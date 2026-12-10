package stats

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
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
	db      *sql.DB
	dbPath  string
	writeMu sync.Mutex
}

const (
	searchSchemaVersion = "1"
	maxIndexedBodyBytes = 16 * 1024
)

// DefaultSearchIndexPath returns ~/Library/Caches/agycount/search_index_v1.sqlite.
func DefaultSearchIndexPath() string {
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "agycount", "search_index_v1.sqlite")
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
	if dbPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			return nil, err
		}
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, err
	}
	if dbPath == ":memory:" || strings.Contains(dbPath, ":memory:") {
		db.SetMaxOpenConns(1)
	} else {
		db.SetMaxOpenConns(4)
	}

	pragmas := []string{
		"PRAGMA busy_timeout = 5000;",
		"PRAGMA temp_store = MEMORY;",
	}
	if dbPath != ":memory:" {
		pragmas = append(pragmas,
			"PRAGMA journal_mode = WAL;",
			"PRAGMA synchronous = NORMAL;",
		)
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, err
		}
	}

	schema := `
	CREATE TABLE IF NOT EXISTS index_meta (
		k TEXT PRIMARY KEY,
		v TEXT NOT NULL
	);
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
		user_raw     TEXT NOT NULL,
		agent_raw    TEXT NOT NULL,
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
	CREATE INDEX IF NOT EXISTS idx_sessions_doc_body ON sessions_doc(body_indexed, last_ts DESC);
	CREATE INDEX IF NOT EXISTS idx_sessions_doc_source_ts ON sessions_doc(source, last_ts DESC);
	CREATE VIRTUAL TABLE IF NOT EXISTS sessions_fts USING fts5(
		conv_key UNINDEXED,
		user_text,
		agent_text,
		title_text,
		meta_text,
		tokenize='unicode61 remove_diacritics 2'
	);`
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, err
	}
	_, _ = db.Exec(`INSERT OR REPLACE INTO index_meta(k, v) VALUES ('schema_version', ?)`, searchSchemaVersion)

	return &SearchIndex{db: db, dbPath: dbPath}, nil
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

