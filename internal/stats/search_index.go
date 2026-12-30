package stats

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

// SearchSortMode controls how search results are ordered.
type SearchSortMode int

const (
	SortRelevance SearchSortMode = 0
	SortRecent    SearchSortMode = 1
	SortTokens    SearchSortMode = 2
)

// SearchHit pairs a SessionInfo with its BM25 rank score and best matched snippet.
type SearchHit struct {
	Session      SessionInfo
	Score        float64
	MatchField   string // "user", "agent", "title", "meta", or ""
	MatchSnippet string
}

// SearchResult holds paginated FTS5 hits plus index coverage metrics.
type SearchResult struct {
	Hits          []SearchHit
	TotalMatched  int
	IndexedBodies int
	TotalDocs     int
}

// SearchIndex manages the persistent SQLite FTS5 + BM25 index for all local agent sessions.
type SearchIndex struct {
	db                 *sql.DB
	dbPath             string
	legacyV2Path       string
	legacyV1Path       string
	writeMu            sync.Mutex
	cachedIndexed      atomic.Int64
	cachedTotal        atomic.Int64
	statsLoaded        atomic.Bool
	lastSyncedVersion  uint64
	lastSyncedAgyStamp string
}

const (
	searchSchemaVersion     = "4"
	maxIndexedUserBytes     = 48 * 1024
	maxIndexedAgentBytes    = 24 * 1024
	maxSingleUserTurnBytes  = 12 * 1024
	maxSingleAgentTurnBytes = 8 * 1024
	agyLiveWindowSec        = 60 * 60
)

// DefaultSearchIndexPath returns ~/Library/Caches/agycount/search_index_v3.sqlite.
func DefaultSearchIndexPath() string {
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "agycount", "search_index_v3.sqlite")
}

// OpenDefaultSearchIndex opens or initializes the default persistent FTS5 index DB.
func OpenDefaultSearchIndex() (*SearchIndex, error) {
	return OpenSearchIndex(DefaultSearchIndexPath())
}

// OpenSearchIndex opens (or creates) a SQLite FTS5 search index at dbPath (or ":memory:").
func OpenSearchIndex(dbPath string) (*SearchIndex, error) {
	if dbPath == "" {
		dbPath = ":memory:"
	}
	isMem := dbPath == ":memory:" || strings.Contains(dbPath, ":memory:")
	if !isMem {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			return nil, err
		}
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, err
	}
	if isMem {
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
	} else {
		db.SetMaxOpenConns(2)
		db.SetMaxIdleConns(1)
		db.SetConnMaxIdleTime(30 * time.Second)
	}

	pragmas := []string{
		"PRAGMA busy_timeout = 5000;",
		"PRAGMA temp_store = MEMORY;",
		"PRAGMA cache_size = -4096;",
	}
	if !isMem {
		pragmas = append(pragmas,
			"PRAGMA journal_mode = WAL;",
			"PRAGMA synchronous = NORMAL;",
			"PRAGMA journal_size_limit = 16777216;",
		)
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, err
		}
	}

	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS index_meta (k TEXT PRIMARY KEY, v TEXT NOT NULL);`); err != nil {
		_ = db.Close()
		return nil, err
	}

	var existingVer string
	_ = db.QueryRow(`SELECT v FROM index_meta WHERE k = 'schema_version'`).Scan(&existingVer)
	upgradedInPlace := existingVer != "" && existingVer != searchSchemaVersion
	if upgradedInPlace {
		_, _ = db.Exec(`
			DROP TABLE IF EXISTS sessions_fts;
			DROP TABLE IF EXISTS sessions_body;
			DROP TABLE IF EXISTS sessions_doc;
			DELETE FROM index_meta WHERE k = 'agy_summary_stamp';
		`)
		if !isMem {
			_, _ = db.Exec(`VACUUM;`)
		}
	}

	schema := `
	CREATE TABLE IF NOT EXISTS sessions_doc (
		doc_id       INTEGER PRIMARY KEY,
		conv_key     TEXT UNIQUE NOT NULL,
		source       TEXT NOT NULL,
		session_id   TEXT NOT NULL,
		title        TEXT NOT NULL,
		preview      TEXT NOT NULL,
		cwd          TEXT NOT NULL,
		model        TEXT NOT NULL,
		source_path  TEXT NOT NULL,
		responses    INTEGER NOT NULL,
		input_tok    INTEGER NOT NULL,
		output_tok   INTEGER NOT NULL,
		cache_read   INTEGER NOT NULL,
		cache_write  INTEGER NOT NULL,
		total_only   INTEGER NOT NULL,
		total_tokens INTEGER NOT NULL,
		first_ts     INTEGER NOT NULL,
		last_ts      INTEGER NOT NULL,
		meta_sig     TEXT NOT NULL,
		body_stamp   TEXT NOT NULL,
		body_indexed INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE IF NOT EXISTS sessions_body (
		doc_id    INTEGER PRIMARY KEY,
		user_raw  TEXT NOT NULL,
		agent_raw TEXT NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_sessions_doc_sync ON sessions_doc(conv_key, doc_id, meta_sig, body_stamp, body_indexed);
	CREATE INDEX IF NOT EXISTS idx_sessions_doc_body ON sessions_doc(body_indexed, last_ts DESC);
	CREATE INDEX IF NOT EXISTS idx_sessions_doc_ts ON sessions_doc(last_ts DESC, total_tokens DESC);
	CREATE INDEX IF NOT EXISTS idx_sessions_doc_tokens ON sessions_doc(total_tokens DESC, last_ts DESC);
	CREATE INDEX IF NOT EXISTS idx_sessions_doc_source_ts ON sessions_doc(source, last_ts DESC, total_tokens DESC);
	CREATE INDEX IF NOT EXISTS idx_sessions_doc_source_tokens ON sessions_doc(source, total_tokens DESC, last_ts DESC);
	CREATE VIRTUAL TABLE IF NOT EXISTS sessions_fts USING fts5(
		conv_key UNINDEXED,
		user_text,
		agent_text,
		title_text,
		meta_text,
		tokenize='unicode61 remove_diacritics 2',
		content='',
		contentless_delete=1
	);`
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, err
	}
	_, _ = db.Exec(`INSERT OR REPLACE INTO index_meta(k, v) VALUES ('schema_version', ?)`, searchSchemaVersion)

	var legacyV2, legacyV1 string
	if !isMem && filepath.Base(dbPath) == "search_index_v3.sqlite" {
		dir := filepath.Dir(dbPath)
		candV2 := filepath.Join(dir, "search_index_v2.sqlite")
		if _, stErr := os.Stat(candV2); stErr == nil {
			legacyV2 = candV2
		}
		candV1 := filepath.Join(dir, "search_index_v1.sqlite")
		if _, stErr := os.Stat(candV1); stErr == nil {
			legacyV1 = candV1
		}
	}

	idx := &SearchIndex{
		db:           db,
		dbPath:       dbPath,
		legacyV2Path: legacyV2,
		legacyV1Path: legacyV1,
	}
	_, _, _ = idx.refreshStats()
	return idx, nil
}

// Close closes the underlying SQLite connection safely.
func (idx *SearchIndex) Close() error {
	if idx == nil || idx.db == nil {
		return nil
	}
	idx.writeMu.Lock()
	defer idx.writeMu.Unlock()
	return idx.db.Close()
}

func (idx *SearchIndex) refreshStats() (indexedBodies int, totalDocs int, err error) {
	if idx == nil || idx.db == nil {
		return 0, 0, nil
	}
	err = idx.db.QueryRow(`SELECT coalesce(sum(CASE WHEN body_indexed > 0 THEN 1 ELSE 0 END), 0), count(*) FROM sessions_doc`).Scan(&indexedBodies, &totalDocs)
	if err == nil {
		idx.cachedIndexed.Store(int64(indexedBodies))
		idx.cachedTotal.Store(int64(totalDocs))
		idx.statsLoaded.Store(true)
	}
	return indexedBodies, totalDocs, err
}

// Stats returns cached (indexedBodies, totalDocs) without scanning SQLite on hot query paths.
func (idx *SearchIndex) Stats() (indexedBodies int, totalDocs int, err error) {
	if idx == nil || idx.db == nil {
		return 0, 0, nil
	}
	if idx.statsLoaded.Load() {
		return int(idx.cachedIndexed.Load()), int(idx.cachedTotal.Load()), nil
	}
	return idx.refreshStats()
}

func isASCIIWordRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_'
}

func isCJKUnified(r rune) bool {
	return unicode.Is(unicode.Han, r)
}

func containsCJKRun(s string, minRun int) bool {
	run := 0
	for _, r := range s {
		if isCJKUnified(r) {
			run++
			if run >= minRun {
				return true
			}
		} else {
			run = 0
		}
	}
	return false
}

// splitCamelCase splits ASCII identifiers like NativeMermaidRenderer, inlineCode, XMLParser, or TokBar
// into lowercased subwords when CamelCase boundaries exist.
func splitCamelCase(raw string) []string {
	if len(raw) < 2 {
		return nil
	}
	hasBoundary := false
	for i := 1; i < len(raw); i++ {
		prev, cur := raw[i-1], raw[i]
		prevLower := prev >= 'a' && prev <= 'z'
		prevUpper := prev >= 'A' && prev <= 'Z'
		prevDigit := prev >= '0' && prev <= '9'
		curUpper := cur >= 'A' && cur <= 'Z'
		curLower := cur >= 'a' && cur <= 'z'
		if (prevLower || prevDigit) && curUpper {
			hasBoundary = true
			break
		}
		if prevUpper && curUpper && i+1 < len(raw) && raw[i+1] >= 'a' && raw[i+1] <= 'z' {
			hasBoundary = true
			break
		}
		if prev == '_' && (curUpper || curLower) {
			hasBoundary = true
			break
		}
	}
	if !hasBoundary {
		return nil
	}

	var parts []string
	start := 0
	for i := 1; i < len(raw); i++ {
		prev, cur := raw[i-1], raw[i]
		if cur == '_' {
			if i > start {
				parts = append(parts, strings.ToLower(raw[start:i]))
			}
			start = i + 1
			continue
		}
		if prev == '_' {
			start = i
			continue
		}
		prevLower := prev >= 'a' && prev <= 'z'
		prevUpper := prev >= 'A' && prev <= 'Z'
		prevDigit := prev >= '0' && prev <= '9'
		curUpper := cur >= 'A' && cur <= 'Z'
		if ((prevLower || prevDigit) && curUpper) ||
			(prevUpper && curUpper && i+1 < len(raw) && raw[i+1] >= 'a' && raw[i+1] <= 'z') {
			if i > start {
				parts = append(parts, strings.ToLower(raw[start:i]))
			}
			start = i
		}
	}
	if start < len(raw) {
		parts = append(parts, strings.ToLower(raw[start:]))
	}
	if len(parts) <= 1 {
		return nil
	}
	return parts
}

// SegmentForFTS tokenizes mixed English/ASCII and Chinese/CJK runs automatically without spaces.
// ASCII runs stay whole words (plus CamelCase subwords for code identifiers);
// contiguous CJK runs >= 2 emit overlapping 2-rune bigrams.
func SegmentForFTS(s string) string {
	if s == "" {
		return ""
	}
	var out strings.Builder
	out.Grow(len(s) + len(s)/4)

	writeSep := func() {
		if out.Len() > 0 {
			out.WriteByte(' ')
		}
	}

	var asciiBuf strings.Builder
	var hanBuf []rune

	flushASCII := func() {
		if asciiBuf.Len() == 0 {
			return
		}
		rawWord := asciiBuf.String()
		asciiBuf.Reset()
		low := strings.ToLower(rawWord)
		writeSep()
		out.WriteString(low)
		if parts := splitCamelCase(rawWord); len(parts) > 1 {
			for _, p := range parts {
				if p != "" && p != low {
					writeSep()
					out.WriteString(p)
				}
			}
		}
	}

	flushHan := func() {
		n := len(hanBuf)
		if n == 0 {
			return
		}
		if n == 1 {
			writeSep()
			out.WriteRune(hanBuf[0])
		} else {
			for i := 0; i < n-1; i++ {
				writeSep()
				out.WriteRune(hanBuf[i])
				out.WriteRune(hanBuf[i+1])
			}
			// Emit trailing rune so 1-char CJK prefix queries ("图"*) hit FTS5 directly without LIKE table scans.
			writeSep()
			out.WriteRune(hanBuf[n-1])
		}
		hanBuf = hanBuf[:0]
	}

	for _, r := range s {
		switch {
		case isASCIIWordRune(r):
			flushHan()
			asciiBuf.WriteRune(r)
		case isCJKUnified(r):
			flushASCII()
			hanBuf = append(hanBuf, r)
		default:
			flushASCII()
			flushHan()
		}
	}
	flushASCII()
	flushHan()
	return out.String()
}

// BuildFTSQuery parses user input into safe FTS5 MATCH tokens, companion 1-char CJK LIKE terms,
// and original lowercased raw terms for snippet extraction.
func BuildFTSQuery(query string) (ftsExpr string, likeTerms []string, rawTerms []string) {
	q := strings.TrimSpace(query)
	if q == "" {
		return "", nil, nil
	}

	rawSeen := map[string]struct{}{}
	for _, f := range strings.Fields(strings.ToLower(q)) {
		if f != "" {
			if _, ok := rawSeen[f]; !ok {
				rawSeen[f] = struct{}{}
				rawTerms = append(rawTerms, f)
			}
		}
	}

	var ftsTokens []string
	ftsSeen := map[string]struct{}{}
	likeSeen := map[string]struct{}{}

	addFTSToken := func(tok string, prefix bool) {
		if tok == "" {
			return
		}
		expr := `"` + strings.ReplaceAll(tok, `"`, `""`) + `"`
		if prefix {
			expr += "*"
		}
		if _, ok := ftsSeen[expr]; !ok {
			ftsSeen[expr] = struct{}{}
			ftsTokens = append(ftsTokens, expr)
		}
	}

	addRawPiece := func(piece string) {
		piece = strings.TrimSpace(strings.ToLower(piece))
		if piece != "" {
			if _, ok := rawSeen[piece]; !ok {
				rawSeen[piece] = struct{}{}
				rawTerms = append(rawTerms, piece)
			}
		}
	}

	var asciiBuf strings.Builder
	var hanBuf []rune

	flushASCII := func() {
		if asciiBuf.Len() == 0 {
			return
		}
		rawWord := asciiBuf.String()
		asciiBuf.Reset()
		tok := strings.ToLower(rawWord)
		addRawPiece(tok)
		if parts := splitCamelCase(rawWord); len(parts) > 1 {
			for i, p := range parts {
				if p == "" {
					continue
				}
				addRawPiece(p)
				addFTSToken(p, i == len(parts)-1 && len(p) >= 2)
			}
			return
		}
		addFTSToken(tok, len(tok) >= 2)
	}

	flushHan := func() {
		n := len(hanBuf)
		if n == 0 {
			return
		}
		addRawPiece(string(hanBuf))
		if n == 1 {
			lt := string(hanBuf)
			if _, ok := likeSeen[lt]; !ok {
				likeSeen[lt] = struct{}{}
				likeTerms = append(likeTerms, lt)
			}
		} else {
			for i := 0; i < n-1; i++ {
				bi := string(hanBuf[i : i+2])
				addFTSToken(bi, false)
			}
		}
		hanBuf = hanBuf[:0]
	}

	for _, r := range q {
		switch {
		case isASCIIWordRune(r):
			flushHan()
			asciiBuf.WriteRune(r)
		case isCJKUnified(r):
			flushASCII()
			hanBuf = append(hanBuf, r)
		default:
			flushASCII()
			flushHan()
		}
	}
	flushASCII()
	flushHan()

	// Sort rawTerms longest-first so snippets match specific phrases before short tokens.
	sort.SliceStable(rawTerms, func(i, j int) bool {
		return utf8.RuneCountInString(rawTerms[i]) > utf8.RuneCountInString(rawTerms[j])
	})

	return strings.Join(ftsTokens, " "), likeTerms, rawTerms
}

