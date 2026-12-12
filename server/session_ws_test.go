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
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/rtapi"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

type sessionWSTestMatchmaker struct {
	Matchmaker
	removeSessionAllCalls atomic.Int32
	// Called when a closing session removes its matchmaker tickets, if set.
	onRemoveSessionAll atomic.Pointer[func()]
}

func (m *sessionWSTestMatchmaker) RemoveSessionAll(string) error {
	m.removeSessionAllCalls.Add(1)
	if fn := m.onRemoveSessionAll.Load(); fn != nil {
		(*fn)()
	}
	return nil
}

type sessionWSTestServer struct {
	url             string
	config          Config
	sessionRegistry SessionRegistry
	matchmaker      *sessionWSTestMatchmaker
	ended           chan string
}

// newSessionWSTestServer serves the real WebSocket acceptor, with no database, for a single authenticated user.
func newSessionWSTestServer(t *testing.T, configure func(*SocketConfig)) *sessionWSTestServer {
	t.Helper()
	return newSessionWSTestServerWithRpcs(t, configure, nil)
}

// newSessionWSTestServerWithRpcs is newSessionWSTestServer with the given runtime RPC functions registered.
func newSessionWSTestServerWithRpcs(t *testing.T, configure func(*SocketConfig), rpcs map[string]RuntimeRpcFunction) *sessionWSTestServer {
	t.Helper()

	config := NewConfig(logger)
	if configure != nil {
		configure(config.GetSocket())
	}

	ended := make(chan string, 4)
	rt := &Runtime{
		rpcFunctions: rpcs,
		eventFunctions: &RuntimeEventFunctions{
			sessionEndFunction: func(_ context.Context, _, _ string, _ map[string][]string, _ map[string]string, _ int64, _, _, _, _ string, _ int64, reason string) {
				ended <- reason
			},
		},
	}

	sessionRegistry := NewLocalSessionRegistry(metrics)
	sessionCache := NewLocalSessionCache(config.GetSession().TokenExpirySec, config.GetSession().RefreshTokenExpirySec)
	statusRegistry := NewLocalStatusRegistry(logger, config, sessionRegistry, protojsonMarshaler)
	t.Cleanup(statusRegistry.Stop)
	tracker := &testTracker{}
	matchmaker := &sessionWSTestMatchmaker{}
	pipeline := NewPipeline(logger, config, nil, protojsonMarshaler, protojsonUnmarshaler, sessionRegistry, statusRegistry, nil, nil, nil, tracker, &testMessageRouter{}, rt, metrics)

	acceptor := NewSocketWsAcceptor(logger, config, sessionRegistry, sessionCache, statusRegistry, matchmaker, tracker, metrics, rt, protojsonMarshaler, protojsonUnmarshaler, pipeline)
	srv := httptest.NewServer(http.HandlerFunc(acceptor))
	t.Cleanup(srv.Close)

	userID := uuid.Must(uuid.NewV4())
	tokenID := uuid.Must(uuid.NewV4()).String()
	token, exp := generateToken(config, tokenID, time.Now().Unix(), userID.String(), "sessionwstest", nil)
	sessionCache.Add(userID, exp, tokenID, 0, "")

	return &sessionWSTestServer{
		url:             "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?token=" + url.QueryEscape(token),
		config:          config,
		sessionRegistry: sessionRegistry,
		matchmaker:      matchmaker,
		ended:           ended,
	}
}

func (s *sessionWSTestServer) dial(t *testing.T, query string, opts *websocket.DialOptions) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.Dial(t.Context(), s.url+query, opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn
}

