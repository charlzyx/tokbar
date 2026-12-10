package stats

import (
	"database/sql"
	"encoding/gob"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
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

type cachedDBEntry struct {
	Stamp        dbStamp
	DecodeErrors int
	Events       []CachedEvent
	Meta         []SessionMeta
}

type diskCache struct {
	Version         int
	AgyEntries      map[string]cachedDBEntry
	CodexEntries    map[string]cachedDBEntry
	OMPEntries      map[string]cachedDBEntry
	PiEntries       map[string]cachedDBEntry
	ClaudeEntries   map[string]cachedDBEntry
	OpenCodeEntries map[string]cachedDBEntry
	CursorEntries   map[string]cachedDBEntry
	CopilotEntries  map[string]cachedDBEntry
	ZedEntries      map[string]cachedDBEntry
	GeminiEntries   map[string]cachedDBEntry
	ClineEntries    map[string]cachedDBEntry
	RooEntries      map[string]cachedDBEntry
	QwenEntries     map[string]cachedDBEntry
	DroidEntries    map[string]cachedDBEntry
	AmpEntries      map[string]cachedDBEntry
}

const cacheVersion = 7

var (
	memCacheMu sync.Mutex
	memCache   = emptyDiskCache()
	memLoaded  bool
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

func defaultCacheFilePath() string {
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "agycount", "db_cache_v7.gob")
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
	dbPaths := collectDBPaths(opts.AgyDirs)

	var cache diskCache
	if opts.CachePath == "" {
		cache = emptyDiskCache()
	} else {
		cache = loadCache(opts.CachePath)
	}

	type scanJob struct {
		idx   int
		path  string
		stamp dbStamp
	}
	type scanResult struct {
		idx   int
		path  string
		entry cachedDBEntry
	}

	agyResults := make([]cachedDBEntry, len(dbPaths))
	var jobs []scanJob
	for i, p := range dbPaths {
		st, ok := statDB(p)
		if !ok {
			continue
		}
		if cached, found := cache.AgyEntries[p]; found && cached.Stamp == st {
			agyResults[i] = cached
			continue
		}
		jobs = append(jobs, scanJob{idx: i, path: p, stamp: st})
	}

	agyDirty := len(jobs) > 0 || len(cache.AgyEntries) != len(dbPaths)
	if len(jobs) > 0 {
		workers := min(runtime.NumCPU(), 8)
		if workers < 1 {
			workers = 1
		}
		jobCh := make(chan scanJob, len(jobs))
		resCh := make(chan scanResult, len(jobs))
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := range jobCh {
					evts, errs := parseSQLiteDB(j.path)
					resCh <- scanResult{
						idx:  j.idx,
						path: j.path,
						entry: cachedDBEntry{
							Stamp:        j.stamp,
							DecodeErrors: errs,
							Events:       evts,
						},
					}
				}
			}()
		}
		for _, j := range jobs {
			jobCh <- j
		}
		close(jobCh)
		wg.Wait()
		close(resCh)
		for r := range resCh {
			agyResults[r.idx] = r.entry
		}
	}

	newAgyCache := cache.AgyEntries
	if agyDirty {
		newAgyCache = make(map[string]cachedDBEntry, len(dbPaths))
		for i, p := range dbPaths {
			if agyResults[i].Stamp.DBSize > 0 || len(agyResults[i].Events) > 0 {
				newAgyCache[p] = agyResults[i]
			}
		}
	}

	var allEvents []CachedEvent
	decodeErrors := 0
	for _, r := range agyResults {
		decodeErrors += r.DecodeErrors
		allEvents = append(allEvents, r.Events...)
	}

	var (
		codexRes    codexScanResult
		codexDirty  bool
		newCodexMap = cache.CodexEntries
	)
	if opts.CodexDir != "" {
		codexRes, codexDirty, newCodexMap = scanCodex(opts.CodexDir, cache.CodexEntries)
		allEvents = append(allEvents, codexRes.Events...)
		decodeErrors += codexRes.DecodeErrors
	}

	var (
		ompRes    piScanResult
		ompDirty  bool
		newOMPMap = cache.OMPEntries
	)
	if len(opts.OMPDirs) > 0 {
		ompRes, ompDirty, newOMPMap = scanPiFamily(opts.OMPDirs, SourceOMP, cache.OMPEntries)
		allEvents = append(allEvents, ompRes.Events...)
		decodeErrors += ompRes.DecodeErrors
	}

	var (
		piRes    piScanResult
		piDirty  bool
		newPiMap = cache.PiEntries
	)
	if len(opts.PiDirs) > 0 {
		piRes, piDirty, newPiMap = scanPiFamily(opts.PiDirs, SourcePi, cache.PiEntries)
		allEvents = append(allEvents, piRes.Events...)
		decodeErrors += piRes.DecodeErrors
	}

	var (
		claudeRes    claudeScanResult
		claudeDirty  bool
		newClaudeMap = cache.ClaudeEntries
	)
	if len(opts.ClaudeDirs) > 0 {
		claudeRes, claudeDirty, newClaudeMap = scanClaude(opts.ClaudeDirs, cache.ClaudeEntries)
		allEvents = append(allEvents, claudeRes.Events...)
		decodeErrors += claudeRes.DecodeErrors
	}

	ocEvents, ocMeta, ocErrs, ocDirty, newOCMap := scanOpenCode(opts.OpenCodeDB, cache.OpenCodeEntries)
	allEvents = append(allEvents, ocEvents...)
	decodeErrors += ocErrs

	cursorEvents, cursorMeta, cursorErrs, cursorDirty, newCursorMap := scanCursor(opts.CursorStateDB, opts.CursorChatDirs, cache.CursorEntries)
	allEvents = append(allEvents, cursorEvents...)
	decodeErrors += cursorErrs

	copilotEvents, copilotMeta, copilotErrs, copilotDirty, newCopilotMap := scanCopilot(opts.CopilotDirs, cache.CopilotEntries)
	allEvents = append(allEvents, copilotEvents...)
	decodeErrors += copilotErrs

	zedEvents, zedMeta, zedErrs, zedDirty, newZedMap := scanZed(opts.ZedDB, cache.ZedEntries)
	allEvents = append(allEvents, zedEvents...)
	decodeErrors += zedErrs

	geminiEvents, geminiMeta, geminiErrs, geminiDirty, newGeminiMap := scanGemini(opts.GeminiDirs, cache.GeminiEntries)
	allEvents = append(allEvents, geminiEvents...)
	decodeErrors += geminiErrs

	clineEvents, clineMeta, clineErrs, clineDirty, newClineMap := scanClineFamily(SourceCline, opts.ClineDirs, cache.ClineEntries)
	allEvents = append(allEvents, clineEvents...)
	decodeErrors += clineErrs

	rooEvents, rooMeta, rooErrs, rooDirty, newRooMap := scanClineFamily(SourceRoo, opts.RooDirs, cache.RooEntries)
	allEvents = append(allEvents, rooEvents...)
	decodeErrors += rooErrs

	qwenEvents, qwenMeta, qwenErrs, qwenDirty, newQwenMap := scanQwen(opts.QwenDirs, cache.QwenEntries)
	allEvents = append(allEvents, qwenEvents...)
	decodeErrors += qwenErrs

	droidEvents, droidMeta, droidErrs, droidDirty, newDroidMap := scanDroid(opts.DroidDirs, cache.DroidEntries)
	allEvents = append(allEvents, droidEvents...)
	decodeErrors += droidErrs

	ampEvents, ampMeta, ampErrs, ampDirty, newAmpMap := scanAmp(opts.AmpDirs, cache.AmpEntries)
	allEvents = append(allEvents, ampEvents...)
	decodeErrors += ampErrs

	anyDirty := agyDirty || codexDirty || ompDirty || piDirty || claudeDirty || ocDirty ||
		cursorDirty || copilotDirty || zedDirty || geminiDirty || clineDirty || rooDirty || qwenDirty || droidDirty || ampDirty
	if opts.CachePath != "" && anyDirty {
		saveCache(opts.CachePath, diskCache{
			Version:         cacheVersion,
			AgyEntries:      newAgyCache,
			CodexEntries:    newCodexMap,
			OMPEntries:      newOMPMap,
			PiEntries:       newPiMap,
			ClaudeEntries:   newClaudeMap,
			OpenCodeEntries: newOCMap,
			CursorEntries:   newCursorMap,
			CopilotEntries:  newCopilotMap,
			ZedEntries:      newZedMap,
			GeminiEntries:   newGeminiMap,
			ClineEntries:    newClineMap,
			RooEntries:      newRooMap,
			QwenEntries:     newQwenMap,
			DroidEntries:    newDroidMap,
			AmpEntries:      newAmpMap,
		})
	}

	metaMap := readAgySummaries(opts.AgyDirs)
	for _, list := range [][]SessionMeta{
		codexRes.Meta, ompRes.Meta, piRes.Meta, claudeRes.Meta, ocMeta,
		cursorMeta, copilotMeta, zedMeta, geminiMeta, clineMeta, rooMeta, qwenMeta, droidMeta, ampMeta,
	} {
		for _, m := range list {
			if m.ConvKey != "" {
				metaMap[m.ConvKey] = m
			}
		}
	}

	snap := BuildSnapshotFromEventsWithMeta(allEvents, len(dbPaths), decodeErrors, now, time.Since(start), metaMap)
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
	snap.AgyDBCount = len(dbPaths)
	snap.AgyActiveCount = snap.BySource[SourceAgy].ActiveSessions
	snap.CodexThreads = codexRes.ThreadCount
	snap.CodexCachedZst = codexRes.CachedZst
	snap.CodexTotalZst = codexRes.TotalZst
	snap.PendingZst = codexRes.PendingZst
	snap.PiFileCount = ompRes.FileCount + piRes.FileCount
	snap.PiActiveCount = snap.BySource[SourcePi].ActiveSessions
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

