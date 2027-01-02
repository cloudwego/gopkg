// Copyright 2024 CloudWeGo Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package ttheader

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"

	"github.com/cloudwego/gopkg/bufiox"
)

const (
	// MagicMask is bit mask for checking version.
	MagicMask = 0xffff0000
)

// DecodeParam is used to return the ttheader info after decoding.
type DecodeParam struct {
	// Flags is used to set up header flags, default is 0.
	Flags HeaderFlags

	// SeqID is used to set up sequence id of a request/response.
	// MUST be unique for each request/response.
	SeqID int32

	// ProtocolID is used to set up protocol id of a request/response.
	// Default is ProtocolIDThriftBinary.
	ProtocolID ProtocolID

	// IntInfo is used to set up int key-value info into InfoIDIntKeyValue.
	// You can refer to metakey.go for more details.
	IntInfo map[uint16]string

	// StrInfo is used to set up string key-value info into InfoIDKeyValue.
	// You can refer to metakey.go for more details.
	StrInfo map[string]string

	// HeaderLen is used to set up header length of a request/response.
	HeaderLen int

	// PayloadLen is used to set up payload length of a request/response.
	PayloadLen int
}

// DecodeFromBytes decodes ttheader param from bytes.
func DecodeFromBytes(ctx context.Context, bs []byte) (param DecodeParam, err error) {
	in := bufiox.NewBytesReader(bs)
	param, err = Decode(ctx, in)
	_ = in.Release(nil)
	return
}

// Decode decodes ttheader param from bufiox.Reader.
func Decode(ctx context.Context, in bufiox.Reader) (param DecodeParam, err error) {
	return DecodeInto(ctx, in, nil, nil)
}

func DecodeInto(ctx context.Context, in bufiox.Reader, intInfo map[uint16]string, strInfo map[string]string) (param DecodeParam, err error) {
	return decodeInto(ctx, in, intInfo, strInfo, nil, nil)
}

func decodeInto(ctx context.Context, in bufiox.Reader, intInfo map[uint16]string, strInfo map[string]string, sink HeaderSink, block HeaderBlockSink) (param DecodeParam, err error) {
	var headerMeta []byte
	headerMeta, err = in.Next(TTHeaderMetaSize)
	if err != nil {
		return
	}
	if !IsTTHeader(headerMeta) {
		err = fmt.Errorf("not TTHeader protocol (first4Bytes=%#x, second4Bytes=%#x)", headerMeta[:4], headerMeta[4:8])
		return
	}
	totalLen := Bytes2Uint32NoCheck(headerMeta[:Size32])
	flags := HeaderFlags(Bytes2Uint16NoCheck(headerMeta[Size16*3:]))
	seqID := int32(Bytes2Uint32NoCheck(headerMeta[Size32*2 : Size32*3]))
	// avoid uint16 * 4 overflow, using uint32 to convert the result of Bytes2Uint16NoCheck
	headerInfoSize := uint32(Bytes2Uint16NoCheck(headerMeta[Size32*3:TTHeaderMetaSize])) * 4
	return decodeInfo(ctx, in, totalLen, flags, seqID, headerInfoSize, intInfo, strInfo, sink, block)
}

// decodeInfo parses the variable header-info section after the fixed 14 B
// prefix has already been consumed. The caller supplies the prefix fields;
// this keeps the native ingress fast path from reading the same bytes twice.
func decodeInfo(ctx context.Context, in bufiox.Reader, totalLen uint32, flags HeaderFlags, seqID int32, headerInfoSize uint32, intInfo map[uint16]string, strInfo map[string]string, sink HeaderSink, block HeaderBlockSink) (param DecodeParam, err error) {
	param.Flags = flags
	param.SeqID = seqID
	if headerInfoSize > MaxHeaderSize || headerInfoSize < 2 {
		err = fmt.Errorf("invalid header length[%d]", headerInfoSize)
		return
	}

	var headerInfo []byte
	var inBlock bool
	if reader, ok := block.(interface {
		ReadHeaderInfo(bufiox.Reader, int) ([]byte, error)
	}); ok {
		headerInfo, err = reader.ReadHeaderInfo(in, int(headerInfoSize))
		if err != nil {
			return
		}
		if headerInfo != nil && len(headerInfo) != int(headerInfoSize) {
			err = fmt.Errorf("invalid header info length[%d], expect[%d]", len(headerInfo), headerInfoSize)
			return
		}
		inBlock = headerInfo != nil
	}
	if !inBlock {
		if headerInfo, err = in.Next(int(headerInfoSize)); err != nil {
			return
		}
	}
	param.ProtocolID = ProtocolID(headerInfo[0])
	if err = checkProtocolID(headerInfo[0]); err != nil {
		return
	}
	hdIdx := 2
	transformIDNum := int(headerInfo[1])
	if int(headerInfoSize)-hdIdx < transformIDNum {
		err = fmt.Errorf("need read %d transformIDs, but not enough", transformIDNum)
		return
	}
	// The transform ids are validated for bounds but not consumed by this
	// decoder; skip them without allocating a scratch slice per request.
	hdIdx += transformIDNum

	if block == nil || !block.DecodeHeaderBlock(headerInfo, hdIdx) {
		if inBlock {
			// The generic sink can overwrite its block as it replays the fields.
			headerInfo = append([]byte(nil), headerInfo...)
		}
		rawSink, _ := sink.(RawHeaderSink)
		param.IntInfo, param.StrInfo, err = readKVInfo(hdIdx, headerInfo, intInfo, strInfo, sink, rawSink)
		if err != nil {
			err = fmt.Errorf("ttHeader read kv info failed, %s, headerInfo=%#x", err.Error(), headerInfo)
			return
		}
	}

	param.HeaderLen = int(uint32(headerInfoSize) + TTHeaderMetaSize)
	param.PayloadLen = int(totalLen) + Size32 - param.HeaderLen
	return
}

