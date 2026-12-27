// Copyright 2025 The Prometheus Authors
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

package zstd

import (
	"bytes"
	"fmt"
	"io"
	"math/rand"
	"runtime"
	"testing"

	kpzstd "github.com/klauspost/compress/zstd"

	prominternal "github.com/prometheus/client_golang/prometheus/promhttp/internal"
)

func TestZstdRegistersWriter(t *testing.T) {
	if prominternal.NewZstdWriter == nil {
		t.Fatal("internal.NewZstdWriter is nil; zstd support not registered")
	}
}

func TestZstdWriterRoundTrip(t *testing.T) {
	if prominternal.NewZstdWriter == nil {
		t.Fatal("internal.NewZstdWriter is nil; zstd support not registered")
	}

	var buf bytes.Buffer
	w, closeFn, err := prominternal.NewZstdWriter(&buf)
	if err != nil {
		t.Fatalf("NewZstdWriter returned error: %v", err)
	}
	if closeFn == nil {
		t.Fatal("closeFn is nil")
	}

	in := []byte("hello zstd")
	if _, err := w.Write(in); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	closeFn()

	r, err := kpzstd.NewReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("zstd NewReader failed: %v", err)
	}
	t.Cleanup(func() { r.Close() })

	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	if !bytes.Equal(out, in) {
		t.Fatalf("round-trip mismatch: got %q, want %q", out, in)
	}
}

func BenchmarkZstdWriter(b *testing.B) {
	sizes := []struct {
		name string
		size int
	}{
		{
			name: "small",
			size: 1 << 10,
		},
		{
			name: "medium",
			size: 64 << 10,
		},
		{
			name: "large",
			size: 1 << 20,
		},
	}

	for _, size := range sizes {
		b.Run("size="+size.name, func(b *testing.B) {
			var buf bytes.Buffer
			copyBuf := make([]byte, 32*1024)

			rnd := rand.New(rand.NewSource(1337))
			in := make([]byte, 0, size.size)
			for i := 0; i < size.size; i += 32 {
				in = fmt.Appendf(in, "my_test_metric_%04d %012d", rnd.Int()%1e4, rnd.Int()%1e12)
			}
			if len(in) < size.size {
				b.Fatalf("input too short: len(in)=%d, expected at least %d", len(in), size.size)
			}
			var r bytes.Reader

			b.ResetTimer()
			b.SetBytes(int64(len(in)))
			b.ReportAllocs()

			for b.Loop() {
				r.Reset(in)
				buf.Reset()

				w, closeFn, err := prominternal.NewZstdWriter(&buf)
				if err != nil {
					b.Fatalf("NewZstdWriter returned error: %v", err)
				}

				n, err := io.CopyBuffer(w, &r, copyBuf)
				closeFn()
				if err != nil {
					b.Fatalf("write failed: %v", err)
				}
				if n != int64(len(in)) {
					b.Fatalf("incomplete write: n=%d, expected=%d", n, len(in))
				}
			}

			runtime.KeepAlive(&buf)
		})
	}
}
