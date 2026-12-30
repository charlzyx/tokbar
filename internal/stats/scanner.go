package stats

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

// RangeKey identifies a selectable time window.
type RangeKey string

const (
	RangeToday RangeKey = "today"
	Range7D    RangeKey = "7d"
	Range30D   RangeKey = "30d"
	Range90D   RangeKey = "90d"
	RangeAll   RangeKey = "all"
)

// AllRangeKeys lists ranges in display order.
var AllRangeKeys = []RangeKey{RangeToday, Range7D, Range30D, Range90D, RangeAll}

// SourceKey identifies a data source filter.
type SourceKey string

const (
	SourceAll      SourceKey = "all"
	SourceAgy      SourceKey = "agy"
	SourceCodex    SourceKey = "codex"
	SourceClaude   SourceKey = "claude"
	SourceCursor   SourceKey = "cursor"
	SourceCopilot  SourceKey = "copilot"
	SourceZed      SourceKey = "zed"
	SourceGemini   SourceKey = "gemini"
	SourceCline    SourceKey = "cline"
	SourceRoo      SourceKey = "roo"
	SourceOMP      SourceKey = "omp"
	SourcePi       SourceKey = "pi"
	SourceOpenCode SourceKey = "opencode"
	SourceQwen     SourceKey = "qwen"
	SourceDroid    SourceKey = "droid"
	SourceAmp      SourceKey = "amp"
)

// AllSourceKeys lists sources in display order.
var AllSourceKeys = []SourceKey{
	SourceAll,
	SourceAgy, SourceCodex, SourceClaude, SourceCursor, SourceCopilot, SourceZed, SourceGemini,
	SourceCline, SourceRoo, SourceOMP, SourcePi, SourceOpenCode, SourceQwen, SourceDroid, SourceAmp,
}

// ModelUsage holds aggregated token counts for a model.
type ModelUsage struct {
	Model      string
	Source     SourceKey
	Responses  int
	Input      int64
	Output     int64
	Thinking   int64
	CacheRead  int64
	CacheWrite int64
	TotalOnly  int64
}

// Total returns total tokens (breakdown + fallback archive totals).
func (m ModelUsage) Total() int64 {
	return m.Input + m.Output + m.CacheRead + m.CacheWrite + m.TotalOnly
}

// CacheHitRate returns percentage (0..100) of cached prompt tokens over events with breakdown.
func (m ModelUsage) CacheHitRate() float64 {
	denom := m.Input + m.CacheRead
	if denom <= 0 {
		return 0
	}
	return float64(m.CacheRead) / float64(denom) * 100
}

// DayStats holds aggregated metrics for one local calendar day.
type DayStats struct {
	Day        string
	Sessions   int
	Responses  int
	Input      int64
	Output     int64
	Thinking   int64
	CacheRead  int64
	CacheWrite int64
	TotalOnly  int64
	LongestMs  int64
	Models     map[string]ModelUsage
}

// Total returns total tokens for the day.
func (d DayStats) Total() int64 {
	return d.Input + d.Output + d.CacheRead + d.CacheWrite + d.TotalOnly
}

// CacheHitRate returns percentage (0..100) of cached prompt tokens for the day.
func (d DayStats) CacheHitRate() float64 {
	denom := d.Input + d.CacheRead
	if denom <= 0 {
		return 0
	}
	return float64(d.CacheRead) / float64(denom) * 100
}

// HeatCell stores aggregated counts for a weekday×hour slot.
type HeatCell struct {
	Tokens    int64
	Responses int
}

// RangeSummary holds all aggregated statistics for a given time range.
type RangeSummary struct {
	From          string
	To            string
	Sessions      int
	Responses     int
	Input         int64
	Output        int64
	Thinking      int64
	CacheRead     int64
	CacheWrite    int64
	TotalOnly     int64
	Total         int64
	CacheHitRate  float64
	ActiveDays    int
	BusiestDay    string
	BusiestTokens int64
	LongestMs     int64
	LongestStreak int
	CurrentStreak int
	Days          []DayStats
	Models        []ModelUsage
	WeekdayHour   [7][24]HeatCell // 0=Mon .. 6=Sun
}

// SourceSnapshot holds aggregated statistics for one source view (All, Agy, or Codex).
type SourceSnapshot struct {
	FirstDate      string
	LastDate       string
	ActiveSessions int
	AllDays        map[string]DayStats
	Ranges         map[RangeKey]RangeSummary
}

// CodexZstJob describes an uncached .jsonl.zst rollout file for background enrichment.
type CodexZstJob struct {
	Path          string
	ThreadID      string
	FallbackModel string
	Stamp         dbStamp
}

// Snapshot is an immutable point-in-time summary across local Antigravity and Codex logs.
type Snapshot struct {
	GeneratedAt     time.Time
	FirstDate       string
	LastDate        string
	Today           string
	DBCount         int
	ActiveDBCount   int
	AgyDBCount      int
	AgyActiveCount  int
	CodexThreads       int
	CodexCachedZst     int
	CodexTotalZst      int
	PendingZst         []CodexZstJob
	PiFileCount        int
	PiActiveCount      int
	SourceActiveCounts map[SourceKey]int
	DedupedCount       int
	UnreportedCount int
	DecodeErrors    int
	ScanDuration    time.Duration
	AllDays         map[string]DayStats
	Ranges          map[RangeKey]RangeSummary
	BySource        map[SourceKey]SourceSnapshot
	Sessions        []SessionInfo
	dataVersion     uint64
}

// CachedEvent is a single parsed generation/turn row cached per DB or rollout.
type CachedEvent struct {
	Source     SourceKey
	ConvKey    string
	Timestamp  int64
	Model      string
	ReqID      string
	Input      int64
	Output     int64
	Thinking   int64
	CacheRead  int64
	CacheWrite int64
	TotalOnly  int64
	DurationMs int64
	Unreported bool
}

// Total returns total tokens represented by this event.
func (e CachedEvent) Total() int64 {
	return e.Input + e.Output + e.CacheRead + e.CacheWrite + e.TotalOnly
}