func agySummariesStampAndMtime(agyDirs []string) (string, int64) {
	if len(agyDirs) == 0 {
		return "", 0
	}
	seenDB := make(map[string]struct{}, len(agyDirs)*2)
	var parts []string
	var maxMtime int64
	for _, dir := range agyDirs {
		if dir == "" {
			continue
		}
		candidates := []string{
			filepath.Join(filepath.Dir(dir), "conversation_summaries.db"),
			filepath.Join(dir, "conversation_summaries.db"),
		}
		for _, dbPath := range candidates {
			if _, ok := seenDB[dbPath]; ok {
				continue
			}
			seenDB[dbPath] = struct{}{}
			if st, ok := statDB(dbPath); ok {
				parts = append(parts, fmt.Sprintf("%s:%d:%d:%d:%d", dbPath, st.DBMtimeNano, st.DBSize, st.WALMtimeNano, st.WALSize))
				if st.DBMtimeNano > maxMtime {
					maxMtime = st.DBMtimeNano
				}
				if st.WALMtimeNano > maxMtime {
					maxMtime = st.WALMtimeNano
				}
			}
		}
	}
	return strings.Join(parts, "|"), maxMtime
}

func agySummariesStamp(agyDirs []string) string {
	stamp, _ := agySummariesStampAndMtime(agyDirs)
	return stamp
}

