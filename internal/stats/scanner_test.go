package stats

import (
	"database/sql"
	"encoding/binary"
	"encoding/gob"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func pbVarint(v uint64) []byte {
	var out []byte
	for v >= 0x80 {
		out = append(out, byte(v)|0x80)
		v >>= 7
	}
	out = append(out, byte(v))
	return out
}

func pbTag(fieldNum int, wireType int) []byte {
	return pbVarint(uint64(fieldNum<<3 | wireType))
}

func pbFieldVarint(fieldNum int, v uint64) []byte {
	var out []byte
	out = append(out, pbTag(fieldNum, 0)...)
	out = append(out, pbVarint(v)...)
	return out
}

func pbFieldBytes(fieldNum int, b []byte) []byte {
	var out []byte
	out = append(out, pbTag(fieldNum, 2)...)
	out = append(out, pbVarint(uint64(len(b)))...)
	out = append(out, b...)
	return out
}

func makeStepMetadataBlob(ts int64) []byte {
	inner := pbFieldVarint(1, uint64(ts))
	return pbFieldBytes(1, inner)
}

func makeGenMetadataBlob(modelDisplay, reqID string, stepIdx int64, in, out, think, cr, cw, durSec uint64) []byte {
	var usage []byte
	usage = append(usage, pbFieldVarint(1, 1532)...)
	usage = append(usage, pbFieldVarint(2, in)...)
	usage = append(usage, pbFieldVarint(3, out)...)
	if cw > 0 {
		usage = append(usage, pbFieldVarint(4, cw)...)
	}
	if cr > 0 {
		usage = append(usage, pbFieldVarint(5, cr)...)
	}
	if think > 0 {
		usage = append(usage, pbFieldVarint(9, think)...)
	}
	if reqID != "" {
		usage = append(usage, pbFieldBytes(11, []byte(reqID))...)
	}

	var dur []byte
	dur = append(dur, pbFieldVarint(1, durSec)...)

	var kv []byte
	kv = append(kv, pbFieldBytes(1, []byte("last_step_index"))...)
	kv = append(kv, pbFieldBytes(2, []byte(strconvInt64(stepIdx)))...)

	var m1 []byte
	m1 = append(m1, pbFieldBytes(4, usage)...)
	m1 = append(m1, pbFieldBytes(11, dur)...)
	m1 = append(m1, pbFieldBytes(19, []byte("gemini-4-neon"))...)
	m1 = append(m1, pbFieldBytes(20, kv)...)
	m1 = append(m1, pbFieldBytes(21, []byte(modelDisplay))...)

	return pbFieldBytes(1, m1)
}

func strconvInt64(v int64) string {
	if v == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}

func createTestConvDB(t *testing.T, path string, rows []struct {
	idx     int64
	stepIdx int64
	ts      int64
	blob    []byte
}) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE steps (idx INTEGER PRIMARY KEY, metadata BLOB);
		CREATE TABLE gen_metadata (idx INTEGER PRIMARY KEY, data BLOB);
		CREATE TABLE trajectory_metadata_blob (id TEXT PRIMARY KEY, data BLOB);
	`)
	if err != nil {
		t.Fatal(err)
	}

	for _, r := range rows {
		if _, err := db.Exec("INSERT OR REPLACE INTO steps(idx, metadata) VALUES(?, ?)", r.stepIdx, makeStepMetadataBlob(r.ts)); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("INSERT INTO gen_metadata(idx, data) VALUES(?, ?)", r.idx, r.blob); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProtoDecode(t *testing.T) {
	blob := makeGenMetadataBlob("Gemini 4 Neon (High)", "req-123", 7, 1000, 500, 200, 9000, 0, 12)
	row, err := parseGenMetadataRow(blob)
	if err != nil {
		t.Fatalf("parseGenMetadataRow error: %v", err)
	}
	if row.Model != "Gemini 4 Neon (High)" || row.ReqID != "req-123" || row.Input != 1000 || row.Output != 500 || row.Thinking != 200 || row.CacheRead != 9000 || row.DurationMs != 12000 || !row.HasStepIdx || row.StepIdx != 7 {
		t.Fatalf("unexpected decoded row: %+v", row)
	}
	tsBlob := makeStepMetadataBlob(1_796_900_000)
	ts, ok := extractStepTimestamp(tsBlob)
	if !ok || ts != 1_796_900_000 {
		t.Fatalf("unexpected step ts: %d ok=%v", ts, ok)
	}
	_ = binary.LittleEndian
}

func TestScanDeduplicationAndCache(t *testing.T) {
	resetScanCache()

	dir := t.TempDir()
	cachePath := filepath.Join(t.TempDir(), "cache.gob")
	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.Local)
	tsToday := now.Add(-1 * time.Hour).Unix()
	tsYesterday := now.Add(-25 * time.Hour).Unix()

	db1 := filepath.Join(dir, "a.db")
	createTestConvDB(t, db1, []struct {
		idx     int64
		stepIdx int64
		ts      int64
		blob    []byte
	}{
		{0, 1, tsYesterday, makeGenMetadataBlob("Gemini 4 Neon (High)", "req-1", 1, 1000, 400, 150, 4000, 0, 5)},
		{1, 2, tsToday, makeGenMetadataBlob("Claude Opus 5.5 (Medium)", "req-2", 2, 2000, 300, 0, 8000, 100, 8)},
		{2, 3, tsToday, makeGenMetadataBlob("Gemini 4 Neon (High)", "req-empty", 3, 0, 0, 0, 0, 0, 1)},
	})

	db2 := filepath.Join(dir, "b.db")
	createTestConvDB(t, db2, []struct {
		idx     int64
		stepIdx int64
		ts      int64
		blob    []byte
	}{
		// Duplicate req-2 across forked conversation
		{0, 1, tsToday, makeGenMetadataBlob("Claude Opus 5.5 (Medium)", "req-2", 1, 2000, 300, 0, 8000, 100, 8)},
		{1, 2, tsToday, makeGenMetadataBlob("Gemini 4 Carbon (High)", "req-3", 2, 500, 100, 40, 1500, 0, 15)},
	})

	snap, err := ScanWithCache([]string{dir}, cachePath, now)
	if err != nil {
		t.Fatalf("ScanWithCache error: %v", err)
	}

	all := snap.Ranges[RangeAll]
	if snap.DBCount != 2 || snap.ActiveDBCount != 2 {
		t.Fatalf("expected 2 DBs, got dbCount=%d active=%d", snap.DBCount, snap.ActiveDBCount)
	}
	if snap.DedupedCount != 1 || snap.UnreportedCount != 1 {
		t.Fatalf("expected dedup=1 unreported=1, got dedup=%d unreported=%d", snap.DedupedCount, snap.UnreportedCount)
	}
	expectedTotal := int64(1000+400+4000) + int64(2000+300+8000+100) + int64(500+100+1500)
	if all.Total != expectedTotal || all.Responses != 3 {
		t.Fatalf("unexpected totals: total=%d (want %d), responses=%d", all.Total, expectedTotal, all.Responses)
	}
	if all.LongestStreak != 2 || all.CurrentStreak != 2 {
		t.Fatalf("expected streak=2, got longest=%d current=%d", all.LongestStreak, all.CurrentStreak)
	}
	if today := snap.Ranges[RangeToday]; today.Responses != 2 || today.Sessions != 2 {
		t.Fatalf("unexpected today stats: %+v", today)
	}

	// Second scan should hit cache seamlessly
	resetScanCache()

	snap2, err := ScanWithCache([]string{dir}, cachePath, now)
	if err != nil {
		t.Fatalf("second ScanWithCache error: %v", err)
	}
	if snap2.Ranges[RangeAll].Total != expectedTotal {
		t.Fatalf("cache mismatch: got %d want %d", snap2.Ranges[RangeAll].Total, expectedTotal)
	}
}

func TestMultiSourceMergeAndAsyncCacheCleanup(t *testing.T) {
	now := time.Date(2026, 6, 15, 14, 30, 0, 0, time.Local)
	tsTodayMorning := time.Date(2026, 6, 15, 9, 15, 0, 0, time.Local).Unix()
	tsTodayAfternoon := time.Date(2026, 6, 15, 14, 20, 0, 0, time.Local).Unix()
	tsYesterday := time.Date(2026, 6, 14, 23, 45, 0, 0, time.Local).Unix()

	events := []CachedEvent{
		{Source: SourceAgy, ConvKey: "agy:1", Timestamp: tsYesterday, Model: "shared-model", Input: 100, Output: 50, CacheRead: 200},
		{Source: SourceAgy, ConvKey: "agy:1", Timestamp: tsTodayMorning, Model: "shared-model", Input: 300, Output: 100, CacheRead: 600},
		{Source: SourceCodex, ConvKey: "codex:1", Timestamp: tsTodayMorning, Model: "shared-model", Input: 400, Output: 200, CacheRead: 1000},
		{Source: SourceCodex, ConvKey: "codex:2", Timestamp: tsTodayAfternoon, Model: "codex-only", Input: 500, Output: 100, CacheRead: 900},
	}

	snap := BuildSnapshotFromEvents(events, 1, 0, now, time.Millisecond)
	all := snap.BySource[SourceAll].Ranges[RangeAll]
	if all.Sessions != 3 || all.Responses != 4 || all.Total != 4450 {
		t.Fatalf("unexpected SourceAll summary: sessions=%d responses=%d total=%d", all.Sessions, all.Responses, all.Total)
	}
	if all.LongestStreak != 2 || all.CurrentStreak != 2 {
		t.Fatalf("expected 2-day streak, got longest=%d current=%d", all.LongestStreak, all.CurrentStreak)
	}
	today := snap.BySource[SourceAll].Ranges[RangeToday]
	if today.Sessions != 3 || today.Responses != 3 || today.Total != 4100 {
		t.Fatalf("unexpected SourceAll today: sessions=%d responses=%d total=%d", today.Sessions, today.Responses, today.Total)
	}
	wdayToday := (int(now.Weekday()) + 6) % 7
	if today.WeekdayHour[wdayToday][9].Responses != 2 || today.WeekdayHour[wdayToday][9].Tokens != 2600 {
		t.Fatalf("unexpected weekday-hour cell at 09:00: %+v", today.WeekdayHour[wdayToday][9])
	}
	if today.WeekdayHour[wdayToday][14].Responses != 1 || today.WeekdayHour[wdayToday][14].Tokens != 1500 {
		t.Fatalf("unexpected weekday-hour cell at 14:00: %+v", today.WeekdayHour[wdayToday][14])
	}

	// Verify async cache persistence + FlushCache + legacy gob cleanup.
	tmp := t.TempDir()
	staleGob := filepath.Join(tmp, "db_cache_v5.gob")
	if err := os.WriteFile(staleGob, []byte("legacy"), 0o600); err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(tmp, "db_cache_v7.gob")
	dbPath := filepath.Join(tmp, "conv.db")
	createTestConvDB(t, dbPath, []struct {
		idx     int64
		stepIdx int64
		ts      int64
		blob    []byte
	}{
		{0, 1, tsTodayMorning, makeGenMetadataBlob("Gemini 4 Neon (High)", "req-async-1", 1, 1000, 200, 0, 3000, 0, 4)},
	})

	resetScanCache()

	if _, err := ScanWithOptions(ScanOptions{
		AgyDirs:        []string{tmp},
		CachePath:      cachePath,
		AsyncCacheSave: true,
		Now:            now,
	}); err != nil {
		t.Fatalf("ScanWithOptions async: %v", err)
	}
	FlushCache()

	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("expected async cache file to exist after FlushCache: %v", err)
	}
	// Legacy cleanup runs in background; wait briefly for removal.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(staleGob); os.IsNotExist(err) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(staleGob); !os.IsNotExist(err) {
		t.Fatalf("expected stale %s to be cleaned up", staleGob)
	}
}

func TestRollupCacheCrossScanForkPromotionDeleteAndShortCircuit(t *testing.T) {
	resetScanCache()
	dir := t.TempDir()
	cachePath := filepath.Join(t.TempDir(), scanCacheFileName)
	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.Local)
	tsToday := now.Add(-1 * time.Hour).Unix()

	db1 := filepath.Join(dir, "01_a.db")
	createTestConvDB(t, db1, []struct {
		idx     int64
		stepIdx int64
		ts      int64
		blob    []byte
	}{
		{0, 1, tsToday, makeGenMetadataBlob("Gemini 4 Neon", "req-1", 1, 1000, 200, 0, 3000, 0, 5)},
		{1, 2, tsToday, makeGenMetadataBlob("Claude Opus", "req-2", 2, 500, 100, 0, 1500, 0, 7)},
	})

	// Scan 1: single file, no cross-file dup yet.
	snap1, err := ScanWithCache([]string{dir}, cachePath, now)
	if err != nil {
		t.Fatalf("scan 1: %v", err)
	}
	want1 := int64((1000 + 200 + 3000) + (500 + 100 + 1500))
	if snap1.Ranges[RangeAll].Total != want1 || snap1.DedupedCount != 0 {
		t.Fatalf("scan 1 total=%d dedup=%d, want %d / 0", snap1.Ranges[RangeAll].Total, snap1.DedupedCount, want1)
	}

	// Scan 2: nothing changed -> !anyDirty short-circuit preserves exact dataVersion & totals.
	snap2, err := ScanWithCache([]string{dir}, cachePath, now)
	if err != nil {
		t.Fatalf("scan 2: %v", err)
	}
	if snap2.dataVersion == 0 || snap2.dataVersion != snap1.dataVersion {
		t.Fatalf("expected short-circuit dataVersion %d, got %d", snap1.dataVersion, snap2.dataVersion)
	}
	if snap2.Ranges[RangeAll].Total != want1 {
		t.Fatalf("scan 2 total=%d, want %d", snap2.Ranges[RangeAll].Total, want1)
	}

	// Scan 3: add forked DB db2 sharing req-2 with already-cached db1.
	db2 := filepath.Join(dir, "02_b.db")
	createTestConvDB(t, db2, []struct {
		idx     int64
		stepIdx int64
		ts      int64
		blob    []byte
	}{
		{0, 1, tsToday, makeGenMetadataBlob("Claude Opus", "req-2", 1, 500, 100, 0, 1500, 0, 7)},
		{1, 2, tsToday, makeGenMetadataBlob("Gemini 4 Carbon", "req-3", 2, 200, 50, 0, 750, 0, 3)},
	})
	snap3, err := ScanWithCache([]string{dir}, cachePath, now)
	if err != nil {
		t.Fatalf("scan 3: %v", err)
	}
	want3 := want1 + int64(200+50+750)
	if snap3.Ranges[RangeAll].Total != want3 || snap3.DedupedCount != 1 {
		t.Fatalf("scan 3 total=%d dedup=%d, want %d / 1", snap3.Ranges[RangeAll].Total, snap3.DedupedCount, want3)
	}

	// Scan 4: delete db1 -> db2's req-2 must still be counted with 0 dedups!
	if err := os.Remove(db1); err != nil {
		t.Fatal(err)
	}
	snap4, err := ScanWithCache([]string{dir}, cachePath, now)
	if err != nil {
		t.Fatalf("scan 4: %v", err)
	}
	want4 := int64((500 + 100 + 1500) + (200 + 50 + 750))
	if snap4.Ranges[RangeAll].Total != want4 || snap4.DedupedCount != 0 {
		t.Fatalf("scan 4 after delete total=%d dedup=%d, want %d / 0", snap4.Ranges[RangeAll].Total, snap4.DedupedCount, want4)
	}
}

func TestLegacyGobV7MigrationAndCleanup(t *testing.T) {
	resetScanCache()
	cacheDir := t.TempDir()
	dataDir := t.TempDir()
	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.Local)
	ts := now.Add(-1 * time.Hour).Unix()

	// Create a dummy .jsonl file whose contents would fail/yield 0 if reparsed,
	// so we prove migration loaded the cached entry directly from db_cache_v7.gob!
	ompFile := filepath.Join(dataDir, "migrated.jsonl")
	if err := os.WriteFile(ompFile, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, ok := statPlainFile(ompFile)
	if !ok {
		t.Fatal("stat failed")
	}

	v7 := legacyDiskCacheV7{
		Version: legacyGobCacheVersion,
		OMPEntries: map[string]legacyCachedDBEntry{
			ompFile: {
				Stamp: st,
				Events: []CachedEvent{{
					Source:    SourceOMP,
					ConvKey:   "omp:migrated-1",
					Timestamp: ts,
					Model:     "glm-5.2",
					Input:     1200,
					Output:    300,
					CacheRead: 4500,
				}},
				Meta: []SessionMeta{{
					ConvKey:    "omp:migrated-1",
					SessionID:  "migrated-1",
					Title:      "Migrated from v7",
					SourcePath: ompFile,
				}},
			},
		},
	}
	v7Path := filepath.Join(cacheDir, "db_cache_v7.gob")
	f, err := os.Create(v7Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := gob.NewEncoder(f).Encode(v7); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	staleV6 := filepath.Join(cacheDir, "db_cache_v6.gob")
	_ = os.WriteFile(staleV6, []byte("old"), 0o600)

	v8Path := filepath.Join(cacheDir, scanCacheFileName)
	snap, err := ScanWithOptions(ScanOptions{
		OMPDirs:   []string{dataDir},
		CachePath: v8Path,
		Now:       now,
	})
	if err != nil {
		t.Fatalf("ScanWithOptions migration: %v", err)
	}
	if got := snap.BySource[SourceOMP].Ranges[RangeAll].Total; got != 6000 {
		t.Fatalf("migrated OMP total = %d, want 6000", got)
	}
	if len(snap.Sessions) != 1 || snap.Sessions[0].Title != "Migrated from v7" {
		t.Fatalf("unexpected migrated sessions: %+v", snap.Sessions)
	}
	if snap.Sessions[0].SourceMtimeNano != st.DBMtimeNano || snap.Sessions[0].SourceSize != st.DBSize {
		t.Fatalf("expected SourceMtimeNano/SourceSize populated on SessionInfo, got %d/%d",
			snap.Sessions[0].SourceMtimeNano, snap.Sessions[0].SourceSize)
	}

	// Verify both db_cache_v7.gob and db_cache_v6.gob are cleaned up.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		_, err7 := os.Stat(v7Path)
		_, err6 := os.Stat(staleV6)
		if os.IsNotExist(err7) && os.IsNotExist(err6) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(v7Path); !os.IsNotExist(err) {
		t.Fatalf("expected db_cache_v7.gob to be removed after migration")
	}
	if _, err := os.Stat(staleV6); !os.IsNotExist(err) {
		t.Fatalf("expected db_cache_v6.gob to be cleaned up")
	}
}

func TestPreviewFileSizeCap(t *testing.T) {
	tmp := t.TempDir()
	bigPayload := `{"messages":[{"type":"user","content":"` + strings.Repeat("a", maxPreviewFileBytes+1024) + `"}]}`

	gemPath := filepath.Join(tmp, "session-big.json")
	clinePath := filepath.Join(tmp, "ui_messages.json")
	ampPath := filepath.Join(tmp, "amp-big.json")
	for _, p := range []string{gemPath, clinePath, ampPath} {
		if err := os.WriteFile(p, []byte(bigPayload), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		src  SourceKey
		path string
	}{
		{SourceGemini, gemPath},
		{SourceCline, clinePath},
		{SourceAmp, ampPath},
	} {
		turns, err := LoadSessionPreview(SessionInfo{
			Source:     tc.src,
			SourcePath: tc.path,
			Preview:    "fallback snippet",
		}, 6)
		if err != nil {
			t.Fatalf("%s oversized preview returned error: %v", tc.src, err)
		}
		if len(turns) != 1 || turns[0].Text != "fallback snippet" {
			t.Fatalf("%s oversized preview expected fallback snippet, got %+v", tc.src, turns)
		}
	}
}