type dbStamp struct {
	DBMtimeNano  int64
	DBSize       int64
	WALMtimeNano int64
	WALSize      int64
}

var (
	lastSnapMu     sync.Mutex
	lastSnapKey    string
	lastSnapCached *Snapshot
	snapVersionSeq atomic.Uint64
)

// DefaultSources returns the standard Antigravity conversation DB directories.
func DefaultSources() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	return []string{
		filepath.Join(home, ".gemini", "antigravity-cli", "conversations"),
		filepath.Join(home, ".gemini", "antigravity", "conversations"),
	}
}

// ScanOptions configures which local agent data sources are scanned.
type ScanOptions struct {
	AgyDirs        []string
	CodexDir       string
	OMPDirs        []string
	PiDirs         []string
	ClaudeDirs     []string
	OpenCodeDB     string
	CursorStateDB  string
	CursorChatDirs []string
	CopilotDirs    []string
	ZedDB          string
	GeminiDirs     []string
	ClineDirs      []string
	RooDirs        []string
	QwenDirs       []string
	DroidDirs      []string
	AmpDirs        []string
	CachePath      string
	AsyncCacheSave bool
	Now            time.Time
}

// DefaultScanOptions returns the standard local directories and databases for all 15 agents.
func DefaultScanOptions() ScanOptions {
	return ScanOptions{
		AgyDirs:        DefaultSources(),
		CodexDir:       DefaultCodexDir(),
		OMPDirs:        DefaultOMPDirs(),
		PiDirs:         DefaultPiDirs(),
		ClaudeDirs:     DefaultClaudeDirs(),
		OpenCodeDB:     DefaultOpenCodeDB(),
		CursorStateDB:  DefaultCursorStateDB(),
		CursorChatDirs: DefaultCursorChatDirs(),
		CopilotDirs:    DefaultCopilotDirs(),
		ZedDB:          DefaultZedDB(),
		GeminiDirs:     DefaultGeminiDirs(),
		ClineDirs:      DefaultClineDirs(),
		RooDirs:        DefaultRooDirs(),
		QwenDirs:       DefaultQwenDirs(),
		DroidDirs:      DefaultDroidDirs(),
		AmpDirs:        DefaultAmpDirs(),
		CachePath:      defaultCacheFilePath(),
		Now:            time.Now(),
	}
}

// Scan reads all local agents using DefaultScanOptions and the incremental gob cache.
func Scan(sources []string) (*Snapshot, error) {
	opts := DefaultScanOptions()
	opts.AgyDirs = sources
	return ScanWithOptions(opts)
}

// ScanWithCache reads Antigravity DBs under sources (for compatibility/tests without other agents).
func ScanWithCache(sources []string, cachePath string, now time.Time) (*Snapshot, error) {
	return ScanWithOptions(ScanOptions{
		AgyDirs:   sources,
		CachePath: cachePath,
		Now:       now,
	})
}

// ScanWithConfig reads Antigravity DBs, Codex logs, and Pi logs (compatibility wrapper).
func ScanWithConfig(sources []string, codexDir string, piDirs []string, cachePath string, now time.Time) (*Snapshot, error) {
	return ScanWithOptions(ScanOptions{
		AgyDirs:   sources,
		CodexDir:  codexDir,
		PiDirs:    piDirs,
		CachePath: cachePath,
		Now:       now,
	})
}

