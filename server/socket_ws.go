// Copyright 2018 The Nakama Authors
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
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/coder/websocket"
	"github.com/gofrs/uuid/v5"
	"go.uber.org/zap"
	"google.golang.org/protobuf/encoding/protojson"
)

func NewSocketWsAcceptor(logger *zap.Logger, config Config, sessionRegistry SessionRegistry, sessionCache SessionCache, statusRegistry StatusRegistry, matchmaker Matchmaker, tracker Tracker, metrics Metrics, runtime *Runtime, protojsonMarshaler *protojson.MarshalOptions, protojsonUnmarshaler *protojson.UnmarshalOptions, pipeline *Pipeline) func(http.ResponseWriter, *http.Request) {
	readBufferSize := config.GetSocket().ReadBufferSizeBytes
	writeBufferSize := config.GetSocket().WriteBufferSizeBytes

	sessionIdGen := uuid.NewGenWithHWAF(func() (net.HardwareAddr, error) {
		hash := NodeToHash(config.GetName())
		return hash[:], nil
	})

	// This handler will be attached to the API Gateway server.
	return func(w http.ResponseWriter, r *http.Request) {
		// Check format.
		var format SessionFormat
		switch r.URL.Query().Get("format") {
		case "", "json":
			format = SessionFormatJson
		case "protobuf":
			format = SessionFormatProtobuf
		default:
			// Invalid values are rejected.
			http.Error(w, "Invalid format parameter", 400)
			return
		}

		// Check authentication.
		var token string
		if auth := r.Header["Authorization"]; len(auth) >= 1 {
			// Attempt header based authentication.
			const prefix = "Bearer "
			if !strings.HasPrefix(auth[0], prefix) {
				http.Error(w, "Missing or invalid token", http.StatusUnauthorized)
				return
			}
			token = auth[0][len(prefix):]
		} else {
			// Attempt query parameter based authentication.
			token = r.URL.Query().Get("token")
		}
		if token == "" {
			http.Error(w, "Missing or invalid token", http.StatusUnauthorized)
			return
		}
		userID, username, vars, expiry, tokenId, issuedAt, ok := parseToken([]byte(config.GetSession().EncryptionKey), token)
		if !ok || !sessionCache.IsValidSession(userID, expiry, tokenId) {
			http.Error(w, "Missing or invalid token", http.StatusUnauthorized)
			return
		}

		// Extract lang query parameter. Use a default if empty or not present.
		lang := "en"
		if langParam := r.URL.Query().Get("lang"); langParam != "" {
			lang = langParam
		}

		// Upgrade to WebSocket.
		var session *sessionWS
		hijackWriter := &wsHijackResponseWriter{ResponseWriter: w, readBufferSize: readBufferSize, writeBufferSize: writeBufferSize}
		conn, err := websocket.Accept(hijackWriter, r, &websocket.AcceptOptions{
			// Accept connections from any origin, clients authenticate with a session token rather than ambient credentials.
			InsecureSkipVerify: true,
			// Message compression is not negotiated, as before.
			CompressionMode: websocket.CompressionDisabled,
			// Pongs are only read once the session consumes the connection, by which point it has been assigned below.
			OnPongReceived: func(context.Context, []byte) { session.resetKeepAlive() },
		})
		if err != nil {
			// http.Error is invoked automatically from within the Accept function.
			logger.Debug("Could not upgrade to WebSocket", zap.Error(err))
			return
		}

		clientIP, clientPort := extractClientAddressFromRequest(logger, config, r)
		status, _ := strconv.ParseBool(r.URL.Query().Get("status"))
		sessionID := uuid.Must(sessionIdGen.NewV1())
		// Mark the start of the session, and its end once this handler returns, even if it panics.
		metrics.CountWebsocketOpened(1)
		defer metrics.CountWebsocketClosed(1)
		headers := make(map[string][]string, len(r.Header))
		for k, v := range r.Header {
			headers[k] = slices.Clone(v)
		}

		// Wrap the connection for application handling.
		session = NewSessionWS(logger, config, format, sessionID, userID, username, tokenId, headers, vars, expiry, issuedAt, clientIP, clientPort, lang, protojsonMarshaler, protojsonUnmarshaler, conn, hijackWriter.abortConn, sessionRegistry, statusRegistry, matchmaker, tracker, metrics, pipeline, runtime)

		// Add to the session registry.
		sessionRegistry.Add(session)

		// Register initial status tracking and presence(s) for this session.
		statusRegistry.Follow(sessionID, map[uuid.UUID]struct{}{userID: {}})
		if status {
			// Both notification and status presence.
			tracker.TrackMulti(session.Context(), sessionID, []*TrackerOp{
				{
					Stream: PresenceStream{Mode: StreamModeNotifications, Subject: userID},
					Meta:   PresenceMeta{Format: format, Username: username, Hidden: true},
				},
				{
					Stream: PresenceStream{Mode: StreamModeStatus, Subject: userID},
					Meta:   PresenceMeta{Format: format, Username: username, Status: ""},
				},
			}, userID)
		} else {
			// Only notification presence.
			tracker.Track(session.Context(), sessionID, PresenceStream{Mode: StreamModeNotifications, Subject: userID}, userID, PresenceMeta{Format: format, Username: username, Hidden: true})
		}

		if config.GetSession().SingleSocket {
			// Kick any other sockets for this user.
			go sessionRegistry.SingleSession(session.Context(), tracker, userID, sessionID)
		}

		// Allow the server to begin processing incoming messages from this session.
		session.Consume()
	}
}