// session returns the server side session, once the acceptor has registered it.
func (s *sessionWSTestServer) session(t *testing.T) Session {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var found Session
		s.sessionRegistry.Range(func(session Session) bool {
			found = session
			return false
		})
		if found != nil {
			return found
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("session was not registered")
	return nil
}

// waitEnded returns the reason reported by the session end event.
func (s *sessionWSTestServer) waitEnded(t *testing.T) string {
	t.Helper()
	select {
	case reason := <-s.ended:
		return reason
	case <-time.After(10 * time.Second):
		t.Fatal("session did not end")
		return ""
	}
}

func TestSessionWSRoundTrip(t *testing.T) {
	testCases := []struct {
		name            string
		format          string
		messageType     websocket.MessageType
		readBufferSize  int
		writeBufferSize int
	}{
		{name: "json", format: "json", messageType: websocket.MessageText, readBufferSize: 4096, writeBufferSize: 4096},
		{name: "protobuf", format: "protobuf", messageType: websocket.MessageBinary, readBufferSize: 4096, writeBufferSize: 4096},
		{name: "resized buffers", format: "json", messageType: websocket.MessageText, readBufferSize: 512, writeBufferSize: 256},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			server := newSessionWSTestServer(t, func(c *SocketConfig) {
				c.ReadBufferSizeBytes = tc.readBufferSize
				c.WriteBufferSizeBytes = tc.writeBufferSize
			})
			conn := server.dial(t, "&format="+tc.format, nil)

			encode := func(envelope *rtapi.Envelope) []byte {
				var data []byte
				var err error
				if tc.format == "protobuf" {
					data, err = proto.Marshal(envelope)
				} else {
					data, err = protojsonMarshaler.Marshal(envelope)
				}
				require.NoError(t, err)
				return data
			}
			decode := func(data []byte) *rtapi.Envelope {
				envelope := &rtapi.Envelope{}
				if tc.format == "protobuf" {
					require.NoError(t, proto.Unmarshal(data, envelope))
				} else {
					require.NoError(t, protojsonUnmarshaler.Unmarshal(data, envelope))
				}
				return envelope
			}

			// Enough messages to pass the ping backoff threshold, with sizes either side of the socket buffer sizes.
			for i := range 50 {
				cid := strconv.Itoa(i)
				if i%2 == 1 {
					cid += strings.Repeat("x", 2048)
				}
				require.NoError(t, conn.Write(t.Context(), tc.messageType, encode(&rtapi.Envelope{Cid: cid, Message: &rtapi.Envelope_Ping{Ping: &rtapi.Ping{}}})))

				messageType, data, err := conn.Read(t.Context())
				require.NoError(t, err)
				require.Equal(t, tc.messageType, messageType)
				response := decode(data)
				assert.Equal(t, cid, response.Cid)
				assert.NotNil(t, response.GetPong())
			}

			require.NoError(t, conn.Close(websocket.StatusNormalClosure, ""))
			assert.Empty(t, server.waitEnded(t), "a normal client close is not an error")
		})
	}
}

func TestSessionWSClosesWithReason(t *testing.T) {
	testCases := []struct {
		name        string
		configure   func(*SocketConfig)
		messageType websocket.MessageType
		payload     []byte
		closeCode   websocket.StatusCode
		reason      string
	}{
		{
			name:        "unexpected message type",
			messageType: websocket.MessageBinary,
			payload:     []byte{1, 2, 3},
			closeCode:   websocket.StatusNormalClosure,
			reason:      "received unexpected WebSocket message type",
		},
		{
			name:        "malformed payload",
			messageType: websocket.MessageText,
			payload:     []byte("not json"),
			closeCode:   websocket.StatusNormalClosure,
			reason:      "received malformed payload",
		},
		{
			name:        "message too big",
			configure:   func(c *SocketConfig) { c.MaxMessageSizeBytes = 128 },
			messageType: websocket.MessageText,
			payload:     bytes.Repeat([]byte("x"), 1024),
			closeCode:   websocket.StatusMessageTooBig,
			reason:      "message too big",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			server := newSessionWSTestServer(t, tc.configure)
			conn := server.dial(t, "", nil)

			require.NoError(t, conn.Write(t.Context(), tc.messageType, tc.payload))
			_, _, err := conn.Read(t.Context())
			var closeErr websocket.CloseError
			require.ErrorAs(t, err, &closeErr)
			assert.Equal(t, tc.closeCode, closeErr.Code)

			assert.Contains(t, server.waitEnded(t), tc.reason)
		})
	}
}

