package stats

import (
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

func TestNineNewClientsScanPreviewAndFTS(t *testing.T) {
	memCacheMu.Lock()
	memCache = emptyDiskCache()
	memLoaded = false
	memCacheMu.Unlock()

	tmp := t.TempDir()
	now := time.Date(2026, 12, 10, 18, 0, 0, 0, time.Local)
	tsISO := now.Add(-1 * time.Hour).UTC().Format(time.RFC3339Nano)
	tsMs := now.Add(-45 * time.Minute).UnixMilli()

	// 1. Cursor state.vscdb + ~/.cursor/chats/*/store.db
	cursorDBPath := filepath.Join(tmp, "state.vscdb")
	cdb, err := sql.Open("sqlite", cursorDBPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = cdb.Exec(`CREATE TABLE cursorDiskKV (key TEXT PRIMARY KEY, value BLOB);`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = cdb.Exec(`INSERT INTO cursorDiskKV VALUES (?, ?)`,
		"composerData:comp-1",
		`{"composerId":"comp-1","name":"Cursor refactor","createdAt":`+strconvInt64(tsMs)+`,"modelConfig":{"modelName":"claude-sonnet-4"}}`,
	)
	if err != nil {
		t.Fatal(err)
	}
	_, err = cdb.Exec(`INSERT INTO cursorDiskKV VALUES (?, ?)`,
		"bubbleId:comp-1:b1",
		`{"type":1,"text":"Optimize Cursor database index","createdAt":"`+tsISO+`","tokenCount":{"inputTokens":0,"outputTokens":0}}`,
	)
	if err != nil {
		t.Fatal(err)
	}
	_, err = cdb.Exec(`INSERT INTO cursorDiskKV VALUES (?, ?)`,
		"bubbleId:comp-1:b2",
		`{"type":2,"text":"Done optimizing SQLite cursor query.","createdAt":"`+tsISO+`","modelInfo":{"modelName":"claude-sonnet-4"},"tokenCount":{"inputTokens":400,"outputTokens":120}}`,
	)
	if err != nil {
		t.Fatal(err)
	}
	_ = cdb.Close()

	cursorChatRoot := filepath.Join(tmp, "cursor-chats")
	storeDir := filepath.Join(cursorChatRoot, "ws1", "agent-99")
	if err := os.MkdirAll(storeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(storeDir, "meta.json"), []byte(`{"createdAtMs":`+strconvInt64(tsMs)+`,"cwd":"/Users/dev/cursor-cli"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	sdb, err := sql.Open("sqlite", filepath.Join(storeDir, "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = sdb.Exec(`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT); CREATE TABLE blobs (id TEXT PRIMARY KEY, data BLOB);`)
	if err != nil {
		t.Fatal(err)
	}
	metaHex := hex.EncodeToString([]byte(`{"agentId":"agent-99","name":"CLI Chat","createdAt":` + strconvInt64(tsMs) + `}`))
	_, _ = sdb.Exec(`INSERT INTO meta VALUES ('0', ?)`, metaHex)
	_, _ = sdb.Exec(`INSERT INTO blobs VALUES ('u1', ?)`, []byte(`{"role":"user","content":"<user_query>Fix cursor CLI flags</user_query>"}`))
	_, _ = sdb.Exec(`INSERT INTO blobs VALUES ('a1', ?)`, []byte(`{"role":"assistant","content":"Fixed the CLI flags cleanly."}`))
	_ = sdb.Close()

	// 2. GitHub Copilot Chat JSONL
	copilotRoot := filepath.Join(tmp, "vscode-ws")
	cpDir := filepath.Join(copilotRoot, "hash1", "chatSessions")
	if err := os.MkdirAll(cpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(copilotRoot, "hash1", "workspace.json"), []byte(`{"folder":"file:///Users/dev/copilot-proj"}`), 0o644)
	cpLines := strings.Join([]string{
		`{"kind":0,"v":{"sessionId":"cp-1","customTitle":"Copilot patch","creationDate":` + strconvInt64(tsMs) + `,"requests":[{"requestId":"r1","timestamp":` + strconvInt64(tsMs) + `,"modelId":"copilot/auto","message":{"text":"Explain Copilot JSONL"},"response":[]}]}}`,
		`{"kind":2,"k":["requests",0,"response"],"v":[{"value":"Copilot stores incremental JSONL patches."}]}`,
		`{"kind":1,"k":["requests",0,"result"],"v":{"details":"GPT-5.3-Codex • 0.9x","timings":{"totalElapsed":1500},"usage":{"promptTokens":600,"completionTokens":200}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(cpDir, "cp-1.jsonl"), []byte(cpLines), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. Zed threads.db (zstd-compressed JSON)
	zedDBPath := filepath.Join(tmp, "threads.db")
	zdb, err := sql.Open("sqlite", zedDBPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = zdb.Exec(`CREATE TABLE threads (id TEXT PRIMARY KEY, summary TEXT, updated_at TEXT, created_at TEXT, folder_paths TEXT, data_type TEXT, data BLOB);`)
	if err != nil {
		t.Fatal(err)
	}
	zedJSON := `{"title":"Zed GPU thread","model":{"provider":"anthropic","model":"claude-3.7-sonnet"},"request_token_usage":{"rq1":{"input_tokens":800,"output_tokens":150,"cache_read_input_tokens":300,"cache_creation_input_tokens":50}},"messages":[{"User":{"content":[{"Text":"Hello Zed agent"}]}},{"Agent":{"content":[{"Text":"Hi from Zed!"}]}}]}`
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	zedBlob := enc.EncodeAll([]byte(zedJSON), nil)
	_ = enc.Close()
	_, err = zdb.Exec(`INSERT INTO threads VALUES ('zed-1', 'Zed GPU thread', ?, ?, '/Users/dev/zed-app', 'zstd', ?)`, tsISO, tsISO, zedBlob)
	if err != nil {
		t.Fatal(err)
	}
	_ = zdb.Close()

	// 4. Gemini CLI session JSON (cached is subtracted from input to avoid double count: 500-200=300 input + 200 cache + 100 out + 50 thoughts = 650)
	geminiRoot := filepath.Join(tmp, "gemini-tmp")
	gemChatDir := filepath.Join(geminiRoot, "hash", "chats")
	_ = os.MkdirAll(gemChatDir, 0o755)
	_ = os.WriteFile(filepath.Join(gemChatDir, "session-g1.json"), []byte(
		`{"sessionId":"g-1","startTime":"`+tsISO+`","lastUpdated":"`+tsISO+`","messages":[{"id":"u1","type":"user","content":"Check Gemini CLI"},{"id":"m1","type":"gemini","model":"gemini-2.5-pro","timestamp":"`+tsISO+`","content":"Checked!","tokens":{"input":500,"output":100,"cached":200,"thoughts":50,"tool":0,"total":650}}]}`,
	), 0o644)

	// 5. Cline & Roo Code tasks
	clineRoot := filepath.Join(tmp, "cline-tasks")
	clineTask := filepath.Join(clineRoot, "task-c1")
	_ = os.MkdirAll(clineTask, 0o755)
	_ = os.WriteFile(filepath.Join(clineTask, "ui_messages.json"), []byte(
		`[{"ts":`+strconvInt64(tsMs)+`,"type":"say","say":"text","text":"Build Cline integration"},{"ts":`+strconvInt64(tsMs)+`,"type":"say","say":"api_req_started","text":"{\"tokensIn\":300,\"tokensOut\":100,\"cacheWrites\":50,\"cacheReads\":200,\"model\":\"claude-3.5-sonnet\"}"}]`,
	), 0o644)
	_ = os.WriteFile(filepath.Join(clineTask, "api_conversation_history.json"), []byte(
		`[{"role":"user","content":"Build Cline integration"},{"role":"assistant","content":"Cline integration ready."}]`,
	), 0o644)

	rooRoot := filepath.Join(tmp, "roo-tasks")
	rooTask := filepath.Join(rooRoot, "task-r1")
	_ = os.MkdirAll(rooTask, 0o755)
	_ = os.WriteFile(filepath.Join(rooTask, "ui_messages.json"), []byte(
		`[{"ts":`+strconvInt64(tsMs)+`,"type":"say","say":"text","text":"Build Roo parser"},{"ts":`+strconvInt64(tsMs)+`,"type":"say","say":"api_req_started","text":"{\"tokensIn\":200,\"tokensOut\":80,\"cacheWrites\":0,\"cacheReads\":120,\"model\":\"deepseek-r1\"}"}]`,
	), 0o644)

	// 6. Qwen Code JSONL
	qwenRoot := filepath.Join(tmp, "qwen")
	_ = os.MkdirAll(qwenRoot, 0o755)
	_ = os.WriteFile(filepath.Join(qwenRoot, "q1.jsonl"), []byte(
		`{"type":"user","sessionId":"qw-1","cwd":"/Users/dev/qwen","timestamp":"`+tsISO+`","message":{"role":"user","content":"Write Qwen parser"}}`+"\n"+
			`{"type":"assistant","sessionId":"qw-1","timestamp":"`+tsISO+`","message":{"id":"qa1","role":"assistant","model":"qwen3-coder","content":"Qwen parser done.","usage":{"prompt_tokens":450,"completion_tokens":150,"cache_read_input_tokens":100}}}`+"\n",
	), 0o644)

	// 7. Factory Droid JSONL
	droidRoot := filepath.Join(tmp, "droid")
	_ = os.MkdirAll(droidRoot, 0o755)
	_ = os.WriteFile(filepath.Join(droidRoot, "d1.jsonl"), []byte(
		`{"type":"session_start","id":"dr-1","title":"Droid session","cwd":"/Users/dev/droid","timestamp":"`+tsISO+`"}`+"\n"+
			`{"type":"message","id":"dm1","timestamp":"`+tsISO+`","message":{"role":"user","content":"Run Droid check"}}`+"\n"+
			`{"type":"message","id":"dm2","timestamp":"`+tsISO+`","message":{"role":"assistant","model":"claude-sonnet-4","content":"Droid check passed.","usage":{"inputTokens":250,"outputTokens":75,"cacheReadTokens":175}}}`+"\n",
	), 0o644)

	// 8. Amp thread JSON
	ampRoot := filepath.Join(tmp, "amp")
	_ = os.MkdirAll(ampRoot, 0o755)
	_ = os.WriteFile(filepath.Join(ampRoot, "amp-1.json"), []byte(
		`{"id":"amp-1","title":"Amp refactor","created":`+strconvInt64(tsMs)+`,"cwd":"/Users/dev/amp","messages":[{"role":"user","content":"Refactor Amp reader"},{"role":"assistant","model":"claude-opus-4","content":"Amp reader refactored.","usage":{"inputTokens":500,"outputTokens":200,"cacheReadInputTokens":300,"cacheCreationInputTokens":100}}]}`,
	), 0o644)

	snap, err := ScanWithOptions(ScanOptions{
		CursorStateDB:  cursorDBPath,
		CursorChatDirs: []string{cursorChatRoot},
		CopilotDirs:    []string{copilotRoot},
		ZedDB:          zedDBPath,
		GeminiDirs:     []string{geminiRoot},
		ClineDirs:      []string{clineRoot},
		RooDirs:        []string{rooRoot},
		QwenDirs:       []string{qwenRoot},
		DroidDirs:      []string{droidRoot},
		AmpDirs:        []string{ampRoot},
		CachePath:      filepath.Join(tmp, "cache_v7.gob"),
		Now:            now,
	})
	if err != nil {
		t.Fatalf("ScanWithOptions error: %v", err)
	}

	wants := map[SourceKey]int64{
		SourceCopilot: 800,  // 600 + 200
		SourceZed:     1300, // 800 + 150 + 300 + 50
		SourceGemini:  650,  // (500-200) + 200 + 100 + 50
		SourceCline:   650,  // 300 + 100 + 50 + 200
		SourceRoo:     400,  // 200 + 80 + 120
		SourceQwen:    700,  // 450 + 150 + 100
		SourceDroid:   500,  // 250 + 75 + 175
		SourceAmp:     1100, // 500 + 200 + 300 + 100
	}
	for sk, want := range wants {
		if got := snap.BySource[sk].Ranges[RangeAll].Total; got != want {
			t.Fatalf("%s total = %d, want %d", sk, got, want)
		}
	}
	// Cursor has 520 exact from state.vscdb + estimated CLI store.db tokens
	if got := snap.BySource[SourceCursor].Ranges[RangeAll].Total; got <= 520 {
		t.Fatalf("cursor total = %d, expected > 520 (state.vscdb + store.db)", got)
	}
	if snap.BySource[SourceCopilot].Ranges[RangeAll].Models[0].Model != "GPT-5.3-Codex" {
		t.Fatalf("expected Copilot routed model GPT-5.3-Codex, got %+v", snap.BySource[SourceCopilot].Ranges[RangeAll].Models)
	}

	// Verify FTS5 body indexing & LoadSessionPreview work across all 9 new clients
	idx, err := OpenSearchIndex(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, _, err := idx.SyncSnapshot(snap, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := idx.IndexBodyBatch(50); err != nil {
		t.Fatal(err)
	}

	queries := []struct {
		src   SourceKey
		query string
	}{
		{SourceCursor, "Optimize Cursor database"},
		{SourceCopilot, "Copilot JSONL"},
		{SourceZed, "Zed agent"},
		{SourceGemini, "Check Gemini CLI"},
		{SourceCline, "Cline integration"},
		{SourceRoo, "Roo parser"},
		{SourceQwen, "Qwen parser"},
		{SourceDroid, "Droid check"},
		{SourceAmp, "Amp reader"},
	}
	for _, tc := range queries {
		res, err := idx.Search(tc.src, tc.query, SortRelevance, 10)
		if err != nil || len(res.Hits) == 0 {
			t.Fatalf("FTS5 search failed for %s query=%q: err=%v hits=%d", tc.src, tc.query, err, len(res.Hits))
		}
		turns, err := LoadSessionPreview(res.Hits[0].Session, 6)
		if err != nil || len(turns) == 0 {
			t.Fatalf("LoadSessionPreview failed for %s: err=%v turns=%d", tc.src, err, len(turns))
		}
	}
}
