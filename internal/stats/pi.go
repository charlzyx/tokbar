package stats

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultPiDirs returns existing ~/.pi/agent/sessions directories.
func DefaultPiDirs() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	d := filepath.Join(home, ".pi", "agent", "sessions")
	if info, err := os.Stat(d); err == nil && info.IsDir() {
		return []string{d}
	}
	return nil
}

// DefaultOMPDirs returns existing ~/.omp/agent/sessions directories.
func DefaultOMPDirs() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	d := filepath.Join(home, ".omp", "agent", "sessions")
	if info, err := os.Stat(d); err == nil && info.IsDir() {
		return []string{d}
	}
	return nil
}

type piSessionFile struct {
	Path  string
	Stamp dbStamp
}

type piScanResult struct {
	Events       []CachedEvent
	Meta         []SessionMeta
	DecodeErrors int
	FileCount    int
}

func scanPiFamily(dirs []string, src SourceKey, cached map[string]cachedDBEntry) (piScanResult, bool, map[string]cachedDBEntry) {
	var res piScanResult
	files := discoverPiSessions(dirs)
	res.FileCount = len(files)
	if len(files) == 0 {
		return res, len(cached) > 0, map[string]cachedDBEntry{}
	}

	newCache := make(map[string]cachedDBEntry, len(files))
	var jobs []piSessionFile
	for _, sf := range files {
		if entry, ok := cached[sf.Path]; ok && entry.Stamp == sf.Stamp {
			newCache[sf.Path] = entry
			res.DecodeErrors += entry.DecodeErrors
			res.Events = append(res.Events, entry.Events...)
			res.Meta = append(res.Meta, entry.Meta...)
			continue
		}
		jobs = append(jobs, sf)
	}

	dirty := len(jobs) > 0 || len(newCache) != len(cached)
	if len(jobs) > 0 {
		type piRes struct {
			sf    piSessionFile
			entry cachedDBEntry
		}
		workers := min(runtime.NumCPU(), 8)
		if workers < 1 {
			workers = 1
		}
		jobCh := make(chan piSessionFile, len(jobs))
		resCh := make(chan piRes, len(jobs))
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for sf := range jobCh {
					evts, meta, err := parsePiSession(sf.Path, src)
					errs := 0
					if err != nil {
						errs = 1
					}
					var metas []SessionMeta
					if meta.ConvKey != "" {
						metas = []SessionMeta{meta}
					}
					resCh <- piRes{
						sf: sf,
						entry: cachedDBEntry{
							Stamp:        sf.Stamp,
							DecodeErrors: errs,
							Events:       evts,
							Meta:         metas,
						},
					}
				}
			}()
		}
		for _, sf := range jobs {
			jobCh <- sf
		}
		close(jobCh)
		wg.Wait()
		close(resCh)

		for pr := range resCh {
			newCache[pr.sf.Path] = pr.entry
			res.DecodeErrors += pr.entry.DecodeErrors
			res.Events = append(res.Events, pr.entry.Events...)
			res.Meta = append(res.Meta, pr.entry.Meta...)
		}
	}

	return res, dirty, newCache
}