func TestSessionWSKeepAlive(t *testing.T) {
	server := newSessionWSTestServer(t, func(c *SocketConfig) {
		c.PingPeriodMs = 50
		c.PongWaitMs = 200
	})

	var pings atomic.Int32
	conn := server.dial(t, "", &websocket.DialOptions{
		OnPingReceived: func(context.Context, []byte) bool {
			pings.Add(1)
			return true
		},
	})
	// Keep reading, which answers pings, without sending any messages.
	conn.CloseRead(t.Context())

	time.Sleep(time.Second)
	select {
	case reason := <-server.ended:
		t.Fatalf("session ended while the client answered pings: %q", reason)
	default:
	}
	assert.GreaterOrEqual(t, pings.Load(), int32(3))

	require.NoError(t, conn.Close(websocket.StatusNormalClosure, ""))
	assert.Empty(t, server.waitEnded(t))
}

func TestSessionWSPongTimeout(t *testing.T) {
	server := newSessionWSTestServer(t, func(c *SocketConfig) {
		c.PingPeriodMs = 50
		c.PongWaitMs = 200
	})
	// Never read, so pings are never answered.
	server.dial(t, "", nil)

	start := time.Now()
	assert.Equal(t, errSessionWSPongTimeout.Error(), server.waitEnded(t))
	assert.GreaterOrEqual(t, time.Since(start), 150*time.Millisecond)
}

func TestSessionWSWriteTimeout(t *testing.T) {
	server := newSessionWSTestServer(t, func(c *SocketConfig) {
		c.WriteWaitMs = 200
		c.PingPeriodMs = 15_000
		c.PongWaitMs = 30_000
		c.OutgoingQueueSize = 1024
	})
	// Never read, so writes stall once the network buffers are full.
	server.dial(t, "", nil)
	session := server.session(t)

	payload := make([]byte, 1<<20)
	for range 256 {
		if err := session.SendBytes(payload, true); err != nil {
			break
		}
	}

	assert.Equal(t, errSessionWSWriteTimeout.Error(), server.waitEnded(t))
}

func TestSessionWSServerCloseHandshake(t *testing.T) {
	server := newSessionWSTestServer(t, func(c *SocketConfig) {
		c.CloseAckWaitMs = 5_000
	})
	conn := server.dial(t, "", nil)
	session := server.session(t)

	type readResult struct {
		messages [][]byte
		err      error
	}
	readDone := make(chan readResult, 1)
	go func() {
		var result readResult
		for {
			_, data, err := conn.Read(context.Background())
			if err != nil {
				result.err = err
				readDone <- result
				return
			}
			result.messages = append(result.messages, data)
		}
	}()

	start := time.Now()
	require.NoError(t, server.sessionRegistry.Disconnect(t.Context(), session.ID(), true))
	assert.Less(t, time.Since(start), time.Second, "close should complete as soon as the client acknowledges it")

	result := <-readDone
	require.Len(t, result.messages, 1, "final envelope must be delivered before the close message")
	envelope := &rtapi.Envelope{}
	require.NoError(t, protojsonUnmarshaler.Unmarshal(result.messages[0], envelope))
	require.Len(t, envelope.GetNotifications().GetNotifications(), 1)
	assert.Equal(t, "banned", envelope.GetNotifications().GetNotifications()[0].Subject)

	var closeErr websocket.CloseError
	require.ErrorAs(t, result.err, &closeErr)
	assert.Equal(t, websocket.StatusNormalClosure, closeErr.Code)
	assert.Equal(t, "server-side session disconnect", closeErr.Reason)

	assert.Equal(t, "server-side session disconnect", server.waitEnded(t))
}

func TestSessionWSCloseAckTimeout(t *testing.T) {
	server := newSessionWSTestServer(t, func(c *SocketConfig) {
		c.CloseAckWaitMs = 200
	})
	// Never read, so the close message is never acknowledged.
	server.dial(t, "", nil)
	session := server.session(t)

	start := time.Now()
	session.Close("server close", runtime.PresenceReasonDisconnect)
	elapsed := time.Since(start)
	assert.GreaterOrEqual(t, elapsed, 150*time.Millisecond)
	assert.Less(t, elapsed, 2*time.Second, "close must be bounded by the configured close ack wait")

	assert.Equal(t, "server close", server.waitEnded(t))
}

