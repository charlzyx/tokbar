package stats

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSegmentAndBuildFTSQuery(t *testing.T) {
	seg := SegmentForFTS("Codex菜单栏搜索cmd+k")
	wantParts := []string{"codex", "菜单", "单栏", "栏搜", "搜索", "cmd", "k"}
	for _, p := range wantParts {
		if !strings.Contains(seg, p) {
			t.Fatalf("SegmentForFTS(%q) = %q, missing %q", "Codex菜单栏搜索cmd+k", seg, p)
		}
	}

	ftsExpr, likeTerms, _ := BuildFTSQuery("codex菜单栏")
	if !strings.Contains(ftsExpr, `"codex"*`) || !strings.Contains(ftsExpr, `"菜单"`) || !strings.Contains(ftsExpr, `"单栏"`) {
		t.Fatalf("unexpected BuildFTSQuery output fts=%q like=%v", ftsExpr, likeTerms)
	}
	if len(likeTerms) != 0 {
		t.Fatalf("expected no 1-char likeTerms, got %v", likeTerms)
	}

	fts1, like1, raw1 := BuildFTSQuery("热")
	if fts1 != "" || len(like1) != 1 || like1[0] != "热" || len(raw1) != 1 {
		t.Fatalf("expected 1-char CJK query in likeTerms, got fts=%q like=%v raw=%v", fts1, like1, raw1)
	}
}

