package stats

import (
	"bufio"
	"database/sql"
	"encoding/binary"
	"encoding/gob"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"unique"

	"github.com/klauspost/compress/zstd"
)

const (
	scanCacheFileName      = "scan_cache_v8.sqlite"
	scanCacheSchemaVersion = "8"
	legacyGobCacheVersion  = 7
	rollupBlobVersion      = 1
	maxPreviewFileBytes    = 4 * 1024 * 1024
)

func internStr(s string) string {
	if s == "" {
		return ""
	}
	return unique.Make(s).Value()
}

func fnv64a(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

func floorBucket15Min(ts int64) int64 {
	const unit = int64(900)
	if ts >= 0 {
		return (ts / unit) * unit
	}
	return -(((-ts + unit - 1) / unit) * unit)
}

// Shared buffer & decoder pools to reduce per-file scan/preview allocations.
var (
	bufioReader256Pool = sync.Pool{
		New: func() any { return bufio.NewReaderSize(nil, 256*1024) },
	}
	bufioReader128Pool = sync.Pool{
		New: func() any { return bufio.NewReaderSize(nil, 128*1024) },
	}
	zstdDecoderPool = sync.Pool{}
	parseSemOnce    sync.Once
	parseSem        chan struct{}
)

func getParseSem() chan struct{} {
	parseSemOnce.Do(func() {
		n := min(runtime.NumCPU(), 8)
		if n < 1 {
			n = 1
		}
		parseSem = make(chan struct{}, n)
	})
	return parseSem
}

func acquireParseSlot() {
	getParseSem() <- struct{}{}
}

func releaseParseSlot() {
	<-getParseSem()
}

func getBufioReader256(r io.Reader) *bufio.Reader {
	br := bufioReader256Pool.Get().(*bufio.Reader)
	br.Reset(r)
	return br
}

func putBufioReader256(br *bufio.Reader) {
	if br == nil {
		return
	}
	br.Reset(nil)
	bufioReader256Pool.Put(br)
}

func getBufioReader128(r io.Reader) *bufio.Reader {
	br := bufioReader128Pool.Get().(*bufio.Reader)
	br.Reset(r)
	return br
}

func putBufioReader128(br *bufio.Reader) {
	if br == nil {
		return
	}
	br.Reset(nil)
	bufioReader128Pool.Put(br)
}

func getZstdDecoder(r io.Reader) (*zstd.Decoder, error) {
	if v := zstdDecoderPool.Get(); v != nil {
		dec := v.(*zstd.Decoder)
		if err := dec.Reset(r); err == nil {
			return dec, nil
		}
		dec.Close()
	}
	return zstd.NewReader(r, zstd.WithDecoderConcurrency(1))
}

func putZstdDecoder(dec *zstd.Decoder) {
	if dec == nil {
		return
	}
	_ = dec.Reset(nil)
	zstdDecoderPool.Put(dec)
}

var errPreviewFileTooLarge = errors.New("preview file exceeds size cap")

// readFileCapped reads a file up to maxBytes, returning errPreviewFileTooLarge if larger.
func readFileCapped(path string, maxBytes int64) ([]byte, error) {
	if path == "" {
		return nil, os.ErrNotExist
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	if info, err := f.Stat(); err == nil && info.Size() > maxBytes {
		return nil, errPreviewFileTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errPreviewFileTooLarge
	}
	return data, nil
}

func statPlainFile(path string) (dbStamp, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return dbStamp{}, false
	}
	return dbStamp{
		DBMtimeNano: info.ModTime().UnixNano(),
		DBSize:      info.Size(),
	}, true
}

// rollupBucket stores pre-aggregated token metrics per (15-min UTC bucket, ConvKey, Model).
type rollupBucket struct {
	BucketTS   int64
	ConvKey    string
	Model      string
	Responses  int32
	Input      int64
	Output     int64
	Thinking   int64
	CacheRead  int64
	CacheWrite int64
	TotalOnly  int64
	LongestMs  int64
}

func (b rollupBucket) Total() int64 {
	return b.Input + b.Output + b.CacheRead + b.CacheWrite + b.TotalOnly
}

type modelTokEntry struct {
	Model  string
	Tokens int64
}

// rollupSession stores compact per-session timestamp and model-dominance summary for one file.
type rollupSession struct {
	ConvKey     string
	FirstTS     int64
	LastTS      int64
	Responses   int32
	Input       int64
	Output      int64
	CacheRead   int64
	CacheWrite  int64
	TotalOnly   int64
	ModelTokens []modelTokEntry
}

// fileSummary is the compact, interned in-memory & persisted cache entry for one source file.
// For 99.5% of files (HasCrossDup == false), RawEvents is nil and only the tiny pre-aggregated
// Buckets + Sessions are retained. RawEvents is kept solely for files sharing a ReqID across files.
type fileSummary struct {
	Source        SourceKey
	Path          string
	Stamp         dbStamp
	DecodeErrors  int
	Unreported    int
	InternalDedup int
	HasEvents     bool
	HasCrossDup   bool
	Buckets       []rollupBucket
	Sessions      []rollupSession
	RawEvents     []CachedEvent
	Meta          []SessionMeta
}

type cacheUpsert struct {
	Source    SourceKey
	Path      string
	Summary   *fileSummary
	ReqHashes []int64
	RawEvents []CachedEvent
}

type cacheDelete struct {
	Source SourceKey
	Path   string
}

type cacheDelta struct {
	Upserts []cacheUpsert
	Deletes []cacheDelete
}

func internCachedEvent(ev CachedEvent) CachedEvent {
	ev.Source = SourceKey(internStr(string(ev.Source)))
	ev.ConvKey = internStr(ev.ConvKey)
	ev.Model = internStr(ev.Model)
	return ev
}

func internSessionMeta(m SessionMeta) SessionMeta {
	m.ConvKey = internStr(m.ConvKey)
	m.CWD = internStr(m.CWD)
	return m
}

func buildFileSummary(src SourceKey, path string, stamp dbStamp, decodeErrs int, events []CachedEvent, metas []SessionMeta) (*fileSummary, []int64) {
	src = SourceKey(internStr(string(src)))
	fs := &fileSummary{
		Source:       src,
		Path:         path,
		Stamp:        stamp,
		DecodeErrors: decodeErrs,
		HasEvents:    len(events) > 0,
	}
	if len(metas) > 0 {
		fs.Meta = make([]SessionMeta, len(metas))
		for i, m := range metas {
			fs.Meta[i] = internSessionMeta(m)
		}
	}
	if len(events) == 0 {
		return fs, nil
	}

	type bucketKey struct {
		bucketTS int64
		convKey  string
		model    string
	}
	type sessAcc struct {
		convKey    string
		firstTS    int64
		lastTS     int64
		responses  int32
		input      int64
		output     int64
		cacheRead  int64
		cacheWrite int64
		totalOnly  int64
		models     []modelTokEntry
	}

	var seenReq map[string]struct{}
	var reqHashSet map[int64]struct{}
	var reqHashes []int64

	bucketIdx := make(map[bucketKey]int, min(len(events), 32))
	buckets := make([]rollupBucket, 0, min(len(events), 16))

	sessIdx := make(map[string]int, 4)
	sessions := make([]sessAcc, 0, 4)

	for i := range events {
		ev := events[i]
		if ev.Source == "" {
			ev.Source = src
		}
		if ev.ReqID != "" {
			if seenReq == nil {
				seenReq = make(map[string]struct{}, len(events))
				reqHashSet = make(map[int64]struct{}, len(events))
				reqHashes = make([]int64, 0, len(events))
			}
			if _, dup := seenReq[ev.ReqID]; dup {
				fs.InternalDedup++
				continue
			}
			seenReq[ev.ReqID] = struct{}{}
			h := int64(fnv64a(ev.ReqID))
			if _, ok := reqHashSet[h]; !ok {
				reqHashSet[h] = struct{}{}
				reqHashes = append(reqHashes, h)
			}
		}
		if ev.Unreported || ev.Total() == 0 {
			fs.Unreported++
			continue
		}

		ck := internStr(ev.ConvKey)
		model := internStr(ev.Model)
		bk := bucketKey{
			bucketTS: floorBucket15Min(ev.Timestamp),
			convKey:  ck,
			model:    model,
		}
		if idx, ok := bucketIdx[bk]; ok {
			b := &buckets[idx]
			b.Responses++
			b.Input += ev.Input
			b.Output += ev.Output
			b.Thinking += ev.Thinking
			b.CacheRead += ev.CacheRead
			b.CacheWrite += ev.CacheWrite
			b.TotalOnly += ev.TotalOnly
			if ev.DurationMs > b.LongestMs {
				b.LongestMs = ev.DurationMs
			}
		} else {
			bucketIdx[bk] = len(buckets)
			buckets = append(buckets, rollupBucket{
				BucketTS:   bk.bucketTS,
				ConvKey:    ck,
				Model:      model,
				Responses:  1,
				Input:      ev.Input,
				Output:     ev.Output,
				Thinking:   ev.Thinking,
				CacheRead:  ev.CacheRead,
				CacheWrite: ev.CacheWrite,
				TotalOnly:  ev.TotalOnly,
				LongestMs:  ev.DurationMs,
			})
		}

		if ck != "" {
			tot := ev.Total()
			var sa *sessAcc
			if idx, ok := sessIdx[ck]; ok {
				sa = &sessions[idx]
			} else {
				sessIdx[ck] = len(sessions)
				sessions = append(sessions, sessAcc{
					convKey: ck,
					firstTS: ev.Timestamp,
					lastTS:  ev.Timestamp,
				})
				sa = &sessions[len(sessions)-1]
			}
			sa.responses++
			sa.input += ev.Input
			sa.output += ev.Output
			sa.cacheRead += ev.CacheRead
			sa.cacheWrite += ev.CacheWrite
			sa.totalOnly += ev.TotalOnly
			if ev.Timestamp > 0 && (sa.firstTS == 0 || ev.Timestamp < sa.firstTS) {
				sa.firstTS = ev.Timestamp
			}
			if ev.Timestamp > sa.lastTS {
				sa.lastTS = ev.Timestamp
			}
			if model != "" {
				found := false
				for mi := range sa.models {
					if sa.models[mi].Model == model {
						sa.models[mi].Tokens += tot
						found = true
						break
					}
				}
				if !found {
					sa.models = append(sa.models, modelTokEntry{Model: model, Tokens: tot})
				}
			}
		}
	}

	fs.Buckets = buckets
	if len(sessions) > 0 {
		fs.Sessions = make([]rollupSession, len(sessions))
		for i, sa := range sessions {
			fs.Sessions[i] = rollupSession{
				ConvKey:     sa.convKey,
				FirstTS:     sa.firstTS,
				LastTS:      sa.lastTS,
				Responses:   sa.responses,
				Input:       sa.input,
				Output:      sa.output,
				CacheRead:   sa.cacheRead,
				CacheWrite:  sa.cacheWrite,
				TotalOnly:   sa.totalOnly,
				ModelTokens: sa.models,
			}
		}
	}
	return fs, reqHashes
}

type sourceScanOutput struct {
	Summaries []*fileSummary
	Upserts   []cacheUpsert
	Deletes   []cacheDelete
	ExtraMeta []SessionMeta
	Fallback  []CachedEvent
	Dirty     bool
}

func collectDeletedPaths(src SourceKey, cached map[string]*fileSummary, seen map[string]struct{}) []cacheDelete {
	if len(cached) == 0 {
		return nil
	}
	var dels []cacheDelete
	for p := range cached {
		if _, ok := seen[p]; !ok {
			dels = append(dels, cacheDelete{Source: src, Path: p})
		}
	}
	return dels
}

func promoteSummaryToCrossDup(fs *fileSummary, rawEvents []CachedEvent) {
	if fs == nil {
		return
	}
	interned := make([]CachedEvent, len(rawEvents))
	for i, ev := range rawEvents {
		if ev.Source == "" {
			ev.Source = fs.Source
		}
		interned[i] = internCachedEvent(ev)
	}
	fs.HasCrossDup = true
	fs.RawEvents = interned
	fs.Buckets = nil
	fs.Sessions = nil
	fs.Unreported = 0
	fs.InternalDedup = 0
}

func clonePromotedSummary(fs *fileSummary, rawEvents []CachedEvent) *fileSummary {
	if fs == nil {
		return nil
	}
	cp := *fs
	promoteSummaryToCrossDup(&cp, rawEvents)
	return &cp
}

// ================================= Compact Binary Codec =================================

type binWriter struct {
	buf []byte
}

func (w *binWriter) uvarint(v uint64) {
	w.buf = binary.AppendUvarint(w.buf, v)
}

func (w *binWriter) varint(v int64) {
	w.buf = binary.AppendVarint(w.buf, v)
}

func (w *binWriter) str(s string) {
	w.uvarint(uint64(len(s)))
	w.buf = append(w.buf, s...)
}

type binReader struct {
	b   []byte
	pos int
}

func (r *binReader) uvarint() (uint64, error) {
	v, n := binary.Uvarint(r.b[r.pos:])
	if n <= 0 {
		return 0, io.ErrUnexpectedEOF
	}
	r.pos += n
	return v, nil
}

func (r *binReader) varint() (int64, error) {
	v, n := binary.Varint(r.b[r.pos:])
	if n <= 0 {
		return 0, io.ErrUnexpectedEOF
	}
	r.pos += n
	return v, nil
}

func (r *binReader) str() (string, error) {
	n, err := r.uvarint()
	if err != nil {
		return "", err
	}
	if n > uint64(len(r.b)-r.pos) {
		return "", io.ErrUnexpectedEOF
	}
	s := string(r.b[r.pos : r.pos+int(n)])
	r.pos += int(n)
	return s, nil
}

func encodeFileSummary(fs *fileSummary) []byte {
	// Build a local string table for repeated ConvKey / Model / Source / CWD strings.
	strIdx := make(map[string]uint64, 16)
	var strs []string
	addStr := func(s string) uint64 {
		if s == "" {
			return 0
		}
		if id, ok := strIdx[s]; ok {
			return id
		}
		id := uint64(len(strs) + 1)
		strs = append(strs, s)
		strIdx[s] = id
		return id
	}

	// Pre-populate string table so we can serialize it first.
	for i := range fs.Buckets {
		addStr(fs.Buckets[i].ConvKey)
		addStr(fs.Buckets[i].Model)
	}
	for i := range fs.Sessions {
		addStr(fs.Sessions[i].ConvKey)
		for j := range fs.Sessions[i].ModelTokens {
			addStr(fs.Sessions[i].ModelTokens[j].Model)
		}
	}
	for i := range fs.RawEvents {
		addStr(string(fs.RawEvents[i].Source))
		addStr(fs.RawEvents[i].ConvKey)
		addStr(fs.RawEvents[i].Model)
	}
	for i := range fs.Meta {
		addStr(fs.Meta[i].ConvKey)
		addStr(fs.Meta[i].CWD)
	}

	w := binWriter{buf: make([]byte, 0, 256)}
	w.buf = append(w.buf, rollupBlobVersion)

	// String table
	w.uvarint(uint64(len(strs)))
	for _, s := range strs {
		w.str(s)
	}

	// Buckets
	w.uvarint(uint64(len(fs.Buckets)))
	for i := range fs.Buckets {
		b := &fs.Buckets[i]
		w.varint(b.BucketTS)
		w.uvarint(addStr(b.ConvKey))
		w.uvarint(addStr(b.Model))
		w.varint(int64(b.Responses))
		w.varint(b.Input)
		w.varint(b.Output)
		w.varint(b.Thinking)
		w.varint(b.CacheRead)
		w.varint(b.CacheWrite)
		w.varint(b.TotalOnly)
		w.varint(b.LongestMs)
	}

	// Sessions
	w.uvarint(uint64(len(fs.Sessions)))
	for i := range fs.Sessions {
		s := &fs.Sessions[i]
		w.uvarint(addStr(s.ConvKey))
		w.varint(s.FirstTS)
		w.varint(s.LastTS)
		w.varint(int64(s.Responses))
		w.varint(s.Input)
		w.varint(s.Output)
		w.varint(s.CacheRead)
		w.varint(s.CacheWrite)
		w.varint(s.TotalOnly)
		w.uvarint(uint64(len(s.ModelTokens)))
		for _, mt := range s.ModelTokens {
			w.uvarint(addStr(mt.Model))
			w.varint(mt.Tokens)
		}
	}

	// RawEvents (only non-empty when HasCrossDup)
	w.uvarint(uint64(len(fs.RawEvents)))
	for i := range fs.RawEvents {
		ev := &fs.RawEvents[i]
		w.uvarint(addStr(string(ev.Source)))
		w.uvarint(addStr(ev.ConvKey))
		w.varint(ev.Timestamp)
		w.uvarint(addStr(ev.Model))
		w.str(ev.ReqID)
		w.varint(ev.Input)
		w.varint(ev.Output)
		w.varint(ev.Thinking)
		w.varint(ev.CacheRead)
		w.varint(ev.CacheWrite)
		w.varint(ev.TotalOnly)
		w.varint(ev.DurationMs)
		if ev.Unreported {
			w.uvarint(1)
		} else {
			w.uvarint(0)
		}
	}

	// SessionMeta
	w.uvarint(uint64(len(fs.Meta)))
	for i := range fs.Meta {
		m := &fs.Meta[i]
		w.uvarint(addStr(m.ConvKey))
		w.str(m.SessionID)
		w.str(m.Title)
		w.str(m.Preview)
		w.uvarint(addStr(m.CWD))
		w.str(m.SourcePath)
	}
	return w.buf
}

func decodeFileSummary(src SourceKey, path string, stamp dbStamp, decodeErrs, unreported, internalDedup int, hasEvents, hasCrossDup bool, blob []byte) (*fileSummary, error) {
	if len(blob) == 0 || blob[0] != rollupBlobVersion {
		return nil, errors.New("unsupported rollup blob version")
	}
	r := binReader{b: blob, pos: 1}

	nStr, err := r.uvarint()
	if err != nil {
		return nil, err
	}
	strs := make([]string, nStr+1)
	for i := uint64(1); i <= nStr; i++ {
		s, err := r.str()
		if err != nil {
			return nil, err
		}
		strs[i] = internStr(s)
	}
	getStr := func(id uint64) (string, error) {
		if id >= uint64(len(strs)) {
			return "", io.ErrUnexpectedEOF
		}
		return strs[id], nil
	}

	fs := &fileSummary{
		Source:        SourceKey(internStr(string(src))),
		Path:          path,
		Stamp:         stamp,
		DecodeErrors:  decodeErrs,
		Unreported:    unreported,
		InternalDedup: internalDedup,
		HasEvents:     hasEvents,
		HasCrossDup:   hasCrossDup,
	}

	// Buckets
	nB, err := r.uvarint()
	if err != nil {
		return nil, err
	}
	if nB > 0 {
		fs.Buckets = make([]rollupBucket, nB)
		for i := range fs.Buckets {
			b := &fs.Buckets[i]
			if b.BucketTS, err = r.varint(); err != nil {
				return nil, err
			}
			ckID, err := r.uvarint()
			if err != nil {
				return nil, err
			}
			if b.ConvKey, err = getStr(ckID); err != nil {
				return nil, err
			}
			mID, err := r.uvarint()
			if err != nil {
				return nil, err
			}
			if b.Model, err = getStr(mID); err != nil {
				return nil, err
			}
			resp, err := r.varint()
			if err != nil {
				return nil, err
			}
			b.Responses = int32(resp)
			if b.Input, err = r.varint(); err != nil {
				return nil, err
			}
			if b.Output, err = r.varint(); err != nil {
				return nil, err
			}
			if b.Thinking, err = r.varint(); err != nil {
				return nil, err
			}
			if b.CacheRead, err = r.varint(); err != nil {
				return nil, err
			}
			if b.CacheWrite, err = r.varint(); err != nil {
				return nil, err
			}
			if b.TotalOnly, err = r.varint(); err != nil {
				return nil, err
			}
			if b.LongestMs, err = r.varint(); err != nil {
				return nil, err
			}
		}
	}

	// Sessions
	nS, err := r.uvarint()
	if err != nil {
		return nil, err
	}
	if nS > 0 {
		fs.Sessions = make([]rollupSession, nS)
		for i := range fs.Sessions {
			s := &fs.Sessions[i]
			ckID, err := r.uvarint()
			if err != nil {
				return nil, err
			}
			if s.ConvKey, err = getStr(ckID); err != nil {
				return nil, err
			}
			if s.FirstTS, err = r.varint(); err != nil {
				return nil, err
			}
			if s.LastTS, err = r.varint(); err != nil {
				return nil, err
			}
			resp, err := r.varint()
			if err != nil {
				return nil, err
			}
			s.Responses = int32(resp)
			if s.Input, err = r.varint(); err != nil {
				return nil, err
			}
			if s.Output, err = r.varint(); err != nil {
				return nil, err
			}
			if s.CacheRead, err = r.varint(); err != nil {
				return nil, err
			}
			if s.CacheWrite, err = r.varint(); err != nil {
				return nil, err
			}
			if s.TotalOnly, err = r.varint(); err != nil {
				return nil, err
			}
			nM, err := r.uvarint()
			if err != nil {
				return nil, err
			}
			if nM > 0 {
				s.ModelTokens = make([]modelTokEntry, nM)
				for j := range s.ModelTokens {
					mID, err := r.uvarint()
					if err != nil {
						return nil, err
					}
					if s.ModelTokens[j].Model, err = getStr(mID); err != nil {
						return nil, err
					}
					if s.ModelTokens[j].Tokens, err = r.varint(); err != nil {
						return nil, err
					}
				}
			}
		}
	}

	// RawEvents
	nE, err := r.uvarint()
	if err != nil {
		return nil, err
	}
	if nE > 0 {
		fs.RawEvents = make([]CachedEvent, nE)
		for i := range fs.RawEvents {
			ev := &fs.RawEvents[i]
			sID, err := r.uvarint()
			if err != nil {
				return nil, err
			}
			srcS, err := getStr(sID)
			if err != nil {
				return nil, err
			}
			ev.Source = SourceKey(srcS)
			ckID, err := r.uvarint()
			if err != nil {
				return nil, err
			}
			if ev.ConvKey, err = getStr(ckID); err != nil {
				return nil, err
			}
			if ev.Timestamp, err = r.varint(); err != nil {
				return nil, err
			}
			mID, err := r.uvarint()
			if err != nil {
				return nil, err
			}
			if ev.Model, err = getStr(mID); err != nil {
				return nil, err
			}
			if ev.ReqID, err = r.str(); err != nil {
				return nil, err
			}
			if ev.Input, err = r.varint(); err != nil {
				return nil, err
			}
			if ev.Output, err = r.varint(); err != nil {
				return nil, err
			}
			if ev.Thinking, err = r.varint(); err != nil {
				return nil, err
			}
			if ev.CacheRead, err = r.varint(); err != nil {
				return nil, err
			}
			if ev.CacheWrite, err = r.varint(); err != nil {
				return nil, err
			}
			if ev.TotalOnly, err = r.varint(); err != nil {
				return nil, err
			}
			if ev.DurationMs, err = r.varint(); err != nil {
				return nil, err
			}
			unrep, err := r.uvarint()
			if err != nil {
				return nil, err
			}
			ev.Unreported = unrep != 0
		}
	}

	// Meta
	nMeta, err := r.uvarint()
	if err != nil {
		return nil, err
	}
	if nMeta > 0 {
		fs.Meta = make([]SessionMeta, nMeta)
		for i := range fs.Meta {
			m := &fs.Meta[i]
			ckID, err := r.uvarint()
			if err != nil {
				return nil, err
			}
			if m.ConvKey, err = getStr(ckID); err != nil {
				return nil, err
			}
			if m.SessionID, err = r.str(); err != nil {
				return nil, err
			}
			if m.Title, err = r.str(); err != nil {
				return nil, err
			}
			if m.Preview, err = r.str(); err != nil {
				return nil, err
			}
			cwdID, err := r.uvarint()
			if err != nil {
				return nil, err
			}
			if m.CWD, err = getStr(cwdID); err != nil {
				return nil, err
			}
			if m.SourcePath, err = r.str(); err != nil {
				return nil, err
			}
		}
	}
	return fs, nil
}

// ================================= In-Memory + SQLite Cache Store =================================

type scanCacheState struct {
	entries map[SourceKey]map[string]*fileSummary
	gen     uint64
}

func newScanCacheState() *scanCacheState {
	m := make(map[SourceKey]map[string]*fileSummary, len(AllSourceKeys))
	for _, sk := range AllSourceKeys[1:] {
		m[sk] = make(map[string]*fileSummary)
	}
	return &scanCacheState{entries: m}
}

func (s *scanCacheState) sourceMap(sk SourceKey) map[string]*fileSummary {
	m, ok := s.entries[sk]
	if !ok {
		m = make(map[string]*fileSummary)
		s.entries[sk] = m
	}
	return m
}

func (s *scanCacheState) snapshotEntries() (map[SourceKey]map[string]*fileSummary, uint64) {
	cp := make(map[SourceKey]map[string]*fileSummary, len(s.entries))
	for sk, m := range s.entries {
		sub := make(map[string]*fileSummary, len(m))
		for k, v := range m {
			sub[k] = v
		}
		cp[sk] = sub
	}
	return cp, s.gen
}

type asyncWriteJob struct {
	cachePath string
	delta     *cacheDelta
}

var (
	scanCacheMu       sync.Mutex
	scanCacheMem      = newScanCacheState()
	scanCachePath     string
	scanCacheLoaded   bool
	scanCacheGen      uint64 = 1

	cachePersistMu     sync.Mutex
	cachePersistInProg bool
	cachePersistQueue  []asyncWriteJob
	cachePersistDoneCh chan struct{}
)

// defaultCacheFilePath returns ~/Library/Caches/agycount/scan_cache_v8.sqlite.
func defaultCacheFilePath() string {
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "agycount", scanCacheFileName)
}