func TestSessionWSCloseAckWaitCapped(t *testing.T) {
	testCases := []struct {
		name         string
		closeAckWait int
		expected     time.Duration
	}{
		{name: "below cap", closeAckWait: 200, expected: 200 * time.Millisecond},
		{name: "at cap", closeAckWait: 5_000, expected: 5 * time.Second},
		{name: "above cap", closeAckWait: 60_000, expected: 5 * time.Second},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			server := newSessionWSTestServer(t, func(c *SocketConfig) {
				c.CloseAckWaitMs = tc.closeAckWait
			})
			server.dial(t, "", nil)
			session, ok := server.session(t).(*sessionWS)
			require.True(t, ok)
			assert.Equal(t, tc.expected, session.closeAckWaitDuration)
		})
	}
}

func TestSessionWSReadErrorReason(t *testing.T) {
	closedErr := fmt.Errorf("failed to get reader: %w", net.ErrClosed)

	testCases := []struct {
		name    string
		err     error
		abort   error
		stopped bool
		reason  string
	}{
		// Closed by the WebSocket library itself, such as after a ping it could not write, which nothing else reports.
		{name: "connection closed by the library", err: closedErr, reason: closedErr.Error()},
		{name: "client closed normally", err: websocket.CloseError{Code: websocket.StatusGoingAway}, reason: ""},
		{name: "server closing", err: io.ErrUnexpectedEOF, stopped: true, reason: ""},
		{name: "aborted", err: closedErr, abort: errSessionWSPongTimeout, reason: errSessionWSPongTimeout.Error()},
		{name: "other error", err: io.ErrUnexpectedEOF, reason: io.ErrUnexpectedEOF.Error()},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			s := &sessionWS{logger: logger}
			if tc.abort != nil {
				s.abortErr.Store(&tc.abort)
			}
			s.stopped.Store(tc.stopped)
			assert.Equal(t, tc.reason, s.readErrorReason(tc.err))
		})
	}
}

func TestSessionWSStopsProcessingOnceServerCloses(t *testing.T) {
	processed := make(chan struct{}, 1)
	server := newSessionWSTestServerWithRpcs(t, nil, map[string]RuntimeRpcFunction{
		"record": func(context.Context, map[string][]string, map[string][]string, string, string, string, map[string]string, int64, string, string, string, string, string) (string, error, codes.Code) {
			select {
			case processed <- struct{}{}:
			default:
			}
			return "", nil, codes.OK
		},
	})
	conn := server.dial(t, "", nil)
	session := server.session(t)

	// Hold the server close part way through, once the session has stopped but before anything is sent to the client.
	closing := make(chan struct{})
	release := make(chan struct{})
	releaseClose := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseClose)
	hold := func() {
		close(closing)
		<-release
	}
	server.matchmaker.onRemoveSessionAll.Store(&hold)
	go session.Close("server close", runtime.PresenceReasonDisconnect)
	select {
	case <-closing:
	case <-time.After(5 * time.Second):
		t.Fatal("session did not start closing")
	}

	sendRpc(t, conn, "1", "record")
	select {
	case <-processed:
		t.Fatal("a message received after the server started closing the session must not be processed")
	case <-time.After(500 * time.Millisecond):
	}
	releaseClose()

	_, _, err := conn.Read(t.Context())
	var closeErr websocket.CloseError
	require.ErrorAs(t, err, &closeErr)
	assert.Equal(t, "server close", closeErr.Reason)
	assert.Equal(t, "server close", server.waitEnded(t))
}

