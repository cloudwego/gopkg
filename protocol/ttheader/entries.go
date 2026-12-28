package ttheader

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"

	"github.com/cloudwego/gopkg/bufiox"
)

type HeaderEntry = struct {
	Kind, ID   uint16
	Op         uint32
	Key, Value string
}

type HeaderEntries struct {
	Entries             []HeaderEntry
	IntCount, StrCount  int
	GDPRIndex           uint32
	StringKind, IntKind uint16
}

type HeaderSink interface {
	SetInt(uint16, string)
	SetString(string, string)
}

// RawHeaderSink is an optional fast path for sinks that keep header bytes in
// their own storage: key and value slices alias the decoder's header buffer
// and are only valid until DecodeTo returns. The sink must copy before
// retaining anything.
type RawHeaderSink interface {
	HeaderSink
	SetIntRaw(id uint16, value []byte)
	SetStringRaw(key, value []byte)
}

// BatchRawHeaderSink is an optional extension for sinks that can commit a
// group of integer entries with one block sync/seal. AddIntRaw is called
// between BeginIntBatch and EndIntBatch; the value aliases the decoder buffer
// and must be copied before returning.
type BatchRawHeaderSink interface {
	RawHeaderSink
	BeginIntBatch()
	AddIntRaw(id uint16, value []byte)
	EndIntBatch()
}

// BatchRawStrHeaderSink is an optional extension for sinks that can commit a
// group of string entries with one block sync/seal. AddStrRaw is called
// between BeginStrBatch and EndStrBatch; key and value alias the decoder buffer
// and must be copied before returning.
type BatchRawStrHeaderSink interface {
	RawHeaderSink
	BeginStrBatch(kvSize int)
	AddStrRaw(key, value []byte)
	EndStrBatch()
}

// HeaderBlockSink can consume the complete info section after the protocol
// and transform prefix has been checked. On false it must leave the sink
// unchanged so the ordinary decoder can replay the section, including errors.
// The input bytes are borrowed for the duration of the call.
type HeaderBlockSink interface {
	HeaderSink
	DecodeHeaderBlock(info []byte, fieldsAt int) bool
}

func DecodeTo(ctx context.Context, in bufiox.Reader, sink HeaderSink) (DecodeParam, error) {
	if sink == nil {
		return DecodeParam{}, fmt.Errorf("nil TTHeader sink")
	}
	return decodeInto(ctx, in, nil, nil, sink, nil)
}

// DecodeToBlock offers whole-section decoding with the same wire semantics as DecodeTo.
func DecodeToBlock(ctx context.Context, in bufiox.Reader, sink HeaderBlockSink) (DecodeParam, error) {
	if sink == nil {
		return DecodeParam{}, fmt.Errorf("nil TTHeader sink")
	}
	return decodeInto(ctx, in, nil, nil, sink, sink)
}

// DecodeInfo decodes the variable header-info section when the fixed 14 B
// TTHeader prefix has already been consumed and validated by the transport.
func DecodeInfo(ctx context.Context, in bufiox.Reader, totalLen uint32, flags HeaderFlags, seqID int32, headerInfoSize uint32) (DecodeParam, error) {
	return decodeInfo(ctx, in, totalLen, flags, seqID, headerInfoSize, nil, nil, nil, nil)
}

// DecodeInfoInto is DecodeInfo with caller-provided maps.
func DecodeInfoInto(ctx context.Context, in bufiox.Reader, totalLen uint32, flags HeaderFlags, seqID int32, headerInfoSize uint32, intInfo map[uint16]string, strInfo map[string]string) (DecodeParam, error) {
	return decodeInfo(ctx, in, totalLen, flags, seqID, headerInfoSize, intInfo, strInfo, nil, nil)
}

// DecodeInfoTo is DecodeInfo with a header sink.
func DecodeInfoTo(ctx context.Context, in bufiox.Reader, totalLen uint32, flags HeaderFlags, seqID int32, headerInfoSize uint32, sink HeaderSink) (DecodeParam, error) {
	if sink == nil {
		return DecodeParam{}, fmt.Errorf("nil TTHeader sink")
	}
	return decodeInfo(ctx, in, totalLen, flags, seqID, headerInfoSize, nil, nil, sink, nil)
}