// SyncSnapshot incrementally synchronizes Snapshot.Sessions (plus Agy conversations_fts & live transcript bodies)
// into the FTS5 index inside a single transaction.
func (idx *SearchIndex) SyncSnapshot(snap *Snapshot, agyDirs []string) (indexedBodies int, totalDocs int, err error) {
	if idx == nil || idx.db == nil || snap == nil {
		return 0, 0, nil
	}

	idx.writeMu.Lock()
	defer idx.writeMu.Unlock()

	curAgyStamp, agyDBMaxMtime := agySummariesStampAndMtime(agyDirs)
	if snap.dataVersion != 0 && idx.lastSyncedVersion == snap.dataVersion && idx.lastSyncedAgyStamp == curAgyStamp {
		return idx.Stats()
	}

	var storedAgyStamp string
	_ = idx.db.QueryRow(`SELECT v FROM index_meta WHERE k = 'agy_summary_stamp'`).Scan(&storedAgyStamp)
	agySummaryChanged := curAgyStamp != "" && curAgyStamp != storedAgyStamp

	type existingRow struct {
		docID       int64
		metaSig     string
		bodyStamp   string
		bodyIndexed int
	}
	existing := make(map[string]existingRow, len(snap.Sessions))
	rows, err := idx.db.Query(`SELECT doc_id, conv_key, meta_sig, body_stamp, body_indexed FROM sessions_doc`)
	if err != nil {
		return 0, 0, err
	}
	for rows.Next() {
		var convKey string
		var r existingRow
		if err := rows.Scan(&r.docID, &convKey, &r.metaSig, &r.bodyStamp, &r.bodyIndexed); err == nil {
			existing[convKey] = r
		}
	}
	_ = rows.Close()

	nowUnix := time.Now().Unix()

	prepared := make([]preparedSession, len(snap.Sessions))
	seen := make(map[string]struct{}, len(snap.Sessions))
	neededAgyIDs := make(map[string]struct{})
	hasAgySession := false
	hasDiff := false
	for i, s := range snap.Sessions {
		seen[s.ConvKey] = struct{}{}
		ms := computeMetaSig(s)
		bs := sessionBodyStamp(s)
		prepared[i] = preparedSession{metaSig: ms, bodyStamp: bs}

		ex, exists := existing[s.ConvKey]
		if s.Source == SourceAgy {
			hasAgySession = true
		}
		if !exists {
			hasDiff = true
			if s.Source == SourceAgy && s.SessionID != "" {
				neededAgyIDs[s.SessionID] = struct{}{}
			}
			continue
		}
		if s.Source == SourceAgy {
			if ex.bodyIndexed != 1 {
				hasDiff = true
				if s.SessionID != "" {
					neededAgyIDs[s.SessionID] = struct{}{}
				}
			}
			if ex.metaSig != ms {
				hasDiff = true
				if s.SessionID != "" && !strings.HasPrefix(ex.bodyStamp, "fts") {
					neededAgyIDs[s.SessionID] = struct{}{}
				}
			}
			continue
		}
		if ex.metaSig != ms || ex.bodyStamp != bs {
			hasDiff = true
		}
	}
	if !hasDiff {
		for ck := range existing {
			if _, ok := seen[ck]; !ok {
				hasDiff = true
				break
			}
		}
	}

	// Read Agy multi-chunk FTS bodies with a 2-pass lightweight diff when conversation_summaries.db
	// has chunk_last_step: Pass 1 scans only (conversation_id, chunk_index, chunk_last_step) (~100KB RAM)
	// to identify only the 1-2 sessions that actually changed, and Pass 2 fetches body text only for those.
	var agyBodies map[string]agyFTSRecord
	var agyStamps map[string]string
	usedFastStamps := false
	if len(agyDirs) > 0 && hasAgySession {
		if agySummaryChanged || storedAgyStamp == "" {
			if stamps, ok := readAgyFTSStamps(agyDirs); ok {
				usedFastStamps = true
				agyStamps = stamps
				for _, s := range snap.Sessions {
					if s.Source != SourceAgy || s.SessionID == "" {
						continue
					}
					if ftsStamp, hasFTS := stamps[s.SessionID]; hasFTS {
						ex, exists := existing[s.ConvKey]
						if !exists || ex.bodyStamp != ftsStamp || ex.bodyIndexed != 1 {
							neededAgyIDs[s.SessionID] = struct{}{}
						}
					}
				}
				if len(neededAgyIDs) > 0 {
					agyBodies = readAgyFTSBodies(agyDirs, neededAgyIDs)
				}
			} else {
				agyBodies = readAgyFTSBodies(agyDirs, nil)
			}
		} else if len(neededAgyIDs) > 0 {
			agyBodies = readAgyFTSBodies(agyDirs, neededAgyIDs)
		}
	}

	// Resolve effective body stamp & live transcript fallback for Agy sessions.
	type agyResolved struct {
		useFTS     bool
		useTr      bool
		ftsRec     agyFTSRecord
		trPath     string
		bodyStamp  string
		bodyChange bool
	}
	agyPlan := make(map[int]agyResolved)
	for i, s := range snap.Sessions {
		if s.Source != SourceAgy {
			continue
		}
		ex, exists := existing[s.ConvKey]
		ftsRec, hasFTSBody := agyBodies[s.SessionID]
		fastStamp, hasFastFTS := "", false
		if usedFastStamps {
			fastStamp, hasFastFTS = agyStamps[s.SessionID]
		}
		hasFTS := hasFTSBody || hasFastFTS

		trPath := ""
		var trStamp dbStamp
		hasTr := false
		// Check live transcript.jsonl when:
		//  (a) session is recent (active within agyLiveWindowSec) and transcript is newer than summaries DB, OR
		//  (b) session has no FTS chunks yet and looks like a real user conversation (title/preview or recent).
		checkTr := s.SourcePath != "" && s.SessionID != "" && (nowUnix-s.LastTS < agyLiveWindowSec || (!hasFTS && (s.Title != "" || s.Preview != "" || nowUnix-s.LastTS < 24*3600)))
		if checkTr {
			if p, st, ok := statAgyTranscript(s.SourcePath, s.SessionID); ok {
				trPath = p
				trStamp = st
				hasTr = true
			}
		}

		trIsNewerThanFTSDB := hasTr && agyDBMaxMtime > 0 && trStamp.DBMtimeNano > agyDBMaxMtime+int64(time.Second)
		trStampStr := ""
		if hasTr {
			trStampStr = "tr:" + strconv.FormatInt(trStamp.DBMtimeNano, 10) + ":" + strconv.FormatInt(trStamp.DBSize, 10)
		}

		var res agyResolved
		switch {
		case hasFTS && !trIsNewerThanFTSDB:
			if hasFTSBody {
				res.useFTS = true
				res.ftsRec = ftsRec
				res.bodyStamp = ftsRec.stamp
				res.bodyChange = !exists || ex.bodyStamp != res.bodyStamp || ex.bodyIndexed != 1
			} else {
				// Fast-stamp matched existing body_stamp exactly — unchanged, zero body I/O!
				res.bodyStamp = fastStamp
				res.bodyChange = !exists || ex.bodyStamp != fastStamp || ex.bodyIndexed != 1
			}
		case hasTr && (!hasFTS || trIsNewerThanFTSDB):
			// If we already hold an FTS body and this wasn't a full FTS scan, only switch to transcript when newer than DB or no FTS body yet.
			if exists && strings.HasPrefix(ex.bodyStamp, "fts") && !trIsNewerThanFTSDB {
				res.bodyStamp = ex.bodyStamp
				res.bodyChange = ex.bodyIndexed != 1
			} else {
				res.useTr = true
				res.trPath = trPath
				res.bodyStamp = trStampStr
				res.bodyChange = !exists || ex.bodyStamp != res.bodyStamp || ex.bodyIndexed != 1
			}
		case exists:
			// Never wipe previously indexed body when conversation_summaries.db hasn't updated yet.
			res.bodyStamp = ex.bodyStamp
			res.bodyChange = ex.bodyIndexed != 1
		default:
			res.bodyStamp = "prev:" + prepared[i].bodyStamp
			res.bodyChange = true
		}

		prepared[i].bodyStamp = res.bodyStamp
		if res.bodyChange {
			hasDiff = true
		}
		agyPlan[i] = res
	}

	if !hasDiff {
		if agySummaryChanged {
			_, _ = idx.db.Exec(`INSERT OR REPLACE INTO index_meta(k, v) VALUES ('agy_summary_stamp', ?)`, curAgyStamp)
		}
		idx.lastSyncedVersion = snap.dataVersion
		idx.lastSyncedAgyStamp = curAgyStamp
		return idx.Stats()
	}

	tx, err := idx.db.Begin()
	if err != nil {
		return 0, 0, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	// Remove sessions that no longer exist on disk.
	delFTS, err := tx.Prepare(`DELETE FROM sessions_fts WHERE rowid = ?`)
	if err != nil {
		return 0, 0, err
	}
	defer delFTS.Close()
	delBody, err := tx.Prepare(`DELETE FROM sessions_body WHERE doc_id = ?`)
	if err != nil {
		return 0, 0, err
	}
	defer delBody.Close()
	delDoc, err := tx.Prepare(`DELETE FROM sessions_doc WHERE doc_id = ?`)
	if err != nil {
		return 0, 0, err
	}
	defer delDoc.Close()

	for ck, ex := range existing {
		if _, ok := seen[ck]; !ok {
			if _, err = delFTS.Exec(ex.docID); err != nil {
				return 0, 0, err
			}
			if _, err = delBody.Exec(ex.docID); err != nil {
				return 0, 0, err
			}
			if _, err = delDoc.Exec(ex.docID); err != nil {
				return 0, 0, err
			}
		}
	}

	insDoc, err := tx.Prepare(`
		INSERT INTO sessions_doc(
			conv_key, source, session_id, title, preview, cwd, model, source_path,
			responses, input_tok, output_tok, cache_read, cache_write,
			total_only, total_tokens, first_ts, last_ts, meta_sig, body_stamp, body_indexed
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, 0, err
	}
	defer insDoc.Close()

	updDoc, err := tx.Prepare(`
		UPDATE sessions_doc SET
			source = ?, session_id = ?, title = ?, preview = ?, cwd = ?, model = ?, source_path = ?,
			responses = ?, input_tok = ?, output_tok = ?, cache_read = ?,
			cache_write = ?, total_only = ?, total_tokens = ?, first_ts = ?, last_ts = ?,
			meta_sig = ?, body_stamp = ?, body_indexed = ?
		WHERE doc_id = ?`)
	if err != nil {
		return 0, 0, err
	}
	defer updDoc.Close()

	selBody, err := tx.Prepare(`SELECT user_raw, agent_raw FROM sessions_body WHERE doc_id = ?`)
	if err != nil {
		return 0, 0, err
	}
	defer selBody.Close()

	upsertBody, err := tx.Prepare(`INSERT OR REPLACE INTO sessions_body(doc_id, user_raw, agent_raw) VALUES (?, ?, ?)`)
	if err != nil {
		return 0, 0, err
	}
	defer upsertBody.Close()

	insFTS, err := tx.Prepare(`
		INSERT INTO sessions_fts(rowid, conv_key, user_text, agent_text, title_text, meta_text)
		VALUES (?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, 0, err
	}
	defer insFTS.Close()

	for i, s := range snap.Sessions {
		metaSig := prepared[i].metaSig
		curStamp := prepared[i].bodyStamp
		ex, exists := existing[s.ConvKey]

		if s.Source == SourceAgy {
			plan := agyPlan[i]
			if exists && ex.metaSig == metaSig && !plan.bodyChange {
				continue
			}

			var userRaw, agentRaw string
			switch {
			case plan.useFTS && plan.bodyChange:
				userRaw = plan.ftsRec.userRaw
				agentRaw = plan.ftsRec.agentRaw
				if userRaw == "" && strings.TrimSpace(s.Preview) != "" {
					userRaw = capHeadTail(s.Preview, maxIndexedUserBytes)
				}
			case plan.useTr && plan.bodyChange:
				userRaw, agentRaw = extractAgyTranscriptBodies(plan.trPath)
				if userRaw == "" && agentRaw == "" && exists {
					// Keep previous indexed body if transcript had no user/assistant text (e.g. subagent).
					_ = selBody.QueryRow(ex.docID).Scan(&userRaw, &agentRaw)
				}
				if userRaw == "" && strings.TrimSpace(s.Preview) != "" {
					userRaw = capHeadTail(s.Preview, maxIndexedUserBytes)
				}
			default:
				if exists {
					_ = selBody.QueryRow(ex.docID).Scan(&userRaw, &agentRaw)
				}
				if userRaw == "" && strings.TrimSpace(s.Preview) != "" {
					userRaw = capHeadTail(s.Preview, maxIndexedUserBytes)
				}
			}
			bodyIndexed := 1

			var docID int64
			if exists {
				docID = ex.docID
				if _, err = updDoc.Exec(
					string(s.Source), s.SessionID, s.Title, s.Preview, s.CWD, s.Model, s.SourcePath,
					s.Responses, s.Input, s.Output, s.CacheRead,
					s.CacheWrite, s.TotalOnly, s.TotalTokens, s.FirstTS, s.LastTS,
					metaSig, curStamp, bodyIndexed, docID,
				); err != nil {
					return 0, 0, err
				}
				if _, err = delFTS.Exec(docID); err != nil {
					return 0, 0, err
				}
			} else {
				res, iErr := insDoc.Exec(
					s.ConvKey, string(s.Source), s.SessionID, s.Title, s.Preview, s.CWD, s.Model, s.SourcePath,
					s.Responses, s.Input, s.Output, s.CacheRead, s.CacheWrite,
					s.TotalOnly, s.TotalTokens, s.FirstTS, s.LastTS, metaSig, curStamp, bodyIndexed,
				)
				if iErr != nil {
					return 0, 0, iErr
				}
				docID, err = res.LastInsertId()
				if err != nil {
					return 0, 0, err
				}
			}

			if _, err = upsertBody.Exec(docID, userRaw, agentRaw); err != nil {
				return 0, 0, err
			}

			if _, err = insFTS.Exec(
				docID,
				s.ConvKey,
				SegmentForFTS(userRaw),
				SegmentForFTS(agentRaw),
				SegmentForFTS(s.Title),
				SegmentForFTS(buildMetaText(s)),
			); err != nil {
				return 0, 0, err
			}
			continue
		}

		if exists && ex.metaSig == metaSig && ex.bodyStamp == curStamp {
			continue
		}

		var userRaw, agentRaw string
		bodyIndexed := ex.bodyIndexed
		if exists && ex.bodyStamp == curStamp {
			_ = selBody.QueryRow(ex.docID).Scan(&userRaw, &agentRaw)
		} else {
			if strings.TrimSpace(s.Preview) != "" {
				userRaw = capHeadTail(s.Preview, maxIndexedUserBytes)
			}
			// Mark unindexed unless there is no source file/DB to extract later.
			if s.SourcePath == "" {
				bodyIndexed = 1
			} else {
				bodyIndexed = 0
			}
		}

		var docID int64
		if exists {
			docID = ex.docID
			if _, err = updDoc.Exec(
				string(s.Source), s.SessionID, s.Title, s.Preview, s.CWD, s.Model, s.SourcePath,
				s.Responses, s.Input, s.Output, s.CacheRead,
				s.CacheWrite, s.TotalOnly, s.TotalTokens, s.FirstTS, s.LastTS,
				metaSig, curStamp, bodyIndexed, docID,
			); err != nil {
				return 0, 0, err
			}
			if _, err = delFTS.Exec(docID); err != nil {
				return 0, 0, err
			}
		} else {
			res, iErr := insDoc.Exec(
				s.ConvKey, string(s.Source), s.SessionID, s.Title, s.Preview, s.CWD, s.Model, s.SourcePath,
				s.Responses, s.Input, s.Output, s.CacheRead, s.CacheWrite,
				s.TotalOnly, s.TotalTokens, s.FirstTS, s.LastTS, metaSig, curStamp, bodyIndexed,
			)
			if iErr != nil {
				return 0, 0, iErr
			}
			docID, err = res.LastInsertId()
			if err != nil {
				return 0, 0, err
			}
		}

		if _, err = upsertBody.Exec(docID, userRaw, agentRaw); err != nil {
			return 0, 0, err
		}

		if _, err = insFTS.Exec(
			docID,
			s.ConvKey,
			SegmentForFTS(userRaw),
			SegmentForFTS(agentRaw),
			SegmentForFTS(s.Title),
			SegmentForFTS(buildMetaText(s)),
		); err != nil {
			return 0, 0, err
		}
	}

	if curAgyStamp != "" {
		_, _ = tx.Exec(`INSERT OR REPLACE INTO index_meta(k, v) VALUES ('agy_summary_stamp', ?)`, curAgyStamp)
	}

	if err = tx.Commit(); err != nil {
		return 0, 0, err
	}

	idx.lastSyncedVersion = snap.dataVersion
	idx.lastSyncedAgyStamp = curAgyStamp
	_, _ = idx.db.Exec("PRAGMA shrink_memory;")
	indexedBodies, totalDocs, err = idx.refreshStats()
	if err == nil && indexedBodies >= totalDocs && (idx.legacyV2Path != "" || idx.legacyV1Path != "") {
		// Cleanup stale legacy index files immediately if all docs are already indexed (e.g. Agy-only).
		v2 := idx.legacyV2Path
		v1 := idx.legacyV1Path
		idx.legacyV2Path = ""
		idx.legacyV1Path = ""
		if idx.dbPath != ":memory:" && !strings.Contains(idx.dbPath, ":memory:") {
			_, _ = idx.db.Exec("PRAGMA wal_checkpoint(TRUNCATE);")
		}
		go removeLegacySQLiteFiles(v2, v1)
	}
	return indexedBodies, totalDocs, err
}

type jobItem struct {
	docID      int64
	convKey    string
	source     SourceKey
	sessionID  string
	title      string
	preview    string
	cwd        string
	model      string
	sourcePath string
	stamp      string
}

type preparedSession struct {
	metaSig   string
	bodyStamp string
}

func loadLegacyV2Bodies(v2Path string, jobs []jobItem) map[string][2]string {
	if v2Path == "" || len(jobs) == 0 {
		return nil
	}
	if _, err := os.Stat(v2Path); err != nil {
		return nil
	}
	db, err := sql.Open("sqlite", v2Path)
	if err != nil {
		return nil
	}
	defer db.Close()
	_, _ = db.Exec("PRAGMA query_only = ON;")
	_, _ = db.Exec("PRAGMA busy_timeout = 1000;")

	stampByKey := make(map[string]string, len(jobs))
	placeholders := make([]string, len(jobs))
	args := make([]any, len(jobs))
	for i, j := range jobs {
		stampByKey[j.convKey] = j.stamp
		placeholders[i] = "?"
		args[i] = j.convKey
	}

	rows, err := db.Query(
		`SELECT d.conv_key, d.body_stamp, b.user_raw, b.agent_raw
		 FROM sessions_doc d
		 JOIN sessions_body b ON b.doc_id = d.doc_id
		 WHERE d.body_indexed = 1 AND d.conv_key IN (`+strings.Join(placeholders, ",")+`)`,
		args...,
	)
	if err != nil {
		return nil
	}
	defer rows.Close()

	out := make(map[string][2]string, len(jobs))
	for rows.Next() {
		var ck, stamp, uRaw, aRaw string
		if rows.Scan(&ck, &stamp, &uRaw, &aRaw) == nil {
			if wantStamp, ok := stampByKey[ck]; ok && wantStamp == stamp {
				out[ck] = [2]string{uRaw, aRaw}
			}
		}
	}
	return out
}

func loadLegacyV1Bodies(v1Path string, jobs []jobItem) map[string][2]string {
	if v1Path == "" || len(jobs) == 0 {
		return nil
	}
	if _, err := os.Stat(v1Path); err != nil {
		return nil
	}
	db, err := sql.Open("sqlite", v1Path)
	if err != nil {
		return nil
	}
	defer db.Close()
	_, _ = db.Exec("PRAGMA query_only = ON;")
	_, _ = db.Exec("PRAGMA busy_timeout = 1000;")

	stampByKey := make(map[string]string, len(jobs))
	placeholders := make([]string, len(jobs))
	args := make([]any, len(jobs))
	for i, j := range jobs {
		stampByKey[j.convKey] = j.stamp
		placeholders[i] = "?"
		args[i] = j.convKey
	}

	rows, err := db.Query(
		`SELECT conv_key, body_stamp, user_raw, agent_raw FROM sessions_doc WHERE body_indexed = 1 AND conv_key IN (`+strings.Join(placeholders, ",")+`)`,
		args...,
	)
	if err != nil {
		return nil
	}
	defer rows.Close()

	out := make(map[string][2]string, len(jobs))
	for rows.Next() {
		var ck, stamp, uRaw, aRaw string
		if rows.Scan(&ck, &stamp, &uRaw, &aRaw) == nil {
			if wantStamp, ok := stampByKey[ck]; ok && wantStamp == stamp {
				out[ck] = [2]string{uRaw, aRaw}
			}
		}
	}
	return out
}

func removeLegacySQLiteFiles(paths ...string) {
	for _, p := range paths {
		if p == "" {
			continue
		}
		_ = os.Remove(p)
		_ = os.Remove(p + "-wal")
		_ = os.Remove(p + "-shm")
	}
}

func (idx *SearchIndex) cleanupLegacyAndCheckpoint() {
	idx.writeMu.Lock()
	v2 := idx.legacyV2Path
	v1 := idx.legacyV1Path
	idx.legacyV2Path = ""
	idx.legacyV1Path = ""
	if idx.db != nil && idx.dbPath != ":memory:" && !strings.Contains(idx.dbPath, ":memory:") {
		_, _ = idx.db.Exec("PRAGMA wal_checkpoint(TRUNCATE);")
		_, _ = idx.db.Exec("PRAGMA shrink_memory;")
	}
	idx.writeMu.Unlock()

	removeLegacySQLiteFiles(v2, v1)
}

// IndexBodyBatch extracts full User + Agent text for up to maxSessions unindexed docs (newest first).
func (idx *SearchIndex) IndexBodyBatch(maxSessions int) (processed int, remaining int, err error) {
	if idx == nil || idx.db == nil || maxSessions <= 0 {
		return 0, 0, nil
	}

	rows, err := idx.db.Query(`
		SELECT doc_id, conv_key, source, session_id, title, preview, cwd, model, source_path, body_stamp
		FROM sessions_doc
		WHERE body_indexed = 0
		ORDER BY last_ts DESC
		LIMIT ?`, maxSessions)
	if err != nil {
		return 0, 0, err
	}
	var jobs []jobItem
	for rows.Next() {
		var j jobItem
		var srcStr string
		if scanErr := rows.Scan(&j.docID, &j.convKey, &srcStr, &j.sessionID, &j.title, &j.preview, &j.cwd, &j.model, &j.sourcePath, &j.stamp); scanErr == nil {
			j.source = SourceKey(srcStr)
			jobs = append(jobs, j)
		}
	}
	_ = rows.Close()

	if len(jobs) == 0 {
		indexed, total, _ := idx.refreshStats()
		remaining = max(0, total-indexed)
		if remaining == 0 {
			idx.cleanupLegacyAndCheckpoint()
		}
		return 0, remaining, nil
	}

	idx.writeMu.Lock()
	v2Path := idx.legacyV2Path
	v1Path := idx.legacyV1Path
	idx.writeMu.Unlock()

	legacyCached := loadLegacyV2Bodies(v2Path, jobs)
	if v1Path != "" && len(legacyCached) < len(jobs) {
		v1 := loadLegacyV1Bodies(v1Path, jobs)
		if legacyCached == nil {
			legacyCached = v1
		} else {
			for k, v := range v1 {
				if _, ok := legacyCached[k]; !ok {
					legacyCached[k] = v
				}
			}
		}
	}

	type jobResult struct {
		job      jobItem
		userRaw  string
		agentRaw string
	}

	results := make([]jobResult, 0, len(jobs))
	var pendingJobs []jobItem
	for _, j := range jobs {
		if pair, ok := legacyCached[j.convKey]; ok {
			uRaw, aRaw := pair[0], pair[1]
			if uRaw == "" && j.preview != "" {
				uRaw = capHeadTail(j.preview, maxIndexedUserBytes)
			}
			results = append(results, jobResult{job: j, userRaw: uRaw, agentRaw: aRaw})
		} else {
			pendingJobs = append(pendingJobs, j)
		}
	}

	if len(pendingJobs) > 0 {
		workers := min(runtime.NumCPU(), 3)
		if workers < 1 {
			workers = 1
		}
		jobCh := make(chan jobItem, len(pendingJobs))
		resCh := make(chan jobResult, len(pendingJobs))
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := range jobCh {
					uRaw, aRaw := extractSessionBodies(j.source, j.sourcePath, j.sessionID)
					if uRaw == "" && j.preview != "" {
						uRaw = capHeadTail(j.preview, maxIndexedUserBytes)
					}
					resCh <- jobResult{job: j, userRaw: uRaw, agentRaw: aRaw}
				}
			}()
		}
		for _, j := range pendingJobs {
			jobCh <- j
		}
		close(jobCh)
		wg.Wait()
		close(resCh)

		for r := range resCh {
			results = append(results, r)
		}
	}

	idx.writeMu.Lock()
	tx, err := idx.db.Begin()
	if err != nil {
		idx.writeMu.Unlock()
		return 0, 0, err
	}
	commitOK := false
	defer func() {
		if !commitOK {
			_ = tx.Rollback()
		}
	}()

	updDoc, err := tx.Prepare(`UPDATE sessions_doc SET body_indexed = 1 WHERE doc_id = ?`)
	if err != nil {
		idx.writeMu.Unlock()
		return 0, 0, err
	}
	defer updDoc.Close()

	upsertBody, err := tx.Prepare(`INSERT OR REPLACE INTO sessions_body(doc_id, user_raw, agent_raw) VALUES (?, ?, ?)`)
	if err != nil {
		idx.writeMu.Unlock()
		return 0, 0, err
	}
	defer upsertBody.Close()

	delFTS, err := tx.Prepare(`DELETE FROM sessions_fts WHERE rowid = ?`)
	if err != nil {
		idx.writeMu.Unlock()
		return 0, 0, err
	}
	defer delFTS.Close()

	insFTS, err := tx.Prepare(`INSERT INTO sessions_fts(rowid, conv_key, user_text, agent_text, title_text, meta_text) VALUES (?, ?, ?, ?, ?, ?)`)
	if err != nil {
		idx.writeMu.Unlock()
		return 0, 0, err
	}
	defer insFTS.Close()

	for _, r := range results {
		if _, err = updDoc.Exec(r.job.docID); err != nil {
			idx.writeMu.Unlock()
			return 0, 0, err
		}
		if _, err = upsertBody.Exec(r.job.docID, r.userRaw, r.agentRaw); err != nil {
			idx.writeMu.Unlock()
			return 0, 0, err
		}
		if _, err = delFTS.Exec(r.job.docID); err != nil {
			idx.writeMu.Unlock()
			return 0, 0, err
		}
		metaStr := buildMetaText(SessionInfo{
			Source:    r.job.source,
			CWD:       r.job.cwd,
			Model:     r.job.model,
			SessionID: r.job.sessionID,
		})
		if _, err = insFTS.Exec(
			r.job.docID,
			r.job.convKey,
			SegmentForFTS(r.userRaw),
			SegmentForFTS(r.agentRaw),
			SegmentForFTS(r.job.title),
			SegmentForFTS(metaStr),
		); err != nil {
			idx.writeMu.Unlock()
			return 0, 0, err
		}
		processed++
	}

	if err = tx.Commit(); err != nil {
		idx.writeMu.Unlock()
		return 0, 0, err
	}
	commitOK = true
	_, _ = idx.db.Exec("PRAGMA shrink_memory;")
	indexed, total, _ := idx.refreshStats()
	idx.writeMu.Unlock()

	remaining = max(0, total-indexed)
	if remaining == 0 {
		idx.cleanupLegacyAndCheckpoint()
	}
	return processed, remaining, nil
}