func TestSessionWSRecoversFromPanicWhileProcessing(t *testing.T) {
	server := newSessionWSTestServerWithRpcs(t, nil, map[string]RuntimeRpcFunction{
		"panic": func(context.Context, map[string][]string, map[string][]string, string, string, string, map[string]string, int64, string, string, string, string, string) (string, error, codes.Code) {
			panic("rpc panic")
		},
	})
	conn := server.dial(t, "", nil)
	session := server.session(t)

	sendRpc(t, conn, "1", "panic")

	// The session closes through the normal close path, including the close handshake.
	_, _, err := conn.Read(t.Context())
	var closeErr websocket.CloseError
	require.ErrorAs(t, err, &closeErr)
	assert.Equal(t, websocket.StatusNormalClosure, closeErr.Code)
	assert.Equal(t, "error processing message", closeErr.Reason)

	assert.Equal(t, "error processing message", server.waitEnded(t))
	assert.Nil(t, server.sessionRegistry.Get(session.ID()), "the session must be removed from the session registry")
	assert.EqualValues(t, 1, server.matchmaker.removeSessionAllCalls.Load(), "the session matchmaker tickets must be removed")
}

func TestSessionWSConcurrentSendAndClose(t *testing.T) {
	server := newSessionWSTestServer(t, func(c *SocketConfig) {
		c.OutgoingQueueSize = 4096
	})
	conn := server.dial(t, "", nil)
	go func() {
		for {
			if _, _, err := conn.Read(context.Background()); err != nil {
				return
			}
		}
	}()
	session := server.session(t)

	payload := []byte(`{"notifications":{}}`)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 200 {
				if err := session.SendBytes(payload, true); err != nil {
					return
				}
			}
		})
	}
	for range 4 {
		wg.Go(func() {
			time.Sleep(5 * time.Millisecond)
			session.Close("concurrent close", runtime.PresenceReasonDisconnect)
		})
	}
	wg.Wait()

	assert.Equal(t, "concurrent close", server.waitEnded(t))
	select {
	case reason := <-server.ended:
		t.Fatalf("session ended more than once, second reason %q", reason)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestSessionWSSendUnencodableEnvelope(t *testing.T) {
	for _, format := range []string{"json", "protobuf"} {
		t.Run(format, func(t *testing.T) {
			server := newSessionWSTestServer(t, nil)
			conn := server.dial(t, "&format="+format, nil)
			session := server.session(t)

			// Invalid UTF-8 in a string field cannot be encoded in either format.
			err := session.Send(&rtapi.Envelope{Cid: "\xff", Message: &rtapi.Envelope_Pong{Pong: &rtapi.Pong{}}}, true)
			require.Error(t, err)

			require.NoError(t, session.Send(&rtapi.Envelope{Cid: "valid", Message: &rtapi.Envelope_Pong{Pong: &rtapi.Pong{}}}, true))
			_, data, err := conn.Read(t.Context())
			require.NoError(t, err)
			require.NotEmpty(t, data, "nothing must be sent for an envelope that could not be encoded")
			envelope := &rtapi.Envelope{}
			if format == "protobuf" {
				require.NoError(t, proto.Unmarshal(data, envelope))
			} else {
				require.NoError(t, protojsonUnmarshaler.Unmarshal(data, envelope))
			}
			assert.Equal(t, "valid", envelope.Cid)
		})
	}
}

func TestSessionWSCloseSkipsUnencodableEnvelope(t *testing.T) {
	server := newSessionWSTestServer(t, nil)
	conn := server.dial(t, "", nil)
	session := server.session(t)

	type readResult struct {
		messages [][]byte
		err      error
	}
	readDone := make(chan readResult, 1)
	go func() {
		var result readResult
		for {
			_, data, err := conn.Read(context.Background())
			if err != nil {
				result.err = err
				readDone <- result
				return
			}
			result.messages = append(result.messages, data)
		}
	}()

	session.Close("server close", runtime.PresenceReasonDisconnect,
		&rtapi.Envelope{Cid: "\xff", Message: &rtapi.Envelope_Pong{Pong: &rtapi.Pong{}}},
		&rtapi.Envelope{Cid: "valid", Message: &rtapi.Envelope_Pong{Pong: &rtapi.Pong{}}},
	)

	result := <-readDone
	require.Len(t, result.messages, 1, "only the envelope that could be encoded must be sent")
	envelope := &rtapi.Envelope{}
	require.NoError(t, protojsonUnmarshaler.Unmarshal(result.messages[0], envelope))
	assert.Equal(t, "valid", envelope.Cid)

	var closeErr websocket.CloseError
	require.ErrorAs(t, result.err, &closeErr)
	assert.Equal(t, "server close", closeErr.Reason)
	assert.Equal(t, "server close", server.waitEnded(t))
}

type blockingRpcResult struct {
	err     error
	elapsed time.Duration
}

// newBlockingRpc returns an RPC function that blocks until its context is done, giving up after 10 seconds, along with
// channels that report when it started and how it ended.
func newBlockingRpc() (RuntimeRpcFunction, <-chan struct{}, <-chan blockingRpcResult) {
	started := make(chan struct{})
	done := make(chan blockingRpcResult, 1)
	fn := func(ctx context.Context, _, _ map[string][]string, _, _, _ string, _ map[string]string, _ int64, _, _, _, _, _ string) (string, error, codes.Code) {
		close(started)
		start := time.Now()
		select {
		case <-ctx.Done():
			done <- blockingRpcResult{err: ctx.Err(), elapsed: time.Since(start)}
			return "", ctx.Err(), codes.Canceled
		case <-time.After(10 * time.Second):
			done <- blockingRpcResult{elapsed: time.Since(start)}
			return "", nil, codes.OK
		}
	}
	return fn, started, done
}

func sendRpc(t *testing.T, conn *websocket.Conn, cid, id string) {
	t.Helper()
	data, err := protojsonMarshaler.Marshal(&rtapi.Envelope{Cid: cid, Message: &rtapi.Envelope_Rpc{Rpc: &api.Rpc{Id: id}}})
	require.NoError(t, err)
	require.NoError(t, conn.Write(t.Context(), websocket.MessageText, data))
}

func readEnvelope(t *testing.T, conn *websocket.Conn) *rtapi.Envelope {
	t.Helper()
	_, data, err := conn.Read(t.Context())
	require.NoError(t, err)
	envelope := &rtapi.Envelope{}
	require.NoError(t, protojsonUnmarshaler.Unmarshal(data, envelope))
	return envelope
}

func waitStarted(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("RPC did not start")
	}
}

