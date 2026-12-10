package stats

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

func TestCodexRolloutAndStateFallback(t *testing.T) {
	memCacheMu.Lock()
	memCache = emptyDiskCache()
	memLoaded = false
	memCacheMu.Unlock()

	codexDir := t.TempDir()
	sessDir := filepath.Join(codexDir, "sessions", "2026", "12", "10")
	archDir := filepath.Join(codexDir, "archived_sessions")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(archDir, 0o755); err != nil {
		t.Fatal(err)
	}

	tidPlain := "01a23ffa-67d2-75a1-8934-a38c65067427"
	plainPath := filepath.Join(sessDir, "rollout-2026-12-10T10-00-00-"+tidPlain+".jsonl")
	plainContent := strings.Join([]string{
		`{"timestamp":"2026-12-10T02:00:00.000Z","type":"session_meta","payload":{"id":"` + tidPlain + `"}}`,
		`{"timestamp":"2026-12-10T02:00:01.000Z","type":"turn_context","payload":{"model":"gpt-6.2-sol"}}`,
		`{"timestamp":"2026-12-10T02:00:05.000Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":10000,"cached_input_tokens":6000,"cache_write_input_tokens":0,"output_tokens":300,"reasoning_output_tokens":100,"total_tokens":10300},"last_token_usage":{"input_tokens":10000,"cached_input_tokens":6000,"cache_write_input_tokens":0,"output_tokens":300,"reasoning_output_tokens":100,"total_tokens":10300}}}}`,
		// Duplicate heartbeat: must be ignored
		`{"timestamp":"2026-12-10T02:00:06.000Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":10000,"cached_input_tokens":6000,"cache_write_input_tokens":0,"output_tokens":300,"reasoning_output_tokens":100,"total_tokens":10300}}}}`,
		// Second turn cumulative delta: input +5000 (4000 cached => 1000 uncached), output +200
		`{"timestamp":"2026-12-10T02:01:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":15000,"cached_input_tokens":10000,"cache_write_input_tokens":0,"output_tokens":500,"reasoning_output_tokens":150,"total_tokens":15500}}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(plainPath, []byte(plainContent), 0o644); err != nil {
		t.Fatal(err)
	}

	tidZst := "01a23ffa-67d2-75a1-8934-111111111111"
	zstPath := filepath.Join(archDir, "rollout-2026-12-09T10-00-00-"+tidZst+".jsonl.zst")
	zstContent := strings.Join([]string{
		`{"timestamp":"2026-12-09T02:00:00.000Z","type":"turn_context","payload":{"model":"codex-auto-review"}}`,
		`{"timestamp":"2026-12-09T02:00:02.000Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":2000,"cached_input_tokens":1000,"cache_write_input_tokens":0,"output_tokens":100,"reasoning_output_tokens":20,"total_tokens":2100}}}}`,
	}, "\n") + "\n"
	zf, err := os.Create(zstPath)
	if err != nil {
		t.Fatal(err)
	}
	zw, err := zstd.NewWriter(zf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write([]byte(zstContent)); err != nil {
		t.Fatal(err)
	}
	_ = zw.Close()
	_ = zf.Close()

	// Create state_5.sqlite containing tidPlain (already covered by plain jsonl) AND tidZst (not yet unpacked)
	stateDB := filepath.Join(codexDir, "state_5.sqlite")
	db, err := sql.Open("sqlite", stateDB)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE threads (id TEXT PRIMARY KEY, rollout_path TEXT, updated_at INTEGER, model TEXT, tokens_used INTEGER);`)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.Local)
	_, err = db.Exec(`INSERT INTO threads VALUES (?, ?, ?, ?, ?), (?, ?, ?, ?, ?)`,
		tidPlain, plainPath, now.Unix(), "gpt-6.2-sol", 15500,
		tidZst, zstPath, now.Add(-24*time.Hour).Unix(), "codex-auto-review", 2100,
	)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// Also add one Antigravity DB so we can verify SourceAll vs SourceAgy vs SourceCodex
	agyDir := t.TempDir()
	agyDB := filepath.Join(agyDir, "conv1.db")
	createTestConvDB(t, agyDB, []struct {
		idx     int64
		stepIdx int64
		ts      int64
		blob    []byte
	}{
		{0, 1, now.Unix(), makeGenMetadataBlob("Gemini 4 Neon (High)", "agy-req-1", 1, 1000, 200, 50, 800, 0, 4)},
	})

	cachePath := filepath.Join(t.TempDir(), "v2.gob")
	snap, err := ScanWithConfig([]string{agyDir}, codexDir, nil, cachePath, now)
	if err != nil {
		t.Fatalf("ScanWithConfig error: %v", err)
	}

	// Verify initial scan: plain jsonl gives 15500 (5000 input + 10000 cacheRead + 500 output),
	// uncached zst falls back to state_5 (2100 TotalOnly) without double counting tidPlain!
	codexAll := snap.BySource[SourceCodex].Ranges[RangeAll]
	if codexAll.Total != 17600 {
		t.Fatalf("codex total = %d, want 17600 (15500 + 2100)", codexAll.Total)
	}
	if codexAll.Input != 5000 || codexAll.CacheRead != 10000 || codexAll.Output != 500 || codexAll.TotalOnly != 2100 {
		t.Fatalf("unexpected codex breakdown: %+v", codexAll)
	}
	if len(snap.PendingZst) != 1 {
		t.Fatalf("expected 1 PendingZst, got %d", len(snap.PendingZst))
	}

	// Enrich the zst batch and rescan
	processed := EnrichCodexZstBatchWithCache(snap.PendingZst, 10, cachePath)
	if processed != 1 {
		t.Fatalf("processed=%d, want 1", processed)
	}
	snap2, err := ScanWithConfig([]string{agyDir}, codexDir, nil, cachePath, now)
	if err != nil {
		t.Fatalf("rescan error: %v", err)
	}
	codex2 := snap2.BySource[SourceCodex].Ranges[RangeAll]
	if codex2.Total != 17600 || codex2.TotalOnly != 0 || codex2.Input != 6000 || codex2.CacheRead != 11000 || codex2.Output != 600 {
		t.Fatalf("expected enriched codex breakdown (6000 in, 11000 cr, 600 out, 0 totalOnly), got %+v", codex2)
	}
	if len(snap2.PendingZst) != 0 || snap2.CodexCachedZst != 1 {
		t.Fatalf("expected 0 pending and 1 cached zst, got pending=%d cached=%d", len(snap2.PendingZst), snap2.CodexCachedZst)
	}

	// Check SourceAgy vs SourceAll
	agySum := snap2.BySource[SourceAgy].Ranges[RangeAll]
	allSum := snap2.BySource[SourceAll].Ranges[RangeAll]
	if agySum.Total != 2000 || allSum.Total != 19600 {
		t.Fatalf("source totals mismatch: agy=%d all=%d", agySum.Total, allSum.Total)
	}
}
