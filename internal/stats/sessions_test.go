package stats

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSessionResumeCommandsAndSearch(t *testing.T) {
	sessions := []SessionInfo{
		{
			ConvKey:     "agy:/tmp/c1.db",
			Source:      SourceAgy,
			SessionID:   "conv-agy-1",
			Title:       "Menu bar dashboard refactor",
			CWD:         "/Users/dev/project",
			Model:       "gemini-4-neon",
			TotalTokens: 12000,
			LastTS:      1700000100,
		},
		{
			ConvKey:     "codex:th-1",
			Source:      SourceCodex,
			SessionID:   "th-1",
			Title:       "Fix Raycast command palette",
			Preview:     "Add Cmd+K quick search",
			CWD:         "/Users/dev/my app",
			Model:       "gpt-5.4",
			TotalTokens: 45000,
			LastTS:      1700000300,
		},
		{
			ConvKey:     "omp:omp-1",
			Source:      SourceOMP,
			SessionID:   "omp-1",
			Preview:     "Optimize SQLite WAL polling",
			CWD:         "/Users/dev/db",
			Model:       "claude-opus",
			TotalTokens: 8000,
			LastTS:      1700000200,
		},
		{
			ConvKey:     "pi:pi-1",
			Source:      SourcePi,
			SessionID:   "pi-1",
			Title:       "Pi test",
			TotalTokens: 1000,
			LastTS:      1700000050,
		},
		{
			ConvKey:     "claude:cl-1",
			Source:      SourceClaude,
			SessionID:   "cl-1",
			CWD:         "/Users/dev/web",
			TotalTokens: 5000,
			LastTS:      1700000010,
		},
		{
			ConvKey:     "opencode:oc-1",
			Source:      SourceOpenCode,
			SessionID:   "oc-1",
			TotalTokens: 2000,
			LastTS:      1700000005,
		},
		{
			ConvKey:     "dots:42",
			Source:      SourceDots,
			SessionID:   "42",
			TotalTokens: 3000,
			LastTS:      1700000001,
		},
	}

	if got := sessions[0].ResumeCommand(); got != "agy --conversation conv-agy-1" {
		t.Fatalf("agy resume = %q", got)
	}
	if got := sessions[1].ResumeCommand(); got != "cd '/Users/dev/my app' && codex resume th-1" {
		t.Fatalf("codex resume = %q", got)
	}
	if got := sessions[2].ResumeCommand(); got != "cd /Users/dev/db && omp --resume omp-1" {
		t.Fatalf("omp resume = %q", got)
	}
	if got := sessions[3].ResumeCommand(); got != "pi --session pi-1" {
		t.Fatalf("pi resume = %q", got)
	}
	if got := sessions[4].ResumeCommand(); got != "cd /Users/dev/web && claude --resume cl-1" {
		t.Fatalf("claude resume = %q", got)
	}
	if got := sessions[5].ResumeCommand(); got != "opencode --session oc-1" {
		t.Fatalf("opencode resume = %q", got)
	}
	if got := sessions[6].ResumeCommand(); got != "dots conversation #42" {
		t.Fatalf("dots resume = %q", got)
	}

	// Default recent sort puts codex (300), omp (200), agy (100) first.
	allRecent := SearchSessions(sessions, SourceAll, "", false)
	if len(allRecent) != 7 || allRecent[0].ConvKey != "codex:th-1" || allRecent[1].ConvKey != "omp:omp-1" {
		t.Fatalf("unexpected recent sort: %+v", allRecent[:3])
	}

	// Token sort puts codex (45k), agy (12k), omp (8k).
	allTokens := SearchSessions(sessions, SourceAll, "", true)
	if allTokens[0].ConvKey != "codex:th-1" || allTokens[1].ConvKey != "agy:/tmp/c1.db" {
		t.Fatalf("unexpected token sort: %+v", allTokens[:3])
	}

	// Multi-term case-insensitive search + source filter.
	matched := SearchSessions(sessions, SourceAll, "cmd+k gpt-5.4", false)
	if len(matched) != 1 || matched[0].ConvKey != "codex:th-1" {
		t.Fatalf("multi-term match failed: %+v", matched)
	}
	if empty := SearchSessions(sessions, SourceOMP, "cmd+k", false); len(empty) != 0 {
		t.Fatalf("source filter should exclude non-omp: %+v", empty)
	}
}