// While a session processes a message nothing reads its connection, so it cannot see the client leave. Once the
// connection is found to be dead the work done for the message must be cancelled, rather than run to completion.
func TestSessionWSCancelsProcessingWhenClientLost(t *testing.T) {
	testCases := []struct {
		name  string
		leave func(conn *websocket.Conn)
	}{
		{name: "client stops responding", leave: func(*websocket.Conn) {}},
		{name: "client drops the connection", leave: func(conn *websocket.Conn) { _ = conn.CloseNow() }},
		{name: "client closes the connection", leave: func(conn *websocket.Conn) {
			// Closing waits for the server to acknowledge, which it cannot do while busy.
			go func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
		}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			rpc, started, done := newBlockingRpc()
			server := newSessionWSTestServerWithRpcs(t, func(c *SocketConfig) {
				c.PingPeriodMs = 100
				c.PongWaitMs = 400
			}, map[string]RuntimeRpcFunction{"block": rpc})
			conn := server.dial(t, "", nil)

			sendRpc(t, conn, "", "block")
			waitStarted(t, started)
			tc.leave(conn)

			result := <-done
			require.ErrorIs(t, result.err, context.Canceled, "the RPC context must be cancelled once the client is lost")
			assert.Less(t, result.elapsed, 3*time.Second, "cancellation is bounded by the pong wait")
			assert.NotEmpty(t, server.waitEnded(t), "losing the client is reported as an error")
		})
	}
}