// ScanWithOptions scans all configured local agent logs and builds a multi-source Snapshot.
func ScanWithOptions(opts ScanOptions) (*Snapshot, error) {
	start := time.Now()
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	localNow := now.In(time.Local)
	todayStr := localNow.Format("2006-01-02")

	cachedBySource, cacheGen := loadScanCacheSnapshot(opts.CachePath)

	var (
		agyDBCount int
		agyOut     sourceScanOutput

		codexRes codexScanResult
		codexOut sourceScanOutput

		ompFiles int
		ompOut   sourceScanOutput

		piFiles int
		piOut   sourceScanOutput

		claudeOut  sourceScanOutput
		ocOut      sourceScanOutput
		cursorOut  sourceScanOutput
		copilotOut sourceScanOutput
		zedOut     sourceScanOutput
		geminiOut  sourceScanOutput
		clineOut   sourceScanOutput
		rooOut     sourceScanOutput
		qwenOut    sourceScanOutput
		droidOut   sourceScanOutput
		ampOut     sourceScanOutput

		metaMap     map[string]SessionMeta
		agySumStamp string
	)

	var wg sync.WaitGroup
	run := func(fn func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn()
		}()
	}

	run(func() {
		dbPaths := collectDBPaths(opts.AgyDirs)
		agyDBCount = len(dbPaths)
		cached := cachedBySource[SourceAgy]
		agyOut.Summaries = make([]*fileSummary, 0, len(dbPaths))
		seen := make(map[string]struct{}, len(dbPaths))

		type scanJob struct {
			path  string
			stamp dbStamp
		}
		var jobs []scanJob
		for _, p := range dbPaths {
			st, ok := statDB(p)
			if !ok {
				continue
			}
			seen[p] = struct{}{}
			if entry, found := cached[p]; found && entry.Stamp == st {
				agyOut.Summaries = append(agyOut.Summaries, entry)
				continue
			}
			jobs = append(jobs, scanJob{path: p, stamp: st})
		}
		agyOut.Deletes = collectDeletedPaths(SourceAgy, cached, seen)
		agyOut.Dirty = len(jobs) > 0 || len(agyOut.Deletes) > 0
		if len(jobs) > 0 {
			workers := min(runtime.NumCPU(), 8, len(jobs))
			if workers < 1 {
				workers = 1
			}
			jobCh := make(chan scanJob, len(jobs))
			resCh := make(chan cacheUpsert, len(jobs))
			var agyWG sync.WaitGroup
			for range workers {
				agyWG.Add(1)
				go func() {
					defer agyWG.Done()
					for j := range jobCh {
						acquireParseSlot()
						evts, errs := parseSQLiteDB(j.path)
						releaseParseSlot()
						fs, reqHashes := buildFileSummary(SourceAgy, j.path, j.stamp, errs, evts, nil)
						var rawEvs []CachedEvent
						if len(reqHashes) > 0 {
							rawEvs = evts
						}
						resCh <- cacheUpsert{
							Source:    SourceAgy,
							Path:      j.path,
							Summary:   fs,
							ReqHashes: reqHashes,
							RawEvents: rawEvs,
						}
					}
				}()
			}
			for _, j := range jobs {
				jobCh <- j
			}
			close(jobCh)
			agyWG.Wait()
			close(resCh)

			agyOut.Upserts = make([]cacheUpsert, 0, len(jobs))
			for u := range resCh {
				agyOut.Summaries = append(agyOut.Summaries, u.Summary)
				agyOut.Upserts = append(agyOut.Upserts, u)
			}
		}
	})

	run(func() { metaMap, agySumStamp = readAgySummaries(opts.AgyDirs) })

	if opts.CodexDir != "" {
		run(func() { codexRes, codexOut = scanCodex(opts.CodexDir, cachedBySource[SourceCodex]) })
	}
	if len(opts.OMPDirs) > 0 {
		run(func() { ompFiles, ompOut = scanPiFamily(opts.OMPDirs, SourceOMP, cachedBySource[SourceOMP]) })
	}
	if len(opts.PiDirs) > 0 {
		run(func() { piFiles, piOut = scanPiFamily(opts.PiDirs, SourcePi, cachedBySource[SourcePi]) })
	}
	if len(opts.ClaudeDirs) > 0 {
		run(func() { claudeOut = scanClaude(opts.ClaudeDirs, cachedBySource[SourceClaude]) })
	}
	if opts.OpenCodeDB != "" {
		run(func() { ocOut = scanOpenCode(opts.OpenCodeDB, cachedBySource[SourceOpenCode]) })
	}
	if opts.CursorStateDB != "" || len(opts.CursorChatDirs) > 0 {
		run(func() { cursorOut = scanCursor(opts.CursorStateDB, opts.CursorChatDirs, cachedBySource[SourceCursor]) })
	}
	if len(opts.CopilotDirs) > 0 {
		run(func() { copilotOut = scanCopilot(opts.CopilotDirs, cachedBySource[SourceCopilot]) })
	}
	if opts.ZedDB != "" {
		run(func() { zedOut = scanZed(opts.ZedDB, cachedBySource[SourceZed]) })
	}
	if len(opts.GeminiDirs) > 0 {
		run(func() { geminiOut = scanGemini(opts.GeminiDirs, cachedBySource[SourceGemini]) })
	}
	if len(opts.ClineDirs) > 0 {
		run(func() { clineOut = scanClineFamily(SourceCline, opts.ClineDirs, cachedBySource[SourceCline]) })
	}
	if len(opts.RooDirs) > 0 {
		run(func() { rooOut = scanClineFamily(SourceRoo, opts.RooDirs, cachedBySource[SourceRoo]) })
	}
	if len(opts.QwenDirs) > 0 {
		run(func() { qwenOut = scanQwen(opts.QwenDirs, cachedBySource[SourceQwen]) })
	}
	if len(opts.DroidDirs) > 0 {
		run(func() { droidOut = scanDroid(opts.DroidDirs, cachedBySource[SourceDroid]) })
	}
	if len(opts.AmpDirs) > 0 {
		run(func() { ampOut = scanAmp(opts.AmpDirs, cachedBySource[SourceAmp]) })
	}

	wg.Wait()

	allOuts := []*sourceScanOutput{
		&agyOut, &codexOut, &ompOut, &piOut, &claudeOut, &ocOut, &cursorOut,
		&copilotOut, &zedOut, &geminiOut, &clineOut, &rooOut, &qwenOut, &droidOut, &ampOut,
	}

	anyDirty := false
	totalUpserts := 0
	totalDeletes := 0
	for _, o := range allOuts {
		if o.Dirty {
			anyDirty = true
		}
		totalUpserts += len(o.Upserts)
		totalDeletes += len(o.Deletes)
	}

	// Fast short-circuit when ZERO files, summary DBs, day cutoffs, or cache gen changed.
	if !anyDirty && opts.CachePath != "" {
		key := computeOptionsKey(opts, todayStr, agySumStamp, codexRes.StateStamp, cacheGen)
		lastSnapMu.Lock()
		if lastSnapCached != nil && lastSnapKey == key {
			cp := *lastSnapCached
			cp.GeneratedAt = localNow
			cp.ScanDuration = time.Since(start)
			lastSnapMu.Unlock()
			return &cp, nil
		}
		lastSnapMu.Unlock()
	}

	// Apply delta to in-memory rollup cache & persist only changed/deleted rows to SQLite.
	if totalUpserts > 0 || totalDeletes > 0 {
		delta := &cacheDelta{
			Upserts: make([]cacheUpsert, 0, totalUpserts),
			Deletes: make([]cacheDelete, 0, totalDeletes),
		}
		for _, o := range allOuts {
			delta.Upserts = append(delta.Upserts, o.Upserts...)
			delta.Deletes = append(delta.Deletes, o.Deletes...)
		}
		if opts.CachePath != "" {
			cacheGen = applyAndPersistCacheDelta(opts.CachePath, delta, opts.AsyncCacheSave)
			// If sync write promoted any previously-cached colliding files, refresh pointers.
			if !opts.AsyncCacheSave {
				freshMap, freshGen := loadScanCacheSnapshot(opts.CachePath)
				cacheGen = freshGen
				for _, o := range allOuts {
					for i, fs := range o.Summaries {
						if updated, ok := freshMap[fs.Source][fs.Path]; ok {
							o.Summaries[i] = updated
						}
					}
				}
			}
		} else {
			// CachePath == "" (memory-only scan): detect cross-file ReqID collisions within this scan.
			detectBatchCrossCollisions(delta.Upserts)
		}
	}

	if metaMap == nil {
		metaMap = make(map[string]SessionMeta)
	}
	putMeta := func(m SessionMeta) {
		if m.ConvKey == "" {
			return
		}
		prev, exists := metaMap[m.ConvKey]
		if !exists {
			metaMap[m.ConvKey] = m
			return
		}
		if prev.SessionID == "" {
			prev.SessionID = m.SessionID
		}
		if prev.Title == "" && m.Title != "" {
			prev.Title = m.Title
		}
		if prev.Preview == "" && m.Preview != "" {
			prev.Preview = m.Preview
		}
		if prev.CWD == "" && m.CWD != "" {
			prev.CWD = m.CWD
		}
		if m.SourcePath != "" && (prev.SourcePath == "" || (isSubagentPath(prev.SourcePath) && !isSubagentPath(m.SourcePath))) {
			prev.SourcePath = m.SourcePath
		}
		metaMap[m.ConvKey] = prev
	}
	for _, o := range allOuts {
		for _, m := range o.ExtraMeta {
			putMeta(m)
		}
		for _, fs := range o.Summaries {
			for _, m := range fs.Meta {
				putMeta(m)
			}
		}
	}

	snap := buildSnapshotFromSummaries(allOuts, agyDBCount, now, time.Since(start), metaMap)
	for i := range snap.Sessions {
		if snap.Sessions[i].SourcePath == "" {
			switch snap.Sessions[i].Source {
			case SourceOpenCode:
				snap.Sessions[i].SourcePath = opts.OpenCodeDB
			case SourceZed:
				snap.Sessions[i].SourcePath = opts.ZedDB
			case SourceCursor:
				snap.Sessions[i].SourcePath = opts.CursorStateDB
			}
		}
	}
	snap.AgyDBCount = agyDBCount
	snap.AgyActiveCount = snap.BySource[SourceAgy].ActiveSessions
	snap.CodexThreads = codexRes.ThreadCount
	snap.CodexCachedZst = codexRes.CachedZst
	snap.CodexTotalZst = codexRes.TotalZst
	snap.PendingZst = codexRes.PendingZst
	snap.PiFileCount = ompFiles + piFiles
	snap.PiActiveCount = snap.BySource[SourcePi].ActiveSessions
	snap.dataVersion = snapVersionSeq.Add(1)

	if opts.CachePath != "" {
		key := computeOptionsKey(opts, todayStr, agySumStamp, codexRes.StateStamp, cacheGen)
		lastSnapMu.Lock()
		lastSnapKey = key
		lastSnapCached = snap
		lastSnapMu.Unlock()
	}

	return snap, nil
}

