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
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// End-to-end: after single-session logout, WebSocket must reject the same JWT using tokenId
// blacklist semantics (see issue #2506). Requires Postgres (TEST_DB_URL or default local nakama DB).
func TestWebSocketRejectsSessionAfterLogout(t *testing.T) {
	runtime, _, err := runtimeWithModules(t, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}

	apiServer, _ := NewAPIServer(t, runtime)
	defer apiServer.Stop()

	conn, client, session, ctx := NewAuthenticatedAPIClient(t, uuid.Must(uuid.NewV4()).String())
	defer conn.Close()

	wsConn, resp, err := dialGameWebSocket(session.Token, "")
	if err != nil {
		if resp != nil {
			t.Fatalf("expected websocket upgrade before logout, got status %d: %v", resp.StatusCode, err)
		}
		t.Fatalf("expected websocket upgrade before logout: %v", err)
	}
	wsConn.CloseNow()

	_, err = client.SessionLogout(ctx, &api.SessionLogoutRequest{
		Token: session.Token,
	})
	if err != nil {
		t.Fatalf("session logout failed: %v", err)
	}

	_, err = client.GetAccount(ctx, &emptypb.Empty{})
	if err == nil {
		t.Fatal("expected GetAccount to fail after session logout")
	}
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated from GetAccount, got %v", err)
	}

	_, resp, err = dialGameWebSocket(session.Token, "")
	if err == nil {
		t.Fatal("expected websocket dial to fail after session logout")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		if resp != nil {
			t.Fatalf("expected websocket HTTP 401 after logout, got status %d: %v", resp.StatusCode, err)
		}
		t.Fatalf("expected websocket HTTP 401 response after logout: %v", err)
	}

	// Query-string token auth must follow the same session cache rules.
	_, resp, err = dialGameWebSocket("", session.Token)
	if err == nil {
		t.Fatal("expected websocket dial with query token to fail after session logout")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		if resp != nil {
			t.Fatalf("expected query-token websocket HTTP 401, got status %d: %v", resp.StatusCode, err)
		}
		t.Fatalf("expected query-token websocket HTTP 401: %v", err)
	}
}

func dialGameWebSocket(bearerToken, queryToken string) (*websocket.Conn, *http.Response, error) {
	wsURL := fmt.Sprintf("ws://127.0.0.1:%d/ws", cfg.GetSocket().Port)
	if queryToken != "" {
		wsURL = fmt.Sprintf("%s?token=%s", wsURL, url.QueryEscape(queryToken))
	}

	header := http.Header{}
	if bearerToken != "" {
		header.Set("Authorization", "Bearer "+bearerToken)
	}

	return websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{HTTPHeader: header})
}

// The handshake response must spell the Sec-WebSocket-* header keys exactly, as some clients match them
// case-sensitively, while the WebSocket library must still find the negotiated subprotocol under the canonical key.
func TestWebSocketHandshakeHeaderCasing(t *testing.T) {
	subprotocolCh := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hijackWriter := &wsHijackResponseWriter{ResponseWriter: w, readBufferSize: 4096, writeBufferSize: 4096}
		conn, err := websocket.Accept(hijackWriter, r, &websocket.AcceptOptions{
			Subprotocols:    []string{"nakama"},
			CompressionMode: websocket.CompressionContextTakeover,
		})
		if err != nil {
			t.Errorf("accept failed: %v", err)
			subprotocolCh <- ""
			return
		}
		subprotocolCh <- conn.Subprotocol()
		conn.CloseNow()
	}))
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set deadline failed: %v", err)
	}

	// A raw request and response, as Go HTTP clients canonicalize the header keys they read.
	if _, err := conn.Write([]byte("GET / HTTP/1.1\r\n" +
		"Host: localhost\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"Sec-WebSocket-Protocol: nakama\r\n" +
		"Sec-WebSocket-Extensions: permessage-deflate\r\n" +
		"\r\n")); err != nil {
		t.Fatalf("write handshake failed: %v", err)
	}

	var lines []string
	reader := bufio.NewReader(conn)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read handshake response failed after %q: %v", lines, err)
		}
		if line == "\r\n" {
			break
		}
		lines = append(lines, strings.TrimSuffix(line, "\r\n"))
	}

	if len(lines) == 0 || lines[0] != "HTTP/1.1 101 Switching Protocols" {
		t.Fatalf("expected 101 response, got %q", lines)
	}
	for _, want := range []string{
		// Accept value for the sample key in RFC 6455 section 1.3.
		"Sec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=",
		"Sec-WebSocket-Protocol: nakama",
		"Sec-WebSocket-Extensions: permessage-deflate",
	} {
		if !slices.Contains(lines[1:], want) {
			t.Errorf("expected header line %q, got %q", want, lines[1:])
		}
	}

	if subprotocol := <-subprotocolCh; subprotocol != "nakama" {
		t.Errorf("expected server-side subprotocol %q, got %q", "nakama", subprotocol)
	}
}
