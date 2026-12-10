package stats

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestClaudeOpenCodeDotsAndSeparatedOMP(t *testing.T) {
	memCacheMu.Lock()
	memCache = emptyDiskCache()
	memLoaded = false
	memCacheMu.Unlock()

	now := time.Date(2026, 12, 10, 18, 0, 0, 0, time.Local)
	tsISO := now.Add(-1 * time.Hour).UTC().Format(time.RFC3339Nano)
	tsMs := now.Add(-30 * time.Minute).UnixMilli()

	// 1. Claude Code JSONL with streaming multi-block duplicate message.id (keep last!)
	claudeDir := filepath.Join(t.TempDir(), "proj-a")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	claudeFile := filepath.Join(claudeDir, "s1.jsonl")
	claudeLines := strings.Join([]string{
		`{"type":"assistant","sessionId":"cs-1","timestamp":"` + tsISO + `","message":{"id":"m1","model":"codex/gpt-6-luna","usage":{"input_tokens":1000,"cache_creation_input_tokens":200,"cache_read_input_tokens":3000,"output_tokens":50,"output_tokens_details":{"thinking_tokens":20}}}}`,
		`{"type":"assistant","sessionId":"cs-1","timestamp":"` + tsISO + `","message":{"id":"m1","model":"codex/gpt-6-luna","usage":{"input_tokens":1000,"cache_creation_input_tokens":200,"cache_read_input_tokens":3000,"output_tokens":150,"output_tokens_details":{"thinking_tokens":80}}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(claudeFile, []byte(claudeLines), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. OpenCode SQLite DB
	ocPath := filepath.Join(t.TempDir(), "opencode.db")
	ocDB, err := sql.Open("sqlite", ocPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = ocDB.Exec(`CREATE TABLE session_message (id TEXT PRIMARY KEY, session_id TEXT, type TEXT, seq INTEGER, time_created INTEGER, time_updated INTEGER, data TEXT);`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = ocDB.Exec(`INSERT INTO session_message VALUES ('om1', 'os-1', 'assistant', 1, ?, ?, ?)`,
		tsMs, tsMs, `{"model":{"id":"tokenhub/hy4-flash"},"tokens":{"input":400,"output":60,"reasoning":40,"cache":{"read":1500,"write":0}}}`)
	if err != nil {
		t.Fatal(err)
	}
	_ = ocDB.Close()

	// 3. Dots SQLite DB (pi.assistant + dots.interjection.result, ignore compaction)
	dotsPath := filepath.Join(t.TempDir(), "dots.sqlite")
	dotsDB, err := sql.Open("sqlite", dotsPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = dotsDB.Exec(`CREATE TABLE entries (id INTEGER PRIMARY KEY, conversation_id INTEGER, head INTEGER, commit_seq INTEGER, record TEXT);`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = dotsDB.Exec(`INSERT INTO entries VALUES
		(1, 10, NULL, 1, '{"kind":"pi.assistant","model":[{"role":"assistant","model":"group/flash","timestamp":`+strconvInt64(tsMs)+`,"durationMs":1200,"usage":{"input":300,"output":100,"cacheRead":600,"cacheWrite":0,"reasoning":20}}]}'),
		(2, 10, NULL, 2, '{"kind":"dots.interjection.result","data":{"modelUsage":[{"model":"group/fast","timestamp":`+strconvInt64(tsMs)+`,"usage":{"input":100,"output":50,"cacheRead":200,"cacheWrite":0}}]}}'),
		(3, 10, NULL, 3, '{"kind":"compaction","model":[{"role":"assistant","model":"ignored","timestamp":`+strconvInt64(tsMs)+`,"usage":{"input":99999,"output":99999,"cacheRead":0,"cacheWrite":0}}]}')`)
	if err != nil {
		t.Fatal(err)
	}
	_ = dotsDB.Close()

	// 4. Separate OMP vs Pi directories
	ompDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(ompDir, "omp1.jsonl"), []byte(
		`{"type":"session","id":"omp-1","timestamp":"`+tsISO+`"}`+"\n"+
			`{"id":"o1","type":"message","timestamp":"`+tsISO+`","message":{"role":"assistant","model":"glm-5.2","usage":{"input":500,"output":100,"cacheRead":400,"cacheWrite":0,"totalTokens":1000}}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	piDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(piDir, "pi1.jsonl"), []byte(
		`{"type":"session","id":"pi-1","timestamp":"`+tsISO+`"}`+"\n"+
			`{"id":"p1","type":"message","timestamp":"`+tsISO+`","message":{"role":"assistant","model":"coder","usage":{"input":200,"output":50,"cacheRead":250,"cacheWrite":0,"totalTokens":500}}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}

	cachePath := filepath.Join(t.TempDir(), "v4.gob")
	snap, err := ScanWithOptions(ScanOptions{
		OMPDirs:    []string{ompDir},
		PiDirs:     []string{piDir},
		ClaudeDirs: []string{claudeDir},
		OpenCodeDB: ocPath,
		DotsDB:     dotsPath,
		CachePath:  cachePath,
		Now:        now,
	})
	if err != nil {
		t.Fatalf("ScanWithOptions error: %v", err)
	}

	if got := snap.BySource[SourceClaude].Ranges[RangeAll].Total; got != 4350 {
		t.Fatalf("claude total = %d, want 4350 (1000+200+3000+150)", got)
	}
	if got := snap.BySource[SourceOpenCode].Ranges[RangeAll].Total; got != 2000 {
		t.Fatalf("opencode total = %d, want 2000 (400+60+40+1500)", got)
	}
	if got := snap.BySource[SourceDots].Ranges[RangeAll].Total; got != 1350 {
		t.Fatalf("dots total = %d, want 1350 (1000+350)", got)
	}
	if got := snap.BySource[SourceOMP].Ranges[RangeAll].Total; got != 1000 {
		t.Fatalf("omp total = %d, want 1000", got)
	}
	if got := snap.BySource[SourcePi].Ranges[RangeAll].Total; got != 500 {
		t.Fatalf("pi total = %d, want 500", got)
	}
	if got := snap.BySource[SourceAll].Ranges[RangeAll].Total; got != 9200 {
		t.Fatalf("combined total = %d, want 9200", got)
	}
}
