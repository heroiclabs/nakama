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
	"testing"

	"github.com/klauspost/compress/gzhttp"
)

func BenchmarkAPIResponseCompressionGzhttp(b *testing.B) {
	handler := newCompressionBenchmarkHandler()
	b.Run("passthrough", func(b *testing.B) {
		benchmarkCompressionResponse(b, gzhttp.GzipHandler(handler), "")
	})
	b.Run("gzip_accepted", func(b *testing.B) {
		benchmarkCompressionResponse(b, gzhttp.GzipHandler(handler), "gzip")
	})
	b.Run("gzip_min_size_0", func(b *testing.B) {
		wrap, err := gzhttp.NewWrapper(gzhttp.MinSize(0))
		if err != nil {
			b.Fatal(err)
		}
		benchmarkCompressionResponse(b, wrap(handler), "gzip")
	})
}
