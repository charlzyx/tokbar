package stats

import (
	"database/sql"
	"encoding/binary"
	"path/filepath"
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
	memCacheMu.Lock()
	memCache = emptyDiskCache()
	memLoaded = false
	memCacheMu.Unlock()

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
	memCacheMu.Lock()
	memCache = emptyDiskCache()
	memLoaded = false
	memCacheMu.Unlock()

	snap2, err := ScanWithCache([]string{dir}, cachePath, now)
	if err != nil {
		t.Fatalf("second ScanWithCache error: %v", err)
	}
	if snap2.Ranges[RangeAll].Total != expectedTotal {
		t.Fatalf("cache mismatch: got %d want %d", snap2.Ranges[RangeAll].Total, expectedTotal)
	}
}