func collectDBPaths(sources []string) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, dir := range sources {
		if dir == "" {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".db") {
				continue
			}
			full := filepath.Join(dir, e.Name())
			if _, ok := seen[full]; ok {
				continue
			}
			seen[full] = struct{}{}
			out = append(out, full)
		}
	}
	sort.Strings(out)
	return out
}

func statDB(dbPath string) (dbStamp, bool) {
	info, err := os.Stat(dbPath)
	if err != nil {
		return dbStamp{}, false
	}
	st := dbStamp{
		DBMtimeNano: info.ModTime().UnixNano(),
		DBSize:      info.Size(),
	}
	if walInfo, err := os.Stat(dbPath + "-wal"); err == nil {
		st.WALMtimeNano = walInfo.ModTime().UnixNano()
		st.WALSize = walInfo.Size()
	}
	return st, true
}

func parseSQLiteDB(dbPath string) ([]CachedEvent, int) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, 0
	}
	defer db.Close()

	_, _ = db.Exec("PRAGMA query_only = ON;")
	_, _ = db.Exec("PRAGMA busy_timeout = 2000;")

	rows, err := db.Query("SELECT idx, data FROM gen_metadata ORDER BY idx")
	if err != nil {
		return nil, 0
	}
	var parsed []*genRow
	neededSteps := map[int64]struct{}{}
	decodeErrors := 0

	for rows.Next() {
		var idx int64
		var blob []byte
		if err := rows.Scan(&idx, &blob); err != nil {
			continue
		}
		if len(blob) == 0 {
			continue
		}
		r, err := parseGenMetadataRow(blob)
		if err != nil {
			decodeErrors++
			continue
		}
		if r == nil {
			continue
		}
		parsed = append(parsed, r)
		if r.HasStepIdx {
			neededSteps[r.StepIdx] = struct{}{}
		}
	}
	_ = rows.Close()

	if len(parsed) == 0 {
		return nil, decodeErrors
	}

	stepTS := map[int64]int64{}
	if len(neededSteps) > 0 {
		indices := make([]int64, 0, len(neededSteps))
		for k := range neededSteps {
			indices = append(indices, k)
		}
		sort.Slice(indices, func(i, j int) bool { return indices[i] < indices[j] })

		const chunkSize = 400
		for i := 0; i < len(indices); i += chunkSize {
			end := min(i+chunkSize, len(indices))
			chunk := indices[i:end]
			var sb strings.Builder
			sb.WriteString("SELECT idx, metadata FROM steps WHERE idx IN (")
			args := make([]any, len(chunk))
			for j, v := range chunk {
				if j > 0 {
					sb.WriteByte(',')
				}
				sb.WriteByte('?')
				args[j] = v
			}
			sb.WriteString(") AND metadata IS NOT NULL")

			sRows, err := db.Query(sb.String(), args...)
			if err != nil {
				continue
			}
			for sRows.Next() {
				var sidx int64
				var smeta []byte
				if err := sRows.Scan(&sidx, &smeta); err != nil {
					continue
				}
				if ts, ok := extractStepTimestamp(smeta); ok {
					stepTS[sidx] = ts
				}
			}
			_ = sRows.Close()
		}
	}

	var (
		fallbackTS    int64
		hasFallbackTS bool
	)
	needFallback := len(stepTS) < len(neededSteps)
	if !needFallback {
		for _, r := range parsed {
			if !r.HasStepIdx {
				needFallback = true
				break
			}
		}
	}
	if needFallback {
		var metaBlob []byte
		if err := db.QueryRow("SELECT metadata FROM steps WHERE metadata IS NOT NULL ORDER BY idx LIMIT 1").Scan(&metaBlob); err == nil {
			if ts, ok := extractStepTimestamp(metaBlob); ok {
				fallbackTS = ts
				hasFallbackTS = true
			}
		}
		if !hasFallbackTS {
			var trajBlob []byte
			if err := db.QueryRow("SELECT data FROM trajectory_metadata_blob WHERE data IS NOT NULL LIMIT 1").Scan(&trajBlob); err == nil {
				if ts, ok := extractTrajTimestamp(trajBlob); ok {
					fallbackTS = ts
					hasFallbackTS = true
				}
			}
		}
		if !hasFallbackTS {
			if info, err := os.Stat(dbPath); err == nil {
				fallbackTS = info.ModTime().Unix()
				hasFallbackTS = true
			}
		}
	}

	events := make([]CachedEvent, 0, len(parsed))
	for _, r := range parsed {
		var ts int64
		if r.HasStepIdx {
			ts = stepTS[r.StepIdx]
		}
		if ts == 0 {
			ts = fallbackTS
		}
		unreported := (r.Input + r.Output + r.CacheRead + r.CacheWrite) == 0
		events = append(events, CachedEvent{
			Source:     SourceAgy,
			ConvKey:    "agy:" + dbPath,
			Timestamp:  ts,
			Model:      r.Model,
			ReqID:      r.ReqID,
			Input:      r.Input,
			Output:     r.Output,
			Thinking:   r.Thinking,
			CacheRead:  r.CacheRead,
			CacheWrite: r.CacheWrite,
			DurationMs: r.DurationMs,
			Unreported: unreported,
		})
	}
	return events, decodeErrors
}