// Search queries the SQLite FTS5 index with BM25 weighting prioritizing User messages > Agent replies > Title > Metadata.
func (idx *SearchIndex) Search(source SourceKey, query string, sortMode SearchSortMode, limit int) (SearchResult, error) {
	return idx.SearchContext(context.Background(), source, query, sortMode, limit)
}

// SearchContext is the cancellation-aware variant of Search for off-main-thread UI typing queries.
func (idx *SearchIndex) SearchContext(ctx context.Context, source SourceKey, query string, sortMode SearchSortMode, limit int) (SearchResult, error) {
	if idx == nil || idx.db == nil {
		return SearchResult{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if limit <= 0 {
		limit = 200
	}

	indexedBodies, totalDocs, err := idx.Stats()
	if err != nil {
		return SearchResult{}, err
	}
	res := SearchResult{
		IndexedBodies: indexedBodies,
		TotalDocs:     totalDocs,
	}

	qTrim := strings.TrimSpace(query)
	if qTrim == "" {
		return idx.searchBrowse(ctx, source, sortMode, limit, res)
	}

	ftsExpr, likeTerms, rawTerms := BuildFTSQuery(qTrim)
	effectiveFTS := combineFTSWithSingleCJK(ftsExpr, likeTerms)
	if effectiveFTS != "" {
		ftsRes, ftsErr := idx.searchFTS(ctx, source, effectiveFTS, rawTerms, sortMode, limit, res)
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		if ftsErr == nil && ftsRes.TotalMatched > 0 {
			return ftsRes, nil
		}
		// Fast metadata-only substring check (<2ms) ONLY for pure-ASCII queries (e.g. mid-word suffix "bar"
		// in "TokBar"). For queries with CJK bigrams, FTS5 already guarantees exact substring recall across
		// title, preview, cwd, model, session_id, and body, so a LIKE fallback on 0 hits can never match.
		if len(rawTerms) > 0 && !containsCJKRun(qTrim, 2) {
			return idx.searchMetaLikeFallback(ctx, source, rawTerms, sortMode, limit, res)
		}
		return res, nil
	}

	// Punctuation-only substring fallback when no word/CJK FTS tokens exist.
	if len(rawTerms) > 0 {
		return idx.searchBodyLikeFallback(ctx, source, rawTerms, sortMode, limit, res)
	}
	return res, nil
}

func combineFTSWithSingleCJK(ftsExpr string, likeTerms []string) string {
	if len(likeTerms) == 0 {
		return ftsExpr
	}
	parts := make([]string, 0, len(likeTerms)+1)
	if ftsExpr != "" {
		parts = append(parts, ftsExpr)
	}
	for _, lt := range likeTerms {
		if lt == "" {
			continue
		}
		parts = append(parts, `"`+strings.ReplaceAll(lt, `"`, `""`)+`"*`)
	}
	return strings.Join(parts, " ")
}

func (idx *SearchIndex) searchBrowse(ctx context.Context, source SourceKey, sortMode SearchSortMode, limit int, res SearchResult) (SearchResult, error) {
	var args []any
	where := ""
	if source != "" && source != SourceAll {
		where = "WHERE source = ?"
		args = append(args, string(source))
		_ = idx.db.QueryRowContext(ctx, `SELECT count(*) FROM sessions_doc `+where, args...).Scan(&res.TotalMatched)
	} else {
		res.TotalMatched = res.TotalDocs
	}
	if ctx.Err() != nil || res.TotalMatched == 0 {
		return res, ctx.Err()
	}

	orderBy := "last_ts DESC, total_tokens DESC"
	if sortMode == SortTokens {
		orderBy = "total_tokens DESC, last_ts DESC"
	}

	qArgs := append(append([]any(nil), args...), limit)
	rows, err := idx.db.QueryContext(ctx, `
		SELECT conv_key, source, session_id, title, preview, cwd, model, source_path,
		       responses, input_tok, output_tok, cache_read, cache_write, total_only, total_tokens, first_ts, last_ts
		FROM sessions_doc `+where+` ORDER BY `+orderBy+` LIMIT ?`, qArgs...)
	if err != nil {
		return res, err
	}
	defer rows.Close()

	res.Hits = make([]SearchHit, 0, min(limit, res.TotalMatched))
	for rows.Next() {
		var s SessionInfo
		var srcStr string
		if scanErr := rows.Scan(
			&s.ConvKey, &srcStr, &s.SessionID, &s.Title, &s.Preview, &s.CWD, &s.Model, &s.SourcePath,
			&s.Responses, &s.Input, &s.Output, &s.CacheRead, &s.CacheWrite, &s.TotalOnly, &s.TotalTokens, &s.FirstTS, &s.LastTS,
		); scanErr == nil {
			s.Source = SourceKey(srcStr)
			res.Hits = append(res.Hits, SearchHit{Session: s})
		}
	}
	return res, rows.Err()
}

func (idx *SearchIndex) fetchBodiesForDocIDs(ctx context.Context, docIDs []int64) (map[int64][2]string, error) {
	if len(docIDs) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(docIDs))
	args := make([]any, len(docIDs))
	for i, id := range docIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	rows, err := idx.db.QueryContext(
		ctx,
		`SELECT doc_id, user_raw, agent_raw FROM sessions_body WHERE doc_id IN (`+strings.Join(placeholders, ",")+`)`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[int64][2]string, len(docIDs))
	for rows.Next() {
		var id int64
		var u, a string
		if rows.Scan(&id, &u, &a) == nil {
			out[id] = [2]string{u, a}
		}
	}
	return out, rows.Err()
}

func (idx *SearchIndex) searchFTS(
	ctx context.Context,
	source SourceKey,
	ftsExpr string,
	rawTerms []string,
	sortMode SearchSortMode,
	limit int,
	res SearchResult,
) (SearchResult, error) {
	if source != "" && source != SourceAll {
		_ = idx.db.QueryRowContext(
			ctx,
			`SELECT count(*) FROM sessions_fts JOIN sessions_doc d ON d.doc_id = sessions_fts.rowid WHERE sessions_fts MATCH ? AND d.source = ?`,
			ftsExpr, string(source),
		).Scan(&res.TotalMatched)
	} else {
		_ = idx.db.QueryRowContext(
			ctx,
			`SELECT count(*) FROM sessions_fts WHERE sessions_fts MATCH ?`,
			ftsExpr,
		).Scan(&res.TotalMatched)
	}

	if ctx.Err() != nil || res.TotalMatched == 0 {
		return res, ctx.Err()
	}

	whereParts := []string{"sessions_fts MATCH ?"}
	whereArgs := []any{ftsExpr}
	if source != "" && source != SourceAll {
		whereParts = append(whereParts, "d.source = ?")
		whereArgs = append(whereArgs, string(source))
	}
	whereSQL := strings.Join(whereParts, " AND ")

	nowTS := time.Now().Unix()
	firstTerm := ""
	if len(rawTerms) > 0 {
		firstTerm = rawTerms[0]
	}

	// Stage 1: Fast Top-K retrieval using ONLY sessions_fts + compact sessions_doc (no large body reads!).
	scoreExpr := `bm25(sessions_fts, 0.0, 24.0, 12.0, 5.0, 1.0)`
	var orderArgs []any
	candLimit := limit
	if sortMode == SortRelevance {
		scoreExpr += ` - (0.35 / (1.0 + max(0.0, (? - d.last_ts) / 2592000.0)))`
		orderArgs = append(orderArgs, float64(nowTS))
		if firstTerm != "" && candLimit < 240 {
			candLimit = 240
		}
	}

	orderSQL := "rank_score ASC, d.last_ts DESC, d.total_tokens DESC"
	switch sortMode {
	case SortRecent:
		orderSQL = "d.last_ts DESC, rank_score ASC"
	case SortTokens:
		orderSQL = "d.total_tokens DESC, rank_score ASC"
	}

	queryArgs := make([]any, 0, len(orderArgs)+len(whereArgs)+1)
	queryArgs = append(queryArgs, orderArgs...)
	queryArgs = append(queryArgs, whereArgs...)
	queryArgs = append(queryArgs, candLimit)

	sqlStr := `
		SELECT d.doc_id, d.conv_key, d.source, d.session_id, d.title, d.preview, d.cwd, d.model, d.source_path,
		       d.responses, d.input_tok, d.output_tok, d.cache_read, d.cache_write,
		       d.total_only, d.total_tokens, d.first_ts, d.last_ts,
		       (` + scoreExpr + `) AS rank_score
		FROM sessions_fts
		JOIN sessions_doc d ON d.doc_id = sessions_fts.rowid
		WHERE ` + whereSQL + `
		ORDER BY ` + orderSQL + `
		LIMIT ?`

	rows, err := idx.db.QueryContext(ctx, sqlStr, queryArgs...)
	if err != nil {
		return res, err
	}

	type ftsCand struct {
		docID int64
		sess  SessionInfo
		score float64
	}
	cands := make([]ftsCand, 0, min(candLimit, res.TotalMatched))
	docIDs := make([]int64, 0, min(candLimit, res.TotalMatched))
	for rows.Next() {
		var c ftsCand
		var srcStr string
		if scanErr := rows.Scan(
			&c.docID, &c.sess.ConvKey, &srcStr, &c.sess.SessionID, &c.sess.Title, &c.sess.Preview, &c.sess.CWD, &c.sess.Model, &c.sess.SourcePath,
			&c.sess.Responses, &c.sess.Input, &c.sess.Output, &c.sess.CacheRead, &c.sess.CacheWrite,
			&c.sess.TotalOnly, &c.sess.TotalTokens, &c.sess.FirstTS, &c.sess.LastTS,
			&c.score,
		); scanErr == nil {
			c.sess.Source = SourceKey(srcStr)
			cands = append(cands, c)
			docIDs = append(docIDs, c.docID)
		}
	}
	_ = rows.Close()
	if ctx.Err() != nil || len(cands) == 0 {
		return res, ctx.Err()
	}

	// Stage 2: Load bodies ONLY for Top-K candidates, apply exact phrase tier boost & extract match snippets in Go.
	bodies, err := idx.fetchBodiesForDocIDs(ctx, docIDs)
	if err != nil {
		return res, err
	}

	if firstTerm != "" {
		for i := range cands {
			pair := bodies[cands[i].docID]
			switch {
			case containsLowerTerm(pair[0], firstTerm):
				cands[i].score -= 12.0
			case containsLowerTerm(pair[1], firstTerm):
				cands[i].score -= 6.0
			case containsLowerTerm(cands[i].sess.Title, firstTerm):
				cands[i].score -= 2.0
			}
		}
		if sortMode == SortRelevance {
			sort.SliceStable(cands, func(i, j int) bool {
				if cands[i].score != cands[j].score {
					return cands[i].score < cands[j].score
				}
				if cands[i].sess.LastTS != cands[j].sess.LastTS {
					return cands[i].sess.LastTS > cands[j].sess.LastTS
				}
				return cands[i].sess.TotalTokens > cands[j].sess.TotalTokens
			})
		}
	}

	if len(cands) > limit {
		cands = cands[:limit]
	}

	res.Hits = make([]SearchHit, 0, len(cands))
	for _, c := range cands {
		pair := bodies[c.docID]
		field, snippet := buildMatchSnippet(pair[0], pair[1], c.sess.Title, buildMetaText(c.sess), rawTerms)
		res.Hits = append(res.Hits, SearchHit{
			Session:      c.sess,
			Score:        c.score,
			MatchField:   field,
			MatchSnippet: snippet,
		})
	}
	return res, nil
}

func hasNonASCIICasedRune(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			for _, r := range s[i:] {
				if r >= utf8.RuneSelf && (unicode.IsLetter(r) && (unicode.ToUpper(r) != r || unicode.ToLower(r) != r)) {
					return true
				}
			}
			return false
		}
	}
	return false
}