func resetScanCache() {
	FlushCache()
	scanCacheMu.Lock()
	scanCacheMem = newScanCacheState()
	scanCachePath = ""
	scanCacheLoaded = false
	scanCacheGen++
	scanCacheMu.Unlock()

	lastSnapMu.Lock()
	lastSnapCached = nil
	lastSnapKey = ""
	lastSnapMu.Unlock()

	agySummaryCacheMu.Lock()
	agySummaryCache = map[string]cachedAgySummary{}
	agySummaryCacheMu.Unlock()

	codexStateCacheMu.Lock()
	codexStateCache = map[string]cachedCodexState{}
	codexStateCacheMu.Unlock()

	piLeafDirCacheMu.Lock()
	piLeafDirCache = map[string]int64{}
	piLeafDirCacheMu.Unlock()
}

func openScanCacheDB(cachePath string) (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		return nil, err
	}
	openAndInit := func() (*sql.DB, error) {
		db, err := sql.Open("sqlite", cachePath)
		if err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		pragmas := []string{
			"PRAGMA busy_timeout = 5000;",
			"PRAGMA journal_mode = WAL;",
			"PRAGMA synchronous = NORMAL;",
			"PRAGMA temp_store = MEMORY;",
			"PRAGMA cache_size = -2048;",
			"PRAGMA journal_size_limit = 8388608;",
		}
		for _, p := range pragmas {
			if _, err := db.Exec(p); err != nil {
				_ = db.Close()
				return nil, err
			}
		}
		schema := `
		CREATE TABLE IF NOT EXISTS cache_meta (
			k TEXT PRIMARY KEY,
			v TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS file_cache (
			file_id        INTEGER PRIMARY KEY,
			source         TEXT NOT NULL,
			path           TEXT NOT NULL,
			db_mtime       INTEGER NOT NULL,
			db_size        INTEGER NOT NULL,
			wal_mtime      INTEGER NOT NULL,
			wal_size       INTEGER NOT NULL,
			decode_errs    INTEGER NOT NULL,
			unreported     INTEGER NOT NULL,
			internal_dedup INTEGER NOT NULL,
			has_events     INTEGER NOT NULL,
			has_cross_dup  INTEGER NOT NULL,
			summary_blob   BLOB NOT NULL,
			UNIQUE(source, path)
		);
		CREATE TABLE IF NOT EXISTS file_reqs (
			req_hash INTEGER NOT NULL,
			file_id  INTEGER NOT NULL,
			PRIMARY KEY(req_hash, file_id)
		) WITHOUT ROWID;
		CREATE INDEX IF NOT EXISTS idx_file_reqs_file ON file_reqs(file_id);`
		if _, err := db.Exec(schema); err != nil {
			_ = db.Close()
			return nil, err
		}

		var ver string
		_ = db.QueryRow(`SELECT v FROM cache_meta WHERE k = 'schema_version'`).Scan(&ver)
		if ver != "" && ver != scanCacheSchemaVersion {
			_, _ = db.Exec(`DELETE FROM file_reqs; DELETE FROM file_cache;`)
		}
		_, _ = db.Exec(`INSERT OR REPLACE INTO cache_meta(k, v) VALUES ('schema_version', ?)`, scanCacheSchemaVersion)
		return db, nil
	}

	db, err := openAndInit()
	if err != nil {
		// Handle corrupt or legacy non-SQLite file at the exact same path cleanly.
		_ = os.Remove(cachePath)
		_ = os.Remove(cachePath + "-wal")
		_ = os.Remove(cachePath + "-shm")
		db, err = openAndInit()
	}
	return db, err
}

