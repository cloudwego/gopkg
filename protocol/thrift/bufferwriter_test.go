/*
 * Copyright 2024 CloudWeGo Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package thrift

import (
	"testing"

	"github.com/bytedance/gopkg/lang/dirtmake"
	"github.com/cloudwego/gopkg/bufiox"
	"github.com/cloudwego/gopkg/internal/assert"
)

const defaultBinaryWriterBufferSize = 4096

func TestBinaryWriter(t *testing.T) {
	buf := dirtmake.Bytes(0, defaultBinaryWriterBufferSize*2)
	w := NewBufferWriter(bufiox.NewBytesWriter(&buf))
	x := BinaryProtocol{}

	b := x.AppendMessageBegin(nil, "hello", 1, 2)
	_ = w.WriteMessageBegin("hello", 1, 2)

	b = x.AppendFieldBegin(b, 3, 4)
	_ = w.WriteFieldBegin(3, 4)

	b = x.AppendFieldStop(b)
	_ = w.WriteFieldStop()

	b = x.AppendMapBegin(b, 5, 6, 7)
	_ = w.WriteMapBegin(5, 6, 7)

	b = x.AppendListBegin(b, 8, 9)
	_ = w.WriteListBegin(8, 9)

	b = x.AppendSetBegin(b, 10, 11)
	_ = w.WriteSetBegin(10, 11)

	b = x.AppendBinary(b, []byte("12"))
	_ = w.WriteBinary([]byte("12"))

	b = x.AppendString(b, "13")
	_ = w.WriteString("13")

	b = x.AppendBool(b, true)
	b = x.AppendBool(b, false)
	_ = w.WriteBool(true)
	_ = w.WriteBool(false)

	b = x.AppendByte(b, 14)
	_ = w.WriteByte(14)

	b = x.AppendI16(b, 15)
	_ = w.WriteI16(15)

	b = x.AppendI32(b, 16)
	_ = w.WriteI32(16)

	b = x.AppendI64(b, 17)
	_ = w.WriteI64(17)

	b = x.AppendDouble(b, 18.5)
	_ = w.WriteDouble(18.5)

	w.w.Flush()
	w.Recycle()

	assert.BytesEqual(t, b, buf)
}

type countingBytesWriter struct {
	bufiox.Writer
	mallocCalls      int
	writeBinaryCalls int
}

func (w *countingBytesWriter) Malloc(n int) ([]byte, error) {
	w.mallocCalls++
	return w.Writer.Malloc(n)
}

func (w *countingBytesWriter) WriteBinary(b []byte) (int, error) {
	w.writeBinaryCalls++
	return w.Writer.WriteBinary(b)
}

func TestBufferWriterWriteBinaryThreshold(t *testing.T) {
	for _, tc := range []struct {
		name            string
		size            int
		wantMalloc      int
		wantWriteBinary int
	}{
		{"small", 16, 1, 0},
		{"justBelow", nocopyWriteThreshold - 1, 1, 0},
		{"atThreshold", nocopyWriteThreshold, 1, 1},
		{"large", nocopyWriteThreshold + 512, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := make([]byte, tc.size)
			for i := range payload {
				payload[i] = byte(i)
			}
			var out []byte
			cw := &countingBytesWriter{Writer: bufiox.NewBytesWriter(&out)}
			bw := NewBufferWriter(cw)
			if err := bw.WriteBinary(payload); err != nil {
				t.Fatal(err)
			}
			_ = cw.Flush()
			bw.Recycle()
			if cw.mallocCalls != tc.wantMalloc || cw.writeBinaryCalls != tc.wantWriteBinary {
				t.Fatalf("size=%d malloc=%d writeBinary=%d want %d/%d", tc.size, cw.mallocCalls, cw.writeBinaryCalls, tc.wantMalloc, tc.wantWriteBinary)
			}
			want := BinaryProtocol{}.AppendBinary(nil, payload)
			assert.BytesEqual(t, want, out)
		})
	}
	// Empty ReadBinary returns non-nil empty slice.
	empty := BinaryProtocol{}.AppendBinary(nil, nil)
	gotB, l, err := BinaryProtocol{}.ReadBinary(empty)
	if err != nil || l != 4 || gotB == nil || len(gotB) != 0 {
		t.Fatalf("ReadBinary(empty) = %#v, %d, %v", gotB, l, err)
	}
	gotS, l, err := BinaryProtocol{}.ReadString(empty)
	if err != nil || l != 4 || gotS != "" {
		t.Fatalf("ReadString(empty) = %q, %d, %v", gotS, l, err)
	}
}