func colLikeExpr(col, term string) string {
	if hasNonASCIICasedRune(term) {
		return `lower(` + col + `) LIKE ? ESCAPE '\'`
	}
	return col + ` LIKE ? ESCAPE '\'`
}

func (idx *SearchIndex) searchMetaLikeFallback(
	ctx context.Context,
	source SourceKey,
	rawTerms []string,
	sortMode SearchSortMode,
	limit int,
	res SearchResult,
) (SearchResult, error) {
	whereParts := make([]string, 0, len(rawTerms)+1)
	var args []any
	if source != "" && source != SourceAll {
		whereParts = append(whereParts, "source = ?")
		args = append(args, string(source))
	}
	cols := []string{"title", "preview", "cwd", "model", "session_id", "source"}
	for _, rt := range rawTerms {
		pat := "%" + escapeSQLLike(rt) + "%"
		sub := make([]string, len(cols))
		for i, col := range cols {
			sub[i] = colLikeExpr(col, rt)
			args = append(args, pat)
		}
		whereParts = append(whereParts, "("+strings.Join(sub, " OR ")+")")
	}
	whereSQL := strings.Join(whereParts, " AND ")

	_ = idx.db.QueryRowContext(ctx, `SELECT count(*) FROM sessions_doc WHERE `+whereSQL, args...).Scan(&res.TotalMatched)
	if ctx.Err() != nil || res.TotalMatched == 0 {
		return res, ctx.Err()
	}

	orderSQL := `last_ts DESC, total_tokens DESC`
	if sortMode == SortTokens {
		orderSQL = `total_tokens DESC, last_ts DESC`
	}

	qArgs := append(append([]any(nil), args...), limit)
	rows, err := idx.db.QueryContext(ctx, `
		SELECT doc_id, conv_key, source, session_id, title, preview, cwd, model, source_path,
		       responses, input_tok, output_tok, cache_read, cache_write,
		       total_only, total_tokens, first_ts, last_ts
		FROM sessions_doc
		WHERE `+whereSQL+`
		ORDER BY `+orderSQL+`
		LIMIT ?`, qArgs...)
	if err != nil {
		return res, err
	}
	defer rows.Close()

	type metaHit struct {
		docID int64
		sess  SessionInfo
	}
	var matched []metaHit
	var docIDs []int64
	for rows.Next() {
		var mh metaHit
		var srcStr string
		if scanErr := rows.Scan(
			&mh.docID, &mh.sess.ConvKey, &srcStr, &mh.sess.SessionID, &mh.sess.Title, &mh.sess.Preview, &mh.sess.CWD, &mh.sess.Model, &mh.sess.SourcePath,
			&mh.sess.Responses, &mh.sess.Input, &mh.sess.Output, &mh.sess.CacheRead, &mh.sess.CacheWrite,
			&mh.sess.TotalOnly, &mh.sess.TotalTokens, &mh.sess.FirstTS, &mh.sess.LastTS,
		); scanErr == nil {
			mh.sess.Source = SourceKey(srcStr)
			matched = append(matched, mh)
			docIDs = append(docIDs, mh.docID)
		}
	}
	_ = rows.Close()
	if ctx.Err() != nil || len(matched) == 0 {
		return res, ctx.Err()
	}

	bodies, _ := idx.fetchBodiesForDocIDs(ctx, docIDs)
	res.Hits = make([]SearchHit, 0, len(matched))
	for _, mh := range matched {
		pair := bodies[mh.docID]
		field, snippet := buildMatchSnippet(pair[0], pair[1], mh.sess.Title, buildMetaText(mh.sess), rawTerms)
		res.Hits = append(res.Hits, SearchHit{
			Session:      mh.sess,
			MatchField:   field,
			MatchSnippet: snippet,
		})
	}
	return res, nil
}