// Stats returns (indexedBodies, totalDocs).
func (idx *SearchIndex) Stats() (indexedBodies int, totalDocs int, err error) {
	if idx == nil || idx.db == nil {
		return 0, 0, nil
	}
	err = idx.db.QueryRow(`SELECT coalesce(sum(body_indexed), 0), count(*) FROM sessions_doc`).Scan(&indexedBodies, &totalDocs)
	return indexedBodies, totalDocs, err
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

// SyncSnapshot incrementally synchronizes Snapshot.Sessions (plus Agy conversations_fts bodies)
// into the FTS5 index inside a single transaction.
func (idx *SearchIndex) SyncSnapshot(snap *Snapshot, agyDirs []string) (indexedBodies int, totalDocs int, err error) {
	if idx == nil || idx.db == nil || snap == nil {
		return 0, 0, nil
	}

	agyBodies := readAgyFTSBodies(agyDirs)

	idx.writeMu.Lock()
	defer idx.writeMu.Unlock()

	type existingRow struct {
		docID       int64
		metaSig     string
		bodyStamp   string
		bodyIndexed int
		userRaw     string
		agentRaw    string
	}
	existing := make(map[string]existingRow, len(snap.Sessions))
	rows, err := idx.db.Query(`SELECT doc_id, conv_key, meta_sig, body_stamp, body_indexed, user_raw, agent_raw FROM sessions_doc`)
	if err != nil {
		return 0, 0, err
	}
	for rows.Next() {
		var convKey string
		var r existingRow
		if err := rows.Scan(&r.docID, &convKey, &r.metaSig, &r.bodyStamp, &r.bodyIndexed, &r.userRaw, &r.agentRaw); err == nil {
			existing[convKey] = r
		}
	}
	_ = rows.Close()

	tx, err := idx.db.Begin()
	if err != nil {
		return 0, 0, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	seen := make(map[string]struct{}, len(snap.Sessions))
	for _, s := range snap.Sessions {
		seen[s.ConvKey] = struct{}{}
	}

	// Remove sessions that no longer exist on disk.
	delFTS, err := tx.Prepare(`DELETE FROM sessions_fts WHERE rowid = ?`)
	if err != nil {
		return 0, 0, err
	}
	defer delFTS.Close()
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
			if _, err = delDoc.Exec(ex.docID); err != nil {
				return 0, 0, err
			}
		}
	}

	insDoc, err := tx.Prepare(`
		INSERT INTO sessions_doc(
			conv_key, source, session_id, title, preview, cwd, model, source_path,
			user_raw, agent_raw, responses, input_tok, output_tok, cache_read, cache_write,
			total_only, total_tokens, first_ts, last_ts, meta_sig, body_stamp, body_indexed
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, 0, err
	}
	defer insDoc.Close()

	updDoc, err := tx.Prepare(`
		UPDATE sessions_doc SET
			source = ?, session_id = ?, title = ?, preview = ?, cwd = ?, model = ?, source_path = ?,
			user_raw = ?, agent_raw = ?, responses = ?, input_tok = ?, output_tok = ?, cache_read = ?,
			cache_write = ?, total_only = ?, total_tokens = ?, first_ts = ?, last_ts = ?,
			meta_sig = ?, body_stamp = ?, body_indexed = ?
		WHERE doc_id = ?`)
	if err != nil {
		return 0, 0, err
	}
	defer updDoc.Close()

	insFTS, err := tx.Prepare(`
		INSERT INTO sessions_fts(rowid, conv_key, user_text, agent_text, title_text, meta_text)
		VALUES (?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, 0, err
	}
	defer insFTS.Close()

	for _, s := range snap.Sessions {
		metaSig := computeMetaSig(s)
		curStamp := sessionBodyStamp(s)
		ex, exists := existing[s.ConvKey]

		var agyPair [2]string
		hasAgyBody := false
		if s.Source == SourceAgy && s.SessionID != "" {
			agyPair, hasAgyBody = agyBodies[s.SessionID]
		}

		if exists && ex.metaSig == metaSig && ex.bodyStamp == curStamp {
			// Skip unchanged doc unless Agy full FTS body became newly available.
			if !hasAgyBody || ex.bodyIndexed == 1 {
				continue
			}
		}

		userRaw := ex.userRaw
		agentRaw := ex.agentRaw
		bodyIndexed := ex.bodyIndexed

		switch {
		case hasAgyBody:
			userRaw = agyPair[0]
			if userRaw == "" {
				userRaw = capHeadTail(s.Preview, maxIndexedBodyBytes)
			}
			agentRaw = agyPair[1]
			bodyIndexed = 1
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
				userRaw, agentRaw, s.Responses, s.Input, s.Output, s.CacheRead,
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
				userRaw, agentRaw, s.Responses, s.Input, s.Output, s.CacheRead, s.CacheWrite,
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

	if err = tx.Commit(); err != nil {
		return 0, 0, err
	}

	return idx.Stats()
}

// IndexBodyBatch extracts full User + Agent text for up to maxSessions unindexed docs (newest first).
func (idx *SearchIndex) IndexBodyBatch(maxSessions int) (processed int, remaining int, err error) {
	if idx == nil || idx.db == nil || maxSessions <= 0 {
		return 0, 0, nil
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
		_ = idx.db.QueryRow(`SELECT count(*) FROM sessions_doc WHERE body_indexed = 0`).Scan(&remaining)
		return 0, remaining, nil
	}

	type jobResult struct {
		job      jobItem
		userRaw  string
		agentRaw string
	}

	workers := min(runtime.NumCPU(), 3)
	if workers < 1 {
		workers = 1
	}
	jobCh := make(chan jobItem, len(jobs))
	resCh := make(chan jobResult, len(jobs))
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
	for _, j := range jobs {
		jobCh <- j
	}
	close(jobCh)
	wg.Wait()
	close(resCh)

	results := make([]jobResult, 0, len(jobs))
	for r := range resCh {
		results = append(results, r)
	}

	idx.writeMu.Lock()
	defer idx.writeMu.Unlock()

	tx, err := idx.db.Begin()
	if err != nil {
		return 0, 0, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	updDoc, err := tx.Prepare(`UPDATE sessions_doc SET user_raw = ?, agent_raw = ?, body_indexed = 1 WHERE doc_id = ?`)
	if err != nil {
		return 0, 0, err
	}
	defer updDoc.Close()

	delFTS, err := tx.Prepare(`DELETE FROM sessions_fts WHERE rowid = ?`)
	if err != nil {
		return 0, 0, err
	}
	defer delFTS.Close()

	insFTS, err := tx.Prepare(`INSERT INTO sessions_fts(rowid, conv_key, user_text, agent_text, title_text, meta_text) VALUES (?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, 0, err
	}
	defer insFTS.Close()

	for _, r := range results {
		if _, err = updDoc.Exec(r.userRaw, r.agentRaw, r.job.docID); err != nil {
			return 0, 0, err
		}
		if _, err = delFTS.Exec(r.job.docID); err != nil {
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
			return 0, 0, err
		}
		processed++
	}

	if err = tx.Commit(); err != nil {
		return 0, 0, err
	}

	_ = idx.db.QueryRow(`SELECT count(*) FROM sessions_doc WHERE body_indexed = 0`).Scan(&remaining)
	return processed, remaining, nil
}

// Search queries the SQLite FTS5 index with BM25 weighting prioritizing User messages > Agent replies > Title > Metadata.
func (idx *SearchIndex) Search(source SourceKey, query string, sortMode SearchSortMode, limit int) (SearchResult, error) {
	if idx == nil || idx.db == nil {
		return SearchResult{}, nil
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
		return idx.searchBrowse(source, sortMode, limit, res)
	}

	ftsExpr, likeTerms, rawTerms := BuildFTSQuery(qTrim)
	if ftsExpr != "" {
		ftsRes, ftsErr := idx.searchFTS(source, ftsExpr, likeTerms, rawTerms, sortMode, limit, res)
		if ftsErr == nil && ftsRes.TotalMatched > 0 {
			return ftsRes, nil
		}
	}

	// Fallback substring LIKE search (covers 1-char CJK queries, punctuation/URL substrings, etc.).
	if len(rawTerms) > 0 {
		return idx.searchLikeFallback(source, rawTerms, sortMode, limit, res)
	}
	return res, nil
}

func (idx *SearchIndex) searchBrowse(source SourceKey, sortMode SearchSortMode, limit int, res SearchResult) (SearchResult, error) {
	var args []any
	where := ""
	if source != "" && source != SourceAll {
		where = "WHERE source = ?"
		args = append(args, string(source))
	}

	_ = idx.db.QueryRow(`SELECT count(*) FROM sessions_doc `+where, args...).Scan(&res.TotalMatched)

	orderBy := "last_ts DESC, total_tokens DESC"
	if sortMode == SortTokens {
		orderBy = "total_tokens DESC, last_ts DESC"
	}

	qArgs := append(append([]any(nil), args...), limit)
	rows, err := idx.db.Query(`
		SELECT conv_key, source, session_id, title, preview, cwd, model, source_path,
		       responses, input_tok, output_tok, cache_read, cache_write, total_only, total_tokens, first_ts, last_ts
		FROM sessions_doc `+where+` ORDER BY `+orderBy+` LIMIT ?`, qArgs...)
	if err != nil {
		return res, err
	}
	defer rows.Close()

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
	return res, nil
}

func (idx *SearchIndex) searchFTS(
	source SourceKey,
	ftsExpr string,
	likeTerms []string,
	rawTerms []string,
	sortMode SearchSortMode,
	limit int,
	res SearchResult,
) (SearchResult, error) {
	whereParts := []string{"sessions_fts MATCH ?"}
	whereArgs := []any{ftsExpr}

	if source != "" && source != SourceAll {
		whereParts = append(whereParts, "d.source = ?")
		whereArgs = append(whereArgs, string(source))
	}
	for _, lt := range likeTerms {
		esc := escapeSQLLike(strings.ToLower(lt))
		whereParts = append(whereParts, `(lower(d.user_raw) LIKE ? ESCAPE '\' OR lower(d.agent_raw) LIKE ? ESCAPE '\' OR lower(d.title) LIKE ? ESCAPE '\' OR lower(d.cwd) LIKE ? ESCAPE '\' OR lower(d.model) LIKE ? ESCAPE '\')`)
		pat := "%" + esc + "%"
		whereArgs = append(whereArgs, pat, pat, pat, pat, pat)
	}
	whereSQL := strings.Join(whereParts, " AND ")

	_ = idx.db.QueryRow(
		`SELECT count(*) FROM sessions_fts JOIN sessions_doc d ON d.doc_id = sessions_fts.rowid WHERE `+whereSQL,
		whereArgs...,
	).Scan(&res.TotalMatched)

	if res.TotalMatched == 0 {
		return res, nil
	}

	nowTS := time.Now().Unix()
	firstTerm := ""
	if len(rawTerms) > 0 {
		firstTerm = rawTerms[0]
	}

	scoreExpr := `bm25(sessions_fts, 0.0, 20.0, 12.0, 5.0, 1.0)`
	var orderArgs []any
	if firstTerm != "" {
		scoreExpr += ` - (CASE WHEN instr(lower(d.user_raw), ?) > 0 THEN 12.0 WHEN instr(lower(d.agent_raw), ?) > 0 THEN 6.0 WHEN instr(lower(d.title), ?) > 0 THEN 2.0 ELSE 0.0 END)`
		orderArgs = append(orderArgs, firstTerm, firstTerm, firstTerm)
	}
	if sortMode == SortRelevance {
		scoreExpr += ` - (0.35 / (1.0 + max(0.0, (? - d.last_ts) / 2592000.0)))`
		orderArgs = append(orderArgs, float64(nowTS))
	}

	orderSQL := "rank_score ASC, d.last_ts DESC, d.total_tokens DESC"
	switch sortMode {
	case SortRecent:
		orderSQL = "d.last_ts DESC, rank_score ASC"
	case SortTokens:
		orderSQL = "d.total_tokens DESC, rank_score ASC"
	}

	var queryArgs []any
	queryArgs = append(queryArgs, orderArgs...)
	queryArgs = append(queryArgs, whereArgs...)
	queryArgs = append(queryArgs, limit)

	sqlStr := `
		SELECT d.conv_key, d.source, d.session_id, d.title, d.preview, d.cwd, d.model, d.source_path,
		       d.user_raw, d.agent_raw,
		       d.responses, d.input_tok, d.output_tok, d.cache_read, d.cache_write,
		       d.total_only, d.total_tokens, d.first_ts, d.last_ts,
		       (` + scoreExpr + `) AS rank_score
		FROM sessions_fts
		JOIN sessions_doc d ON d.doc_id = sessions_fts.rowid
		WHERE ` + whereSQL + `
		ORDER BY ` + orderSQL + `
		LIMIT ?`

	rows, err := idx.db.Query(sqlStr, queryArgs...)
	if err != nil {
		return res, err
	}
	defer rows.Close()

	for rows.Next() {
		var s SessionInfo
		var srcStr, userRaw, agentRaw string
		var rankScore float64
		if scanErr := rows.Scan(
			&s.ConvKey, &srcStr, &s.SessionID, &s.Title, &s.Preview, &s.CWD, &s.Model, &s.SourcePath,
			&userRaw, &agentRaw,
			&s.Responses, &s.Input, &s.Output, &s.CacheRead, &s.CacheWrite,
			&s.TotalOnly, &s.TotalTokens, &s.FirstTS, &s.LastTS,
			&rankScore,
		); scanErr == nil {
			s.Source = SourceKey(srcStr)
			field, snippet := buildMatchSnippet(userRaw, agentRaw, s.Title, buildMetaText(s), rawTerms)
			res.Hits = append(res.Hits, SearchHit{
				Session:      s,
				Score:        rankScore,
				MatchField:   field,
				MatchSnippet: snippet,
			})
		}
	}
	return res, nil
}

func (idx *SearchIndex) searchLikeFallback(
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
	for _, rt := range rawTerms {
		pat := "%" + escapeSQLLike(rt) + "%"
		whereParts = append(whereParts, `(lower(user_raw) LIKE ? ESCAPE '\' OR lower(agent_raw) LIKE ? ESCAPE '\' OR lower(title) LIKE ? ESCAPE '\' OR lower(cwd) LIKE ? ESCAPE '\' OR lower(model) LIKE ? ESCAPE '\' OR lower(session_id) LIKE ? ESCAPE '\' OR lower(source) LIKE ? ESCAPE '\')`)
		args = append(args, pat, pat, pat, pat, pat, pat, pat)
	}
	whereSQL := strings.Join(whereParts, " AND ")

	_ = idx.db.QueryRow(`SELECT count(*) FROM sessions_doc WHERE `+whereSQL, args...).Scan(&res.TotalMatched)
	if res.TotalMatched == 0 {
		return res, nil
	}

	primary := rawTerms[0]
	var prioArgs []any
	prioExpr := `(CASE WHEN instr(lower(user_raw), ?) > 0 THEN 0 WHEN instr(lower(agent_raw), ?) > 0 THEN 1 WHEN instr(lower(title), ?) > 0 THEN 2 ELSE 3 END)`
	prioArgs = append(prioArgs, primary, primary, primary)

	orderSQL := prioExpr + ` ASC, last_ts DESC, total_tokens DESC`
	switch sortMode {
	case SortRecent:
		orderSQL = `last_ts DESC, total_tokens DESC`
		prioArgs = nil
	case SortTokens:
		orderSQL = `total_tokens DESC, last_ts DESC`
		prioArgs = nil
	}

	qArgs := append(append([]any(nil), args...), prioArgs...)
	qArgs = append(qArgs, limit)
	rows, err := idx.db.Query(`
		SELECT conv_key, source, session_id, title, preview, cwd, model, source_path,
		       user_raw, agent_raw,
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
	return res, nil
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
	return fmt.Sprintf("%s|%s|%s|%s|%d|%d|%d|%s",
		s.Title, s.Preview, s.CWD, s.Model, s.Responses, s.TotalTokens, s.LastTS, s.SourcePath)
}

func sessionBodyStamp(s SessionInfo) string {
	switch s.Source {
	case SourceOMP, SourcePi, SourceClaude, SourceCodex:
		if s.SourcePath != "" {
			if st, err := os.Stat(s.SourcePath); err == nil {
				return fmt.Sprintf("%d:%d", st.ModTime().UnixNano(), st.Size())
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

func findEarliestTermByte(text string, terms []string) (int, bool) {
	lower := strings.ToLower(text)
	best := -1
	for _, t := range terms {
		if t == "" {
			continue
		}
		if pos := strings.Index(lower, t); pos >= 0 {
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
	runes := []rune(text)
	targetRune := utf8.RuneCountInString(text[:byteIdx])
	start := targetRune - 14
	prefixDots := false
	if start > 0 {
		prefixDots = true
	} else {
		start = 0
	}
	end := start + maxRunes
	if end > len(runes) {
		end = len(runes)
	}
	snip := collapseWhitespace(string(runes[start:end]))
	if prefixDots && snip != "" {
		snip = "…" + snip
	}
	if end < len(runes) && snip != "" {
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

func readAgyFTSBodies(agyDirs []string) map[string][2]string {
	out := make(map[string][2]string)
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
			rows, err := db.Query(`SELECT conversation_id, coalesce(user_body, ''), coalesce(agent_body, '') FROM conversations_fts`)
			if err == nil {
				for rows.Next() {
					var cid, uBody, aBody string
					if rows.Scan(&cid, &uBody, &aBody) == nil && cid != "" {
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
				_ = rows.Close()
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
	case SourceDots:
		return extractDotsBodies(sourcePath, sessionID)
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

	br := bufio.NewReaderSize(f, 128*1024)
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

	br := bufio.NewReaderSize(f, 128*1024)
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
		dec, err := zstd.NewReader(f)
		if err != nil {
			return "", ""
		}
		defer dec.Close()
		reader = dec
	}

	br := bufio.NewReaderSize(reader, 128*1024)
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

func extractDotsBodies(dbPath, sessionID string) (string, string) {
	cid, err := strconv.ParseInt(sessionID, 10, 64)
	if err != nil {
		return "", ""
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return "", ""
	}
	defer db.Close()
	_, _ = db.Exec("PRAGMA query_only = ON;")
	_, _ = db.Exec("PRAGMA busy_timeout = 2000;")

	rows, err := db.Query(`SELECT record FROM entries WHERE conversation_id = ? ORDER BY id ASC`, cid)
	if err != nil {
		return "", ""
	}
	defer rows.Close()

	var userB, agentB strings.Builder
	for rows.Next() {
		var recStr string
		if rows.Scan(&recStr) != nil {
			continue
		}
		var rec struct {
			Kind  string `json:"kind"`
			Model []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"model"`
			Data *struct {
				Text string `json:"text"`
			} `json:"data"`
		}
		if json.Unmarshal([]byte(recStr), &rec) != nil {
			continue
		}
		switch rec.Kind {
		case "posy.user":
			if rec.Data != nil {
				appendCapped(&userB, rec.Data.Text, maxIndexedBodyBytes)
			}
		case "pi.user", "dots.user", "pi.assistant":
			for _, m := range rec.Model {
				txt := extractContentText(m.Content)
				if m.Role == "user" || (m.Role == "" && rec.Kind != "pi.assistant") {
					appendCapped(&userB, txt, maxIndexedBodyBytes)
				} else {
					appendCapped(&agentB, txt, maxIndexedBodyBytes)
				}
			}
		}
	}
	return userB.String(), agentB.String()
}