// BuildSnapshotFromEvents aggregates cached events into multi-source, multi-range Snapshots.
func BuildSnapshotFromEvents(events []CachedEvent, dbCount, decodeErrors int, now time.Time, dur time.Duration) *Snapshot {
	return BuildSnapshotFromEventsWithMeta(events, dbCount, decodeErrors, now, dur, nil)
}

type localDayInfo struct {
	startTS int64
	endTS   int64
	dayStr  string
	wday    int // Mon=0..Sun=6
	normal  bool
}

type localDayCache struct {
	last     localDayInfo
	byBucket map[int64]localDayInfo
}

func newLocalDayCache() *localDayCache {
	return &localDayCache{
		byBucket: make(map[int64]localDayInfo, 256),
	}
}

func (c *localDayCache) resolve(ts int64) (dayStr string, wday int, hour int) {
	if c.last.dayStr != "" && ts >= c.last.startTS && ts < c.last.endTS {
		if c.last.normal {
			return c.last.dayStr, c.last.wday, int((ts - c.last.startTS) / 3600)
		}
		dt := time.Unix(ts, 0).In(time.Local)
		return c.last.dayStr, c.last.wday, dt.Hour()
	}
	b := ts / 86400
	for _, k := range [3]int64{b, b - 1, b + 1} {
		if d, ok := c.byBucket[k]; ok && ts >= d.startTS && ts < d.endTS {
			c.last = d
			if d.normal {
				return d.dayStr, d.wday, int((ts - d.startTS) / 3600)
			}
			dt := time.Unix(ts, 0).In(time.Local)
			return d.dayStr, d.wday, dt.Hour()
		}
	}
	dt := time.Unix(ts, 0).In(time.Local)
	y, m, day := dt.Date()
	startTS := time.Date(y, m, day, 0, 0, 0, 0, time.Local).Unix()
	endTS := time.Date(y, m, day+1, 0, 0, 0, 0, time.Local).Unix()
	d := localDayInfo{
		startTS: startTS,
		endTS:   endTS,
		dayStr:  dt.Format("2006-01-02"),
		wday:    (int(dt.Weekday()) + 6) % 7,
		normal:  endTS-startTS == 86400,
	}
	c.byBucket[startTS/86400] = d
	c.last = d
	return d.dayStr, d.wday, dt.Hour()
}

type dayAgg struct {
	stats     DayStats
	wday      int
	sessions  map[string]struct{}
	hourCells [24]HeatCell
}

type sourceAgg struct {
	days map[string]*dayAgg
}

func newSourceAgg() *sourceAgg {
	return &sourceAgg{
		days: make(map[string]*dayAgg, 64),
	}
}

func (sa *sourceAgg) addEvent(ev *CachedEvent, dayCache *localDayCache, lastDay *string, lastConv *string, lastDA **dayAgg) {
	dayStr, wday, hour := dayCache.resolve(ev.Timestamp)
	var da *dayAgg
	if *lastDA != nil && dayStr == *lastDay {
		da = *lastDA
	} else {
		da = sa.days[dayStr]
		if da == nil {
			da = &dayAgg{
				stats: DayStats{
					Day:    dayStr,
					Models: make(map[string]ModelUsage, 4),
				},
				wday:     wday,
				sessions: make(map[string]struct{}, 8),
			}
			sa.days[dayStr] = da
		}
		*lastDay = dayStr
		*lastConv = ""
		*lastDA = da
	}
	if ev.ConvKey != *lastConv {
		da.sessions[ev.ConvKey] = struct{}{}
		*lastConv = ev.ConvKey
	}

	ds := &da.stats
	ds.Responses++
	ds.Input += ev.Input
	ds.Output += ev.Output
	ds.Thinking += ev.Thinking
	ds.CacheRead += ev.CacheRead
	ds.CacheWrite += ev.CacheWrite
	ds.TotalOnly += ev.TotalOnly
	if ev.DurationMs > ds.LongestMs {
		ds.LongestMs = ev.DurationMs
	}

	mu := ds.Models[ev.Model]
	mu.Model = ev.Model
	if mu.Source == "" {
		mu.Source = ev.Source
	}
	mu.Responses++
	mu.Input += ev.Input
	mu.Output += ev.Output
	mu.Thinking += ev.Thinking
	mu.CacheRead += ev.CacheRead
	mu.CacheWrite += ev.CacheWrite
	mu.TotalOnly += ev.TotalOnly
	ds.Models[ev.Model] = mu

	da.hourCells[hour].Tokens += ev.Total()
	da.hourCells[hour].Responses++
}