// BuildSnapshotFromEventsWithMeta aggregates cached events and attaches session search metadata.
func BuildSnapshotFromEventsWithMeta(events []CachedEvent, dbCount, decodeErrors int, now time.Time, dur time.Duration, metaMap map[string]SessionMeta) *Snapshot {
	localNow := now.In(time.Local)
	todayStr := localNow.Format("2006-01-02")

	seenReq := make(map[string]struct{}, len(events))
	dedupedCount := 0
	unreportedCount := 0

	var validEvents []CachedEvent
	validEvents = make([]CachedEvent, 0, len(events))

	for _, ev := range events {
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
		validEvents = append(validEvents, ev)
	}

	bySource := make(map[SourceKey]SourceSnapshot, len(AllSourceKeys))
	for _, sk := range AllSourceKeys {
		var subset []CachedEvent
		if sk == SourceAll {
			subset = validEvents
		} else {
			for _, ev := range validEvents {
				if ev.Source == sk {
					subset = append(subset, ev)
				}
			}
		}
		bySource[sk] = aggregateSource(subset, todayStr)
	}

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
		Sessions:           buildSessionsFromEvents(validEvents, metaMap),
	}
}

func aggregateSource(events []CachedEvent, todayStr string) SourceSnapshot {
	cutoffs := map[RangeKey]string{
		RangeToday: todayStr,
		Range7D:    shiftDay(todayStr, -6),
		Range30D:   shiftDay(todayStr, -29),
		Range90D:   shiftDay(todayStr, -89),
		RangeAll:   "0000-00-00",
	}

	activeSessions := make(map[string]struct{})
	allDaysMap := map[string]*DayStats{}
	daySessions := map[string]map[string]struct{}{}
	rangeSessions := map[RangeKey]map[string]struct{}{
		RangeToday: {},
		Range7D:    {},
		Range30D:   {},
		Range90D:   {},
		RangeAll:   {},
	}
	var weekdayHour [5][7][24]HeatCell

	for _, ev := range events {
		activeSessions[ev.ConvKey] = struct{}{}
		dt := time.Unix(ev.Timestamp, 0).In(time.Local)
		dayStr := dt.Format("2006-01-02")
		wday := (int(dt.Weekday()) + 6) % 7 // Mon=0..Sun=6
		hour := dt.Hour()
		tokSum := ev.Total()

		ds := allDaysMap[dayStr]
		if ds == nil {
			ds = &DayStats{
				Day:    dayStr,
				Models: map[string]ModelUsage{},
			}
			allDaysMap[dayStr] = ds
			daySessions[dayStr] = map[string]struct{}{}
		}
		daySessions[dayStr][ev.ConvKey] = struct{}{}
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

		for i, rk := range AllRangeKeys {
			if dayStr >= cutoffs[rk] {
				rangeSessions[rk][ev.ConvKey] = struct{}{}
				weekdayHour[i][wday][hour].Tokens += tokSum
				weekdayHour[i][wday][hour].Responses++
			}
		}
	}

	sortedDays := make([]string, 0, len(allDaysMap))
	finalDays := make(map[string]DayStats, len(allDaysMap))
	for dayStr, ds := range allDaysMap {
		ds.Sessions = len(daySessions[dayStr])
		finalDays[dayStr] = *ds
		sortedDays = append(sortedDays, dayStr)
	}
	sort.Strings(sortedDays)

	firstDate := todayStr
	lastDate := todayStr
	if len(sortedDays) > 0 {
		firstDate = sortedDays[0]
		lastDate = sortedDays[len(sortedDays)-1]
	}

	ranges := make(map[RangeKey]RangeSummary, len(AllRangeKeys))
	for i, rk := range AllRangeKeys {
		from := cutoffs[rk]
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
			Sessions:    len(rangeSessions[rk]),
			WeekdayHour: weekdayHour[i],
		}

		modelAgg := map[string]ModelUsage{}
		activeSet := map[string]struct{}{}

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
		ActiveSessions: len(activeSessions),
		AllDays:        finalDays,
		Ranges:         ranges,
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

func emptyDiskCache() diskCache {
	return diskCache{
		Version:         cacheVersion,
		AgyEntries:      map[string]cachedDBEntry{},
		CodexEntries:    map[string]cachedDBEntry{},
		OMPEntries:      map[string]cachedDBEntry{},
		PiEntries:       map[string]cachedDBEntry{},
		ClaudeEntries:   map[string]cachedDBEntry{},
		OpenCodeEntries: map[string]cachedDBEntry{},
		CursorEntries:   map[string]cachedDBEntry{},
		CopilotEntries:  map[string]cachedDBEntry{},
		ZedEntries:      map[string]cachedDBEntry{},
		GeminiEntries:   map[string]cachedDBEntry{},
		ClineEntries:    map[string]cachedDBEntry{},
		RooEntries:      map[string]cachedDBEntry{},
		QwenEntries:     map[string]cachedDBEntry{},
		DroidEntries:    map[string]cachedDBEntry{},
		AmpEntries:      map[string]cachedDBEntry{},
	}
}

func normalizeDiskCache(dc *diskCache) {
	dc.Version = cacheVersion
	if dc.AgyEntries == nil {
		dc.AgyEntries = map[string]cachedDBEntry{}
	}
	if dc.CodexEntries == nil {
		dc.CodexEntries = map[string]cachedDBEntry{}
	}
	if dc.OMPEntries == nil {
		dc.OMPEntries = map[string]cachedDBEntry{}
	}
	if dc.PiEntries == nil {
		dc.PiEntries = map[string]cachedDBEntry{}
	}
	if dc.ClaudeEntries == nil {
		dc.ClaudeEntries = map[string]cachedDBEntry{}
	}
	if dc.OpenCodeEntries == nil {
		dc.OpenCodeEntries = map[string]cachedDBEntry{}
	}
	if dc.CursorEntries == nil {
		dc.CursorEntries = map[string]cachedDBEntry{}
	}
	if dc.CopilotEntries == nil {
		dc.CopilotEntries = map[string]cachedDBEntry{}
	}
	if dc.ZedEntries == nil {
		dc.ZedEntries = map[string]cachedDBEntry{}
	}
	if dc.GeminiEntries == nil {
		dc.GeminiEntries = map[string]cachedDBEntry{}
	}
	if dc.ClineEntries == nil {
		dc.ClineEntries = map[string]cachedDBEntry{}
	}
	if dc.RooEntries == nil {
		dc.RooEntries = map[string]cachedDBEntry{}
	}
	if dc.QwenEntries == nil {
		dc.QwenEntries = map[string]cachedDBEntry{}
	}
	if dc.DroidEntries == nil {
		dc.DroidEntries = map[string]cachedDBEntry{}
	}
	if dc.AmpEntries == nil {
		dc.AmpEntries = map[string]cachedDBEntry{}
	}
}

func cloneEntryMap(m map[string]cachedDBEntry) map[string]cachedDBEntry {
	out := make(map[string]cachedDBEntry, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func loadCache(cachePath string) diskCache {
	memCacheMu.Lock()
	defer memCacheMu.Unlock()
	if memLoaded {
		return cloneDiskCache(memCache)
	}
	memLoaded = true
	f, err := os.Open(cachePath)
	if err != nil {
		return cloneDiskCache(memCache)
	}
	defer f.Close()

	var dc diskCache
	if err := gob.NewDecoder(f).Decode(&dc); err == nil && dc.Version == cacheVersion {
		normalizeDiskCache(&dc)
		memCache = dc
	}
	return cloneDiskCache(memCache)
}

func cloneDiskCache(dc diskCache) diskCache {
	return diskCache{
		Version:         cacheVersion,
		AgyEntries:      cloneEntryMap(dc.AgyEntries),
		CodexEntries:    cloneEntryMap(dc.CodexEntries),
		OMPEntries:      cloneEntryMap(dc.OMPEntries),
		PiEntries:       cloneEntryMap(dc.PiEntries),
		ClaudeEntries:   cloneEntryMap(dc.ClaudeEntries),
		OpenCodeEntries: cloneEntryMap(dc.OpenCodeEntries),
		CursorEntries:   cloneEntryMap(dc.CursorEntries),
		CopilotEntries:  cloneEntryMap(dc.CopilotEntries),
		ZedEntries:      cloneEntryMap(dc.ZedEntries),
		GeminiEntries:   cloneEntryMap(dc.GeminiEntries),
		ClineEntries:    cloneEntryMap(dc.ClineEntries),
		RooEntries:      cloneEntryMap(dc.RooEntries),
		QwenEntries:     cloneEntryMap(dc.QwenEntries),
		DroidEntries:    cloneEntryMap(dc.DroidEntries),
		AmpEntries:      cloneEntryMap(dc.AmpEntries),
	}
}

func saveCache(cachePath string, dc diskCache) {
	normalizeDiskCache(&dc)
	memCacheMu.Lock()
	memCache = cloneDiskCache(dc)
	memLoaded = true
	memCacheMu.Unlock()

	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		return
	}
	tmp := fmt.Sprintf("%s.tmp.%d", cachePath, time.Now().UnixNano())
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return
	}
	err = gob.NewEncoder(f).Encode(dc)
	_ = f.Close()
	if err != nil {
		_ = os.Remove(tmp)
		return
	}
	_ = os.Rename(tmp, cachePath)
}
