// Copyright 2026 The Nakama Authors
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

package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/klauspost/compress/gzhttp"
	"github.com/xi2/httpgzip"
)

// This writer keeps recorder header snapshots and buffer growth out of the measurement.
type compressionBenchmarkWriter struct {
	bytes.Buffer
	header http.Header
}

func (w *compressionBenchmarkWriter) Header() http.Header { return w.header }
func (*compressionBenchmarkWriter) WriteHeader(int)       {}

const compressionBenchmarkPayload = `{"owner_id":"00000000-0000-4000-8000-000000000001","username":"player-01","score":10,"rank":1,"metadata":{"region":"us-east-1"}}`

func BenchmarkAPIResponseCompression(b *testing.B) {
	payload := []byte(compressionBenchmarkPayload)
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	})
	for _, tc := range []struct {
		name       string
		encoding   string
		middleware string
	}{
		{name: "bare"},
		{name: "nakama/passthrough", middleware: "nakama"},
		{name: "nakama/gzip", encoding: "gzip", middleware: "nakama"},
		{name: "satori/passthrough", middleware: "satori"},
		{name: "satori/gzip_skipped_size", encoding: "gzip", middleware: "satori"},
		{name: "satori/gzip", encoding: "gzip, identity;q=0", middleware: "satori"},
		{name: "gzhttp/passthrough", middleware: "gzhttp"},
		{name: "gzhttp/gzip_skipped_size", encoding: "gzip", middleware: "gzhttp"},
		{name: "gzhttp/gzip", encoding: "gzip", middleware: "gzhttp_min_size_0"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var h http.Handler = handler
			switch tc.middleware {
			case "nakama":
				h = compressHandler(h)
			case "satori":
				h = httpgzip.NewHandler(h, nil)
			case "gzhttp":
				h = gzhttp.GzipHandler(h)
			case "gzhttp_min_size_0":
				wrap, err := gzhttp.NewWrapper(gzhttp.MinSize(0))
				if err != nil {
					b.Fatal(err)
				}
				h = wrap(h)
			}
			benchmarkCompressionResponse(b, h, tc.encoding)
		})
	}
}

func benchmarkCompressionResponse(b *testing.B, h http.Handler, encoding string) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	accept := []string{encoding}
	w := &compressionBenchmarkWriter{header: http.Header{"Content-Type": {"application/json"}}}
	w.Grow(len(compressionBenchmarkPayload) + 64)
	for b.Loop() {
		clear(w.header)
		w.Reset()
		if encoding != "" {
			// Nakama removes this header on the compressed path.
			r.Header["Accept-Encoding"] = accept
		}
		h.ServeHTTP(w, r)
	}
}