func (sa *sourceAgg) addBucket(b *rollupBucket, src SourceKey, dayCache *localDayCache, lastDay *string, lastConv *string, lastDA **dayAgg) {
	dayStr, wday, hour := dayCache.resolve(b.BucketTS)
	var da *dayAgg
	if *lastDA != nil && dayStr == *lastDay {
		da = *lastDA
	} else {
		da = sa.days[dayStr]
		if da == nil {
			da = &dayAgg{
				stats: DayStats{
					Day:    dayStr,
					Models: make(map[string]ModelUsage, 4),
				},
				wday:     wday,
				sessions: make(map[string]struct{}, 8),
			}
			sa.days[dayStr] = da
		}
		*lastDay = dayStr
		*lastConv = ""
		*lastDA = da
	}
	if b.ConvKey != *lastConv {
		da.sessions[b.ConvKey] = struct{}{}
		*lastConv = b.ConvKey
	}

	ds := &da.stats
	ds.Responses += int(b.Responses)
	ds.Input += b.Input
	ds.Output += b.Output
	ds.Thinking += b.Thinking
	ds.CacheRead += b.CacheRead
	ds.CacheWrite += b.CacheWrite
	ds.TotalOnly += b.TotalOnly
	if b.LongestMs > ds.LongestMs {
		ds.LongestMs = b.LongestMs
	}

	mu := ds.Models[b.Model]
	mu.Model = b.Model
	if mu.Source == "" {
		mu.Source = src
	}
	mu.Responses += int(b.Responses)
	mu.Input += b.Input
	mu.Output += b.Output
	mu.Thinking += b.Thinking
	mu.CacheRead += b.CacheRead
	mu.CacheWrite += b.CacheWrite
	mu.TotalOnly += b.TotalOnly
	ds.Models[b.Model] = mu

	da.hourCells[hour].Tokens += b.Total()
	da.hourCells[hour].Responses += int(b.Responses)
}

func mergeSourceAggs(parts []*sourceAgg) *sourceAgg {
	all := &sourceAgg{
		days: make(map[string]*dayAgg, 256),
	}
	for _, p := range parts {
		if p == nil || len(p.days) == 0 {
			continue
		}
		for dayStr, src := range p.days {
			dst := all.days[dayStr]
			if dst == nil {
				dst = &dayAgg{
					stats: DayStats{
						Day:    dayStr,
						Models: make(map[string]ModelUsage, len(src.stats.Models)),
					},
					wday:     src.wday,
					sessions: make(map[string]struct{}, len(src.sessions)),
				}
				all.days[dayStr] = dst
			}
			for ck := range src.sessions {
				dst.sessions[ck] = struct{}{}
			}
			ds := &dst.stats
			ss := &src.stats
			ds.Responses += ss.Responses
			ds.Input += ss.Input
			ds.Output += ss.Output
			ds.Thinking += ss.Thinking
			ds.CacheRead += ss.CacheRead
			ds.CacheWrite += ss.CacheWrite
			ds.TotalOnly += ss.TotalOnly
			if ss.LongestMs > ds.LongestMs {
				ds.LongestMs = ss.LongestMs
			}
			for mName, sm := range ss.Models {
				dm := ds.Models[mName]
				dm.Model = mName
				if dm.Source == "" {
					dm.Source = sm.Source
				}
				dm.Responses += sm.Responses
				dm.Input += sm.Input
				dm.Output += sm.Output
				dm.Thinking += sm.Thinking
				dm.CacheRead += sm.CacheRead
				dm.CacheWrite += sm.CacheWrite
				dm.TotalOnly += sm.TotalOnly
				ds.Models[mName] = dm
			}
			for h := 0; h < 24; h++ {
				dst.hourCells[h].Tokens += src.hourCells[h].Tokens
				dst.hourCells[h].Responses += src.hourCells[h].Responses
			}
		}
	}
	return all
}

func finalizeSourceAgg(sa *sourceAgg, todayStr string, cutoffs [5]string) SourceSnapshot {
	if sa == nil || len(sa.days) == 0 {
		ranges := make(map[RangeKey]RangeSummary, len(AllRangeKeys))
		for i, rk := range AllRangeKeys {
			from := cutoffs[i]
			to := todayStr
			if rk == RangeAll {
				from = todayStr
			}
			ranges[rk] = RangeSummary{From: from, To: to}
		}
		return SourceSnapshot{
			FirstDate: todayStr,
			LastDate:  todayStr,
			AllDays:   map[string]DayStats{},
			Ranges:    ranges,
		}
	}

	sortedDays := make([]string, 0, len(sa.days))
	finalDays := make(map[string]DayStats, len(sa.days))
	var rangeSessions [5]map[string]struct{}
	for i := range rangeSessions {
		rangeSessions[i] = make(map[string]struct{}, 64)
	}
	var weekdayHour [5][7][24]HeatCell

	for dayStr, da := range sa.days {
		da.stats.Sessions = len(da.sessions)
		finalDays[dayStr] = da.stats
		sortedDays = append(sortedDays, dayStr)

		for i := range AllRangeKeys {
			if dayStr >= cutoffs[i] {
				rs := rangeSessions[i]
				for ck := range da.sessions {
					rs[ck] = struct{}{}
				}
				w := da.wday
				for h := 0; h < 24; h++ {
					if da.hourCells[h].Responses > 0 || da.hourCells[h].Tokens > 0 {
						weekdayHour[i][w][h].Tokens += da.hourCells[h].Tokens
						weekdayHour[i][w][h].Responses += da.hourCells[h].Responses
					}
				}
			}
		}
	}
	sort.Strings(sortedDays)

	firstDate := sortedDays[0]
	lastDate := sortedDays[len(sortedDays)-1]

	ranges := make(map[RangeKey]RangeSummary, len(AllRangeKeys))
	for i, rk := range AllRangeKeys {
		from := cutoffs[i]
		to := todayStr
		if rk == RangeAll {
			from = firstDate
			if lastDate > to {
				to = lastDate
			}
		}

		sum := RangeSummary{
			From:        from,
			To:          to,
			Sessions:    len(rangeSessions[i]),
			WeekdayHour: weekdayHour[i],
		}

		modelAgg := make(map[string]ModelUsage, 16)
		activeSet := make(map[string]struct{}, len(sortedDays))

		for _, dayStr := range sortedDays {
			if dayStr < from || dayStr > to {
				continue
			}
			ds := finalDays[dayStr]
			activeSet[dayStr] = struct{}{}
			sum.Days = append(sum.Days, ds)
			sum.Responses += ds.Responses
			sum.Input += ds.Input
			sum.Output += ds.Output
			sum.Thinking += ds.Thinking
			sum.CacheRead += ds.CacheRead
			sum.CacheWrite += ds.CacheWrite
			sum.TotalOnly += ds.TotalOnly
			if ds.LongestMs > sum.LongestMs {
				sum.LongestMs = ds.LongestMs
			}
			dtok := ds.Total()
			if dtok > sum.BusiestTokens {
				sum.BusiestTokens = dtok
				sum.BusiestDay = dayStr
			}
			for mName, mu := range ds.Models {
				agg := modelAgg[mName]
				agg.Model = mName
				if agg.Source == "" {
					agg.Source = mu.Source
				}
				agg.Responses += mu.Responses
				agg.Input += mu.Input
				agg.Output += mu.Output
				agg.Thinking += mu.Thinking
				agg.CacheRead += mu.CacheRead
				agg.CacheWrite += mu.CacheWrite
				agg.TotalOnly += mu.TotalOnly
				modelAgg[mName] = agg
			}
		}

		sum.Total = sum.Input + sum.Output + sum.CacheRead + sum.CacheWrite + sum.TotalOnly
		if sum.Input+sum.CacheRead > 0 {
			sum.CacheHitRate = float64(sum.CacheRead) / float64(sum.Input+sum.CacheRead) * 100
		}
		sum.ActiveDays = len(sum.Days)

		models := make([]ModelUsage, 0, len(modelAgg))
		for _, m := range modelAgg {
			models = append(models, m)
		}
		sort.Slice(models, func(a, b int) bool {
			ta, tb := models[a].Total(), models[b].Total()
			if ta != tb {
				return ta > tb
			}
			return models[a].Model < models[b].Model
		})
		sum.Models = models

		sum.LongestStreak, sum.CurrentStreak = computeStreaks(from, to, activeSet)
		ranges[rk] = sum
	}

	return SourceSnapshot{
		FirstDate:      firstDate,
		LastDate:       lastDate,
		ActiveSessions: len(rangeSessions[4]), // RangeAll
		AllDays:        finalDays,
		Ranges:         ranges,
	}
}