// Legacy v7 gob structures solely for one-time lossless migration into scan_cache_v8.sqlite.
type legacyCachedDBEntry struct {
	Stamp        dbStamp
	DecodeErrors int
	Events       []CachedEvent
	Meta         []SessionMeta
}

type legacyDiskCacheV7 struct {
	Version         int
	AgyEntries      map[string]legacyCachedDBEntry
	CodexEntries    map[string]legacyCachedDBEntry
	OMPEntries      map[string]legacyCachedDBEntry
	PiEntries       map[string]legacyCachedDBEntry
	ClaudeEntries   map[string]legacyCachedDBEntry
	OpenCodeEntries map[string]legacyCachedDBEntry
	CursorEntries   map[string]legacyCachedDBEntry
	CopilotEntries  map[string]legacyCachedDBEntry
	ZedEntries      map[string]legacyCachedDBEntry
	GeminiEntries   map[string]legacyCachedDBEntry
	ClineEntries    map[string]legacyCachedDBEntry
	RooEntries      map[string]legacyCachedDBEntry
	QwenEntries     map[string]legacyCachedDBEntry
	DroidEntries    map[string]legacyCachedDBEntry
	AmpEntries      map[string]legacyCachedDBEntry
}

func migrateLegacyGobV7(db *sql.DB, cachePath string, state *scanCacheState) bool {
	if filepath.Base(cachePath) != scanCacheFileName {
		return false
	}
	var migrated string
	_ = db.QueryRow(`SELECT v FROM cache_meta WHERE k = 'migrated_v7'`).Scan(&migrated)
	if migrated == "1" {
		return false
	}
	var rowCount int
	_ = db.QueryRow(`SELECT count(*) FROM file_cache`).Scan(&rowCount)
	if rowCount > 0 {
		_, _ = db.Exec(`INSERT OR REPLACE INTO cache_meta(k, v) VALUES ('migrated_v7', '1')`)
		return false
	}

	v7Path := filepath.Join(filepath.Dir(cachePath), "db_cache_v7.gob")
	if _, err := os.Stat(v7Path); err != nil {
		_, _ = db.Exec(`INSERT OR REPLACE INTO cache_meta(k, v) VALUES ('migrated_v7', '1')`)
		return false
	}

	upserts := decodeLegacyGobV7ToUpserts(v7Path)
	if len(upserts) > 0 {
		detectBatchCrossCollisions(upserts)
		if err := persistDeltaToDB(db, &cacheDelta{Upserts: upserts}, state); err == nil {
			for _, u := range upserts {
				state.sourceMap(u.Source)[u.Path] = u.Summary
			}
			_, _ = db.Exec(`INSERT OR REPLACE INTO cache_meta(k, v) VALUES ('migrated_v7', '1')`)
			_ = os.Remove(v7Path)
			return true
		}
	} else {
		_, _ = db.Exec(`INSERT OR REPLACE INTO cache_meta(k, v) VALUES ('migrated_v7', '1')`)
		_ = os.Remove(v7Path)
	}
	return false
}