// wsHijackResponseWriter keeps a reference to the network connection taken over by the WebSocket handshake, and gives
// it buffers of the configured sizes.
//
// The WebSocket library does not expose the connection it hijacks. Holding on to it lets a session abort the connection
// at any time, including during a close handshake, where the library would otherwise only give up once its own fixed
// internal timeouts expire.
type wsHijackResponseWriter struct {
	http.ResponseWriter
	wroteHeader     bool
	readBufferSize  int
	writeBufferSize int

	// The connection to close when aborting. For TLS this is the connection underneath, so an abort never waits to
	// send a TLS close notification to a client that is likely not reading.
	abortConn net.Conn
}

var wsExactHeaderKeys = [...]struct{ canonical, exact string }{
	{"Sec-Websocket-Accept", "Sec-WebSocket-Accept"},
	{"Sec-Websocket-Protocol", "Sec-WebSocket-Protocol"},
	{"Sec-Websocket-Extensions", "Sec-WebSocket-Extensions"},
}

func (w *wsHijackResponseWriter) WriteHeader(statusCode int) {
	var changed bool
	if !w.wroteHeader {
		w.wroteHeader = true
		h := w.Header()

		// Check exact casing on certain header keys.
		for _, headerKey := range wsExactHeaderKeys {
			if vals, ok := h[headerKey.canonical]; ok {
				delete(h, headerKey.canonical)
				// Direct map assignment bypasses CanonicalMIMEHeaderKey
				h[headerKey.exact] = vals
				changed = true
			}
		}
	}

	w.ResponseWriter.WriteHeader(statusCode)

	// If needed, put the canonical keys back in.
	if changed {
		h := w.Header()
		for _, headerKey := range wsExactHeaderKeys {
			if vals, ok := h[headerKey.exact]; ok {
				delete(h, headerKey.exact)
				// Direct map assignment bypasses CanonicalMIMEHeaderKey
				h[headerKey.canonical] = vals
			}
		}
	}
}

func (w *wsHijackResponseWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the original http.ResponseWriter.
func (w *wsHijackResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *wsHijackResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}

	w.abortConn = conn
	if tlsConn, ok := conn.(*tls.Conn); ok {
		w.abortConn = tlsConn.NetConn()
	}

	if brw.Reader.Size() != w.readBufferSize {
		brw.Reader = resizeBufferedReader(brw.Reader, conn, w.readBufferSize)
	}
	// Nothing is left buffered for writing once the handshake response has been flushed during the hijack.
	if brw.Writer.Size() != w.writeBufferSize && brw.Writer.Buffered() == 0 {
		brw.Writer = bufio.NewWriterSize(conn, w.writeBufferSize)
	}

	return conn, brw, nil
}

// resizeBufferedReader returns a reader of the given size over conn, carrying over any bytes the client sent right after
// its handshake request which are already buffered in br. They are moved into the buffer of the new reader itself, as the
// WebSocket library only preserves bytes buffered by the reader it is handed.
func resizeBufferedReader(br *bufio.Reader, conn net.Conn, size int) *bufio.Reader {
	pending := br.Buffered()
	if pending == 0 {
		return bufio.NewReaderSize(conn, size)
	}

	b, _ := br.Peek(pending)
	resized := bufio.NewReaderSize(io.MultiReader(bytes.NewReader(b), conn), max(size, pending))
	// The pending bytes are returned by the first read from the underlying reader, so this never reads from conn.
	if _, err := resized.Peek(pending); err != nil {
		return br
	}
	return resized
}