func TestScanMetadataAndPreviewLoading(t *testing.T) {
	tmp := t.TempDir()

	// 1. Setup OMP JSONL with title + cwd + user prompt + assistant usage.
	ompDir := filepath.Join(tmp, "omp")
	if err := os.MkdirAll(ompDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ompFile := filepath.Join(ompDir, "sess1.jsonl")
	ompLines := `{"type":"title","v":1,"title":"Build search palette"}
{"type":"session","version":3,"id":"omp-abc","timestamp":"2026-12-10T01:00:00Z","cwd":"/Users/test/repo"}
{"type":"message","id":"m1","timestamp":"2026-12-10T01:00:05Z","message":{"role":"user","content":[{"type":"text","text":"Implement Cmd+K session search"}]}}
{"type":"message","id":"m2","timestamp":"2026-12-10T01:00:10Z","message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"Sure, let us add Cmd+K."}]}}
{"type":"model_usage","id":"u1","timestamp":"2026-12-10T01:00:11Z","model":"claude-sonnet-4","usage":{"input":100,"output":50,"cacheRead":400}}
`
	if err := os.WriteFile(ompFile, []byte(ompLines), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Setup OpenCode SQLite with session_v2 + session_message + session_part.
	ocDB := filepath.Join(tmp, "opencode.db")
	db, err := sql.Open("sqlite", ocDB)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		CREATE TABLE session_v2 (id TEXT PRIMARY KEY, title TEXT, directory TEXT, model TEXT, time_updated INTEGER);
		CREATE TABLE session_message (id TEXT PRIMARY KEY, session_id TEXT, type TEXT, time_created INTEGER, data TEXT);
		CREATE TABLE session_part (message_id TEXT, session_id TEXT, ordinal INTEGER, type TEXT, data TEXT);
		INSERT INTO session_v2 VALUES ('oc-1', 'Debug Go build', '/tmp/ocdir', 'gpt-5', 1700000000);
		INSERT INTO session_message VALUES ('msg-u', 'oc-1', 'user', 1000, '{}');
		INSERT INTO session_message VALUES ('msg-a', 'oc-1', 'assistant', 2000, '{"modelID":"gpt-5","tokens":{"input":300,"output":120}}');
		INSERT INTO session_part VALUES ('msg-u', 'oc-1', 0, 'text', '{"text":"Why is build failing?"}');
		INSERT INTO session_part VALUES ('msg-a', 'oc-1', 0, 'text', '{"text":"Missing import fixed."}');
	`)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// 3. Setup Dots SQLite.
	dotsDB := filepath.Join(tmp, "dots.sqlite")
	db2, err := sql.Open("sqlite", dotsDB)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db2.Exec(`
		CREATE TABLE entries (id INTEGER PRIMARY KEY, conversation_id INTEGER, record TEXT);
		INSERT INTO entries VALUES (1, 7, '{"kind":"dots.user","model":[{"role":"user","content":"Hello Dots"}]}');
		INSERT INTO entries VALUES (2, 7, '{"kind":"pi.assistant","model":[{"role":"assistant","model":"gemini-3","timestamp":1700000500,"content":[{"type":"text","text":"Hi there!"}],"usage":{"input":50,"output":25}}]}');
	`)
	if err != nil {
		t.Fatal(err)
	}
	_ = db2.Close()

	snap, err := ScanWithOptions(ScanOptions{
		OMPDirs:    []string{ompDir},
		OpenCodeDB: ocDB,
		DotsDB:     dotsDB,
		Now:        time.Date(2026, 12, 10, 10, 0, 0, 0, time.Local),
	})
	if err != nil {
		t.Fatalf("ScanWithOptions failed: %v", err)
	}

	if len(snap.Sessions) != 3 {
		t.Fatalf("expected 3 sessions, got %d: %+v", len(snap.Sessions), snap.Sessions)
	}

	byKey := map[string]SessionInfo{}
	for _, s := range snap.Sessions {
		byKey[s.ConvKey] = s
	}

	ompS := byKey["omp:omp-abc"]
	if ompS.Title != "Build search palette" || ompS.CWD != "/Users/test/repo" || ompS.Preview == "" {
		t.Fatalf("unexpected OMP metadata: %+v", ompS)
	}
	turns, err := LoadSessionPreview(ompS, 6)
	if err != nil || len(turns) != 2 {
		t.Fatalf("unexpected OMP preview turns=%+v err=%v", turns, err)
	}

	ocS := byKey["opencode:oc-1"]
	if ocS.Title != "Debug Go build" || ocS.CWD != "/tmp/ocdir" || ocS.TotalTokens != 420 {
		t.Fatalf("unexpected OpenCode metadata: %+v", ocS)
	}
	ocTurns, err := LoadSessionPreview(ocS, 6)
	if err != nil || len(ocTurns) != 2 {
		t.Fatalf("unexpected OpenCode preview turns=%+v err=%v", ocTurns, err)
	}

	dotsS := byKey["dots:7"]
	if dotsS.Preview != "Hello Dots" || dotsS.TotalTokens != 75 {
		t.Fatalf("unexpected Dots metadata: %+v", dotsS)
	}
	dotsTurns, err := LoadSessionPreview(dotsS, 6)
	if err != nil || len(dotsTurns) != 2 {
		t.Fatalf("unexpected Dots preview turns=%+v err=%v", dotsTurns, err)
	}
}
