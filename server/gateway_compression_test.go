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
	"compress/flate"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
)

func newTestGatewayCompressionHandler(t *testing.T, minSizeBytes int, maxBodySizeBytes int64, next http.HandlerFunc) http.Handler {
	t.Helper()
	handler, err := newGatewayCompressionHandler(minSizeBytes, maxBodySizeBytes, next)
	require.NoError(t, err)
	return handler
}

func gzipBytes(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err := zw.Write(b)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

type closeTrackingBody struct {
	io.Reader
	closed bool
}

func (b *closeTrackingBody) Close() error {
	b.closed = true
	return nil
}

// gatewayRequestBodyHandler reads the request body as the gateway would, and reports the outcome in the response.
type gatewayRequestBodyHandler struct {
	body            []byte
	err             error
	contentEncoding string
}

func (h *gatewayRequestBodyHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.contentEncoding = r.Header.Get("Content-Encoding")
	h.body, h.err = io.ReadAll(r.Body)
	if h.err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func TestGatewayCompressionResponseNegotiation(t *testing.T) {
	body := strings.Repeat(`{"key":"value"}`, 100)
	handler := newTestGatewayCompressionHandler(t, 512, 1024, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	})

	tests := []struct {
		acceptEncoding  string
		contentEncoding string
	}{
		{acceptEncoding: "", contentEncoding: ""},
		{acceptEncoding: "gzip", contentEncoding: "gzip"},
		{acceptEncoding: "zstd", contentEncoding: "zstd"},
		{acceptEncoding: "gzip, zstd", contentEncoding: "zstd"},
		{acceptEncoding: "gzip;q=1.0, zstd;q=0.5", contentEncoding: "gzip"},
		{acceptEncoding: "deflate", contentEncoding: ""},
	}
	for _, tt := range tests {
		t.Run("accept-encoding="+tt.acceptEncoding, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			if tt.acceptEncoding != "" {
				r.Header.Set("Accept-Encoding", tt.acceptEncoding)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)

			assert.Equal(t, http.StatusOK, w.Code)
			assert.Equal(t, tt.contentEncoding, w.Header().Get("Content-Encoding"))
			assert.Contains(t, w.Header().Values("Vary"), "Accept-Encoding")

			var decoded []byte
			var err error
			switch tt.contentEncoding {
			case "gzip":
				var zr *gzip.Reader
				zr, err = gzip.NewReader(w.Body)
				require.NoError(t, err)
				decoded, err = io.ReadAll(zr)
			case "zstd":
				var zr *zstd.Decoder
				zr, err = zstd.NewReader(w.Body)
				require.NoError(t, err)
				defer zr.Close()
				decoded, err = io.ReadAll(zr)
			default:
				decoded, err = io.ReadAll(w.Body)
			}
			require.NoError(t, err)
			assert.Equal(t, body, string(decoded))
		})
	}
}

func TestGatewayCompressionMinSize(t *testing.T) {
	for _, size := range []int{511, 512} {
		body := strings.Repeat("a", size)
		handler := newTestGatewayCompressionHandler(t, 512, 1024, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		})

		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("Accept-Encoding", "gzip")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)

		assert.Contains(t, w.Header().Values("Vary"), "Accept-Encoding")
		if size < 512 {
			assert.Empty(t, w.Header().Get("Content-Encoding"))
			assert.Equal(t, body, w.Body.String())
		} else {
			assert.Equal(t, "gzip", w.Header().Get("Content-Encoding"))
		}
	}
}

func TestGatewayCompressionRequestDecompression(t *testing.T) {
	body := []byte(`{"key":"value"}`)
	next := &gatewayRequestBodyHandler{}
	handler := newTestGatewayCompressionHandler(t, 512, 1024, next.ServeHTTP)

	trackingBody := &closeTrackingBody{Reader: bytes.NewReader(gzipBytes(t, body))}
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.Body = trackingBody
	r.Header.Set("Content-Encoding", "gzip")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)

	assert.Equal(t, http.StatusOK, w.Code)
	require.NoError(t, next.err)
	assert.Equal(t, body, next.body)
	assert.Empty(t, next.contentEncoding)
	// Closing the decompressed body is what returns its decompressor to the pool.
	assert.True(t, trackingBody.closed)
}