func discoverPiSessions(dirs []string) []piSessionFile {
	var out []piSessionFile
	seen := map[string]struct{}{}
	for _, root := range dirs {
		if root == "" {
			continue
		}
		if _, err := os.Stat(root); err != nil {
			continue
		}
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".jsonl") {
				return nil
			}
			if _, ok := seen[path]; ok {
				return nil
			}
			seen[path] = struct{}{}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			out = append(out, piSessionFile{
				Path: path,
				Stamp: dbStamp{
					DBMtimeNano: info.ModTime().UnixNano(),
					DBSize:      info.Size(),
				},
			})
			return nil
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

type piUsageJSON struct {
	Input       int64 `json:"input"`
	Output      int64 `json:"output"`
	CacheRead   int64 `json:"cacheRead"`
	CacheWrite  int64 `json:"cacheWrite"`
	Reasoning   int64 `json:"reasoning"`
	TotalTokens int64 `json:"totalTokens"`
}

type piRow struct {
	ID                      string          `json:"id"`
	Type                    string          `json:"type"`
	Timestamp               json.RawMessage `json:"timestamp"`
	CWD                     string          `json:"cwd"`
	Title                   string          `json:"title"`
	Name                    string          `json:"name"`
	ParentSession           string          `json:"parentSession"`
	InheritedThroughEntryID string          `json:"inheritedThroughEntryId"`
	Model                   string          `json:"model"`
	Usage                   *piUsageJSON    `json:"usage"`
	Message                 *struct {
		Role       string          `json:"role"`
		Model      string          `json:"model"`
		Content    json.RawMessage `json:"content"`
		Timestamp  json.RawMessage `json:"timestamp"`
		ResponseID string          `json:"responseId"`
		RequestID  string          `json:"requestId"`
		Usage      *piUsageJSON    `json:"usage"`
	} `json:"message"`
}

func parseFlexibleTimestamp(raw json.RawMessage) (int64, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return 0, false
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
				return t.Unix(), true
			}
		}
		return 0, false
	}
	if v, err := strconv.ParseInt(string(raw), 10, 64); err == nil && v > 0 {
		if v > 1_000_000_000_000 {
			return v / 1000, true
		}
		return v, true
	}
	return 0, false
}

func parsePiSession(path string, src SourceKey) ([]CachedEvent, SessionMeta, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, SessionMeta{}, err
	}
	defer f.Close()

	var fallbackTS int64
	if info, err := f.Stat(); err == nil {
		fallbackTS = info.ModTime().Unix()
	}

	br := bufio.NewReaderSize(f, 256*1024)
	isSubagent := strings.Contains(filepath.ToSlash(path), "/run-")

	var (
		sessionID     string
		cwd           string
		title         string
		firstUser     string
		headerTS      int64
		hasHeaderTS   bool
		parentSession string
		inheritedID   string
		inheritedHit  bool
		skipping      bool
		lineIdx       int
		events        []CachedEvent
	)

	var inheritedBytes []byte
	usageTag := []byte(`"usage"`)
	titleTag := []byte(`"title"`)
	infoTag := []byte(`"session_info"`)
	userTag := []byte(`"user"`)

	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			lineIdx++
			if lineIdx <= 2 && sessionID == "" {
				var hdr piRow
				if json.Unmarshal(line, &hdr) == nil && hdr.Type == "session" {
					sessionID = strings.TrimSpace(hdr.ID)
					parentSession = strings.TrimSpace(hdr.ParentSession)
					inheritedID = strings.TrimSpace(hdr.InheritedThroughEntryID)
					headerTS, hasHeaderTS = parseFlexibleTimestamp(hdr.Timestamp)
					if cwd == "" {
						cwd = strings.TrimSpace(hdr.CWD)
					}
					if title == "" {
						title = strings.TrimSpace(hdr.Title)
					}
					if inheritedID != "" {
						skipping = true
						inheritedBytes = []byte(inheritedID)
					}
					if err != nil {
						break
					}
					continue
				}
			}

			if skipping {
				if bytes.Contains(line, inheritedBytes) {
					var row piRow
					if json.Unmarshal(line, &row) == nil && strings.TrimSpace(row.ID) == inheritedID {
						skipping = false
						inheritedHit = true
					}
				}
			} else if bytes.Contains(line, usageTag) {
				var row piRow
				if json.Unmarshal(line, &row) == nil {
					var ts int64
					var hasTS bool
					if rowTS, ok := parseFlexibleTimestamp(row.Timestamp); ok {
						ts = rowTS
						hasTS = true
					} else if row.Message != nil {
						if msgTS, ok := parseFlexibleTimestamp(row.Message.Timestamp); ok {
							ts = msgTS
							hasTS = true
						}
					}

					if inheritedID == "" && parentSession != "" && !isSubagent {
						if !hasHeaderTS || !hasTS || ts <= headerTS {
							goto nextLine
						}
					}
					if !hasTS {
						ts = fallbackTS
					}

					if row.Type == "model_usage" && row.Usage != nil {
						if ev, ok := buildPiEvent(src, sessionID, path, row.ID, row.Model, "", ts, row.Usage, true); ok {
							events = append(events, ev)
						}
					} else if row.Type == "message" && row.Message != nil && row.Message.Role == "assistant" && row.Message.Usage != nil {
						reqID := strings.TrimSpace(row.Message.ResponseID)
						if reqID == "" {
							reqID = strings.TrimSpace(row.Message.RequestID)
						}
						if ev, ok := buildPiEvent(src, sessionID, path, row.ID, row.Message.Model, reqID, ts, row.Message.Usage, false); ok {
							events = append(events, ev)
						}
					}
				}
			} else {
				needTitle := title == "" && (bytes.Contains(line, titleTag) || bytes.Contains(line, infoTag))
				needUser := firstUser == "" && bytes.Contains(line, userTag)
				if needTitle || needUser {
					var row piRow
					if json.Unmarshal(line, &row) == nil {
						if row.Type == "title" && strings.TrimSpace(row.Title) != "" {
							title = strings.TrimSpace(row.Title)
						} else if row.Type == "session_info" {
							if strings.TrimSpace(row.Name) != "" {
								title = strings.TrimSpace(row.Name)
							} else if strings.TrimSpace(row.Title) != "" {
								title = strings.TrimSpace(row.Title)
							}
						} else if firstUser == "" && row.Type == "message" && row.Message != nil && row.Message.Role == "user" {
							if txt := collapseWhitespace(extractContentText(row.Message.Content)); txt != "" {
								firstUser = truncateRunes(txt, 220)
							}
						}
					}
				}
			}
		}
	nextLine:
		if err != nil {
			if err == io.EOF {
				break
			}
			return events, SessionMeta{}, err
		}
	}

	if inheritedID != "" && !inheritedHit {
		return nil, SessionMeta{}, nil
	}
	ck := sessionID
	if ck == "" {
		ck = path
	}
	meta := SessionMeta{
		ConvKey:    string(src) + ":" + ck,
		SessionID:  ck,
		Title:      title,
		Preview:    firstUser,
		CWD:        cwd,
		SourcePath: path,
	}
	return events, meta, nil
}