// DecodeInfoToBlock is DecodeInfo with a whole-section header block sink.
func DecodeInfoToBlock(ctx context.Context, in bufiox.Reader, totalLen uint32, flags HeaderFlags, seqID int32, headerInfoSize uint32, sink HeaderBlockSink) (DecodeParam, error) {
	if sink == nil {
		return DecodeParam{}, fmt.Errorf("nil TTHeader sink")
	}
	return decodeInfo(ctx, in, totalLen, flags, seqID, headerInfoSize, nil, nil, sink, sink)
}

// HeaderBlockSource exposes header entries without materializing a slice.
// sharedFields implements it over the shared header block, so encoding walks
// the block directly instead of building a 64-entry temporary array. Entry
// must be stable for the duration of the call.
type HeaderBlockSource interface {
	Count() int
	// Entry reports the i-th entry. op != 0 entries are tombstones and are
	// skipped by the encoder.
	Entry(i int) (kind, id uint16, op uint32, key, value string)
}

type sliceHeaderSource []HeaderEntry

func (s sliceHeaderSource) Count() int { return len(s) }
func (s sliceHeaderSource) Entry(i int) (uint16, uint16, uint32, string, string) {
	e := &s[i]
	return e.Kind, e.ID, e.Op, e.Key, e.Value
}

func EncodeEntries(ctx context.Context, param EncodeParam, headers HeaderEntries, out bufiox.Writer) ([]byte, error) {
	if headers.StringKind == headers.IntKind {
		return nil, fmt.Errorf("identical TTHeader entry kinds")
	}
	if headers.IntCount < 0 || headers.IntCount > math.MaxUint16 || headers.StrCount < 0 || headers.StrCount > math.MaxUint16 {
		return nil, fmt.Errorf("invalid TTHeader entry counts[%d,%d]", headers.IntCount, headers.StrCount)
	}
	src := sliceHeaderSource(headers.Entries)
	if headers.GDPRIndex == 0 {
		// Keep the historical contract: a GDPR token must be declared with
		// its one-based index so the caller cannot silently lose the ACL
		// block's special placement.
		for i := range headers.Entries {
			e := &headers.Entries[i]
			if e.Op == 0 && e.Kind == headers.StringKind && e.Key == GDPRToken {
				return nil, fmt.Errorf("unindexed TTHeader GDPR entry[%d]", i)
			}
		}
	}
	if headers.GDPRIndex != 0 {
		if uint64(headers.GDPRIndex) > uint64(len(headers.Entries)) || headers.StrCount == 0 {
			return nil, fmt.Errorf("invalid TTHeader GDPR index[%d]", headers.GDPRIndex)
		}
		kind, _, op, key, _ := src.Entry(int(headers.GDPRIndex - 1))
		if op != 0 || kind != headers.StringKind || key != GDPRToken {
			return nil, fmt.Errorf("invalid TTHeader GDPR entry[%d]", headers.GDPRIndex)
		}
	}
	return encodeSource(param, src, headers.StringKind, headers.IntKind, headers.StrCount, headers.IntCount, out)
}

// EncodeBlockSource encodes entries straight from a source such as the shared
// header block. strCount/intCount must include every op==0 entry of the
// matching kind (including the GDPR token); the encoder validates the counts
// while it computes the wire size.
func EncodeBlockSource(ctx context.Context, param EncodeParam, src HeaderBlockSource,
	strKind, intKind uint16, strCount, intCount int, out bufiox.Writer) ([]byte, error) {
	if src == nil {
		return nil, fmt.Errorf("nil TTHeader block source")
	}
	if strKind == intKind {
		return nil, fmt.Errorf("identical TTHeader entry kinds")
	}
	if intCount < 0 || intCount > math.MaxUint16 || strCount < 0 || strCount > math.MaxUint16 {
		return nil, fmt.Errorf("invalid TTHeader entry counts[%d,%d]", intCount, strCount)
	}
	return encodeSource(param, src, strKind, intKind, strCount, intCount, out)
}

