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
	memCacheMu       sync.Mutex
	memCache         = emptyDiskCache()
	memCachePath     string
	memLoaded        bool
	cacheWriteMu     sync.Mutex
	cacheWriteInProg bool
	cacheWriteHasNew bool
	cacheWritePath   string
	cacheWriteData   diskCache
	cacheWriteDoneCh chan struct{}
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

	var cache diskCache
	if opts.CachePath == "" {
		cache = emptyDiskCache()
	} else {
		cache = loadCacheReadOnly(opts.CachePath)
	}

	var (
		dbPaths    []string
		agyResults []cachedDBEntry
		agyDirty   bool
		newAgyMap  = cache.AgyEntries

		codexRes    codexScanResult
		codexDirty  bool
		newCodexMap = cache.CodexEntries

		ompRes    piScanResult
		ompDirty  bool
		newOMPMap = cache.OMPEntries

		piRes    piScanResult
		piDirty  bool
		newPiMap = cache.PiEntries

		claudeRes    claudeScanResult
		claudeDirty  bool
		newClaudeMap = cache.ClaudeEntries

		ocEvents []CachedEvent
		ocMeta   []SessionMeta
		ocErrs   int
		ocDirty  bool
		newOCMap = cache.OpenCodeEntries

		cursorEvents []CachedEvent
		cursorMeta   []SessionMeta
		cursorErrs   int
		cursorDirty  bool
		newCursorMap = cache.CursorEntries

		copilotEvents []CachedEvent
		copilotMeta   []SessionMeta
		copilotErrs   int
		copilotDirty  bool
		newCopilotMap = cache.CopilotEntries

		zedEvents []CachedEvent
		zedMeta   []SessionMeta
		zedErrs   int
		zedDirty  bool
		newZedMap = cache.ZedEntries

		geminiEvents []CachedEvent
		geminiMeta   []SessionMeta
		geminiErrs   int
		geminiDirty  bool
		newGeminiMap = cache.GeminiEntries

		clineEvents []CachedEvent
		clineMeta   []SessionMeta
		clineErrs   int
		clineDirty  bool
		newClineMap = cache.ClineEntries

		rooEvents []CachedEvent
		rooMeta   []SessionMeta
		rooErrs   int
		rooDirty  bool
		newRooMap = cache.RooEntries

		qwenEvents []CachedEvent
		qwenMeta   []SessionMeta
		qwenErrs   int
		qwenDirty  bool
		newQwenMap = cache.QwenEntries

		droidEvents []CachedEvent
		droidMeta   []SessionMeta
		droidErrs   int
		droidDirty  bool
		newDroidMap = cache.DroidEntries

		ampEvents []CachedEvent
		ampMeta   []SessionMeta
		ampErrs   int
		ampDirty  bool
		newAmpMap = cache.AmpEntries

		metaMap map[string]SessionMeta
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
		dbPaths = collectDBPaths(opts.AgyDirs)
		type scanJob struct {
			idx   int
			path  string
			stamp dbStamp
		}
		type scanResult struct {
			idx   int
			entry cachedDBEntry
		}
		agyResults = make([]cachedDBEntry, len(dbPaths))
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
		agyDirty = len(jobs) > 0 || len(cache.AgyEntries) != len(dbPaths)
		if len(jobs) > 0 {
			workers := min(runtime.NumCPU(), 8)
			if workers < 1 {
				workers = 1
			}
			jobCh := make(chan scanJob, len(jobs))
			resCh := make(chan scanResult, len(jobs))
			var agyWG sync.WaitGroup
			for range workers {
				agyWG.Add(1)
				go func() {
					defer agyWG.Done()
					for j := range jobCh {
						evts, errs := parseSQLiteDB(j.path)
						resCh <- scanResult{
							idx: j.idx,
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
			agyWG.Wait()
			close(resCh)
			for r := range resCh {
				agyResults[r.idx] = r.entry
			}
		}
		if agyDirty {
			newAgyMap = make(map[string]cachedDBEntry, len(dbPaths))
			for i, p := range dbPaths {
				if agyResults[i].Stamp.DBSize > 0 || len(agyResults[i].Events) > 0 {
					newAgyMap[p] = agyResults[i]
				}
			}
		}
	})

	run(func() { metaMap = readAgySummaries(opts.AgyDirs) })

	if opts.CodexDir != "" {
		run(func() { codexRes, codexDirty, newCodexMap = scanCodex(opts.CodexDir, cache.CodexEntries) })
	}
	if len(opts.OMPDirs) > 0 {
		run(func() { ompRes, ompDirty, newOMPMap = scanPiFamily(opts.OMPDirs, SourceOMP, cache.OMPEntries) })
	}
	if len(opts.PiDirs) > 0 {
		run(func() { piRes, piDirty, newPiMap = scanPiFamily(opts.PiDirs, SourcePi, cache.PiEntries) })
	}
	if len(opts.ClaudeDirs) > 0 {
		run(func() { claudeRes, claudeDirty, newClaudeMap = scanClaude(opts.ClaudeDirs, cache.ClaudeEntries) })
	}
	if opts.OpenCodeDB != "" {
		run(func() { ocEvents, ocMeta, ocErrs, ocDirty, newOCMap = scanOpenCode(opts.OpenCodeDB, cache.OpenCodeEntries) })
	}
	if opts.CursorStateDB != "" || len(opts.CursorChatDirs) > 0 {
		run(func() {
			cursorEvents, cursorMeta, cursorErrs, cursorDirty, newCursorMap = scanCursor(opts.CursorStateDB, opts.CursorChatDirs, cache.CursorEntries)
		})
	}
	if len(opts.CopilotDirs) > 0 {
		run(func() { copilotEvents, copilotMeta, copilotErrs, copilotDirty, newCopilotMap = scanCopilot(opts.CopilotDirs, cache.CopilotEntries) })
	}
	if opts.ZedDB != "" {
		run(func() { zedEvents, zedMeta, zedErrs, zedDirty, newZedMap = scanZed(opts.ZedDB, cache.ZedEntries) })
	}
	if len(opts.GeminiDirs) > 0 {
		run(func() { geminiEvents, geminiMeta, geminiErrs, geminiDirty, newGeminiMap = scanGemini(opts.GeminiDirs, cache.GeminiEntries) })
	}
	if len(opts.ClineDirs) > 0 {
		run(func() { clineEvents, clineMeta, clineErrs, clineDirty, newClineMap = scanClineFamily(SourceCline, opts.ClineDirs, cache.ClineEntries) })
	}
	if len(opts.RooDirs) > 0 {
		run(func() { rooEvents, rooMeta, rooErrs, rooDirty, newRooMap = scanClineFamily(SourceRoo, opts.RooDirs, cache.RooEntries) })
	}
	if len(opts.QwenDirs) > 0 {
		run(func() { qwenEvents, qwenMeta, qwenErrs, qwenDirty, newQwenMap = scanQwen(opts.QwenDirs, cache.QwenEntries) })
	}
	if len(opts.DroidDirs) > 0 {
		run(func() { droidEvents, droidMeta, droidErrs, droidDirty, newDroidMap = scanDroid(opts.DroidDirs, cache.DroidEntries) })
	}
	if len(opts.AmpDirs) > 0 {
		run(func() { ampEvents, ampMeta, ampErrs, ampDirty, newAmpMap = scanAmp(opts.AmpDirs, cache.AmpEntries) })
	}

	wg.Wait()

	anyDirty := agyDirty || codexDirty || ompDirty || piDirty || claudeDirty || ocDirty ||
		cursorDirty || copilotDirty || zedDirty || geminiDirty || clineDirty || rooDirty || qwenDirty || droidDirty || ampDirty
	if opts.CachePath != "" && anyDirty {
		updated := diskCache{
			Version:         cacheVersion,
			AgyEntries:      newAgyMap,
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
		}
		if opts.AsyncCacheSave {
			saveCacheAsync(opts.CachePath, updated)
		} else {
			saveCache(opts.CachePath, updated)
		}
	}

	agyEventCount := 0
	decodeErrors := codexRes.DecodeErrors + ompRes.DecodeErrors + piRes.DecodeErrors + claudeRes.DecodeErrors +
		ocErrs + cursorErrs + copilotErrs + zedErrs + geminiErrs + clineErrs + rooErrs + qwenErrs + droidErrs + ampErrs
	for _, r := range agyResults {
		decodeErrors += r.DecodeErrors
		agyEventCount += len(r.Events)
	}

	totalEventCount := agyEventCount + len(codexRes.Events) + len(ompRes.Events) + len(piRes.Events) +
		len(claudeRes.Events) + len(ocEvents) + len(cursorEvents) + len(copilotEvents) + len(zedEvents) +
		len(geminiEvents) + len(clineEvents) + len(rooEvents) + len(qwenEvents) + len(droidEvents) + len(ampEvents)
	allEvents := make([]CachedEvent, 0, totalEventCount)
	for _, r := range agyResults {
		allEvents = append(allEvents, r.Events...)
	}
	allEvents = append(allEvents, codexRes.Events...)
	allEvents = append(allEvents, ompRes.Events...)
	allEvents = append(allEvents, piRes.Events...)
	allEvents = append(allEvents, claudeRes.Events...)
	allEvents = append(allEvents, ocEvents...)
	allEvents = append(allEvents, cursorEvents...)
	allEvents = append(allEvents, copilotEvents...)
	allEvents = append(allEvents, zedEvents...)
	allEvents = append(allEvents, geminiEvents...)
	allEvents = append(allEvents, clineEvents...)
	allEvents = append(allEvents, rooEvents...)
	allEvents = append(allEvents, qwenEvents...)
	allEvents = append(allEvents, droidEvents...)
	allEvents = append(allEvents, ampEvents...)

	if metaMap == nil {
		metaMap = make(map[string]SessionMeta)
	}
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

	validEvents := make([]CachedEvent, 0, len(events))
	sourceAggs := make(map[SourceKey]*sourceAgg, len(AllSourceKeys))
	dayCache := newLocalDayCache()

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
		validEvents = append(validEvents, ev)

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
		Sessions:           buildSessionsFromEvents(validEvents, metaMap),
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

func loadCacheReadOnly(cachePath string) diskCache {
	memCacheMu.Lock()
	defer memCacheMu.Unlock()
	if memLoaded && memCachePath == cachePath {
		return memCache
	}
	memLoaded = true
	memCachePath = cachePath
	memCache = emptyDiskCache()
	go cleanupLegacyGobCaches(cachePath)

	f, err := os.Open(cachePath)
	if err != nil {
		return memCache
	}
	defer f.Close()

	var dc diskCache
	if err := gob.NewDecoder(f).Decode(&dc); err == nil && dc.Version == cacheVersion {
		normalizeDiskCache(&dc)
		memCache = dc
	}
	return memCache
}

func loadCache(cachePath string) diskCache {
	return cloneDiskCache(loadCacheReadOnly(cachePath))
}

func cleanupLegacyGobCaches(cachePath string) {
	if cachePath == "" {
		return
	}
	base := filepath.Base(cachePath)
	if !strings.HasPrefix(base, "db_cache_v") || !strings.HasSuffix(base, ".gob") {
		return
	}
	dir := filepath.Dir(cachePath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if name == base {
			continue
		}
		if strings.HasPrefix(name, "db_cache_v") && strings.HasSuffix(name, ".gob") {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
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

func writeDiskCacheFile(cachePath string, dc diskCache) {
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

func saveCache(cachePath string, dc diskCache) {
	normalizeDiskCache(&dc)
	memCacheMu.Lock()
	memCache = cloneDiskCache(dc)
	memCachePath = cachePath
	memLoaded = true
	memCacheMu.Unlock()

	writeDiskCacheFile(cachePath, dc)
}

func saveCacheAsync(cachePath string, dc diskCache) {
	normalizeDiskCache(&dc)
	memCacheMu.Lock()
	memCache = dc
	memCachePath = cachePath
	memLoaded = true
	memCacheMu.Unlock()

	cacheWriteMu.Lock()
	cacheWritePath = cachePath
	cacheWriteData = dc
	cacheWriteHasNew = true
	if cacheWriteInProg {
		cacheWriteMu.Unlock()
		return
	}
	cacheWriteInProg = true
	doneCh := make(chan struct{})
	cacheWriteDoneCh = doneCh
	cacheWriteMu.Unlock()

	go func() {
		defer close(doneCh)
		for {
			cacheWriteMu.Lock()
			if !cacheWriteHasNew {
				cacheWriteInProg = false
				cacheWriteMu.Unlock()
				return
			}
			p := cacheWritePath
			data := cacheWriteData
			cacheWriteHasNew = false
			cacheWriteMu.Unlock()

			writeDiskCacheFile(p, data)
		}
	}()
}

// FlushCache waits for any in-flight asynchronous cache persistence to finish.
func FlushCache() {
	cacheWriteMu.Lock()
	ch := cacheWriteDoneCh
	inProg := cacheWriteInProg
	cacheWriteMu.Unlock()
	if inProg && ch != nil {
		<-ch
	}
}