func buildPiEvent(
	src SourceKey,
	sessionID, path, entryID, model, reqID string,
	ts int64,
	u *piUsageJSON,
	isModelUsage bool,
) (CachedEvent, bool) {
	inp := max(0, u.Input)
	out := max(0, u.Output)
	cr := max(0, u.CacheRead)
	cw := max(0, u.CacheWrite)
	think := max(0, u.Reasoning)
	var totalOnly int64
	if inp+out+cr+cw == 0 && u.TotalTokens > 0 {
		totalOnly = u.TotalTokens
	}
	if inp+out+cr+cw+totalOnly == 0 {
		return CachedEvent{}, false
	}

	if src == "" {
		src = SourcePi
	}
	m := strings.TrimSpace(model)
	if m == "" {
		m = string(src)
	}
	ck := sessionID
	if ck == "" {
		ck = path
	}
	finalReqID := reqID
	if isModelUsage && sessionID != "" && strings.TrimSpace(entryID) != "" {
		finalReqID = string(src) + ":model_usage:" + sessionID + ":" + strings.TrimSpace(entryID)
	}

	return CachedEvent{
		Source:     src,
		ConvKey:    string(src) + ":" + ck,
		Timestamp:  ts,
		Model:      m,
		ReqID:      finalReqID,
		Input:      inp,
		Output:     out,
		Thinking:   think,
		CacheRead:  cr,
		CacheWrite: cw,
		TotalOnly:  totalOnly,
	}, true
}