func TestSearchIndexBM25UserAgentPriorityAndBodyExtraction(t *testing.T) {
	tmp := t.TempDir()
	now := time.Date(2026, 12, 10, 14, 0, 0, 0, time.Local)

	// Prepare 4 OMP sessions that all contain "菜单栏热力图" in different priority tiers:
	// 1) In CWD (meta) -> lowest rank
	// 2) In Title -> above meta
	// 3) In Agent reply turn #2 -> above title
	// 4) In User prompt turn #2 -> highest rank!
	ompDir := filepath.Join(tmp, "omp")
	metaDir := filepath.Join(tmp, "菜单栏热力图项目")
	if err := os.MkdirAll(ompDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}

	writeOMP := func(name, id, title, cwd, u1, u2, a2 string, ts string) {
		p := filepath.Join(ompDir, name)
		content := `{"type":"title","v":1,"title":` + `"` + title + `"}` + "\n" +
			`{"type":"session","version":3,"id":"` + id + `","timestamp":"` + ts + `","cwd":"` + cwd + `"}` + "\n" +
			`{"type":"message","id":"m1","timestamp":"` + ts + `","message":{"role":"user","content":[{"type":"text","text":"` + u1 + `"}]}}` + "\n" +
			`{"type":"message","id":"m2","timestamp":"` + ts + `","message":{"role":"assistant","model":"claude-4","content":[{"type":"text","text":"好的，收到。"}]}}` + "\n" +
			`{"type":"message","id":"m3","timestamp":"` + ts + `","message":{"role":"user","content":[{"type":"text","text":"` + u2 + `"}]}}` + "\n" +
			`{"type":"message","id":"m4","timestamp":"` + ts + `","message":{"role":"assistant","model":"claude-4","content":[{"type":"text","text":"` + a2 + `"}]}}` + "\n" +
			`{"type":"model_usage","id":"u1","timestamp":"` + ts + `","model":"claude-4","usage":{"input":100,"output":50,"cacheRead":200}}` + "\n"
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Give meta/title slightly NEWER timestamps so only User/Agent BM25 weighting wins!
	writeOMP("s_meta.jsonl", "id-meta", "普通配置任务", metaDir, "初始化项目", "看下构建状态", "构建完成。", "2026-12-10T13:04:00Z")
	writeOMP("s_title.jsonl", "id-title", "重构菜单栏热力图布局", "/Users/dev/app", "调整网格颜色", "再微调圆角", "圆角已改成 3px。", "2026-12-10T13:03:00Z")
	writeOMP("s_agent.jsonl", "id-agent", "日常研发会话", "/Users/dev/app", "看下这个接口", "帮我梳理改动", "我已经完成菜单栏热力图的夜间配色和悬停详情修复。", "2026-12-10T13:02:00Z")
	writeOMP("s_user.jsonl", "id-user", "日常讨论", "/Users/dev/app", "先聊聊需求", "请帮我检查菜单栏热力图点击为什么不刷新", "排查完是刷新信号没触发，已修复。", "2026-12-10T13:01:00Z")

	// Also add an OpenCode DB whose deep assistant turn mentions "codex菜单栏搜索".
	ocDB := filepath.Join(tmp, "opencode.db")
	db, err := sql.Open("sqlite", ocDB)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		CREATE TABLE session_v2 (id TEXT PRIMARY KEY, title TEXT, directory TEXT, model TEXT, time_updated INTEGER);
		CREATE TABLE session_message (id TEXT PRIMARY KEY, session_id TEXT, type TEXT, time_created INTEGER, data TEXT);
		CREATE TABLE session_part (message_id TEXT, session_id TEXT, ordinal INTEGER, type TEXT, data TEXT);
		INSERT INTO session_v2 VALUES ('oc-deep', 'Misc task', '/Users/dev/oc', 'gpt-5', 1700000000);
		INSERT INTO session_message VALUES ('m-u1', 'oc-deep', 'user', 1000, '{}');
		INSERT INTO session_message VALUES ('m-a1', 'oc-deep', 'assistant', 2000, '{"modelID":"gpt-5","tokens":{"input":200,"output":80}}');
		INSERT INTO session_part VALUES ('m-u1', 'oc-deep', 0, 'text', '{"text":"hello"}');
		INSERT INTO session_part VALUES ('m-a1', 'oc-deep', 0, 'text', '{"text":"我们已经接入codex菜单栏搜索索引，欢迎试用"}');
	`)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	snap, err := ScanWithOptions(ScanOptions{
		OMPDirs:    []string{ompDir},
		OpenCodeDB: ocDB,
		Now:        now,
	})
	if err != nil {
		t.Fatalf("ScanWithOptions failed: %v", err)
	}

	idxPath := filepath.Join(tmp, "search_index.sqlite")
	idx, err := OpenSearchIndex(idxPath)
	if err != nil {
		t.Fatalf("OpenSearchIndex failed: %v", err)
	}
	defer idx.Close()

	indexed, total, err := idx.SyncSnapshot(snap, nil)
	if err != nil || total != 5 {
		t.Fatalf("SyncSnapshot indexed=%d total=%d err=%v", indexed, total, err)
	}

	// Run background body indexing batch to extract full turns.
	processed, remaining, err := idx.IndexBodyBatch(20)
	if err != nil || processed != 5 || remaining != 0 {
		t.Fatalf("IndexBodyBatch processed=%d remaining=%d err=%v", processed, remaining, err)
	}

	// Verify BM25 priority strictly ranks: user > agent > title > meta!
	res, err := idx.Search(SourceAll, "菜单栏热力图", SortRelevance, 20)
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if res.TotalMatched != 4 || len(res.Hits) != 4 {
		t.Fatalf("expected 4 matches, got %+v", res)
	}
	gotOrder := []string{
		res.Hits[0].Session.SessionID,
		res.Hits[1].Session.SessionID,
		res.Hits[2].Session.SessionID,
		res.Hits[3].Session.SessionID,
	}
	wantOrder := []string{"id-user", "id-agent", "id-title", "id-meta"}
	for i := range wantOrder {
		if gotOrder[i] != wantOrder[i] {
			t.Fatalf("rank order = %v, want %v (scores: %.2f, %.2f, %.2f, %.2f)",
				gotOrder, wantOrder,
				res.Hits[0].Score, res.Hits[1].Score, res.Hits[2].Score, res.Hits[3].Score)
		}
	}
	if res.Hits[0].MatchField != "user" || !strings.Contains(res.Hits[0].MatchSnippet, "菜单栏热力图") {
		t.Fatalf("unexpected hit[0] snippet: field=%s snip=%q", res.Hits[0].MatchField, res.Hits[0].MatchSnippet)
	}
	if res.Hits[1].MatchField != "agent" {
		t.Fatalf("unexpected hit[1] field=%s", res.Hits[1].MatchField)
	}

	// Verify mixed ASCII+Chinese without spaces hits OpenCode agent body!
	mixedRes, err := idx.Search(SourceAll, "codex菜单栏搜索", SortRelevance, 10)
	if err != nil || mixedRes.TotalMatched != 1 || mixedRes.Hits[0].Session.SessionID != "oc-deep" {
		t.Fatalf("mixed search failed: %+v err=%v", mixedRes, err)
	}
	if mixedRes.Hits[0].MatchField != "agent" {
		t.Fatalf("expected agent match for OpenCode deep turn, got %s", mixedRes.Hits[0].MatchField)
	}

	// Verify 1-char CJK search ("热" and trailing rune "图") works cleanly via FTS5 prefix.
	singleRes, err := idx.Search(SourceAll, "热", SortRelevance, 10)
	if err != nil || singleRes.TotalMatched != 4 {
		t.Fatalf("1-char CJK search failed: %+v err=%v", singleRes, err)
	}
	trailingRes, err := idx.Search(SourceAll, "图", SortRelevance, 10)
	if err != nil || trailingRes.TotalMatched != 4 {
		t.Fatalf("trailing 1-char CJK search failed: %+v err=%v", trailingRes, err)
	}

	// Verify SearchContext honors pre-canceled context cleanly.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, cErr := idx.SearchContext(canceledCtx, SourceAll, "菜单栏", SortRelevance, 10); cErr == nil {
		t.Fatalf("expected error from canceled SearchContext")
	}

	// Verify persistence after closing & reopening SQLite DB.
	_ = idx.Close()
	idx2, err := OpenSearchIndex(idxPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer idx2.Close()
	ib, td, err := idx2.Stats()
	if err != nil || ib != 5 || td != 5 {
		t.Fatalf("expected persisted 5/5 bodies, got %d/%d err=%v", ib, td, err)
	}
}

func TestSearchIndexV3ContentlessV2MigrationAndAgyNoStall(t *testing.T) {
	tmp := t.TempDir()

	// 1. Create a mock legacy search_index_v2.sqlite containing a pre-extracted body.
	v2Path := filepath.Join(tmp, "search_index_v2.sqlite")
	v2DB, err := sql.Open("sqlite", v2Path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = v2DB.Exec(`
		CREATE TABLE sessions_doc (doc_id INTEGER PRIMARY KEY, conv_key TEXT UNIQUE, source TEXT, body_stamp TEXT, body_indexed INTEGER);
		CREATE TABLE sessions_body (doc_id INTEGER PRIMARY KEY, user_raw TEXT, agent_raw TEXT);
		INSERT INTO sessions_doc VALUES (1, 'omp:v2-sess', 'omp', '123456789:4096', 1);
		INSERT INTO sessions_body VALUES (1, 'migrated user prompt from v2', 'migrated assistant reply from v2');
	`)
	if err != nil {
		t.Fatal(err)
	}
	_ = v2DB.Close()

	// 2. Open search_index_v3.sqlite in the same directory.
	v3Path := filepath.Join(tmp, "search_index_v3.sqlite")
	idx, err := OpenSearchIndex(v3Path)
	if err != nil {
		t.Fatalf("OpenSearchIndex v3: %v", err)
	}
	defer idx.Close()

	// Verify contentless FTS5 (sessions_fts_content table must NOT exist!) and covering index plan.
	var contentTblCnt int
	_ = idx.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name = 'sessions_fts_content'`).Scan(&contentTblCnt)
	if contentTblCnt != 0 {
		t.Fatalf("expected contentless FTS5 without sessions_fts_content table, found %d", contentTblCnt)
	}
	var planDetail string
	var p1, p2, p3 int
	if err := idx.db.QueryRow(`EXPLAIN QUERY PLAN SELECT doc_id, conv_key, meta_sig, body_stamp, body_indexed FROM sessions_doc`).Scan(&p1, &p2, &p3, &planDetail); err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN failed: %v", err)
	}
	if !strings.Contains(planDetail, "idx_sessions_doc_sync") {
		t.Fatalf("expected covering index idx_sessions_doc_sync in query plan, got: %s", planDetail)
	}

	// 3. Build a Snapshot with:
	//    - omp:v2-sess carrying SourceMtimeNano/SourceSize (SourcePath intentionally nonexistent to prove zero os.Stat + v2 migration!)
	//    - old Agy session (>10m old) absent from conversations_fts (must NOT stall at body_indexed=0!)
	oldTS := time.Now().Add(-2 * time.Hour).Unix()
	snap := &Snapshot{
		dataVersion: 42,
		Sessions: []SessionInfo{
			{
				ConvKey:         "omp:v2-sess",
				Source:          SourceOMP,
				SessionID:       "v2-sess",
				Title:           "V2 migrated session",
				SourcePath:      filepath.Join(tmp, "does-not-exist.jsonl"),
				SourceMtimeNano: 123456789,
				SourceSize:      4096,
				TotalTokens:     1000,
				LastTS:          oldTS,
			},
			{
				ConvKey:     "agy:/tmp/old-agy.db",
				Source:      SourceAgy,
				SessionID:   "old-agy",
				Title:       "Old Agy without FTS chunk",
				Preview:     "agy preview fallback text",
				SourcePath:  "/tmp/old-agy.db",
				TotalTokens: 500,
				LastTS:      oldTS,
			},
		},
	}

	// Verify sessionBodyStamp uses SourceMtimeNano/SourceSize without hitting disk.
	if got := sessionBodyStamp(snap.Sessions[0]); got != "123456789:4096" {
		t.Fatalf("sessionBodyStamp = %q, want 123456789:4096", got)
	}
	if ms := computeMetaSig(snap.Sessions[0]); len(ms) > 16 {
		t.Fatalf("expected compact hashed meta_sig (<=16 hex chars), got %q", ms)
	}

	ib, td, err := idx.SyncSnapshot(snap, nil)
	if err != nil || td != 2 || ib != 1 {
		t.Fatalf("SyncSnapshot ib=%d td=%d err=%v (want 1/2: Agy resolved immediately, OMP pending v2 migration)", ib, td, err)
	}

	// IndexBodyBatch should migrate omp:v2-sess body from v2 and delete search_index_v2.sqlite!
	proc, rem, err := idx.IndexBodyBatch(10)
	if err != nil || proc != 1 || rem != 0 {
		t.Fatalf("IndexBodyBatch proc=%d rem=%d err=%v (want 1/0)", proc, rem, err)
	}
	if _, err := os.Stat(v2Path); !os.IsNotExist(err) {
		t.Fatalf("expected legacy search_index_v2.sqlite to be removed after migration")
	}

	// Search must find the migrated v2 body AND the Agy preview fallback.
	res, err := idx.Search(SourceOMP, "migrated user prompt", SortRelevance, 10)
	if err != nil || res.TotalMatched != 1 || res.Hits[0].Session.SessionID != "v2-sess" {
		t.Fatalf("migrated v2 search failed: %+v err=%v", res, err)
	}
	resAgy, err := idx.Search(SourceAgy, "fallback text", SortRelevance, 10)
	if err != nil || resAgy.TotalMatched != 1 || resAgy.Hits[0].Session.SessionID != "old-agy" {
		t.Fatalf("old Agy fallback search failed: %+v err=%v", resAgy, err)
	}

	// Repeat SyncSnapshot with same dataVersion -> instant fast path, still 2/2.
	ib2, td2, err := idx.SyncSnapshot(snap, nil)
	if err != nil || ib2 != 2 || td2 != 2 {
		t.Fatalf("second SyncSnapshot ib=%d td=%d err=%v", ib2, td2, err)
	}
}