/**
 * +------------------------------------------------------------+
 * |                  4Byte                 |       2Byte       |
 * +------------------------------------------------------------+
 * |   			     Length			    	|   HEADER MAGIC    |
 * +------------------------------------------------------------+
 */

func IsTTHeader(flagBuf []byte) bool {
	return binary.BigEndian.Uint32(flagBuf[Size32:])&MagicMask == TTHeaderMagic
}

func readKVInfo(idx int, buf []byte, intInfo map[uint16]string, strInfo map[string]string, sink HeaderSink, raw RawHeaderSink) (intKVMap map[uint16]string, strKVMap map[string]string, err error) {
	intKVMap, strKVMap = intInfo, strInfo
	for {
		var infoID uint8
		infoID, err = Bytes2Uint8(buf, idx)
		idx++
		if err != nil {
			// this is the last field, read until there is no more padding
			if err == io.EOF {
				err = nil
			}
			return
		}
		switch InfoIDType(infoID) {
		case InfoIDPadding:
			continue
		case InfoIDKeyValue:
			if strKVMap == nil && sink == nil {
				strKVMap = make(map[string]string)
			}
			_, err = readStrKVInfo(&idx, buf, strKVMap, sink, raw)
			if err != nil {
				return
			}
		case InfoIDIntKeyValue:
			if intKVMap == nil && sink == nil {
				intKVMap = make(map[uint16]string)
			}
			_, err = readIntKVInfo(&idx, buf, intKVMap, sink, raw)
			if err != nil {
				return
			}
		case InfoIDACLToken:
			if strKVMap == nil && sink == nil {
				strKVMap = make(map[string]string)
			}
			if err = readACLToken(&idx, buf, strKVMap, sink, raw); err != nil {
				return
			}
		default:
			err = fmt.Errorf("invalid infoIDType[%#x]", infoID)
			return
		}
	}
}

func readIntKVInfo(idx *int, buf []byte, info map[uint16]string, sink HeaderSink, raw RawHeaderSink) (has bool, err error) {
	kvSize, err := Bytes2Uint16(buf, *idx)
	*idx += 2
	if err != nil {
		return false, fmt.Errorf("error reading int kv info size: %s", err.Error())
	}
	if kvSize <= 0 {
		return false, nil
	}
	if batchSink, ok := raw.(BatchRawHeaderSink); ok {
		batchSink.BeginIntBatch()
		defer batchSink.EndIntBatch()
		for i := uint16(0); i < kvSize; i++ {
			key, err := Bytes2Uint16(buf, *idx)
			*idx += 2
			if err != nil {
				return false, fmt.Errorf("error reading int kv info: %s", err.Error())
			}
			val, n, err := ReadString2BLenRaw(buf, *idx)
			*idx += n
			if err != nil {
				return false, fmt.Errorf("error reading int kv info: %s", err.Error())
			}
			batchSink.AddIntRaw(key, val)
		}
		return true, nil
	}
	if raw != nil {
		for i := uint16(0); i < kvSize; i++ {
			key, err := Bytes2Uint16(buf, *idx)
			*idx += 2
			if err != nil {
				return false, fmt.Errorf("error reading int kv info: %s", err.Error())
			}
			val, n, err := ReadString2BLenRaw(buf, *idx)
			*idx += n
			if err != nil {
				return false, fmt.Errorf("error reading int kv info: %s", err.Error())
			}
			raw.SetIntRaw(key, val)
		}
		return true, nil
	}
	if sink != nil {
		for i := uint16(0); i < kvSize; i++ {
			key, err := Bytes2Uint16(buf, *idx)
			*idx += 2
			if err != nil {
				return false, fmt.Errorf("error reading int kv info: %s", err.Error())
			}
			val, n, err := ReadString2BLen(buf, *idx)
			*idx += n
			if err != nil {
				return false, fmt.Errorf("error reading int kv info: %s", err.Error())
			}
			sink.SetInt(key, val)
		}
		return true, nil
	}
	for i := uint16(0); i < kvSize; i++ {
		key, err := Bytes2Uint16(buf, *idx)
		*idx += 2
		if err != nil {
			return false, fmt.Errorf("error reading int kv info: %s", err.Error())
		}
		val, n, err := ReadString2BLen(buf, *idx)
		*idx += n
		if err != nil {
			return false, fmt.Errorf("error reading int kv info: %s", err.Error())
		}
		info[key] = val
	}
	return true, nil
}