func TestSessionWSProcessingTimeout(t *testing.T) {
	rpc, started, done := newBlockingRpc()
	server := newSessionWSTestServerWithRpcs(t, func(c *SocketConfig) {
		c.ProcessingTimeoutMs = 200
	}, map[string]RuntimeRpcFunction{"block": rpc})
	conn := server.dial(t, "", nil)

	sendRpc(t, conn, "1", "block")
	waitStarted(t, started)
	result := <-done
	require.ErrorIs(t, result.err, context.DeadlineExceeded)
	assert.GreaterOrEqual(t, result.elapsed, 150*time.Millisecond)
	assert.Less(t, result.elapsed, 3*time.Second)

	// The client is told the RPC failed, and the session carries on.
	envelope := readEnvelope(t, conn)
	assert.Equal(t, "1", envelope.Cid)
	require.NotNil(t, envelope.GetError())
	assert.Equal(t, int32(rtapi.Error_RUNTIME_FUNCTION_EXCEPTION), envelope.GetError().Code)

	data, err := protojsonMarshaler.Marshal(&rtapi.Envelope{Cid: "2", Message: &rtapi.Envelope_Ping{Ping: &rtapi.Ping{}}})
	require.NoError(t, err)
	require.NoError(t, conn.Write(t.Context(), websocket.MessageText, data))
	envelope = readEnvelope(t, conn)
	assert.Equal(t, "2", envelope.Cid)
	assert.NotNil(t, envelope.GetPong())

	select {
	case reason := <-server.ended:
		t.Fatalf("session ended after a processing timeout: %q", reason)
	default:
	}
}

func TestSessionWSRpcContext(t *testing.T) {
	testCases := []struct {
		name        string
		timeoutMs   int
		hasDeadline bool
	}{
		{name: "processing timeout", timeoutMs: 60_000, hasDeadline: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			type rpcContext struct {
				hasDeadline bool
				traceID     string
			}
			seen := make(chan rpcContext, 1)
			server := newSessionWSTestServerWithRpcs(t, func(c *SocketConfig) {
				c.ProcessingTimeoutMs = tc.timeoutMs
			}, map[string]RuntimeRpcFunction{
				"inspect": func(ctx context.Context, _, _ map[string][]string, _, _, _ string, _ map[string]string, _ int64, _, _, _, _, _ string) (string, error, codes.Code) {
					_, hasDeadline := ctx.Deadline()
					traceID, _ := ctx.Value(ctxTraceId{}).(string)
					seen <- rpcContext{hasDeadline: hasDeadline, traceID: traceID}
					return "ok", nil, codes.OK
				},
			})
			conn := server.dial(t, "", nil)

			sendRpc(t, conn, "1", "inspect")
			assert.Equal(t, "ok", readEnvelope(t, conn).GetRpc().GetPayload())
			got := <-seen
			assert.Equal(t, tc.hasDeadline, got.hasDeadline)
			assert.NotEmpty(t, got.traceID, "the RPC context carries the trace ID")
		})
	}
}

func TestResizeBufferedReader(t *testing.T) {
	const pending = "sent-with-handshake"
	const following = "-sent-later"

	testCases := []struct {
		name         string
		size         int
		expectedSize int
	}{
		{name: "smaller than pending", size: 16, expectedSize: len(pending)},
		{name: "larger than pending", size: 64, expectedSize: 64},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			client, conn := net.Pipe()
			t.Cleanup(func() {
				_ = client.Close()
				_ = conn.Close()
			})
			go func() {
				_, _ = client.Write([]byte(pending))
				_, _ = client.Write([]byte(following))
			}()

			// The HTTP server has already buffered bytes sent immediately after the handshake request.
			br := bufio.NewReaderSize(conn, 4096)
			_, err := br.Peek(len(pending))
			require.NoError(t, err)

			resized := resizeBufferedReader(br, conn, tc.size)
			assert.Equal(t, tc.expectedSize, resized.Size())
			require.Equal(t, len(pending), resized.Buffered())

			// The WebSocket library re-wraps the reader it is handed, keeping only the bytes in its buffer.
			b, _ := resized.Peek(resized.Buffered())
			resized.Reset(io.MultiReader(bytes.NewReader(b), conn))

			data := make([]byte, len(pending)+len(following))
			_, err = io.ReadFull(resized, data)
			require.NoError(t, err)
			assert.Equal(t, pending+following, string(data))
		})
	}

	t.Run("nothing pending", func(t *testing.T) {
		_, conn := net.Pipe()
		t.Cleanup(func() { _ = conn.Close() })
		resized := resizeBufferedReader(bufio.NewReaderSize(conn, 4096), conn, 1024)
		assert.Equal(t, 1024, resized.Size())
	})
}