func buildSnapshotFromSummaries(outs []*sourceScanOutput, dbCount int, now time.Time, dur time.Duration, metaMap map[string]SessionMeta) *Snapshot {
	localNow := now.In(time.Local)
	todayStr := localNow.Format("2006-01-02")
	cutoffs := [5]string{
		todayStr,
		shiftDay(todayStr, -6),
		shiftDay(todayStr, -29),
		shiftDay(todayStr, -89),
		"0000-00-00",
	}

	sourceAggs := make(map[SourceKey]*sourceAgg, len(AllSourceKeys))
	dayCache := newLocalDayCache()
	sessAgg := newSessionAggregator(256)

	var (
		decodeErrors    int
		dedupedCount    int
		unreportedCount int
		seenReq         map[string]struct{}
	)

	getSA := func(sk SourceKey) *sourceAgg {
		sa := sourceAggs[sk]
		if sa == nil {
			sa = newSourceAgg()
			sourceAggs[sk] = sa
		}
		return sa
	}

	for _, o := range outs {
		if len(o.Summaries) > 1 {
			sort.Slice(o.Summaries, func(i, j int) bool {
				return o.Summaries[i].Path < o.Summaries[j].Path
			})
		}
		var (
			lastSrc  SourceKey
			lastSA   *sourceAgg
			lastDay  string
			lastConv string
			lastDA   *dayAgg
		)
		for _, fs := range o.Summaries {
			decodeErrors += fs.DecodeErrors
			src := fs.Source
			if src == "" {
				src = SourceAgy
			}
			if src != lastSrc || lastSA == nil {
				lastSrc = src
				lastSA = getSA(src)
				lastDay = ""
				lastConv = ""
				lastDA = nil
			}

			if !fs.HasCrossDup {
				dedupedCount += fs.InternalDedup
				unreportedCount += fs.Unreported
				for i := range fs.Buckets {
					lastSA.addBucket(&fs.Buckets[i], src, dayCache, &lastDay, &lastConv, &lastDA)
				}
				for i := range fs.Sessions {
					sessAgg.addRollupSession(src, &fs.Sessions[i], fs.Path, fs.Stamp)
				}
				continue
			}

			// Cross-file colliding file (~0.5% of files): exact ReqID dedup over its RawEvents.
			if seenReq == nil {
				seenReq = make(map[string]struct{}, 256)
			}
			for i := range fs.RawEvents {
				ev := fs.RawEvents[i]
				if ev.Source == "" {
					ev.Source = src
				}
				if ev.ReqID != "" {
					if _, dup := seenReq[ev.ReqID]; dup {
						dedupedCount++
						continue
					}
					seenReq[ev.ReqID] = struct{}{}
				}
				if ev.Unreported || ev.Total() == 0 {
					unreportedCount++
					continue
				}
				lastSA.addEvent(&ev, dayCache, &lastDay, &lastConv, &lastDA)
				sessAgg.addEventWithStamp(&ev, fs.Path, fs.Stamp)
			}
		}

		// Fallback events (e.g., Codex state_5.sqlite uncached .zst threads)
		for i := range o.Fallback {
			ev := o.Fallback[i]
			if ev.Source == "" {
				ev.Source = SourceCodex
			}
			if ev.Unreported || ev.Total() == 0 {
				unreportedCount++
				continue
			}
			if ev.Source != lastSrc || lastSA == nil {
				lastSrc = ev.Source
				lastSA = getSA(ev.Source)
				lastDay = ""
				lastConv = ""
				lastDA = nil
			}
			lastSA.addEvent(&ev, dayCache, &lastDay, &lastConv, &lastDA)
			sessAgg.addEvent(&ev)
		}
	}

	bySource := make(map[SourceKey]SourceSnapshot, len(AllSourceKeys))
	nonEmptyAggs := make([]*sourceAgg, 0, len(AllSourceKeys))
	for _, sk := range AllSourceKeys[1:] {
		sa := sourceAggs[sk]
		if sa != nil && len(sa.days) > 0 {
			nonEmptyAggs = append(nonEmptyAggs, sa)
		}
		bySource[sk] = finalizeSourceAgg(sa, todayStr, cutoffs)
	}
	bySource[SourceAll] = finalizeSourceAgg(mergeSourceAggs(nonEmptyAggs), todayStr, cutoffs)

	allSnap := bySource[SourceAll]
	srcCounts := make(map[SourceKey]int, len(AllSourceKeys))
	for _, sk := range AllSourceKeys {
		srcCounts[sk] = bySource[sk].ActiveSessions
	}
	return &Snapshot{
		GeneratedAt:        localNow,
		FirstDate:          allSnap.FirstDate,
		LastDate:           allSnap.LastDate,
		Today:              todayStr,
		DBCount:            dbCount,
		ActiveDBCount:      allSnap.ActiveSessions,
		SourceActiveCounts: srcCounts,
		DedupedCount:       dedupedCount,
		UnreportedCount:    unreportedCount,
		DecodeErrors:       decodeErrors,
		ScanDuration:       dur,
		AllDays:            allSnap.AllDays,
		Ranges:             allSnap.Ranges,
		BySource:           bySource,
		Sessions:           sessAgg.finish(metaMap),
	}
}