func readStrKVInfo(idx *int, buf []byte, info map[string]string, sink HeaderSink, raw RawHeaderSink) (has bool, err error) {
	kvSize, err := Bytes2Uint16(buf, *idx)
	*idx += 2
	if err != nil {
		return false, fmt.Errorf("error reading str kv info size: %s", err.Error())
	}
	if kvSize <= 0 {
		return false, nil
	}
	if batchSink, ok := raw.(BatchRawStrHeaderSink); ok {
		batchSink.BeginStrBatch(int(kvSize))
		defer batchSink.EndStrBatch()
		for i := uint16(0); i < kvSize; i++ {
			key, n, err := ReadString2BLenRaw(buf, *idx)
			*idx += n
			if err != nil {
				return false, fmt.Errorf("error reading str kv info: %s", err.Error())
			}
			val, n, err := ReadString2BLenRaw(buf, *idx)
			*idx += n
			if err != nil {
				return false, fmt.Errorf("error reading str kv info: %s", err.Error())
			}
			batchSink.AddStrRaw(key, val)
		}
		return true, nil
	}
	if raw != nil {
		for i := uint16(0); i < kvSize; i++ {
			key, n, err := ReadString2BLenRaw(buf, *idx)
			*idx += n
			if err != nil {
				return false, fmt.Errorf("error reading str kv info: %s", err.Error())
			}
			val, n, err := ReadString2BLenRaw(buf, *idx)
			*idx += n
			if err != nil {
				return false, fmt.Errorf("error reading str kv info: %s", err.Error())
			}
			raw.SetStringRaw(key, val)
		}
		return true, nil
	}
	if sink != nil {
		for i := uint16(0); i < kvSize; i++ {
			key, n, err := ReadString2BLen(buf, *idx)
			*idx += n
			if err != nil {
				return false, fmt.Errorf("error reading str kv info: %s", err.Error())
			}
			val, n, err := ReadString2BLen(buf, *idx)
			*idx += n
			if err != nil {
				return false, fmt.Errorf("error reading str kv info: %s", err.Error())
			}
			sink.SetString(key, val)
		}
		return true, nil
	}
	for i := uint16(0); i < kvSize; i++ {
		key, n, err := ReadString2BLen(buf, *idx)
		*idx += n
		if err != nil {
			return false, fmt.Errorf("error reading str kv info: %s", err.Error())
		}
		val, n, err := ReadString2BLen(buf, *idx)
		*idx += n
		if err != nil {
			return false, fmt.Errorf("error reading str kv info: %s", err.Error())
		}
		info[key] = val
	}
	return true, nil
}

// readACLToken reads acl token
func readACLToken(idx *int, buf []byte, info map[string]string, sink HeaderSink, raw RawHeaderSink) error {
	var val string
	var valRaw []byte
	var n int
	var err error
	if raw != nil {
		valRaw, n, err = ReadString2BLenRaw(buf, *idx)
	} else {
		val, n, err = ReadString2BLen(buf, *idx)
	}
	*idx += n
	if err != nil {
		return fmt.Errorf("error reading acl token: %s", err.Error())
	}
	if raw != nil {
		raw.SetStringRaw(gdprTokenBytes, valRaw)
	} else if sink == nil {
		info[GDPRToken] = val
	} else {
		sink.SetString(GDPRToken, val)
	}
	return nil
}

// protoID just for ttheader
var gdprTokenBytes = []byte(GDPRToken)

func checkProtocolID(protoID uint8) error {
	switch protoID {
	case uint8(ProtocolIDThriftBinary):
	case uint8(ProtocolIDKitexProtobuf):
	case uint8(ProtocolIDThriftCompactV2):
		// just for compatibility
	case uint8(ProtocolIDThriftStruct):
	case uint8(ProtocolIDProtobufStruct):
	default:
		return fmt.Errorf("unsupported ProtocolID[%d]", protoID)
	}
	return nil
}
