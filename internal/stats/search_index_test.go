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

func TestSearchIndexAgyMultiChunkAndLateChunkSync(t *testing.T) {
	tmp := t.TempDir()
	appDir := filepath.Join(tmp, "antigravity-cli")
	convDir := filepath.Join(appDir, "conversations")
	if err := os.MkdirAll(convDir, 0o755); err != nil {
		t.Fatal(err)
	}

	sumDBPath := filepath.Join(appDir, "conversation_summaries.db")
	db, err := sql.Open("sqlite", sumDBPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		CREATE TABLE conversation_summaries (
			conversation_id TEXT PRIMARY KEY,
			title TEXT NOT NULL DEFAULT '',
			preview TEXT NOT NULL DEFAULT '',
			workspace_uris TEXT NOT NULL DEFAULT ''
		);
		CREATE VIRTUAL TABLE conversations_fts USING fts5(
			conversation_id UNINDEXED,
			chunk_index UNINDEXED,
			chunk_last_step UNINDEXED,
			user_body,
			agent_body
		);
		INSERT INTO conversation_summaries VALUES ('conv-chunked', '处理工单#81', '处理工单#81', '["file:///Users/dev/popleap"]');
		INSERT INTO conversation_summaries VALUES ('conv-delayed', '延迟入库会话', '延迟入库会话', '["file:///Users/dev/popleap"]');
		-- chunk_index = -1 metadata row (empty bodies, comes first in scan order!)
		INSERT INTO conversations_fts VALUES ('conv-chunked', -1, 0, '', '');
		-- chunk 0: longer early user text + external_system_instructions noise
		INSERT INTO conversations_fts VALUES (
			'conv-chunked', 0, 120,
			'<external_system_instructions>secret_noise_token_xyz</external_system_instructions>' || char(10) ||
			'第一轮很长的用户描述：为什么这个预览是 webview 呢，我要的是纯原生渲染方案，帮忙调研开源的 SwiftUI Markdown 渲染库并且对比性能表现与内存占用。',
			'第一轮回复：已调研完成，开始替换。'
		);
		-- chunk 1: shorter late user turn (previously discarded because len(chunk1) < len(chunk0)!)
		INSERT INTO conversations_fts VALUES (
			'conv-chunked', 1, 240,
			'感觉蛮卡的，行内代码块样式也有点细节问题',
			'定位到两个核心根因：NativeMermaidRenderer 和 highlight.min.js'
		);
	`)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	now := time.Now().Unix()
	snap := &Snapshot{
		dataVersion: 1,
		Sessions: []SessionInfo{
			{
				ConvKey:     "agy:" + filepath.Join(convDir, "conv-chunked.db"),
				Source:      SourceAgy,
				SessionID:   "conv-chunked",
				Title:       "处理工单#81",
				Preview:     "处理工单#81",
				CWD:         "/Users/dev/popleap",
				SourcePath:  filepath.Join(convDir, "conv-chunked.db"),
				TotalTokens: 50000,
				LastTS:      now - 7200,
			},
			{
				ConvKey:     "agy:" + filepath.Join(convDir, "conv-delayed.db"),
				Source:      SourceAgy,
				SessionID:   "conv-delayed",
				Title:       "延迟入库会话",
				Preview:     "延迟入库会话",
				CWD:         "/Users/dev/popleap",
				SourcePath:  filepath.Join(convDir, "conv-delayed.db"),
				TotalTokens: 12000,
				LastTS:      now - 7200,
			},
		},
	}

	idx, err := OpenSearchIndex(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	ib, td, err := idx.SyncSnapshot(snap, []string{convDir})
	if err != nil || ib != 2 || td != 2 {
		t.Fatalf("SyncSnapshot ib=%d td=%d err=%v", ib, td, err)
	}

	// 1. Late shorter chunk ("感觉蛮卡的") must be searchable via FTS5!
	res, err := idx.Search(SourceAll, "感觉蛮卡的", SortRecent, 10)
	if err != nil || res.TotalMatched != 1 || res.Hits[0].Session.SessionID != "conv-chunked" {
		t.Fatalf("search '感觉蛮卡的' failed: %+v err=%v", res, err)
	}
	if res.Hits[0].MatchField != "user" || !strings.Contains(res.Hits[0].MatchSnippet, "感觉蛮卡的") {
		t.Fatalf("unexpected snippet: field=%s snip=%q", res.Hits[0].MatchField, res.Hits[0].MatchSnippet)
	}

	// 2. Early chunk ("纯原生渲染方案") must ALSO be searchable!
	resEarly, err := idx.Search(SourceAll, "纯原生渲染方案", SortRelevance, 10)
	if err != nil || resEarly.TotalMatched != 1 || resEarly.Hits[0].Session.SessionID != "conv-chunked" {
		t.Fatalf("search early chunk failed: %+v err=%v", resEarly, err)
	}

	// 3. <external_system_instructions> noise must be stripped!
	resNoise, err := idx.Search(SourceAll, "secret_noise_token_xyz", SortRelevance, 10)
	if err != nil || resNoise.TotalMatched != 0 {
		t.Fatalf("expected stripped external_system_instructions, got %+v err=%v", resNoise, err)
	}

	// 4. CamelCase identifier in agent chunk ("Mermaid", "Renderer", "MermaidRenderer") & dotted name ("highlight.min") must all hit via FTS5 (<5ms)!
	for _, q := range []string{"Mermaid", "Renderer", "MermaidRenderer", "highlight.min"} {
		r, qErr := idx.Search(SourceAll, q, SortRelevance, 10)
		if qErr != nil || r.TotalMatched != 1 || r.Hits[0].Session.SessionID != "conv-chunked" {
			t.Fatalf("search %q failed: %+v err=%v", q, r, qErr)
		}
	}

	// 5. LoadSessionPreview must skip chunk_index=-1 and load real turns from chunks 0..1.
	turns, err := LoadSessionPreview(snap.Sessions[0], 6)
	if err != nil || len(turns) < 2 {
		t.Fatalf("LoadSessionPreview expected >=2 turns, got %+v err=%v", turns, err)
	}
	if !strings.Contains(turns[0].Text, "第一轮") {
		t.Fatalf("LoadSessionPreview user turn unexpected: %+v", turns)
	}

	// 6. Simulate Antigravity lazily flushing new chunks AFTER sessions were already body_indexed=1
	//    (and WITHOUT changing snap.dataVersion!).
	db2, err := sql.Open("sqlite", sumDBPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db2.Exec(`
		INSERT INTO conversations_fts VALUES ('conv-chunked', 2, 360, '行内代码块样式直角有点太硬了吧', '已改成 4px 圆角。');
		INSERT INTO conversations_fts VALUES ('conv-delayed', 0, 42, '终于异步写入全文检索表了', '确认已经收到。');
	`)
	if err != nil {
		t.Fatal(err)
	}
	_ = db2.Close()
	// Bump mtime explicitly in case filesystem timestamp granularity is coarse.
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(sumDBPath, future, future)

	if _, _, err := idx.SyncSnapshot(snap, []string{convDir}); err != nil {
		t.Fatalf("second SyncSnapshot failed: %v", err)
	}

	resChunk2, err := idx.Search(SourceAll, "直角有点太硬", SortRecent, 10)
	if err != nil || resChunk2.TotalMatched != 1 || resChunk2.Hits[0].Session.SessionID != "conv-chunked" {
		t.Fatalf("newly flushed chunk 2 not indexed: %+v err=%v", resChunk2, err)
	}
	resDelayed, err := idx.Search(SourceAll, "异步写入全文检索", SortRecent, 10)
	if err != nil || resDelayed.TotalMatched != 1 || resDelayed.Hits[0].Session.SessionID != "conv-delayed" {
		t.Fatalf("delayed Agy session body not picked up: %+v err=%v", resDelayed, err)
	}
}

func TestSearchIndexAgyLiveTranscriptFallback(t *testing.T) {
	tmp := t.TempDir()
	appDir := filepath.Join(tmp, "antigravity-cli")
	convDir := filepath.Join(appDir, "conversations")
	sid := "conv-live-1"
	trDir := filepath.Join(appDir, "brain", sid, ".system_generated", "logs")
	if err := os.MkdirAll(convDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(trDir, 0o755); err != nil {
		t.Fatal(err)
	}
	trPath := filepath.Join(trDir, "transcript.jsonl")
	trContent := `{"step_index":0,"type":"USER_INPUT","content":"<USER_REQUEST>\n搜索有问题吧？左边记录明明有\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\ntime=now\n</ADDITIONAL_METADATA>"}` + "\n" +
		`{"step_index":1,"type":"PLANNER_RESPONSE","content":"已经定位到多 chunk 丢失问题，准备修复。"}` + "\n"
	if err := os.WriteFile(trPath, []byte(trContent), 0o644); err != nil {
		t.Fatal(err)
	}

	snap := &Snapshot{
		dataVersion: 1,
		Sessions: []SessionInfo{
			{
				ConvKey:     "agy:" + filepath.Join(convDir, sid+".db"),
				Source:      SourceAgy,
				SessionID:   sid,
				Title:       "Fix 会话搜索无匹配问题",
				SourcePath:  filepath.Join(convDir, sid+".db"),
				TotalTokens: 3000,
				LastTS:      time.Now().Unix(),
			},
		},
	}

	idx, err := OpenSearchIndex(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	if _, _, err := idx.SyncSnapshot(snap, []string{convDir}); err != nil {
		t.Fatalf("SyncSnapshot failed: %v", err)
	}

	resU, err := idx.Search(SourceAgy, "左边记录明明有", SortRelevance, 10)
	if err != nil || resU.TotalMatched != 1 {
		t.Fatalf("live transcript user search failed: %+v err=%v", resU, err)
	}
	resA, err := idx.Search(SourceAgy, "多 chunk 丢失", SortRelevance, 10)
	if err != nil || resA.TotalMatched != 1 {
		t.Fatalf("live transcript agent search failed: %+v err=%v", resA, err)
	}

	turns, err := LoadSessionPreview(snap.Sessions[0], 6)
	if err != nil || len(turns) != 2 || turns[0].Role != "user" || turns[1].Role != "assistant" {
		t.Fatalf("live transcript preview failed: %+v err=%v", turns, err)
	}
}

func TestSearchIndexHeadTailAndCodexDedup(t *testing.T) {
	tmp := t.TempDir()
	codexFile := filepath.Join(tmp, "rollout-long.jsonl")

	var sb strings.Builder
	// System preamble that must be ignored
	sb.WriteString(`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<permissions instructions>ignore_me_perm_block</permissions instructions>"}]}}` + "\n")
	// Turn 1: huge pasted log, emitted TWICE (event_msg + response_item)
	bigLog := "首轮开场白关键词 " + strings.Repeat("build_log_line_12345 ", 1400)
	sb.WriteString(`{"type":"event_msg","payload":{"type":"user_message","message":"` + bigLog + `"}}` + "\n")
	sb.WriteString(`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"` + bigLog + `"}]}}` + "\n")
	// Many middle turns overflowing 64KB
	for i := 0; i < 40; i++ {
		mid := strings.Repeat("middle_filler_turn_text ", 120)
		sb.WriteString(`{"type":"event_msg","payload":{"type":"user_message","message":"turn_` + string(rune('a'+i%26)) + ` ` + mid + `"}}` + "\n")
	}
	// Final late turn (previously lost forever after 16KB!)
	sb.WriteString(`{"type":"event_msg","payload":{"type":"user_message","message":"感觉蛮卡的，最终排查完成"}}` + "\n")
	sb.WriteString(`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"感觉蛮卡的，最终排查完成"}]}}` + "\n")
	sb.WriteString(`{"type":"event_msg","payload":{"type":"agent_message","message":"已全部优化为纯原生渲染。"}}` + "\n")
	sb.WriteString(`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"已全部优化为纯原生渲染。"}]}}` + "\n")

	if err := os.WriteFile(codexFile, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	uRaw, aRaw := extractCodexBodies(codexFile)
	if strings.Contains(uRaw, "ignore_me_perm_block") {
		t.Fatalf("expected Codex permissions preamble to be excluded")
	}
	if !strings.Contains(uRaw, "首轮开场白关键词") {
		t.Fatalf("expected opening turn to be preserved in head")
	}
	if !strings.Contains(uRaw, "感觉蛮卡的，最终排查完成") {
		t.Fatalf("expected final late turn to be preserved in rolling tail")
	}
	if strings.Count(uRaw, "感觉蛮卡的，最终排查完成") != 1 {
		t.Fatalf("expected dual-emitted Codex turn to be deduplicated, count=%d", strings.Count(uRaw, "感觉蛮卡的，最终排查完成"))
	}
	if strings.Count(aRaw, "已全部优化为纯原生渲染") != 1 {
		t.Fatalf("expected dual-emitted Codex agent turn to be deduplicated, got %q", aRaw)
	}

	// Verify LoadSessionPreview also deduplicates and skips preamble.
	turns, err := loadCodexPreview(codexFile, 4)
	if err != nil || len(turns) == 0 {
		t.Fatalf("loadCodexPreview failed: %+v err=%v", turns, err)
	}
	if strings.Contains(turns[0].Text, "ignore_me_perm_block") {
		t.Fatalf("preview should skip Codex permissions preamble, got %+v", turns[0])
	}
	if len(turns) >= 2 && turns[0].Text == turns[1].Text {
		t.Fatalf("preview should deduplicate dual-emitted Codex messages, got %+v", turns[:2])
	}
}

func TestOpenCodeMessageDataFallbackAndClaudeSubagentMeta(t *testing.T) {
	tmp := t.TempDir()

	// 1. OpenCode session_v2 where session_part is empty and text is stored on session_message.data.
	ocDB := filepath.Join(tmp, "opencode.db")
	db, err := sql.Open("sqlite", ocDB)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		CREATE TABLE session_v2 (id TEXT PRIMARY KEY, title TEXT, directory TEXT, model TEXT, time_updated INTEGER);
		CREATE TABLE session_message (id TEXT PRIMARY KEY, session_id TEXT, type TEXT, time_created INTEGER, data TEXT);
		CREATE TABLE session_part (message_id TEXT, session_id TEXT, ordinal INTEGER, type TEXT, data TEXT);
		INSERT INTO session_v2 VALUES ('oc-v2', 'OpenCode v2 task', '/tmp/oc', 'gpt-5', 1700000000);
		INSERT INTO session_message VALUES ('m1', 'oc-v2', 'user', 1000, '{"text":"请排查 OpenCode 检索为空的问题"}');
		INSERT INTO session_message VALUES ('m2', 'oc-v2', 'assistant', 2000, '{"modelID":"gpt-5","content":[{"type":"text","text":"已兼容 session_message.data 文本读取"}],"tokens":{"input":100,"output":50}}');
	`)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	uOC, aOC := extractOpenCodeBodies(ocDB, "oc-v2")
	if !strings.Contains(uOC, "请排查 OpenCode 检索为空的问题") || !strings.Contains(aOC, "已兼容 session_message.data") {
		t.Fatalf("OpenCode fallback extraction failed: u=%q a=%q", uOC, aOC)
	}
	ocTurns, err := loadOpenCodePreview(ocDB, "oc-v2", 6)
	if err != nil || len(ocTurns) != 2 {
		t.Fatalf("OpenCode fallback preview failed: %+v err=%v", ocTurns, err)
	}

	// 2. Claude session with subagents/agent-*.jsonl sharing sessionId must NOT clobber main Preview or SourcePath.
	claudeDir := filepath.Join(tmp, "claude", "proj")
	subDir := filepath.Join(claudeDir, "cl-main", "subagents")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mainFile := filepath.Join(claudeDir, "cl-main.jsonl")
	subFile := filepath.Join(subDir, "agent-sub1.jsonl")
	mainLines := `{"type":"user","sessionId":"cl-main","cwd":"/tmp/cl","isSidechain":false,"timestamp":"2026-12-10T10:00:00Z","message":{"role":"user","content":"主会话真实提问内容"}}` + "\n" +
		`{"type":"assistant","sessionId":"cl-main","cwd":"/tmp/cl","isSidechain":false,"timestamp":"2026-12-10T10:00:05Z","message":{"id":"msg-1","model":"claude-opus","content":[{"type":"text","text":"主会话回复"}],"usage":{"input_tokens":100,"output_tokens":50}}}` + "\n"
	subLines := `{"type":"user","sessionId":"cl-main","cwd":"/tmp/cl","isSidechain":true,"timestamp":"2026-12-10T10:01:00Z","message":{"role":"user","content":"子代理内部消息"}}` + "\n" +
		`{"type":"assistant","sessionId":"cl-main","cwd":"/tmp/cl","isSidechain":true,"timestamp":"2026-12-10T10:01:05Z","message":{"id":"msg-2","model":"claude-opus","content":[{"type":"text","text":"子代理回复"}],"usage":{"input_tokens":20,"output_tokens":10}}}` + "\n"
	if err := os.WriteFile(mainFile, []byte(mainLines), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subFile, []byte(subLines), 0o644); err != nil {
		t.Fatal(err)
	}

	snap, err := ScanWithOptions(ScanOptions{
		ClaudeDirs: []string{filepath.Join(tmp, "claude")},
		Now:        time.Date(2026, 12, 10, 12, 0, 0, 0, time.Local),
	})
	if err != nil {
		t.Fatalf("ScanWithOptions Claude failed: %v", err)
	}
	if len(snap.Sessions) != 1 {
		t.Fatalf("expected 1 merged Claude session, got %d: %+v", len(snap.Sessions), snap.Sessions)
	}
	s := snap.Sessions[0]
	if s.Preview != "主会话真实提问内容" {
		t.Fatalf("Claude main Preview was clobbered: got %q", s.Preview)
	}
	if s.SourcePath != mainFile {
		t.Fatalf("Claude SourcePath = %q, want mainFile %q", s.SourcePath, mainFile)
	}
	if info, err := os.Stat(mainFile); err == nil && s.SourceSize != info.Size() {
		t.Fatalf("Claude SourceSize = %d, want mainFile size %d", s.SourceSize, info.Size())
	}
}