// BuildSnapshotFromEventsWithMeta aggregates cached events and attaches session search metadata.
func BuildSnapshotFromEventsWithMeta(events []CachedEvent, dbCount, decodeErrors int, now time.Time, dur time.Duration, metaMap map[string]SessionMeta) *Snapshot {
	localNow := now.In(time.Local)
	todayStr := localNow.Format("2006-01-02")
	cutoffs := [5]string{
		todayStr,
		shiftDay(todayStr, -6),
		shiftDay(todayStr, -29),
		shiftDay(todayStr, -89),
		"0000-00-00",
	}

	seenReq := make(map[string]struct{}, min(len(events), 65536))
	dedupedCount := 0
	unreportedCount := 0

	sourceAggs := make(map[SourceKey]*sourceAgg, len(AllSourceKeys))
	dayCache := newLocalDayCache()
	sessAgg := newSessionAggregator(len(events) / 16)

	var (
		lastSrc  SourceKey
		lastSA   *sourceAgg
		lastDay  string
		lastConv string
		lastDA   *dayAgg
	)

	for i := range events {
		ev := events[i]
		if ev.Source == "" {
			ev.Source = SourceAgy
		}
		if ev.ReqID != "" {
			if _, dup := seenReq[ev.ReqID]; dup {
				dedupedCount++
				continue
			}
			seenReq[ev.ReqID] = struct{}{}
		}
		if ev.Unreported || ev.Total() == 0 {
			unreportedCount++
			continue
		}

		var sa *sourceAgg
		if ev.Source == lastSrc && lastSA != nil {
			sa = lastSA
		} else {
			sa = sourceAggs[ev.Source]
			if sa == nil {
				sa = newSourceAgg()
				sourceAggs[ev.Source] = sa
			}
			lastSrc = ev.Source
			lastSA = sa
			lastDay = ""
			lastConv = ""
			lastDA = nil
		}
		sa.addEvent(&ev, dayCache, &lastDay, &lastConv, &lastDA)
		sessAgg.addEvent(&ev)
	}

	bySource := make(map[SourceKey]SourceSnapshot, len(AllSourceKeys))
	nonEmptyAggs := make([]*sourceAgg, 0, len(AllSourceKeys))
	for _, sk := range AllSourceKeys[1:] {
		sa := sourceAggs[sk]
		if sa != nil && len(sa.days) > 0 {
			nonEmptyAggs = append(nonEmptyAggs, sa)
		}
		bySource[sk] = finalizeSourceAgg(sa, todayStr, cutoffs)
	}
	bySource[SourceAll] = finalizeSourceAgg(mergeSourceAggs(nonEmptyAggs), todayStr, cutoffs)

	allSnap := bySource[SourceAll]
	srcCounts := make(map[SourceKey]int, len(AllSourceKeys))
	for _, sk := range AllSourceKeys {
		srcCounts[sk] = bySource[sk].ActiveSessions
	}
	return &Snapshot{
		GeneratedAt:        localNow,
		FirstDate:          allSnap.FirstDate,
		LastDate:           allSnap.LastDate,
		Today:              todayStr,
		DBCount:            dbCount,
		ActiveDBCount:      allSnap.ActiveSessions,
		SourceActiveCounts: srcCounts,
		DedupedCount:       dedupedCount,
		UnreportedCount:    unreportedCount,
		DecodeErrors:       decodeErrors,
		ScanDuration:       dur,
		AllDays:            allSnap.AllDays,
		Ranges:             allSnap.Ranges,
		BySource:           bySource,
		Sessions:           sessAgg.finish(metaMap),
	}
}

func computeStreaks(from, to string, active map[string]struct{}) (longest, current int) {
	startT, err1 := time.Parse("2006-01-02", from)
	endT, err2 := time.Parse("2006-01-02", to)
	if err1 != nil || err2 != nil || endT.Before(startT) {
		return 0, 0
	}

	run := 0
	for cur := startT; !cur.After(endT); cur = cur.AddDate(0, 0, 1) {
		if _, ok := active[cur.Format("2006-01-02")]; ok {
			run++
			if run > longest {
				longest = run
			}
		} else {
			run = 0
		}
	}

	cursor := endT
	if _, ok := active[cursor.Format("2006-01-02")]; !ok {
		cursor = cursor.AddDate(0, 0, -1)
	}
	for !cursor.Before(startT) {
		if _, ok := active[cursor.Format("2006-01-02")]; !ok {
			break
		}
		current++
		cursor = cursor.AddDate(0, 0, -1)
	}
	return longest, current
}

func shiftDay(day string, offset int) string {
	t, err := time.Parse("2006-01-02", day)
	if err != nil {
		return day
	}
	return t.AddDate(0, 0, offset).Format("2006-01-02")
}