func TestGatewayCompressionRequestSizeLimits(t *testing.T) {
	const maxBodySizeBytes = 64 * 1024

	tests := []struct {
		name            string
		body            []byte
		contentEncoding string
	}{
		{
			name: "uncompressed body over limit",
			body: bytes.Repeat([]byte("a"), maxBodySizeBytes+1),
		},
		{
			// Compresses to far less than the limit, and is only cut off once decompressed.
			name:            "gzip bomb",
			body:            gzipBytes(t, make([]byte, 10*1024*1024)),
			contentEncoding: "gzip",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			next := &gatewayRequestBodyHandler{}
			handler := newTestGatewayCompressionHandler(t, 512, maxBodySizeBytes, next.ServeHTTP)

			r := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(tt.body))
			if tt.contentEncoding != "" {
				r.Header.Set("Content-Encoding", tt.contentEncoding)
				require.Less(t, len(tt.body), maxBodySizeBytes)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)

			assert.Equal(t, http.StatusBadRequest, w.Code)
			maxBytesErr, ok := errors.AsType[*http.MaxBytesError](next.err)
			require.True(t, ok, "expected *http.MaxBytesError, got %v", next.err)
			assert.EqualValues(t, maxBodySizeBytes, maxBytesErr.Limit)
			assert.LessOrEqual(t, len(next.body), maxBodySizeBytes)
		})
	}
}

func TestGatewayCompressionMalformedGzipRequest(t *testing.T) {
	validGzip := gzipBytes(t, bytes.Repeat([]byte(`{"key":"value"}`), 10))
	tests := []struct {
		name string
		body []byte
	}{
		{name: "not gzip", body: []byte("not gzip data")},
		{name: "truncated gzip", body: validGzip[:len(validGzip)/2]},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			next := &gatewayRequestBodyHandler{}
			handler := newTestGatewayCompressionHandler(t, 512, 1024, next.ServeHTTP)

			r := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(tt.body))
			r.Header.Set("Content-Encoding", "gzip")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)

			require.Error(t, next.err)
			_, isMaxBytesErr := errors.AsType[*http.MaxBytesError](next.err)
			assert.False(t, isMaxBytesErr)
		})
	}
}

func TestGatewayCompressionDeflateRequestNotDecoded(t *testing.T) {
	var buf bytes.Buffer
	fw, err := flate.NewWriter(&buf, flate.DefaultCompression)
	require.NoError(t, err)
	_, err = fw.Write([]byte(`{"key":"value"}`))
	require.NoError(t, err)
	require.NoError(t, fw.Close())
	deflated := buf.Bytes()

	next := &gatewayRequestBodyHandler{}
	handler := newTestGatewayCompressionHandler(t, 512, 1024, next.ServeHTTP)

	r := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(deflated))
	r.Header.Set("Content-Encoding", "deflate")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)

	require.NoError(t, next.err)
	assert.Equal(t, "deflate", next.contentEncoding)
	assert.Equal(t, deflated, next.body)
}

func TestRpcFuncHttpRequestBodyErrors(t *testing.T) {
	const maxBodySizeBytes = 64 * 1024
	testConfig := NewConfig(zap.NewNop())
	var rpcCalled bool
	s := &ApiServer{
		logger: zap.NewNop(),
		config: testConfig,
		runtime: &Runtime{rpcFunctions: map[string]RuntimeRpcFunction{
			"test": func(ctx context.Context, headers, queryParams map[string][]string, traceID, userID, username string, vars map[string]string, expiry int64, sessionID, clientIP, clientPort, lang, payload string) (string, error, codes.Code) {
				rpcCalled = true
				return payload, nil, codes.OK
			},
		}},
		metrics: metrics,
	}
	router := mux.NewRouter()
	router.HandleFunc("/v2/rpc/{id:.*}", s.RpcFuncHttp).Methods(http.MethodPost)
	handler := newTestGatewayCompressionHandler(t, 512, maxBodySizeBytes, router.ServeHTTP)

	validGzip := gzipBytes(t, []byte(`"payload"`))
	tests := []struct {
		name         string
		body         []byte
		wantCode     int
		wantResponse []byte
	}{
		{name: "valid gzip", body: validGzip, wantCode: http.StatusOK, wantResponse: []byte(`{"payload":"payload"}`)},
		{name: "malformed gzip", body: []byte("not gzip data"), wantCode: http.StatusBadRequest, wantResponse: requestBodyInvalidBytes},
		{name: "truncated gzip", body: validGzip[:len(validGzip)/2], wantCode: http.StatusBadRequest, wantResponse: requestBodyInvalidBytes},
		{name: "gzip bomb", body: gzipBytes(t, make([]byte, 10*1024*1024)), wantCode: http.StatusBadRequest, wantResponse: requestBodyTooLargeBytes},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Less(t, len(tt.body), maxBodySizeBytes)
			rpcCalled = false
			r := httptest.NewRequest(http.MethodPost, "/v2/rpc/test?http_key="+testConfig.GetRuntime().HTTPKey, bytes.NewReader(tt.body))
			r.Header.Set("Content-Encoding", "gzip")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)

			assert.Equal(t, tt.wantCode, w.Code)
			assert.Equal(t, string(tt.wantResponse), w.Body.String())
			assert.Equal(t, tt.wantCode == http.StatusOK, rpcCalled)
		})
	}
}