func decodeLegacyGobV7ToUpserts(v7Path string) []cacheUpsert {
	f, err := os.Open(v7Path)
	if err != nil {
		return nil
	}
	defer f.Close()

	var dc legacyDiskCacheV7
	if err := gob.NewDecoder(f).Decode(&dc); err != nil || dc.Version != legacyGobCacheVersion {
		return nil
	}

	sources := []struct {
		sk SourceKey
		m  map[string]legacyCachedDBEntry
	}{
		{SourceAgy, dc.AgyEntries},
		{SourceCodex, dc.CodexEntries},
		{SourceOMP, dc.OMPEntries},
		{SourcePi, dc.PiEntries},
		{SourceClaude, dc.ClaudeEntries},
		{SourceOpenCode, dc.OpenCodeEntries},
		{SourceCursor, dc.CursorEntries},
		{SourceCopilot, dc.CopilotEntries},
		{SourceZed, dc.ZedEntries},
		{SourceGemini, dc.GeminiEntries},
		{SourceCline, dc.ClineEntries},
		{SourceRoo, dc.RooEntries},
		{SourceQwen, dc.QwenEntries},
		{SourceDroid, dc.DroidEntries},
		{SourceAmp, dc.AmpEntries},
	}

	total := 0
	for _, s := range sources {
		total += len(s.m)
	}
	upserts := make([]cacheUpsert, 0, total)
	for _, s := range sources {
		if len(s.m) == 0 {
			continue
		}
		paths := make([]string, 0, len(s.m))
		for p := range s.m {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		for _, p := range paths {
			e := s.m[p]
			fs, reqHashes := buildFileSummary(s.sk, p, e.Stamp, e.DecodeErrors, e.Events, e.Meta)
			var rawEvs []CachedEvent
			if len(reqHashes) > 0 {
				rawEvs = e.Events
			}
			upserts = append(upserts, cacheUpsert{
				Source:    s.sk,
				Path:      p,
				Summary:   fs,
				ReqHashes: reqHashes,
				RawEvents: rawEvs,
			})
		}
	}
	return upserts
}

// detectBatchCrossCollisions marks any upserts in the same batch that share a ReqID hash
// as HasCrossDup and attaches their RawEvents, clearing RawEvents for non-colliding upserts.
func detectBatchCrossCollisions(upserts []cacheUpsert) {
	firstIdx := make(map[int64]int, 1024)
	colliding := make(map[int]struct{})
	for i := range upserts {
		for _, h := range upserts[i].ReqHashes {
			if prev, exists := firstIdx[h]; exists {
				if prev != i {
					colliding[prev] = struct{}{}
					colliding[i] = struct{}{}
				}
			} else {
				firstIdx[h] = i
			}
		}
	}
	for idx := range colliding {
		if len(upserts[idx].RawEvents) > 0 {
			promoteSummaryToCrossDup(upserts[idx].Summary, upserts[idx].RawEvents)
		}
	}
}

func cleanupLegacyCacheFiles(cachePath string) {
	if cachePath == "" {
		return
	}
	base := filepath.Base(cachePath)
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
		if name == base || name == base+"-wal" || name == base+"-shm" {
			continue
		}
		if strings.HasPrefix(name, "db_cache_v") && strings.HasSuffix(name, ".gob") {
			_ = os.Remove(filepath.Join(dir, name))
		} else if strings.HasPrefix(name, "scan_cache_v") && strings.Contains(name, ".sqlite") {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

func loadScanCacheSnapshot(cachePath string) (map[SourceKey]map[string]*fileSummary, uint64) {
	if cachePath == "" {
		st := newScanCacheState()
		return st.entries, 0
	}

	scanCacheMu.Lock()
	if scanCacheLoaded && scanCachePath == cachePath {
		snap, gen := scanCacheMem.snapshotEntries()
		scanCacheMu.Unlock()
		return snap, gen
	}
	scanCacheMu.Unlock()

	// Ensure any in-flight write for a prior cache path has settled.
	FlushCache()

	scanCacheMu.Lock()
	defer scanCacheMu.Unlock()
	if scanCacheLoaded && scanCachePath == cachePath {
		return scanCacheMem.snapshotEntries()
	}

	st := newScanCacheState()
	db, err := openScanCacheDB(cachePath)
	if err == nil {
		// One-time lossless migration from db_cache_v7.gob if present.
		populated := migrateLegacyGobV7(db, cachePath, st)

		if !populated {
			rows, qErr := db.Query(`
				SELECT source, path, db_mtime, db_size, wal_mtime, wal_size,
				       decode_errs, unreported, internal_dedup, has_events, has_cross_dup, summary_blob
				FROM file_cache`)
			if qErr == nil {
				for rows.Next() {
					var srcStr, path string
					var stp dbStamp
					var decErrs, unrep, intDedup, hasEv, hasCD int
					var blob []byte
					if rows.Scan(
						&srcStr, &path, &stp.DBMtimeNano, &stp.DBSize, &stp.WALMtimeNano, &stp.WALSize,
						&decErrs, &unrep, &intDedup, &hasEv, &hasCD, &blob,
					) == nil {
						sk := SourceKey(internStr(srcStr))
						if fs, dErr := decodeFileSummary(sk, path, stp, decErrs, unrep, intDedup, hasEv != 0, hasCD != 0, blob); dErr == nil {
							st.sourceMap(sk)[path] = fs
						}
					}
				}
				_ = rows.Close()
			}
		}
		_, _ = db.Exec("PRAGMA shrink_memory;")
		_ = db.Close()
	}

	scanCacheGen++
	st.gen = scanCacheGen
	scanCacheMem = st
	scanCachePath = cachePath
	scanCacheLoaded = true

	go cleanupLegacyCacheFiles(cachePath)
	return scanCacheMem.snapshotEntries()
}

func applyAndPersistCacheDelta(cachePath string, delta *cacheDelta, async bool) uint64 {
	if delta == nil || (len(delta.Upserts) == 0 && len(delta.Deletes) == 0) {
		scanCacheMu.Lock()
		g := scanCacheMem.gen
		scanCacheMu.Unlock()
		return g
	}

	// Detect collisions within the current batch immediately (before snapshot assembly!).
	detectBatchCrossCollisions(delta.Upserts)

	scanCacheMu.Lock()
	if !scanCacheLoaded || scanCachePath != cachePath {
		scanCacheMem = newScanCacheState()
		scanCachePath = cachePath
		scanCacheLoaded = true
	}
	for _, d := range delta.Deletes {
		delete(scanCacheMem.sourceMap(d.Source), d.Path)
	}
	for _, u := range delta.Upserts {
		scanCacheMem.sourceMap(u.Source)[u.Path] = u.Summary
	}
	scanCacheGen++
	scanCacheMem.gen = scanCacheGen
	gen := scanCacheMem.gen
	scanCacheMu.Unlock()

	if cachePath == "" {
		return gen
	}

	if !async {
		FlushCache()
		persistDeltaToPath(cachePath, delta)
		// Clear RawEvents references from upserts that did not collide.
		for i := range delta.Upserts {
			delta.Upserts[i].RawEvents = nil
			delta.Upserts[i].ReqHashes = nil
		}
		return gen
	}

	cachePersistMu.Lock()
	cachePersistQueue = append(cachePersistQueue, asyncWriteJob{
		cachePath: cachePath,
		delta:     delta,
	})
	if cachePersistInProg {
		cachePersistMu.Unlock()
		return gen
	}
	cachePersistInProg = true
	doneCh := make(chan struct{})
	cachePersistDoneCh = doneCh
	cachePersistMu.Unlock()

	go func() {
		defer close(doneCh)
		for {
			cachePersistMu.Lock()
			if len(cachePersistQueue) == 0 {
				cachePersistInProg = false
				cachePersistQueue = nil // release backing array immediately
				cachePersistMu.Unlock()
				return
			}
			job := cachePersistQueue[0]
			cachePersistQueue[0] = asyncWriteJob{} // avoid pinning delta pointers
			cachePersistQueue = cachePersistQueue[1:]
			cachePersistMu.Unlock()

			persistDeltaToPath(job.cachePath, job.delta)
			// Release temporary raw slices immediately after commit.
			if job.delta != nil {
				for i := range job.delta.Upserts {
					job.delta.Upserts[i].RawEvents = nil
					job.delta.Upserts[i].ReqHashes = nil
				}
			}
		}
	}()

	return gen
}

func persistDeltaToPath(cachePath string, delta *cacheDelta) {
	if cachePath == "" || delta == nil {
		return
	}
	db, err := openScanCacheDB(cachePath)
	if err != nil {
		return
	}
	defer func() {
		_, _ = db.Exec("PRAGMA shrink_memory;")
		_ = db.Close()
	}()

	scanCacheMu.Lock()
	var stateForUpdate *scanCacheState
	if scanCacheLoaded && scanCachePath == cachePath {
		stateForUpdate = scanCacheMem
	}
	scanCacheMu.Unlock()

	_ = persistDeltaToDB(db, delta, stateForUpdate)
}

func persistDeltaToDB(db *sql.DB, delta *cacheDelta, memState *scanCacheState) error {
	if delta == nil || (len(delta.Upserts) == 0 && len(delta.Deletes) == 0) {
		return nil
	}

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	commitOK := false
	defer func() {
		if !commitOK {
			_ = tx.Rollback()
		}
	}()

	selFileID, err := tx.Prepare(`SELECT file_id, has_cross_dup FROM file_cache WHERE source = ? AND path = ?`)
	if err != nil {
		return err
	}
	defer selFileID.Close()

	delReqs, err := tx.Prepare(`DELETE FROM file_reqs WHERE file_id = ?`)
	if err != nil {
		return err
	}
	defer delReqs.Close()

	delFile, err := tx.Prepare(`DELETE FROM file_cache WHERE file_id = ?`)
	if err != nil {
		return err
	}
	defer delFile.Close()

	for _, d := range delta.Deletes {
		var fid int64
		var hcd int
		if selFileID.QueryRow(string(d.Source), d.Path).Scan(&fid, &hcd) == nil {
			_, _ = delReqs.Exec(fid)
			_, _ = delFile.Exec(fid)
		}
	}

	insFile, err := tx.Prepare(`
		INSERT INTO file_cache(
			source, path, db_mtime, db_size, wal_mtime, wal_size,
			decode_errs, unreported, internal_dedup, has_events, has_cross_dup, summary_blob
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer insFile.Close()

	updFile, err := tx.Prepare(`
		UPDATE file_cache SET
			db_mtime = ?, db_size = ?, wal_mtime = ?, wal_size = ?,
			decode_errs = ?, unreported = ?, internal_dedup = ?, has_events = ?, has_cross_dup = ?, summary_blob = ?
		WHERE file_id = ?`)
	if err != nil {
		return err
	}
	defer updFile.Close()

	insReq, err := tx.Prepare(`INSERT OR IGNORE INTO file_reqs(req_hash, file_id) VALUES (?, ?)`)
	if err != nil {
		return err
	}
	defer insReq.Close()

	type promoteCandidate struct {
		fileID int64
		source SourceKey
		path   string
	}
	needPromote := make(map[int64]promoteCandidate)
	upsertedIDs := make(map[int64]int, len(delta.Upserts))

	var promotedInMem []*fileSummary

	for i := range delta.Upserts {
		u := &delta.Upserts[i]
		fs := u.Summary

		var fid int64
		var oldHCD int
		exists := selFileID.QueryRow(string(u.Source), u.Path).Scan(&fid, &oldHCD) == nil
		if exists {
			_, _ = delReqs.Exec(fid)
		}

		// Check if any ReqID hash collides with another file already persisted in file_reqs.
		if len(u.ReqHashes) > 0 {
			const chunkSize = 400
			collided := false
			for start := 0; start < len(u.ReqHashes); start += chunkSize {
				end := min(start+chunkSize, len(u.ReqHashes))
				chunk := u.ReqHashes[start:end]
				var sb strings.Builder
				sb.WriteString(`SELECT DISTINCT r.file_id, f.source, f.path, f.has_cross_dup FROM file_reqs r JOIN file_cache f ON f.file_id = r.file_id WHERE r.req_hash IN (`)
				args := make([]any, len(chunk))
				for j, h := range chunk {
					if j > 0 {
						sb.WriteByte(',')
					}
					sb.WriteByte('?')
					args[j] = h
				}
				sb.WriteByte(')')
				rows, qErr := tx.Query(sb.String(), args...)
				if qErr == nil {
					for rows.Next() {
						var otherID int64
						var oSrc, oPath string
						var oHCD int
						if rows.Scan(&otherID, &oSrc, &oPath, &oHCD) == nil && otherID != fid {
							collided = true
							if oHCD == 0 {
								needPromote[otherID] = promoteCandidate{
									fileID: otherID,
									source: SourceKey(oSrc),
									path:   oPath,
								}
							}
						}
					}
					_ = rows.Close()
				}
			}
			if collided && !fs.HasCrossDup && len(u.RawEvents) > 0 {
				fs = clonePromotedSummary(fs, u.RawEvents)
				promotedInMem = append(promotedInMem, fs)
			}
		}

		hasEvInt := 0
		if fs.HasEvents {
			hasEvInt = 1
		}
		hasCDInt := 0
		if fs.HasCrossDup {
			hasCDInt = 1
		}
		blob := encodeFileSummary(fs)

		if exists {
			if _, err = updFile.Exec(
				fs.Stamp.DBMtimeNano, fs.Stamp.DBSize, fs.Stamp.WALMtimeNano, fs.Stamp.WALSize,
				fs.DecodeErrors, fs.Unreported, fs.InternalDedup, hasEvInt, hasCDInt, blob, fid,
			); err != nil {
				return err
			}
		} else {
			res, iErr := insFile.Exec(
				string(u.Source), u.Path,
				fs.Stamp.DBMtimeNano, fs.Stamp.DBSize, fs.Stamp.WALMtimeNano, fs.Stamp.WALSize,
				fs.DecodeErrors, fs.Unreported, fs.InternalDedup, hasEvInt, hasCDInt, blob,
			)
			if iErr != nil {
				return iErr
			}
			fid, err = res.LastInsertId()
			if err != nil {
				return err
			}
		}
		upsertedIDs[fid] = i

		for _, h := range u.ReqHashes {
			if _, err = insReq.Exec(h, fid); err != nil {
				return err
			}
		}
	}

	// Promote any previously stored non-colliding file that now collides with a newly added fork.
	for otherID, pc := range needPromote {
		if idx, inBatch := upsertedIDs[otherID]; inBatch {
			u := &delta.Upserts[idx]
			if !u.Summary.HasCrossDup && len(u.RawEvents) > 0 {
				promoted := clonePromotedSummary(u.Summary, u.RawEvents)
				blob := encodeFileSummary(promoted)
				hasEvInt := 0
				if promoted.HasEvents {
					hasEvInt = 1
				}
				_, _ = updFile.Exec(
					promoted.Stamp.DBMtimeNano, promoted.Stamp.DBSize, promoted.Stamp.WALMtimeNano, promoted.Stamp.WALSize,
					promoted.DecodeErrors, 0, 0, hasEvInt, 1, blob, otherID,
				)
				promotedInMem = append(promotedInMem, promoted)
			}
			continue
		}
		// Re-parse just this 1 previously-cached colliding file from disk to retain its raw events.
		if promoted := reparseFileForCrossDup(pc.source, pc.path); promoted != nil {
			blob := encodeFileSummary(promoted)
			hasEvInt := 0
			if promoted.HasEvents {
				hasEvInt = 1
			}
			_, _ = updFile.Exec(
				promoted.Stamp.DBMtimeNano, promoted.Stamp.DBSize, promoted.Stamp.WALMtimeNano, promoted.Stamp.WALSize,
				promoted.DecodeErrors, 0, 0, hasEvInt, 1, blob, otherID,
			)
			promotedInMem = append(promotedInMem, promoted)
		}
	}

	if err = tx.Commit(); err != nil {
		return err
	}
	commitOK = true

	if len(promotedInMem) > 0 && memState != nil {
		scanCacheMu.Lock()
		if scanCacheMem == memState {
			for _, pfs := range promotedInMem {
				scanCacheMem.sourceMap(pfs.Source)[pfs.Path] = pfs
			}
			scanCacheGen++
			scanCacheMem.gen = scanCacheGen
		}
		scanCacheMu.Unlock()
	}

	return nil
}

func reparseFileForCrossDup(src SourceKey, path string) *fileSummary {
	var (
		evts  []CachedEvent
		metas []SessionMeta
		errs  int
		st    dbStamp
		ok    bool
	)
	switch src {
	case SourceAgy:
		st, ok = statDB(path)
		if !ok {
			return nil
		}
		evts, errs = parseSQLiteDB(path)
	case SourceOMP, SourcePi:
		st, ok = statPlainFile(path)
		if !ok {
			return nil
		}
		var meta SessionMeta
		var pErr error
		evts, meta, pErr = parsePiSession(path, src)
		if pErr != nil {
			errs = 1
		}
		if meta.ConvKey != "" {
			metas = []SessionMeta{meta}
		}
	case SourceClaude:
		st, ok = statPlainFile(path)
		if !ok {
			return nil
		}
		var meta SessionMeta
		var pErr error
		evts, meta, pErr = parseClaudeSession(path)
		if pErr != nil {
			errs = 1
		}
		if meta.ConvKey != "" {
			metas = []SessionMeta{meta}
		}
	case SourceOpenCode:
		st, ok = statDB(path)
		if !ok {
			return nil
		}
		evts, metas, errs = parseOpenCodeDB(path)
	case SourceCursor:
		st, ok = statDB(path)
		if !ok {
			return nil
		}
		if strings.HasSuffix(path, "store.db") {
			evts, metas, errs = parseCursorChatStoreDB(path)
		} else {
			evts, metas, errs = parseCursorStateDB(path)
		}
	case SourceCopilot:
		st, ok = statPlainFile(path)
		if !ok {
			return nil
		}
		var meta SessionMeta
		var pErr error
		evts, meta, pErr = parseCopilotSession(path)
		if pErr != nil {
			errs = 1
		}
		if meta.ConvKey != "" {
			metas = []SessionMeta{meta}
		}
	case SourceZed:
		st, ok = statDB(path)
		if !ok {
			return nil
		}
		evts, metas, errs = parseZedDB(path)
	case SourceGemini:
		st, ok = statPlainFile(path)
		if !ok {
			return nil
		}
		var meta SessionMeta
		var pErr error
		evts, meta, pErr = parseGeminiSessionFile(SourceGemini, path)
		if pErr != nil {
			errs = 1
		}
		if meta.ConvKey != "" {
			metas = []SessionMeta{meta}
		}
	case SourceQwen:
		st, ok = statPlainFile(path)
		if !ok {
			return nil
		}
		var meta SessionMeta
		var pErr error
		if strings.HasSuffix(path, ".json") {
			evts, meta, pErr = parseGeminiSessionFile(SourceQwen, path)
		} else {
			evts, meta, pErr = parseGenericAgentJSONL(SourceQwen, path)
		}
		if pErr != nil {
			errs = 1
		}
		if meta.ConvKey != "" {
			metas = []SessionMeta{meta}
		}
	case SourceDroid:
		st, ok = statPlainFile(path)
		if !ok {
			return nil
		}
		var meta SessionMeta
		var pErr error
		evts, meta, pErr = parseGenericAgentJSONL(SourceDroid, path)
		if pErr != nil {
			errs = 1
		}
		if meta.ConvKey != "" {
			metas = []SessionMeta{meta}
		}
	default:
		return nil
	}
	fs, _ := buildFileSummary(src, path, st, errs, evts, metas)
	promoteSummaryToCrossDup(fs, evts)
	return fs
}

// FlushCache waits for any in-flight asynchronous cache persistence to finish.
func FlushCache() {
	for {
		cachePersistMu.Lock()
		ch := cachePersistDoneCh
		inProg := cachePersistInProg
		cachePersistMu.Unlock()
		if !inProg || ch == nil {
			return
		}
		<-ch
	}
}

// computeOptionsKey creates a compact fingerprint of ScanOptions source paths so
// the !anyDirty snapshot short-circuit never serves stale data for different configs.
func computeOptionsKey(opts ScanOptions, todayStr, agySumStamp string, codexStateSt dbStamp, cacheGen uint64) string {
	var sb strings.Builder
	sb.Grow(256)
	fmt.Fprintf(&sb, "%s|%d|%s|%d:%d:%d:%d|%s|%s|%s|%s",
		todayStr, cacheGen, agySumStamp,
		codexStateSt.DBMtimeNano, codexStateSt.DBSize, codexStateSt.WALMtimeNano, codexStateSt.WALSize,
		opts.CachePath, opts.CodexDir, opts.OpenCodeDB, opts.CursorStateDB,
	)
	sb.WriteByte('|')
	sb.WriteString(opts.ZedDB)
	appendList := func(list []string) {
		sb.WriteByte('|')
		for i, item := range list {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(item)
		}
	}
	appendList(opts.AgyDirs)
	appendList(opts.OMPDirs)
	appendList(opts.PiDirs)
	appendList(opts.ClaudeDirs)
	appendList(opts.CursorChatDirs)
	appendList(opts.CopilotDirs)
	appendList(opts.GeminiDirs)
	appendList(opts.ClineDirs)
	appendList(opts.RooDirs)
	appendList(opts.QwenDirs)
	appendList(opts.DroidDirs)
	appendList(opts.AmpDirs)
	return sb.String()
}
