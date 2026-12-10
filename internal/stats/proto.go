package stats

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

var (
	errTruncated = errors.New("protobuf: truncated data")
	errOverflow  = errors.New("protobuf: varint overflow")
	errWireType  = errors.New("protobuf: unsupported wire type")
)

type pbField struct {
	num      int
	wireType int
	varint   uint64
	bytes    []byte
}

func decodeVarint(buf []byte, pos int) (uint64, int, error) {
	var result uint64
	var shift uint
	for pos < len(buf) {
		b := buf[pos]
		pos++
		result |= uint64(b&0x7f) << shift
		if b&0x80 == 0 {
			return result, pos, nil
		}
		shift += 7
		if shift > 70 {
			return 0, pos, errOverflow
		}
	}
	return 0, pos, errTruncated
}

func decodeFields(buf []byte) ([]pbField, error) {
	pos := 0
	var fields []pbField
	for pos < len(buf) {
		tag, next, err := decodeVarint(buf, pos)
		if err != nil {
			return nil, err
		}
		pos = next
		num := int(tag >> 3)
		wt := int(tag & 7)
		switch wt {
		case 0:
			v, n, err := decodeVarint(buf, pos)
			if err != nil {
				return nil, err
			}
			pos = n
			fields = append(fields, pbField{num: num, wireType: 0, varint: v})
		case 1:
			if pos+8 > len(buf) {
				return nil, errTruncated
			}
			fields = append(fields, pbField{num: num, wireType: 1, bytes: buf[pos : pos+8]})
			pos += 8
		case 2:
			sz, n, err := decodeVarint(buf, pos)
			if err != nil {
				return nil, err
			}
			pos = n
			if sz > uint64(len(buf)-pos) {
				return nil, errTruncated
			}
			end := pos + int(sz)
			fields = append(fields, pbField{num: num, wireType: 2, bytes: buf[pos:end]})
			pos = end
		case 5:
			if pos+4 > len(buf) {
				return nil, errTruncated
			}
			fields = append(fields, pbField{num: num, wireType: 5, bytes: buf[pos : pos+4]})
			pos += 4
		default:
			return nil, errWireType
		}
	}
	return fields, nil
}

type genRow struct {
	Model       string
	Input       int64
	Output      int64
	CacheWrite  int64
	CacheRead   int64
	Thinking    int64
	DurationMs  int64
	ReqID       string
	StepIdx     int64
	HasStepIdx  bool
}

func parseGenMetadataRow(blob []byte) (*genRow, error) {
	top, err := decodeFields(blob)
	if err != nil {
		return nil, err
	}
	var m1Bytes []byte
	for _, f := range top {
		if f.num == 1 && f.wireType == 2 {
			m1Bytes = f.bytes
			break
		}
	}
	if m1Bytes == nil {
		return nil, nil
	}

	m1, err := decodeFields(m1Bytes)
	if err != nil {
		return nil, err
	}

	var (
		modelSlug    string
		modelDisplay string
		modelEnumKV  string
		usageBytes   []byte
		durationMs   int64
		stepIdx      int64
		hasStepIdx   bool
	)

	for _, f := range m1 {
		switch {
		case f.num == 4 && f.wireType == 2:
			usageBytes = f.bytes
		case f.num == 11 && f.wireType == 2:
			durFields, err := decodeFields(f.bytes)
			if err == nil {
				var secs, nanos uint64
				for _, df := range durFields {
					if df.num == 1 && df.wireType == 0 {
						secs = df.varint
					} else if df.num == 2 && df.wireType == 0 {
						nanos = df.varint
					}
				}
				durationMs = int64(secs)*1000 + int64(nanos)/1_000_000
			}
		case f.num == 19 && f.wireType == 2:
			modelSlug = strings.TrimSpace(string(f.bytes))
		case f.num == 21 && f.wireType == 2:
			modelDisplay = strings.TrimSpace(string(f.bytes))
		case f.num == 20 && f.wireType == 2:
			kvFields, err := decodeFields(f.bytes)
			if err == nil {
				var k, v string
				for _, kf := range kvFields {
					if kf.num == 1 && kf.wireType == 2 {
						k = strings.TrimSpace(string(kf.bytes))
					} else if kf.num == 2 && kf.wireType == 2 {
						v = strings.TrimSpace(string(kf.bytes))
					}
				}
				switch k {
				case "last_step_index":
					if idx, err := strconv.ParseInt(v, 10, 64); err == nil {
						stepIdx = idx
						hasStepIdx = true
					}
				case "model_enum":
					modelEnumKV = v
				}
			}
		}
	}

	row := &genRow{
		DurationMs: durationMs,
		StepIdx:    stepIdx,
		HasStepIdx: hasStepIdx,
	}

	var (
		modelEnumID   uint64
		fallbackReqID string
	)
	if usageBytes != nil {
		uFields, err := decodeFields(usageBytes)
		if err != nil {
			return nil, err
		}
		for _, uf := range uFields {
			switch {
			case uf.num == 1 && uf.wireType == 0:
				modelEnumID = uf.varint
			case uf.num == 2 && uf.wireType == 0:
				row.Input = int64(uf.varint)
			case uf.num == 3 && uf.wireType == 0:
				row.Output = int64(uf.varint)
			case uf.num == 4 && uf.wireType == 0:
				row.CacheWrite = int64(uf.varint)
			case uf.num == 5 && uf.wireType == 0:
				row.CacheRead = int64(uf.varint)
			case uf.num == 9 && uf.wireType == 0:
				row.Thinking = int64(uf.varint)
			case uf.num == 11 && uf.wireType == 2:
				row.ReqID = strings.TrimSpace(string(uf.bytes))
			case uf.num == 7 && uf.wireType == 2:
				fallbackReqID = strings.TrimSpace(string(uf.bytes))
			}
		}
	}

	if row.ReqID == "" {
		row.ReqID = fallbackReqID
	}

	switch {
	case modelDisplay != "":
		row.Model = modelDisplay
	case modelSlug != "":
		row.Model = modelSlug
	case modelEnumKV != "":
		row.Model = modelEnumKV
	case modelEnumID != 0:
		row.Model = fmt.Sprintf("Model #%d", modelEnumID)
	default:
		row.Model = "Unknown"
	}

	return row, nil
}

func extractStepTimestamp(blob []byte) (int64, bool) {
	fields, err := decodeFields(blob)
	if err != nil {
		return 0, false
	}
	for _, f := range fields {
		if f.num == 1 && f.wireType == 2 {
			sub, err := decodeFields(f.bytes)
			if err != nil {
				return 0, false
			}
			for _, sf := range sub {
				if sf.num == 1 && sf.wireType == 0 && sf.varint >= 1_500_000_000 && sf.varint <= 2_500_000_000 {
					return int64(sf.varint), true
				}
			}
			break
		}
	}
	return 0, false
}

func extractTrajTimestamp(blob []byte) (int64, bool) {
	fields, err := decodeFields(blob)
	if err != nil {
		return 0, false
	}
	for _, f := range fields {
		if f.num == 2 && f.wireType == 2 {
			sub, err := decodeFields(f.bytes)
			if err != nil {
				return 0, false
			}
			for _, sf := range sub {
				if sf.num == 1 && sf.wireType == 0 && sf.varint >= 1_500_000_000 && sf.varint <= 2_500_000_000 {
					return int64(sf.varint), true
				}
			}
			break
		}
	}
	return 0, false
}