func (idx *SearchIndex) searchBodyLikeFallback(
	ctx context.Context,
	source SourceKey,
	rawTerms []string,
	sortMode SearchSortMode,
	limit int,
	res SearchResult,
) (SearchResult, error) {
	whereParts := make([]string, 0, len(rawTerms)+1)
	var args []any
	if source != "" && source != SourceAll {
		whereParts = append(whereParts, "d.source = ?")
		args = append(args, string(source))
	}
	cols := []string{"b.user_raw", "b.agent_raw", "d.title", "d.cwd", "d.model", "d.session_id", "d.source"}
	for _, rt := range rawTerms {
		pat := "%" + escapeSQLLike(rt) + "%"
		sub := make([]string, len(cols))
		for i, col := range cols {
			sub[i] = colLikeExpr(col, rt)
			args = append(args, pat)
		}
		whereParts = append(whereParts, "("+strings.Join(sub, " OR ")+")")
	}
	whereSQL := strings.Join(whereParts, " AND ")

	_ = idx.db.QueryRowContext(
		ctx,
		`SELECT count(*) FROM sessions_doc d LEFT JOIN sessions_body b ON b.doc_id = d.doc_id WHERE `+whereSQL,
		args...,
	).Scan(&res.TotalMatched)
	if ctx.Err() != nil || res.TotalMatched == 0 {
		return res, ctx.Err()
	}

	orderSQL := `d.last_ts DESC, d.total_tokens DESC`
	if sortMode == SortTokens {
		orderSQL = `d.total_tokens DESC, d.last_ts DESC`
	}

	qArgs := append(append([]any(nil), args...), limit)
	rows, err := idx.db.QueryContext(ctx, `
		SELECT d.conv_key, d.source, d.session_id, d.title, d.preview, d.cwd, d.model, d.source_path,
		       coalesce(b.user_raw, ''), coalesce(b.agent_raw, ''),
		       d.responses, d.input_tok, d.output_tok, d.cache_read, d.cache_write,
		       d.total_only, d.total_tokens, d.first_ts, d.last_ts
		FROM sessions_doc d
		LEFT JOIN sessions_body b ON b.doc_id = d.doc_id
		WHERE `+whereSQL+`
		ORDER BY `+orderSQL+`
		LIMIT ?`, qArgs...)
	if err != nil {
		return res, err
	}
	defer rows.Close()

	for rows.Next() {
		var s SessionInfo
		var srcStr, userRaw, agentRaw string
		if scanErr := rows.Scan(
			&s.ConvKey, &srcStr, &s.SessionID, &s.Title, &s.Preview, &s.CWD, &s.Model, &s.SourcePath,
			&userRaw, &agentRaw,
			&s.Responses, &s.Input, &s.Output, &s.CacheRead, &s.CacheWrite,
			&s.TotalOnly, &s.TotalTokens, &s.FirstTS, &s.LastTS,
		); scanErr == nil {
			s.Source = SourceKey(srcStr)
			field, snippet := buildMatchSnippet(userRaw, agentRaw, s.Title, buildMetaText(s), rawTerms)
			res.Hits = append(res.Hits, SearchHit{
				Session:      s,
				MatchField:   field,
				MatchSnippet: snippet,
			})
		}
	}
	return res, rows.Err()
}

func escapeSQLLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

func buildMetaText(s SessionInfo) string {
	parts := make([]string, 0, 4)
	if s.CWD != "" {
		parts = append(parts, s.CWD)
	}
	if s.Model != "" {
		parts = append(parts, s.Model)
	}
	if s.SessionID != "" {
		parts = append(parts, s.SessionID)
	}
	if s.Source != "" {
		parts = append(parts, string(s.Source))
	}
	return strings.Join(parts, " ")
}

func computeMetaSig(s SessionInfo) string {
	h := fnv.New64a()
	writeField := func(v string) {
		_, _ = h.Write([]byte(v))
		_, _ = h.Write([]byte{0})
	}
	writeField(s.Title)
	writeField(s.Preview)
	writeField(s.CWD)
	writeField(s.Model)
	writeField(strconv.Itoa(s.Responses))
	writeField(strconv.FormatInt(s.TotalTokens, 10))
	writeField(strconv.FormatInt(s.LastTS, 10))
	writeField(s.SourcePath)
	return strconv.FormatUint(h.Sum64(), 16)
}

func sessionBodyStamp(s SessionInfo) string {
	switch s.Source {
	case SourceOMP, SourcePi, SourceClaude, SourceCodex:
		if s.SourceMtimeNano != 0 || s.SourceSize != 0 {
			return strconv.FormatInt(s.SourceMtimeNano, 10) + ":" + strconv.FormatInt(s.SourceSize, 10)
		}
		if s.SourcePath != "" {
			if st, err := os.Stat(s.SourcePath); err == nil {
				return strconv.FormatInt(st.ModTime().UnixNano(), 10) + ":" + strconv.FormatInt(st.Size(), 10)
			}
		}
	}
	return fmt.Sprintf("ts:%d:tok:%d", s.LastTS, s.TotalTokens)
}

// buildMatchSnippet prioritizes user message > agent reply > title > metadata for snippet display.
func buildMatchSnippet(userRaw, agentRaw, title, meta string, terms []string) (field string, snippet string) {
	candidates := []struct {
		name string
		text string
	}{
		{name: "user", text: userRaw},
		{name: "agent", text: agentRaw},
		{name: "title", text: title},
		{name: "meta", text: meta},
	}

	for _, c := range candidates {
		if strings.TrimSpace(c.text) == "" {
			continue
		}
		if idx, found := findEarliestTermByte(c.text, terms); found {
			return c.name, extractSnippetWindow(c.text, idx, 74)
		}
	}
	if u := collapseWhitespace(userRaw); u != "" {
		return "user", truncateRunes(u, 74)
	}
	return "", ""
}

func hasASCIILowerLetter(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'a' && s[i] <= 'z' {
			return true
		}
	}
	return false
}

