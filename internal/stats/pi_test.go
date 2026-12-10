package stats

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPiSessionAndForkBoundary(t *testing.T) {
	memCacheMu.Lock()
	memCache = emptyDiskCache()
	memLoaded = false
	memCacheMu.Unlock()

	piRoot := t.TempDir()
	projDir := filepath.Join(piRoot, "--Users-dev-demo--")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 10, 18, 0, 0, 0, time.Local)
	t1 := now.Add(-2 * time.Hour).UTC().Format(time.RFC3339Nano)
	t2 := now.Add(-1 * time.Hour).UTC().Format(time.RFC3339Nano)
	t3 := now.Add(-30 * time.Minute).UTC().Format(time.RFC3339Nano)

	// Main session with assistant usage (ISO + epoch ms) and model_usage compaction
	mainFile := filepath.Join(projDir, "main.jsonl")
	mainContent := strings.Join([]string{
		`{"type":"session","id":"sess-main","timestamp":"` + t1 + `"}`,
		`{"id":"e1","type":"message","timestamp":"` + t1 + `","message":{"role":"assistant","model":"coder","responseId":"resp-1","usage":{"input":1000,"output":200,"cacheRead":4000,"cacheWrite":0,"reasoning":50,"totalTokens":5200}}}`,
		// Duplicate responseId should be deduped globally
		`{"id":"e1b","type":"message","timestamp":"` + t1 + `","message":{"role":"assistant","model":"coder","responseId":"resp-1","usage":{"input":1000,"output":200,"cacheRead":4000,"cacheWrite":0,"reasoning":50,"totalTokens":5200}}}`,
		`{"id":"e2","type":"model_usage","timestamp":"` + t2 + `","purpose":"compaction:auto","model":"group/pro","usage":{"input":500,"output":100,"cacheRead":0,"cacheWrite":0,"totalTokens":600}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(mainFile, []byte(mainContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// Forked session inheriting up to e1: inherited e1 must be skipped, only post-fork e3 counted
	forkFile := filepath.Join(projDir, "fork.jsonl")
	forkContent := strings.Join([]string{
		`{"type":"title","v":1,"pad":"xxx"}`,
		`{"type":"session","id":"sess-fork","parentSession":"` + mainFile + `","inheritedThroughEntryId":"e1","timestamp":"` + t2 + `"}`,
		`{"id":"e1","type":"message","timestamp":"` + t1 + `","message":{"role":"assistant","model":"coder","usage":{"input":1000,"output":200,"cacheRead":4000,"cacheWrite":0,"totalTokens":5200}}}`,
		`{"id":"e3","type":"message","message":{"role":"assistant","model":"deepseek-v4-flash","timestamp":` + strconvInt64(now.Add(-30*time.Minute).UnixMilli()) + `,"usage":{"input":300,"output":50,"cacheRead":700,"cacheWrite":0,"totalTokens":1050}}}`,
		// Verify ISO timestamp variable used cleanly
		`{"id":"e4","type":"message","timestamp":"` + t3 + `","message":{"role":"assistant","model":"deepseek-v4-flash","usage":{"input":100,"output":50,"cacheRead":0,"cacheWrite":0,"totalTokens":150}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(forkFile, []byte(forkContent), 0o644); err != nil {
		t.Fatal(err)
	}

	cachePath := filepath.Join(t.TempDir(), "pi_cache.gob")
	snap, err := ScanWithConfig(nil, "", []string{piRoot}, cachePath, now)
	if err != nil {
		t.Fatalf("ScanWithConfig error: %v", err)
	}

	piAll := snap.BySource[SourcePi].Ranges[RangeAll]
	// Expected: e1 (5200) + e2 (600) + e3 (1050) + e4 (150) = 7000
	if piAll.Total != 7000 {
		t.Fatalf("expected Pi total 7000, got %d (in=%d out=%d cr=%d)", piAll.Total, piAll.Input, piAll.Output, piAll.CacheRead)
	}
	if piAll.Responses != 4 || piAll.Sessions != 2 {
		t.Fatalf("expected 4 responses across 2 sessions, got responses=%d sessions=%d", piAll.Responses, piAll.Sessions)
	}
	if snap.DedupedCount != 1 {
		t.Fatalf("expected 1 deduped row, got %d", snap.DedupedCount)
	}
}
