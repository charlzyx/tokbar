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
	searchSchemaVersion = "3"
	maxIndexedBodyBytes = 16 * 1024
	agyRetryWindowSec   = 10 * 60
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

// SegmentForFTS tokenizes mixed English/ASCII and Chinese/CJK runs automatically without spaces.
// ASCII runs stay whole words; contiguous CJK runs >= 2 emit overlapping 2-rune bigrams.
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
		writeSep()
		out.WriteString(strings.ToLower(asciiBuf.String()))
		asciiBuf.Reset()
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
		tok := strings.ToLower(asciiBuf.String())
		asciiBuf.Reset()
		addRawPiece(tok)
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

func agySummariesStamp(agyDirs []string) string {
	if len(agyDirs) == 0 {
		return ""
	}
	seenDB := make(map[string]struct{}, len(agyDirs)*2)
	var parts []string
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
			}
		}
	}
	return strings.Join(parts, "|")
}

// SyncSnapshot incrementally synchronizes Snapshot.Sessions (plus Agy conversations_fts bodies)
// into the FTS5 index inside a single transaction.
func (idx *SearchIndex) SyncSnapshot(snap *Snapshot, agyDirs []string) (indexedBodies int, totalDocs int, err error) {
	if idx == nil || idx.db == nil || snap == nil {
		return 0, 0, nil
	}

	idx.writeMu.Lock()
	defer idx.writeMu.Unlock()

	curAgyStamp := agySummariesStamp(agyDirs)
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
	hasDiff := false
	for i, s := range snap.Sessions {
		seen[s.ConvKey] = struct{}{}
		ms := computeMetaSig(s)
		bs := sessionBodyStamp(s)
		prepared[i] = preparedSession{metaSig: ms, bodyStamp: bs}

		ex, exists := existing[s.ConvKey]
		if !exists {
			hasDiff = true
			if s.Source == SourceAgy && s.SessionID != "" {
				neededAgyIDs[s.SessionID] = struct{}{}
			}
			continue
		}
		if s.Source == SourceAgy && s.SessionID != "" {
			if ex.bodyIndexed == 0 {
				hasDiff = true
				neededAgyIDs[s.SessionID] = struct{}{}
			} else if ex.bodyIndexed == 2 {
				if agySummaryChanged {
					neededAgyIDs[s.SessionID] = struct{}{}
				} else if nowUnix-s.LastTS >= agyRetryWindowSec {
					// Promote aged absent Agy row to body_indexed=1 so it never stalls again.
					hasDiff = true
				}
			}
		}
		if ex.metaSig != ms || ex.bodyStamp != bs {
			hasDiff = true
			if s.Source == SourceAgy && s.SessionID != "" && (agySummaryChanged || storedAgyStamp == "") {
				neededAgyIDs[s.SessionID] = struct{}{}
			}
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

	var agyBodies map[string][2]string
	var legacyAgyMigrated map[string][2]string
	if len(neededAgyIDs) > 0 && idx.legacyV2Path != "" && len(existing) == 0 {
		// On fresh v2->v3 migration, copy already-extracted Agy bodies from search_index_v2.sqlite
		// before scanning the large conversation_summaries.db FTS table.
		legacyAgyMigrated = loadLegacyV2AgyBodies(idx.legacyV2Path, snap.Sessions, prepared[0:len(snap.Sessions)])
		if len(legacyAgyMigrated) > 0 {
			agyBodies = make(map[string][2]string, len(legacyAgyMigrated))
			for sid, pair := range legacyAgyMigrated {
				agyBodies[sid] = pair
				delete(neededAgyIDs, sid)
			}
		}
	}
	if len(neededAgyIDs) > 0 && len(agyDirs) > 0 {
		fetched := readAgyFTSBodiesForIDs(agyDirs, neededAgyIDs)
		if len(fetched) > 0 {
			if agyBodies == nil {
				agyBodies = fetched
			} else {
				for sid, pair := range fetched {
					agyBodies[sid] = pair
				}
			}
		}
		if !hasDiff && len(agyBodies) > 0 {
			for _, s := range snap.Sessions {
				if s.Source == SourceAgy && s.SessionID != "" {
					if ex, ok := existing[s.ConvKey]; ok && ex.bodyIndexed != 1 {
						if _, hasBody := agyBodies[s.SessionID]; hasBody {
							hasDiff = true
							break
						}
					}
				}
			}
		}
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

		var agyPair [2]string
		hasAgyBody := false
		if s.Source == SourceAgy && s.SessionID != "" && len(agyBodies) > 0 {
			agyPair, hasAgyBody = agyBodies[s.SessionID]
		}

		needAgyResolve := s.Source == SourceAgy && exists && (ex.bodyIndexed == 0 || (ex.bodyIndexed == 2 && (hasAgyBody || nowUnix-s.LastTS >= agyRetryWindowSec)))
		if exists && ex.metaSig == metaSig && ex.bodyStamp == curStamp && !needAgyResolve {
			// Skip unchanged doc unless Agy full FTS body became newly available.
			if !hasAgyBody || ex.bodyIndexed == 1 {
				continue
			}
		}

		var userRaw, agentRaw string
		bodyIndexed := ex.bodyIndexed
		if exists && ex.bodyStamp == curStamp && !hasAgyBody {
			_ = selBody.QueryRow(ex.docID).Scan(&userRaw, &agentRaw)
		}

		switch {
		case hasAgyBody:
			userRaw = agyPair[0]
			if userRaw == "" {
				userRaw = capHeadTail(s.Preview, maxIndexedBodyBytes)
			}
			agentRaw = agyPair[1]
			bodyIndexed = 1
		case s.Source == SourceAgy:
			// Agy bodies only come from conversation_summaries.db (extractSessionBodies has no fallback).
			// Retry recently active sessions while summary DB updates; otherwise mark checked (1) with Preview.
			if userRaw == "" && strings.TrimSpace(s.Preview) != "" {
				userRaw = capHeadTail(s.Preview, maxIndexedBodyBytes)
			}
			if len(agyDirs) > 0 && s.SessionID != "" && nowUnix-s.LastTS < agyRetryWindowSec {
				bodyIndexed = 2
			} else {
				bodyIndexed = 1
			}
		case !exists || ex.bodyStamp != curStamp:
			if strings.TrimSpace(s.Preview) != "" {
				userRaw = capHeadTail(s.Preview, maxIndexedBodyBytes)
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

func loadLegacyV2AgyBodies(v2Path string, sessions []SessionInfo, prepared []preparedSession) map[string][2]string {
	if v2Path == "" || len(sessions) == 0 {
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

	want := make(map[string]struct {
		sid   string
		stamp string
	})
	for i, s := range sessions {
		if s.Source == SourceAgy && s.SessionID != "" {
			want[s.ConvKey] = struct {
				sid   string
				stamp string
			}{sid: s.SessionID, stamp: prepared[i].bodyStamp}
		}
	}
	if len(want) == 0 {
		return nil
	}

	rows, err := db.Query(`
		SELECT d.conv_key, d.body_stamp, b.user_raw, b.agent_raw
		FROM sessions_doc d
		JOIN sessions_body b ON b.doc_id = d.doc_id
		WHERE d.source = 'agy' AND d.body_indexed = 1`)
	if err != nil {
		return nil
	}
	defer rows.Close()

	out := make(map[string][2]string, len(want))
	for rows.Next() {
		var ck, stamp, uRaw, aRaw string
		if rows.Scan(&ck, &stamp, &uRaw, &aRaw) == nil {
			if w, ok := want[ck]; ok && w.stamp == stamp && (uRaw != "" || aRaw != "") {
				out[w.sid] = [2]string{uRaw, aRaw}
			}
		}
	}
	return out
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
				uRaw = capHeadTail(j.preview, maxIndexedBodyBytes)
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
						uRaw = capHeadTail(j.preview, maxIndexedBodyBytes)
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
		// Fast metadata-only substring check (covers mid-word ASCII suffixes like "bar" in "TokBar" in <2ms without scanning bodies).
		if len(rawTerms) > 0 {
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

func readAgyFTSBodiesForIDs(agyDirs []string, neededIDs map[string]struct{}) map[string][2]string {
	out := make(map[string][2]string, len(neededIDs))
	if len(neededIDs) == 0 {
		return out
	}
	ids := make([]string, 0, len(neededIDs))
	for id := range neededIDs {
		ids = append(ids, id)
	}
	sort.Strings(ids)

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

			scanRows := func(rows *sql.Rows) {
				if rows == nil {
					return
				}
				defer rows.Close()
				for rows.Next() {
					var cid, uBody, aBody string
					if rows.Scan(&cid, &uBody, &aBody) != nil || cid == "" {
						continue
					}
					if _, want := neededIDs[cid]; !want {
						continue
					}
					u := capHeadTail(uBody, maxIndexedBodyBytes)
					a := capHeadTail(aBody, maxIndexedBodyBytes)
					prev := out[cid]
					if len(u) > len(prev[0]) {
						prev[0] = u
					}
					if len(a) > len(prev[1]) {
						prev[1] = a
					}
					out[cid] = prev
				}
			}

			if len(ids) <= 400 {
				var sb strings.Builder
				sb.WriteString(`SELECT conversation_id, coalesce(user_body, ''), coalesce(agent_body, '') FROM conversations_fts WHERE conversation_id IN (`)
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
				if rows, qErr := db.Query(`SELECT conversation_id, coalesce(user_body, ''), coalesce(agent_body, '') FROM conversations_fts`); qErr == nil {
					scanRows(rows)
				}
			}
			_ = db.Close()
		}
	}
	return out
}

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

func appendCapped(b *strings.Builder, chunk string, limit int) {
	chunk = collapseWhitespace(chunk)
	if chunk == "" || b.Len() >= limit {
		return
	}
	if b.Len() > 0 {
		b.WriteByte('\n')
	}
	rem := limit - b.Len()
	if len(chunk) > rem {
		chunk = chunk[:rem]
		for len(chunk) > 0 && !utf8.ValidString(chunk) {
			chunk = chunk[:len(chunk)-1]
		}
	}
	b.WriteString(chunk)
}

func extractPiBodies(path string) (string, string) {
	f, err := os.Open(path)
	if err != nil {
		return "", ""
	}
	defer f.Close()

	br := getBufioReader128(f)
	defer putBufioReader128(br)
	var userB, agentB strings.Builder
	msgTag := []byte(`"message"`)

	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 && bytes.Contains(line, msgTag) {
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
					appendCapped(&userB, extractContentText(row.Message.Content), maxIndexedBodyBytes)
				case "assistant":
					appendCapped(&agentB, extractContentText(row.Message.Content), maxIndexedBodyBytes)
				}
			}
		}
		if userB.Len() >= maxIndexedBodyBytes && agentB.Len() >= maxIndexedBodyBytes {
			break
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
	var userB, agentB strings.Builder
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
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
					appendCapped(&userB, extractContentText(row.Message.Content), maxIndexedBodyBytes)
				case "assistant":
					appendCapped(&agentB, extractContentText(row.Message.Content), maxIndexedBodyBytes)
				}
			}
		}
		if userB.Len() >= maxIndexedBodyBytes && agentB.Len() >= maxIndexedBodyBytes {
			break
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
	var userB, agentB strings.Builder
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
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
					appendCapped(&userB, row.Payload.Message, maxIndexedBodyBytes)
				case row.Type == "event_msg" && row.Payload.Type == "agent_message":
					appendCapped(&agentB, row.Payload.Message, maxIndexedBodyBytes)
				case row.Type == "response_item" && row.Payload.Type == "message":
					txt := collapseWhitespace(extractContentText(row.Payload.Content))
					if txt != "" && !strings.HasPrefix(txt, "# AGENTS.md instructions") && !strings.HasPrefix(txt, "<environment_context>") {
						if row.Payload.Role == "user" {
							appendCapped(&userB, txt, maxIndexedBodyBytes)
						} else if row.Payload.Role == "assistant" {
							appendCapped(&agentB, txt, maxIndexedBodyBytes)
						}
					}
				}
			}
		}
		if userB.Len() >= maxIndexedBodyBytes && agentB.Len() >= maxIndexedBodyBytes {
			break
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

	rows, err := db.Query(`
		SELECT m.type, p.data
		FROM session_message m
		JOIN session_part p ON p.message_id = m.id
		WHERE m.session_id = ? AND p.type = 'text'
		ORDER BY m.time_created ASC, p.ordinal ASC`, sessionID)
	if err != nil {
		return "", ""
	}
	defer rows.Close()

	var userB, agentB strings.Builder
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
				appendCapped(&userB, d.Text, maxIndexedBodyBytes)
			} else if role == "assistant" {
				appendCapped(&agentB, d.Text, maxIndexedBodyBytes)
			}
		}
	}
	return userB.String(), agentB.String()
}