// indexLowerTerm finds lowerTerm inside text case-insensitively without allocating strings.ToLower(text)
// for ASCII and CJK queries.
func indexLowerTerm(text, lowerTerm string) int {
	n := len(lowerTerm)
	if n == 0 {
		return 0
	}
	if len(text) < n {
		return -1
	}
	if !hasASCIILowerLetter(lowerTerm) && !hasNonASCIICasedRune(lowerTerm) {
		return strings.Index(text, lowerTerm)
	}
	if hasNonASCIICasedRune(lowerTerm) {
		return strings.Index(strings.ToLower(text), lowerTerm)
	}
	c0 := lowerTerm[0]
	hasUpper0 := c0 >= 'a' && c0 <= 'z'
	u0 := c0 - ('a' - 'A')
	limit := len(text) - n
	for i := 0; i <= limit; i++ {
		b := text[i]
		if b != c0 && (!hasUpper0 || b != u0) {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			tb := text[i+j]
			if tb >= 'A' && tb <= 'Z' {
				tb += 'a' - 'A'
			}
			if tb != lowerTerm[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func containsLowerTerm(text, lowerTerm string) bool {
	return indexLowerTerm(text, lowerTerm) >= 0
}

func findEarliestTermByte(text string, terms []string) (int, bool) {
	best := -1
	for _, t := range terms {
		if t == "" {
			continue
		}
		if pos := indexLowerTerm(text, t); pos >= 0 {
			if best < 0 || pos < best {
				best = pos
			}
		}
	}
	if best >= 0 {
		return best, true
	}
	return -1, false
}

func extractSnippetWindow(text string, byteIdx int, maxRunes int) string {
	if byteIdx < 0 || byteIdx >= len(text) {
		return truncateRunes(collapseWhitespace(text), maxRunes)
	}
	startByte := byteIdx
	for back := 0; back < 14 && startByte > 0; back++ {
		_, sz := utf8.DecodeLastRuneInString(text[:startByte])
		if sz <= 0 {
			break
		}
		startByte -= sz
	}
	prefixDots := startByte > 0

	endByte := startByte
	for fwd := 0; fwd < maxRunes && endByte < len(text); fwd++ {
		_, sz := utf8.DecodeRuneInString(text[endByte:])
		if sz <= 0 {
			break
		}
		endByte += sz
	}

	snip := collapseWhitespace(text[startByte:endByte])
	if prefixDots && snip != "" {
		snip = "…" + snip
	}
	if endByte < len(text) && snip != "" {
		snip += "…"
	}
	return snip
}

func capHeadTail(s string, maxBytes int) string {
	s = collapseWhitespace(s)
	if len(s) <= maxBytes {
		return s
	}
	half := maxBytes/2 - 16
	if half <= 0 {
		return truncateRunes(s, 200)
	}
	// Trim cleanly on UTF-8 rune boundaries.
	head := s[:half]
	for len(head) > 0 && !utf8.ValidString(head) {
		head = head[:len(head)-1]
	}
	tailStart := len(s) - half
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	return head + "\n...\n" + s[tailStart:]
}

type agyFTSRecord struct {
	userRaw  string
	agentRaw string
	rawBytes int
	stamp    string
}

func cleanAgyUserBody(s string) string {
	for {
		start := strings.Index(s, "<external_system_instructions>")
		if start < 0 {
			break
		}
		endRel := strings.Index(s[start:], "</external_system_instructions>")
		if endRel < 0 {
			s = s[:start]
			break
		}
		end := start + endRel + len("</external_system_instructions>")
		s = s[:start] + "\n" + s[end:]
	}
	return strings.TrimSpace(s)
}

func unwrapAgyUserRequest(content string) string {
	content = cleanAgyUserBody(content)
	if start := strings.Index(content, "<USER_REQUEST>"); start >= 0 {
		rest := content[start+len("<USER_REQUEST>"):]
		if end := strings.Index(rest, "</USER_REQUEST>"); end >= 0 {
			return strings.TrimSpace(rest[:end])
		}
		return strings.TrimSpace(rest)
	}
	if metaIdx := strings.Index(content, "<ADDITIONAL_METADATA>"); metaIdx >= 0 {
		content = content[:metaIdx]
	}
	return strings.TrimSpace(content)
}

func agyTranscriptPath(sourcePath, sessionID string) string {
	if sourcePath == "" || sessionID == "" {
		return ""
	}
	appDir := filepath.Dir(filepath.Dir(sourcePath))
	if appDir == "" || appDir == "." || appDir == "/" {
		return ""
	}
	return filepath.Join(appDir, "brain", sessionID, ".system_generated", "logs", "transcript.jsonl")
}

func statAgyTranscript(sourcePath, sessionID string) (string, dbStamp, bool) {
	p := agyTranscriptPath(sourcePath, sessionID)
	if p == "" {
		return "", dbStamp{}, false
	}
	st, ok := statPlainFile(p)
	if !ok || st.DBSize == 0 {
		return "", dbStamp{}, false
	}
	return p, st, true
}

func extractAgyTranscriptBodies(path string) (string, string) {
	if path == "" {
		return "", ""
	}
	f, err := os.Open(path)
	if err != nil {
		return "", ""
	}
	defer f.Close()

	br := getBufioReader128(f)
	defer putBufioReader128(br)
	userB := newHeadTailBuffer(maxIndexedUserBytes, maxSingleUserTurnBytes)
	agentB := newHeadTailBuffer(maxIndexedAgentBytes, maxSingleAgentTurnBytes)

	userTag := []byte(`"USER_INPUT"`)
	plannerTag := []byte(`"PLANNER_RESPONSE"`)
	contentTag := []byte(`"content"`)

	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			isUser := bytes.Contains(line, userTag)
			isPlanner := !isUser && bytes.Contains(line, plannerTag) && bytes.Contains(line, contentTag)
			if isUser || isPlanner {
				var row struct {
					Type    string `json:"type"`
					Content string `json:"content"`
				}
				if json.Unmarshal(line, &row) == nil && row.Content != "" {
					switch row.Type {
					case "USER_INPUT":
						if u := unwrapAgyUserRequest(row.Content); u != "" {
							userB.Add(u)
						}
					case "PLANNER_RESPONSE":
						agentB.Add(row.Content)
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	return userB.String(), agentB.String()
}

func tableHasColumn(db *sql.DB, tableName, colName string) bool {
	rows, err := db.Query(`PRAGMA table_info(` + tableName + `)`)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk) == nil {
			if strings.EqualFold(name, colName) {
				return true
			}
		}
	}
	return false
}

type agyStampAgg struct {
	count       int
	maxChunk    int
	maxLastStep int64
	sumLastStep int64
}

func (a agyStampAgg) String() string {
	return fmt.Sprintf("fts2:%d:%d:%d:%d", a.count, a.maxChunk, a.maxLastStep, a.sumLastStep)
}

func (a agyStampAgg) betterThan(b agyStampAgg) bool {
	if a.count != b.count {
		return a.count > b.count
	}
	if a.maxLastStep != b.maxLastStep {
		return a.maxLastStep > b.maxLastStep
	}
	return a.sumLastStep > b.sumLastStep
}

// readAgyFTSStamps performs a lightweight metadata-only scan of conversations_fts (zero body text
// allocated in Go) when chunk_index and chunk_last_step columns exist. Returns (stamps, true) on
// success so SyncSnapshot can fetch full body text ONLY for the few conversations that changed.
func readAgyFTSStamps(agyDirs []string) (map[string]string, bool) {
	if len(agyDirs) == 0 {
		return nil, false
	}
	best := make(map[string]agyStampAgg)
	seenDB := make(map[string]struct{})
	anyDB := false

	for _, dir := range agyDirs {
		if dir == "" {
			continue
		}
		candidates := []string{
			filepath.Join(filepath.Dir(dir), "conversation_summaries.db"),
			filepath.Join(dir, "conversation_summaries.db"),
		}
		for _, dbPath := range candidates {
			if _, ok := seenDB[dbPath]; ok {
				continue
			}
			seenDB[dbPath] = struct{}{}
			if _, err := os.Stat(dbPath); err != nil {
				continue
			}
			db, err := sql.Open("sqlite", dbPath)
			if err != nil {
				continue
			}
			_, _ = db.Exec("PRAGMA query_only = ON;")
			_, _ = db.Exec("PRAGMA busy_timeout = 2000;")

			if !tableHasColumn(db, "conversations_fts", "chunk_index") || !tableHasColumn(db, "conversations_fts", "chunk_last_step") {
				_ = db.Close()
				return nil, false
			}
			anyDB = true
			rows, qErr := db.Query(`SELECT conversation_id, coalesce(chunk_index, 0), coalesce(chunk_last_step, 0) FROM conversations_fts WHERE chunk_index >= 0`)
			if qErr != nil {
				_ = db.Close()
				return nil, false
			}
			perDB := make(map[string]agyStampAgg, 256)
			for rows.Next() {
				var cid string
				var cidx int
				var lastStep int64
				if rows.Scan(&cid, &cidx, &lastStep) != nil || cid == "" {
					continue
				}
				agg := perDB[cid]
				agg.count++
				if cidx > agg.maxChunk {
					agg.maxChunk = cidx
				}
				if lastStep > agg.maxLastStep {
					agg.maxLastStep = lastStep
				}
				agg.sumLastStep += lastStep
				perDB[cid] = agg
			}
			_ = rows.Close()
			_ = db.Close()

			for cid, agg := range perDB {
				if prev, ok := best[cid]; !ok || agg.betterThan(prev) {
					best[cid] = agg
				}
			}
		}
	}
	if !anyDB {
		return nil, false
	}
	out := make(map[string]string, len(best))
	for cid, agg := range best {
		out[cid] = agg.String()
	}
	return out, true
}

// readAgyFTSBodies reads and chronologically assembles all chunks from Antigravity's
// conversations_fts tables across agyDirs. When neededIDs is nil, all conversations are read.
func readAgyFTSBodies(agyDirs []string, neededIDs map[string]struct{}) map[string]agyFTSRecord {
	out := make(map[string]agyFTSRecord)
	if len(agyDirs) == 0 {
		return out
	}

	var ids []string
	if neededIDs != nil {
		if len(neededIDs) == 0 {
			return out
		}
		ids = make([]string, 0, len(neededIDs))
		for id := range neededIDs {
			ids = append(ids, id)
		}
		sort.Strings(ids)
	}

	type agyChunk struct {
		chunkIdx int
		lastStep int64
		seq      int
		uBody    string
		aBody    string
	}

	seenDB := make(map[string]struct{})
	for _, dir := range agyDirs {
		if dir == "" {
			continue
		}
		candidates := []string{
			filepath.Join(filepath.Dir(dir), "conversation_summaries.db"),
			filepath.Join(dir, "conversation_summaries.db"),
		}
		for _, dbPath := range candidates {
			if _, ok := seenDB[dbPath]; ok {
				continue
			}
			seenDB[dbPath] = struct{}{}
			if _, err := os.Stat(dbPath); err != nil {
				continue
			}
			db, err := sql.Open("sqlite", dbPath)
			if err != nil {
				continue
			}
			_, _ = db.Exec("PRAGMA query_only = ON;")
			_, _ = db.Exec("PRAGMA busy_timeout = 2000;")

			hasChunkIdx := tableHasColumn(db, "conversations_fts", "chunk_index")
			hasLastStep := hasChunkIdx && tableHasColumn(db, "conversations_fts", "chunk_last_step")
			perDB := make(map[string][]agyChunk)

			scanRows := func(rows *sql.Rows) {
				if rows == nil {
					return
				}
				defer rows.Close()
				seq := 0
				for rows.Next() {
					var cid, uBody, aBody string
					var cidx int
					var lastStep int64
					if rows.Scan(&cid, &cidx, &lastStep, &uBody, &aBody) != nil || cid == "" {
						continue
					}
					if hasChunkIdx && cidx < 0 {
						continue
					}
					if neededIDs != nil {
						if _, want := neededIDs[cid]; !want {
							continue
						}
					}
					if uBody == "" && aBody == "" && !hasLastStep {
						continue
					}
					seq++
					perDB[cid] = append(perDB[cid], agyChunk{
						chunkIdx: cidx,
						lastStep: lastStep,
						seq:      seq,
						uBody:    uBody,
						aBody:    aBody,
					})
				}
			}

			selectCols := `SELECT conversation_id, 0, 0, coalesce(user_body, ''), coalesce(agent_body, '') FROM conversations_fts`
			if hasLastStep {
				selectCols = `SELECT conversation_id, coalesce(chunk_index, 0), coalesce(chunk_last_step, 0), coalesce(user_body, ''), coalesce(agent_body, '') FROM conversations_fts`
			} else if hasChunkIdx {
				selectCols = `SELECT conversation_id, coalesce(chunk_index, 0), 0, coalesce(user_body, ''), coalesce(agent_body, '') FROM conversations_fts`
			}

			if neededIDs != nil && len(ids) <= 400 {
				var sb strings.Builder
				sb.WriteString(selectCols)
				sb.WriteString(` WHERE `)
				if hasChunkIdx {
					sb.WriteString(`chunk_index >= 0 AND `)
				}
				sb.WriteString(`conversation_id IN (`)
				args := make([]any, len(ids))
				for i, id := range ids {
					if i > 0 {
						sb.WriteByte(',')
					}
					sb.WriteByte('?')
					args[i] = id
				}
				sb.WriteByte(')')
				if rows, qErr := db.Query(sb.String(), args...); qErr == nil {
					scanRows(rows)
				}
			} else {
				q := selectCols
				if hasChunkIdx {
					q += ` WHERE chunk_index >= 0`
				}
				if rows, qErr := db.Query(q); qErr == nil {
					scanRows(rows)
				}
			}
			_ = db.Close()

			for cid, chunks := range perDB {
				if len(chunks) > 1 {
					sort.Slice(chunks, func(i, j int) bool {
						if chunks[i].chunkIdx != chunks[j].chunkIdx {
							return chunks[i].chunkIdx < chunks[j].chunkIdx
						}
						return chunks[i].seq < chunks[j].seq
					})
				}

				uBuf := newHeadTailBuffer(maxIndexedUserBytes, maxSingleUserTurnBytes)
				aBuf := newHeadTailBuffer(maxIndexedAgentBytes, maxSingleAgentTurnBytes)
				var agg agyStampAgg
				var h hash64Writer
				if !hasLastStep {
					h = newHash64Writer()
				}
				rawBytes := 0

				for _, ch := range chunks {
					agg.count++
					if ch.chunkIdx > agg.maxChunk {
						agg.maxChunk = ch.chunkIdx
					}
					if ch.lastStep > agg.maxLastStep {
						agg.maxLastStep = ch.lastStep
					}
					agg.sumLastStep += ch.lastStep
					rawBytes += len(ch.uBody) + len(ch.aBody)
					if !hasLastStep {
						h.writeChunk(ch.chunkIdx, ch.uBody, ch.aBody)
					}

					if cleaned := cleanAgyUserBody(ch.uBody); cleaned != "" {
						for _, line := range strings.Split(cleaned, "\n") {
							if strings.TrimSpace(line) != "" {
								uBuf.Add(line)
							}
						}
					}
					if strings.TrimSpace(ch.aBody) != "" {
						aBuf.Add(ch.aBody)
					}
				}
				// Release chunk string references promptly as we iterate to keep peak heap low.
				delete(perDB, cid)

				uStr := uBuf.String()
				aStr := aBuf.String()
				if uStr == "" && aStr == "" && !hasLastStep {
					continue
				}
				stamp := agg.String()
				if !hasLastStep {
					stamp = fmt.Sprintf("fts:%d:%d:%x", agg.count, agg.maxChunk, h.sum64())
				}
				rec := agyFTSRecord{
					userRaw:  uStr,
					agentRaw: aStr,
					rawBytes: rawBytes,
					stamp:    stamp,
				}
				if prev, ok := out[cid]; !ok || rec.rawBytes > prev.rawBytes {
					out[cid] = rec
				}
			}
		}
	}
	return out
}

type hash64Writer struct {
	v uint64
}

func newHash64Writer() hash64Writer {
	return hash64Writer{v: 14695981039346656037}
}

func (h *hash64Writer) writeStr(s string) {
	const prime64 = 1099511628211
	v := h.v
	for i := 0; i < len(s); i++ {
		v ^= uint64(s[i])
		v *= prime64
	}
	v ^= 0
	v *= prime64
	h.v = v
}

func (h *hash64Writer) writeChunk(idx int, u, a string) {
	h.writeStr(strconv.Itoa(idx))
	h.writeStr(u)
	h.writeStr(a)
}

func (h hash64Writer) sum64() uint64 { return h.v }

func extractSessionBodies(src SourceKey, sourcePath, sessionID string) (string, string) {
	if sourcePath == "" {
		return "", ""
	}
	switch src {
	case SourceOMP, SourcePi:
		return extractPiBodies(sourcePath)
	case SourceClaude:
		return extractClaudeBodies(sourcePath)
	case SourceCodex:
		return extractCodexBodies(sourcePath)
	case SourceOpenCode:
		return extractOpenCodeBodies(sourcePath, sessionID)
	case SourceCursor:
		return extractCursorBodies(sourcePath, sessionID)
	case SourceCopilot:
		return extractCopilotBodies(sourcePath)
	case SourceZed:
		return extractZedBodies(sourcePath, sessionID)
	case SourceGemini:
		return extractGeminiBodies(sourcePath)
	case SourceCline, SourceRoo:
		return extractClineBodies(sourcePath)
	case SourceQwen, SourceDroid:
		return extractGenericJSONLBodies(sourcePath)
	case SourceAmp:
		return extractAmpBodies(sourcePath)
	default:
		return "", ""
	}
}

// headTailBuffer accumulates conversation turns in bounded memory:
// lossless up to limit bytes; beyond limit it keeps the opening ~limit/2 bytes
// plus a rolling tail of the most recent ~limit/2 bytes so late turns are never lost.
type headTailBuffer struct {
	limit     int
	turnCap   int
	overflow  bool
	head      strings.Builder
	tailTurns []string
	tailBytes int
}

func newHeadTailBuffer(limit, turnCap int) *headTailBuffer {
	if limit <= 0 {
		limit = maxIndexedUserBytes
	}
	return &headTailBuffer{
		limit:   limit,
		turnCap: turnCap,
	}
}

func trimUTF8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	res := s[:maxBytes]
	for len(res) > 0 && !utf8.ValidString(res) {
		res = res[:len(res)-1]
	}
	return res
}

func trimUTF8Suffix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func (b *headTailBuffer) tailLimit() int {
	rem := b.limit - b.head.Len() - 5 // "\n...\n"
	if rem < 64 {
		return 64
	}
	return rem
}

func (b *headTailBuffer) pushTail(chunk string) {
	if chunk == "" {
		return
	}
	tl := b.tailLimit()
	if len(chunk) > tl {
		chunk = trimUTF8Suffix(chunk, tl)
		if chunk == "" {
			return
		}
		b.tailTurns = []string{chunk}
		b.tailBytes = len(chunk)
		return
	}
	if len(b.tailTurns) > 0 {
		b.tailBytes++ // '\n'
	}
	b.tailTurns = append(b.tailTurns, chunk)
	b.tailBytes += len(chunk)

	for len(b.tailTurns) > 1 && b.tailBytes > tl {
		dropped := b.tailTurns[0]
		b.tailTurns = b.tailTurns[1:]
		b.tailBytes -= len(dropped) + 1
	}
	if len(b.tailTurns) == 1 && b.tailBytes > tl {
		b.tailTurns[0] = trimUTF8Suffix(b.tailTurns[0], tl)
		b.tailBytes = len(b.tailTurns[0])
	}
}

func (b *headTailBuffer) Add(raw string) {
	chunk := collapseWhitespace(raw)
	if chunk == "" {
		return
	}
	if b.turnCap > 0 && len(chunk) > b.turnCap {
		chunk = capHeadTail(chunk, b.turnCap)
	}

	if !b.overflow {
		need := len(chunk)
		if b.head.Len() > 0 {
			need++
		}
		if b.head.Len()+need <= b.limit {
			if b.head.Len() > 0 {
				b.head.WriteByte('\n')
			}
			b.head.WriteString(chunk)
			return
		}

		// Transition into head + rolling-tail mode without dropping the turns that overflowed.
		prev := b.head.String()
		headLimit := b.limit/2 - 16
		if headLimit < 64 {
			headLimit = b.limit / 2
		}
		keptHead := trimUTF8Prefix(prev, headLimit)
		var spill string
		if len(keptHead) < len(prev) {
			spill = strings.TrimSpace(prev[len(keptHead):])
		}
		b.head.Reset()
		b.head.WriteString(keptHead)
		b.overflow = true
		if spill != "" {
			for _, ln := range strings.Split(spill, "\n") {
				ln = strings.TrimSpace(ln)
				if ln != "" {
					b.pushTail(ln)
				}
			}
		}
		b.pushTail(chunk)
		return
	}

	b.pushTail(chunk)
}

func (b *headTailBuffer) String() string {
	if !b.overflow || len(b.tailTurns) == 0 {
		return b.head.String()
	}
	if b.head.Len() == 0 {
		return strings.Join(b.tailTurns, "\n")
	}
	var out strings.Builder
	out.Grow(b.head.Len() + 5 + b.tailBytes)
	out.WriteString(b.head.String())
	out.WriteString("\n...\n")
	for i, t := range b.tailTurns {
		if i > 0 {
			out.WriteByte('\n')
		}
		out.WriteString(t)
	}
	return out.String()
}

func isCodexSystemPreamble(txt string) bool {
	return strings.HasPrefix(txt, "# AGENTS.md instructions") ||
		strings.HasPrefix(txt, "<environment_context>") ||
		strings.HasPrefix(txt, "<permissions instructions>") ||
		strings.HasPrefix(txt, "<INSTRUCTIONS>") ||
		strings.HasPrefix(txt, "<user_instructions>") ||
		strings.HasPrefix(txt, "<collaboration_mode>") ||
		strings.HasPrefix(txt, "<skills_instructions>") ||
		strings.HasPrefix(txt, "<turn_aborted>")
}

func extractPiBodies(path string) (string, string) {
	f, err := os.Open(path)
	if err != nil {
		return "", ""
	}
	defer f.Close()

	br := getBufioReader128(f)
	defer putBufioReader128(br)
	userB := newHeadTailBuffer(maxIndexedUserBytes, maxSingleUserTurnBytes)
	agentB := newHeadTailBuffer(maxIndexedAgentBytes, maxSingleAgentTurnBytes)
	msgTag := []byte(`"message"`)
	userRoleTag := []byte(`"user"`)
	asstRoleTag := []byte(`"assistant"`)

	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 && bytes.Contains(line, msgTag) && (bytes.Contains(line, userRoleTag) || bytes.Contains(line, asstRoleTag)) {
			var row struct {
				Type    string `json:"type"`
				Message *struct {
					Role    string          `json:"role"`
					Content json.RawMessage `json:"content"`
				} `json:"message"`
			}
			if json.Unmarshal(line, &row) == nil && row.Type == "message" && row.Message != nil {
				switch row.Message.Role {
				case "user":
					userB.Add(extractContentText(row.Message.Content))
				case "assistant":
					agentB.Add(extractContentText(row.Message.Content))
				}
			}
		}
		if err != nil {
			break
		}
	}
	return userB.String(), agentB.String()
}

func extractClaudeBodies(path string) (string, string) {
	f, err := os.Open(path)
	if err != nil {
		return "", ""
	}
	defer f.Close()

	br := getBufioReader128(f)
	defer putBufioReader128(br)
	userB := newHeadTailBuffer(maxIndexedUserBytes, maxSingleUserTurnBytes)
	agentB := newHeadTailBuffer(maxIndexedAgentBytes, maxSingleAgentTurnBytes)
	userTag := []byte(`"user"`)
	asstTag := []byte(`"assistant"`)
	msgTag := []byte(`"message"`)
	sidechainTrue := []byte(`"isSidechain":true`)
	metaTrue := []byte(`"isMeta":true`)

	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 &&
			bytes.Contains(line, msgTag) &&
			(bytes.Contains(line, userTag) || bytes.Contains(line, asstTag)) &&
			!bytes.Contains(line, sidechainTrue) &&
			!bytes.Contains(line, metaTrue) {
			var row struct {
				Type        string `json:"type"`
				IsMeta      bool   `json:"isMeta"`
				IsSidechain bool   `json:"isSidechain"`
				Message     *struct {
					Content json.RawMessage `json:"content"`
				} `json:"message"`
			}
			if json.Unmarshal(line, &row) == nil && !row.IsMeta && !row.IsSidechain && row.Message != nil {
				switch row.Type {
				case "user":
					userB.Add(extractContentText(row.Message.Content))
				case "assistant":
					agentB.Add(extractContentText(row.Message.Content))
				}
			}
		}
		if err != nil {
			break
		}
	}
	return userB.String(), agentB.String()
}

func extractCodexBodies(path string) (string, string) {
	f, err := os.Open(path)
	if err != nil {
		return "", ""
	}
	defer f.Close()

	var reader io.Reader = f
	if strings.HasSuffix(path, ".zst") {
		dec, err := getZstdDecoder(f)
		if err != nil {
			return "", ""
		}
		defer putZstdDecoder(dec)
		reader = dec
	}

	br := getBufioReader128(reader)
	defer putBufioReader128(br)
	userB := newHeadTailBuffer(maxIndexedUserBytes, maxSingleUserTurnBytes)
	agentB := newHeadTailBuffer(maxIndexedAgentBytes, maxSingleAgentTurnBytes)

	// Deduplicate dual-emitted messages (Codex writes both event_msg and response_item for the same turn).
	seenUser := make(map[uint64]struct{}, 32)
	seenAgent := make(map[uint64]struct{}, 32)
	addUnique := func(buf *headTailBuffer, seen map[uint64]struct{}, raw string) {
		norm := collapseWhitespace(raw)
		if norm == "" || isCodexSystemPreamble(norm) {
			return
		}
		h := fnv64a(norm)
		if _, dup := seen[h]; dup {
			return
		}
		seen[h] = struct{}{}
		buf.Add(norm)
	}

	userMsgTag := []byte(`"user_message"`)
	agentMsgTag := []byte(`"agent_message"`)
	respItemTag := []byte(`"response_item"`)
	msgTypeTag := []byte(`"message"`)

	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 &&
			(bytes.Contains(line, userMsgTag) ||
				bytes.Contains(line, agentMsgTag) ||
				(bytes.Contains(line, respItemTag) && bytes.Contains(line, msgTypeTag))) {
			var row struct {
				Type    string `json:"type"`
				Payload *struct {
					Type    string          `json:"type"`
					Role    string          `json:"role"`
					Message string          `json:"message"`
					Content json.RawMessage `json:"content"`
				} `json:"payload"`
			}
			if json.Unmarshal(line, &row) == nil && row.Payload != nil {
				switch {
				case row.Type == "event_msg" && row.Payload.Type == "user_message":
					addUnique(userB, seenUser, row.Payload.Message)
				case row.Type == "event_msg" && row.Payload.Type == "agent_message":
					addUnique(agentB, seenAgent, row.Payload.Message)
				case row.Type == "response_item" && row.Payload.Type == "message":
					txt := extractContentText(row.Payload.Content)
					if row.Payload.Role == "user" {
						addUnique(userB, seenUser, txt)
					} else if row.Payload.Role == "assistant" {
						addUnique(agentB, seenAgent, txt)
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	return userB.String(), agentB.String()
}

func extractOpenCodeBodies(dbPath, sessionID string) (string, string) {
	if sessionID == "" {
		return "", ""
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return "", ""
	}
	defer db.Close()
	_, _ = db.Exec("PRAGMA query_only = ON;")
	_, _ = db.Exec("PRAGMA busy_timeout = 2000;")

	userB := newHeadTailBuffer(maxIndexedUserBytes, maxSingleUserTurnBytes)
	agentB := newHeadTailBuffer(maxIndexedAgentBytes, maxSingleAgentTurnBytes)

	rows, err := db.Query(`
		SELECT m.type, p.data
		FROM session_message m
		JOIN session_part p ON p.message_id = m.id
		WHERE m.session_id = ? AND p.type = 'text'
		ORDER BY m.time_created ASC, p.ordinal ASC`, sessionID)
	if err == nil {
		for rows.Next() {
			var role, dataStr string
			if rows.Scan(&role, &dataStr) != nil {
				continue
			}
			var d struct {
				Text string `json:"text"`
			}
			if json.Unmarshal([]byte(dataStr), &d) == nil {
				if role == "user" {
					userB.Add(d.Text)
				} else if role == "assistant" {
					agentB.Add(d.Text)
				}
			}
		}
		_ = rows.Close()
	}

	// Fallback for OpenCode session_v2 records where message text lives directly on session_message.data.
	if userB.String() == "" || agentB.String() == "" {
		needUser := userB.String() == ""
		needAgent := agentB.String() == ""
		if mRows, mErr := db.Query(`
			SELECT type, data
			FROM session_message
			WHERE session_id = ? AND type IN ('user', 'assistant')
			ORDER BY time_created ASC`, sessionID); mErr == nil {
			for mRows.Next() {
				var role, dataStr string
				if mRows.Scan(&role, &dataStr) != nil {
					continue
				}
				var d struct {
					Text    string          `json:"text"`
					Content json.RawMessage `json:"content"`
				}
				if json.Unmarshal([]byte(dataStr), &d) != nil {
					continue
				}
				txt := strings.TrimSpace(d.Text)
				if txt == "" {
					txt = extractContentText(d.Content)
				}
				if txt == "" {
					continue
				}
				if role == "user" && needUser {
					userB.Add(txt)
				} else if role == "assistant" && needAgent {
					agentB.Add(txt)
				}
			}
			_ = mRows.Close()
		}
	}
	return userB.String(), agentB.String()
}