func encodeSource(param EncodeParam, src HeaderBlockSource, strKind, intKind uint16, strCount, intCount int, out bufiox.Writer) ([]byte, error) {
	count := src.Count()
	stringCount := strCount
	gdprValue := ""
	gdprFound := false
	size := 2
	stringsWritten, intsWritten := 0, 0
	var strIdx, intIdx [256]uint8
	useIdx := count <= len(strIdx)
	for i := 0; i < count; i++ {
		kind, _, op, key, value := src.Entry(i)
		if op > 1 || (kind != strKind && kind != intKind) {
			return nil, fmt.Errorf("invalid TTHeader entry[%d] kind[%d] op[%d]", i, kind, op)
		}
		if op == 1 {
			continue
		}
		if len(value) > math.MaxUint16 {
			return nil, fmt.Errorf("TTHeader entry[%d] value too long", i)
		}
		if kind == strKind {
			stringsWritten++
			if key == GDPRToken {
				if gdprFound {
					return nil, fmt.Errorf("duplicate TTHeader GDPR entry[%d]", i)
				}
				gdprFound = true
				gdprValue = value
				continue
			}
			if len(key) > math.MaxUint16 {
				return nil, fmt.Errorf("TTHeader entry[%d] key too long", i)
			}
			if useIdx {
				strIdx[stringsWritten-boolToInt(gdprFound)-1] = uint8(i)
			}
			size += 4 + len(key) + len(value)
		} else {
			if useIdx {
				intIdx[intsWritten] = uint8(i)
			}
			intsWritten++
			size += 4 + len(value)
		}
	}
	if stringsWritten != strCount || intsWritten != intCount {
		return nil, fmt.Errorf("TTHeader entry count mismatch[%d,%d/%d,%d]", stringsWritten, intsWritten, strCount, intCount)
	}
	if gdprFound {
		stringCount--
		size += 3 + len(gdprValue)
	}
	if stringCount != 0 {
		size += 3
	}
	if intCount != 0 {
		size += 3
	}
	padding := (4 - size%4) % 4
	size += padding
	if size > int(MaxHeaderSize) {
		return nil, fmt.Errorf("invalid header length[%d]", size)
	}
	buf, err := out.Malloc(TTHeaderMetaSize + size)
	if err != nil {
		return nil, fmt.Errorf("ttHeader malloc header meta failed, %s", err)
	}
	binary.BigEndian.PutUint32(buf[0:4], 0)
	binary.BigEndian.PutUint32(buf[4:8], TTHeaderMagic+uint32(param.Flags))
	binary.BigEndian.PutUint32(buf[8:12], uint32(param.SeqID))
	binary.BigEndian.PutUint16(buf[12:14], uint16(size/4))
	offset := TTHeaderMetaSize
	buf[offset], buf[offset+1] = byte(param.ProtocolID), 0
	offset += 2
	if gdprFound {
		buf[offset] = byte(InfoIDACLToken)
		offset = writeEntryString(buf, offset+1, gdprValue)
	}
	if stringCount > 0 {
		buf[offset] = byte(InfoIDKeyValue)
		binary.BigEndian.PutUint16(buf[offset+1:], uint16(stringCount))
		offset += 3
		if useIdx {
			for j := 0; j < stringCount; j++ {
				_, _, _, key, value := src.Entry(int(strIdx[j]))
				offset = writeEntryString(buf, offset, key)
				offset = writeEntryString(buf, offset, value)
			}
		} else {
			for i := 0; i < count; i++ {
				kind, _, op, key, value := src.Entry(i)
				if op == 0 && kind == strKind && key != GDPRToken {
					offset = writeEntryString(buf, offset, key)
					offset = writeEntryString(buf, offset, value)
				}
			}
		}
	}
	if intCount > 0 {
		buf[offset] = byte(InfoIDIntKeyValue)
		binary.BigEndian.PutUint16(buf[offset+1:], uint16(intCount))
		offset += 3
		if useIdx {
			for j := 0; j < intCount; j++ {
				_, id, _, _, value := src.Entry(int(intIdx[j]))
				binary.BigEndian.PutUint16(buf[offset:], id)
				offset = writeEntryString(buf, offset+2, value)
			}
		} else {
			for i := 0; i < count; i++ {
				kind, id, op, _, value := src.Entry(i)
				if op == 0 && kind == intKind {
					binary.BigEndian.PutUint16(buf[offset:], id)
					offset = writeEntryString(buf, offset+2, value)
				}
			}
		}
	}
	for i := range buf[offset:] {
		buf[offset+i] = 0
	}
	return buf[:4], nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func writeEntryString(buf []byte, offset int, value string) int {
	binary.BigEndian.PutUint16(buf[offset:], uint16(len(value)))
	offset += 2
	return offset + copy(buf[offset:], value)
}
