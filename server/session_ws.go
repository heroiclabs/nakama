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
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/rtapi"
	"github.com/heroiclabs/nakama-common/runtime"
	"go.uber.org/zap"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

var ErrSessionQueueFull = errors.New("session outgoing queue full")

var (
	errSessionWSPongTimeout  = errors.New("client did not respond within pong wait")
	errSessionWSWriteTimeout = errors.New("client did not accept data within write wait")

	sessionWSClockBase = time.Now()

	sessionWSReadBufferPool = sync.Pool{
		New: func() any {
			return new(bytes.Buffer)
		},
	}
)

const sessionWSReadBufferPoolMaxCap = 64 * 1024

// The configured close ack wait is capped at the time the WebSocket library itself waits for a close acknowledgement.
const sessionWSMaxCloseAckWait = 5 * time.Second

func releaseSessionWSReadBuffer(buf *bytes.Buffer) {
	if buf.Cap() > sessionWSReadBufferPoolMaxCap {
		return
	}
	buf.Reset()
	sessionWSReadBufferPool.Put(buf)
}

type sessionWS struct {
	logger     *zap.Logger
	config     Config
	id         uuid.UUID
	format     SessionFormat
	headers    map[string][]string
	userID     uuid.UUID
	username   atomic.Pointer[string]
	vars       map[string]string
	expiry     int64
	clientIP   string
	clientPort string
	lang       string

	ctx         context.Context
	ctxCancelFn context.CancelFunc

	protojsonMarshaler   *protojson.MarshalOptions
	protojsonUnmarshaler *protojson.UnmarshalOptions
	wsMessageType        websocket.MessageType
	pingPeriodDuration   time.Duration
	pongWaitDuration     time.Duration
	writeWaitDuration    time.Duration
	closeAckWaitDuration time.Duration
	pingBackoffThreshold int

	sessionRegistry SessionRegistry
	statusRegistry  StatusRegistry
	matchmaker      Matchmaker
	tracker         Tracker
	metrics         Metrics
	pipeline        *Pipeline
	runtime         *Runtime

	// The WebSocket connection is safe for concurrent use. Reads never share a lock with writes, so a slow client write
	// cannot delay processing of messages received from that client.
	conn *websocket.Conn
	// The network connection underneath the WebSocket connection. It is only ever closed directly, which interrupts any
	// read or write in progress immediately without waiting on WebSocket library locks or its internal timeouts.
	netConn net.Conn

	stopped      atomic.Bool
	abortErr     atomic.Pointer[error]
	pingInFlight atomic.Bool
	// Every timer runs its function on its own goroutine when it fires, none of them ever stall reads or writes.
	pingTimer     *time.Timer
	pongTimer     *time.Timer
	writeTimer    *time.Timer
	writeDeadline atomic.Int64
	// Held by the outgoing routine around each queued message write, and by Close while it writes final messages, so
	// nothing queued is written after them. Only those two ever contend for it, and only while a session closes.
	writeMu    sync.Mutex
	outgoingCh chan []byte
	closeMu    sync.Mutex
}

func NewSessionWS(logger *zap.Logger, config Config, format SessionFormat, sessionID, userID uuid.UUID, username, tokenId string, headers map[string][]string, vars map[string]string, tokenExpiry, tokenIssuedAt int64, clientIP, clientPort, lang string, protojsonMarshaler *protojson.MarshalOptions, protojsonUnmarshaler *protojson.UnmarshalOptions, conn *websocket.Conn, netConn net.Conn, sessionRegistry SessionRegistry, statusRegistry StatusRegistry, matchmaker Matchmaker, tracker Tracker, metrics Metrics, pipeline *Pipeline, runtime *Runtime) *sessionWS {
	sessionLogger := logger.With(zap.String("uid", userID.String()), zap.String("sid", sessionID.String()))

	sessionLogger.Info("New WebSocket session connected", zap.Uint8("format", uint8(format)))

	ctx, ctxCancelFn := context.WithCancel(context.Background())
	ctx = populateCtx(ctx, userID, username, tokenId, vars, tokenExpiry, tokenIssuedAt)

	wsMessageType := websocket.MessageText
	if format == SessionFormatProtobuf {
		wsMessageType = websocket.MessageBinary
	}

	s := &sessionWS{
		logger:     sessionLogger,
		config:     config,
		id:         sessionID,
		format:     format,
		headers:    headers,
		userID:     userID,
		vars:       vars,
		expiry:     tokenExpiry,
		clientIP:   clientIP,
		clientPort: clientPort,
		lang:       lang,

		ctx:         ctx,
		ctxCancelFn: ctxCancelFn,

		protojsonMarshaler:   protojsonMarshaler,
		protojsonUnmarshaler: protojsonUnmarshaler,
		wsMessageType:        wsMessageType,
		pingPeriodDuration:   time.Duration(config.GetSocket().PingPeriodMs) * time.Millisecond,
		pongWaitDuration:     time.Duration(config.GetSocket().PongWaitMs) * time.Millisecond,
		writeWaitDuration:    time.Duration(config.GetSocket().WriteWaitMs) * time.Millisecond,
		closeAckWaitDuration: min(time.Duration(config.GetSocket().CloseAckWaitMs)*time.Millisecond, sessionWSMaxCloseAckWait),
		pingBackoffThreshold: config.GetSocket().PingBackoffThreshold,

		sessionRegistry: sessionRegistry,
		statusRegistry:  statusRegistry,
		matchmaker:      matchmaker,
		tracker:         tracker,
		metrics:         metrics,
		pipeline:        pipeline,
		runtime:         runtime,

		conn:       conn,
		netConn:    netConn,
		outgoingCh: make(chan []byte, config.GetSocket().OutgoingQueueSize),
	}
	s.username.Store(&username)

	// Timers start disarmed. Consume arms the keep alive timers, and each outgoing write arms the write timer.
	s.pingTimer = newStoppedTimer(s.ping)
	s.pongTimer = newStoppedTimer(s.pongTimeout)
	s.writeTimer = newStoppedTimer(s.writeTimeout)

	return s
}

// newStoppedTimer returns a timer that is not armed until Reset, and then runs fn on its own goroutine when it fires.
func newStoppedTimer(fn func()) *time.Timer {
	t := time.AfterFunc(math.MaxInt64, fn)
	t.Stop()
	return t
}

func (s *sessionWS) Logger() *zap.Logger {
	return s.logger
}

func (s *sessionWS) ID() uuid.UUID {
	return s.id
}

func (s *sessionWS) UserID() uuid.UUID {
	return s.userID
}

func (s *sessionWS) ClientIP() string {
	return s.clientIP
}

func (s *sessionWS) ClientPort() string {
	return s.clientPort
}

func (s *sessionWS) Lang() string {
	return s.lang
}

func (s *sessionWS) Context() context.Context {
	return s.ctx
}

func (s *sessionWS) Username() string {
	return *s.username.Load()
}

func (s *sessionWS) SetUsername(username string) {
	s.username.Store(&username)
}

func (s *sessionWS) Vars() map[string]string {
	return s.vars
}

func (s *sessionWS) Headers() map[string][]string {
	return s.headers
}

func (s *sessionWS) Expiry() int64 {
	return s.expiry
}

func (s *sessionWS) Consume() {
	// Fire an event for session start.
	if fn := s.runtime.EventSessionStart(); fn != nil {
		fn(s.ctx, s.userID.String(), s.Username(), s.headers, s.vars, s.expiry, s.id.String(), s.clientIP, s.clientPort, s.lang, time.Now().UTC().Unix())
	}

	s.conn.SetReadLimit(s.config.GetSocket().MaxMessageSizeBytes)

	// Start enforcing the pong wait, and schedule the first ping.
	s.resetKeepAlive()

	// Start a routine to process outbound messages.
	go s.processOutgoing()

	var readFailed bool
	var reason string
	var size int
	receivedMessageCounter := s.pingBackoffThreshold

IncomingLoop:
	for {
		size = 0

		// Reads use a context with no Done channel, so the WebSocket library does not register and remove a cancellation
		// callback for every frame it reads. A blocked read is interrupted by closing the connection instead.
		messageType, reader, err := s.conn.Reader(context.Background())
		if err != nil {
			readFailed = true
			reason = s.readErrorReason(err)
			break
		}

		// A buffer is only taken once a message has started to arrive.
		buf := sessionWSReadBufferPool.Get().(*bytes.Buffer)
		_, err = buf.ReadFrom(reader)
		data := buf.Bytes()
		size = len(data)
		if err != nil {
			releaseSessionWSReadBuffer(buf)
			readFailed = true
			reason = s.readErrorReason(err)
			break
		}

		if s.stopped.Load() {
			// The server is closing the session, with its own reason, so nothing more from the client is processed.
			releaseSessionWSReadBuffer(buf)
			break
		}

		if messageType != s.wsMessageType {
			releaseSessionWSReadBuffer(buf)
			// Expected text but received binary, or expected binary but received text.
			// Disconnect client if it attempts to use this kind of mixed protocol mode.
			s.logger.Debug("Received unexpected WebSocket message type", zap.Int("expected", int(s.wsMessageType)), zap.Int("actual", int(messageType)))
			reason = "received unexpected WebSocket message type"
			break
		}

		receivedMessageCounter--
		if receivedMessageCounter <= 0 {
			receivedMessageCounter = s.pingBackoffThreshold
			s.resetKeepAlive()
		}

		request := &rtapi.Envelope{}
		switch s.format {
		case SessionFormatProtobuf:
			err = proto.Unmarshal(data, request)
		case SessionFormatJson:
			fallthrough
		default:
			err = s.protojsonUnmarshaler.Unmarshal(data, request)
		}
		if err != nil {
			// If the payload is malformed the client is incompatible or misbehaving, either way disconnect it now.
			// The buffer is not returned to the pool, as the log entry may still refer to its contents.
			s.logger.Warn("Received malformed payload", zap.Binary("data", data))
			reason = "received malformed payload"
			break
		}
		// Decoding copies all the data it keeps, the envelope never refers to the buffer.
		releaseSessionWSReadBuffer(buf)

		switch request.Cid {
		case "":
			if !s.processRequest(s.logger, request) {
				reason = "error processing message"
				break IncomingLoop
			}
		default:
			// Most messages are processed without logging, so the field is only encoded once the logger is used.
			requestLogger := s.logger.WithLazy(zap.String("cid", request.Cid))
			if !s.processRequest(requestLogger, request) {
				reason = "error processing message"
				break IncomingLoop
			}
		}

		// Update incoming message metrics.
		s.metrics.Message(int64(size), false)
	}

	if reason != "" {
		// Update incoming message metrics.
		s.metrics.Message(int64(size), true)
	}

	s.close(reason, runtime.PresenceReasonDisconnect, !readFailed)
}

// processRequest processes a message received from the client, and reports whether the session should stay open. A panic
// while processing is reported as a failure, so the session closes and cleans up straight away, rather than staying
// connected until it times out.
func (s *sessionWS) processRequest(logger *zap.Logger, request *rtapi.Envelope) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			logger.Error("Panic while processing message", zap.Any("panic", r), zap.Stack("stack"))
			ok = false
		}
	}()
	return s.pipeline.ProcessRequest(logger, s, request)
}

// readErrorReason classifies an error returned while reading from the client, and returns the reason to close the
// session with. An empty reason indicates a normal closure.
func (s *sessionWS) readErrorReason(err error) string {
	if cause := s.abortCause(); cause != nil {
		// Report why the connection was aborted, rather than the I/O error resulting from it. This is checked first because
		// aborting also starts closing the session, which must not make the abort look like a normal closure.
		s.logger.Debug("Error reading message from client", zap.Error(cause))
		return cause.Error()
	}
	if s.stopped.Load() {
		// The server is already closing the session, with its own reason. Whatever the client does now is not an error.
		return ""
	}
	switch websocket.CloseStatus(err) {
	case websocket.StatusNormalClosure, websocket.StatusGoingAway, websocket.StatusNoStatusRcvd:
		// The client closed the connection normally.
		return ""
	}
	s.logger.Debug("Error reading message from client", zap.Error(err))
	return err.Error()
}

// resetKeepAlive records that the client has shown it is alive, by answering a ping or by sending enough messages. This
// extends the pong wait, and postpones the next ping. Safe to call from any goroutine, it never blocks.
func (s *sessionWS) resetKeepAlive() {
	if s.stopped.Load() {
		return
	}
	s.pongTimer.Reset(s.pongWaitDuration)
	s.pingTimer.Reset(s.pingPeriodDuration)
	if s.stopped.Load() {
		// Close stopped the timers concurrently, possibly before they were reset above, so ensure they stay stopped.
		s.pongTimer.Stop()
		s.pingTimer.Stop()
	}
}

// ping runs on its own goroutine when the ping timer fires, because sending a ping blocks until the matching pong is
// read by the session's read loop, or the wait expires.
func (s *sessionWS) ping() {
	if s.stopped.Load() || !s.pingInFlight.CompareAndSwap(false, true) {
		return
	}
	defer s.pingInFlight.Store(false)

	ctx, cancel := context.WithTimeout(context.Background(), s.pongWaitDuration)
	err := s.conn.Ping(ctx)
	pongWaitExpired := ctx.Err() != nil
	cancel()

	// A pong arriving late, or not at all, is handled by the pong timer, which also accounts for other client activity.
	// The library also gives up after its own fixed timeout when the ping cannot be written promptly, for example behind
	// a slow data write, which is bounded by the write wait instead. A closed connection is handled by whoever closed it.
	if err == nil || pongWaitExpired || errors.Is(err, context.DeadlineExceeded) || s.stopped.Load() || errors.Is(err, net.ErrClosed) {
		return
	}
	s.logger.Warn("Could not send ping", zap.Error(err))
	s.abort(fmt.Errorf("could not send ping: %w", err))
}

// pongTimeout runs on its own goroutine when the client has not shown it is alive within the pong wait.
func (s *sessionWS) pongTimeout() {
	if s.stopped.Load() {
		return
	}
	s.abort(errSessionWSPongTimeout)
}

// writeTimeout runs on its own goroutine when a single outgoing write has not completed within the write wait.
func (s *sessionWS) writeTimeout() {
	deadline := s.writeDeadline.Load()
	if deadline == 0 || int64(time.Since(sessionWSClockBase)) < deadline {
		return
	}
	s.abort(errSessionWSWriteTimeout)
}

// abort records why the connection must end, then closes the network connection to interrupt any read or write in
// progress. The first recorded cause is the one reported.
//
// It also closes the session, rather than leaving that to the read loop. The read loop may be busy processing a message
// for a long time, and the session context must be cancelled now so that processing stops for a client that is gone.
func (s *sessionWS) abort(cause error) {
	first := s.abortErr.CompareAndSwap(nil, &cause)
	_ = s.netConn.Close()
	if first {
		// Close waits for any write in progress, which closing the network connection above has already interrupted.
		go s.Close(cause.Error(), runtime.PresenceReasonDisconnect)
	}
}

func (s *sessionWS) abortCause() error {
	if cause := s.abortErr.Load(); cause != nil {
		return *cause
	}
	return nil
}

func (s *sessionWS) processOutgoing() {
	var reason string

OutgoingLoop:
	for {
		select {
		case <-s.ctx.Done():
			// Session is closing, whoever is closing it is responsible for final messages and cleanup.
			return
		case payload := <-s.outgoingCh:
			s.writeMu.Lock()
			if s.stopped.Load() {
				// The connection may have stopped between the payload being queued on the outgoing channel and reaching here.
				// If that's the case then abort outgoing processing at this point and exit.
				s.writeMu.Unlock()
				return
			}

			// As with reads, the context has no Done channel so the WebSocket library does no per message cancellation
			// setup. The write wait is enforced by a reusable timer that aborts the connection if it fires instead.
			s.writeDeadline.Store(int64(time.Since(sessionWSClockBase) + s.writeWaitDuration))
			s.writeTimer.Reset(s.writeWaitDuration)
			err := s.conn.Write(context.Background(), s.wsMessageType, payload)
			s.writeDeadline.Store(0)
			s.writeTimer.Stop()
			s.writeMu.Unlock()
			if err != nil {
				cause := s.abortCause()
				if cause == nil && s.stopped.Load() {
					// A session close is already in progress.
					return
				}
				if cause == nil && errors.Is(err, net.ErrClosed) {
					// The WebSocket library closed the connection itself, after a read error or a ping it could not write. The
					// read loop reports why once it reads again, but it may be busy processing a message for a long time, so
					// stop that processing now without deciding how the session closes.
					s.cancelContext()
					return
				}
				if cause != nil {
					err = cause
				}
				s.logger.Warn("Could not write message", zap.Error(err))
				reason = err.Error()
				break OutgoingLoop
			}

			// Update outgoing message metrics.
			s.metrics.MessageBytesSent(int64(len(payload)))
		}
	}

	// The write failed, so the connection cannot deliver final messages or a close handshake either.
	s.close(reason, runtime.PresenceReasonDisconnect, false)
}

func (s *sessionWS) Format() SessionFormat {
	return s.format
}

func (s *sessionWS) Send(envelope *rtapi.Envelope, reliable bool) error {
	var payload []byte
	var err error
	switch s.format {
	case SessionFormatProtobuf:
		payload, err = proto.Marshal(envelope)
	case SessionFormatJson:
		fallthrough
	default:
		payload, err = s.protojsonMarshaler.Marshal(envelope)
	}
	if err != nil {
		s.logger.Warn("Could not marshal envelope", zap.Error(err))
		return err
	}

	if s.logger.Core().Enabled(zap.DebugLevel) {
		switch envelope.Message.(type) {
		case *rtapi.Envelope_Error:
			s.logger.Debug("Sending error message", zap.Binary("payload", payload))
		default:
			s.logger.Debug(fmt.Sprintf("Sending %T message", envelope.Message), zap.Any("envelope", envelope))
		}
	}

	return s.SendBytes(payload, reliable)
}

func (s *sessionWS) SendBytes(payload []byte, reliable bool) error {
	// Attempt to queue messages and observe failures.
	select {
	case s.outgoingCh <- payload:
		return nil
	default:
		// The outgoing queue is full, likely because the remote client can't keep up.
		// Terminate the connection immediately because the only alternative that doesn't block the server is
		// to start dropping messages, which might cause unexpected behaviour.
		s.logger.Warn("Could not write message, session outgoing queue full")
		// Close in a goroutine as the method can block
		go s.Close(ErrSessionQueueFull.Error(), runtime.PresenceReasonDisconnect)
		return ErrSessionQueueFull
	}
}

func (s *sessionWS) CloseLock() {
	s.closeMu.Lock()
}

func (s *sessionWS) CloseUnlock() {
	s.closeMu.Unlock()
}

// cancelContext cancels any ongoing operations tied to this session. Holding the close lock while cancelling ensures
// operations that check the context under the same lock, such as presence tracking, see a consistent state.
func (s *sessionWS) cancelContext() {
	s.CloseLock()
	s.ctxCancelFn()
	s.CloseUnlock()
}

func (s *sessionWS) Close(msg string, reason runtime.PresenceReason, envelopes ...*rtapi.Envelope) {
	s.close(msg, reason, true, envelopes...)
}

// close handles the underlying session Close logic with awareness if the connection is still usable.
// If it is not there is no way to deliver final messages, so these will not be attempted.
func (s *sessionWS) close(msg string, reason runtime.PresenceReason, connUsable bool, envelopes ...*rtapi.Envelope) {
	s.cancelContext()

	if !s.stopped.CompareAndSwap(false, true) {
		return
	}

	if s.logger.Core().Enabled(zap.DebugLevel) {
		s.logger.Info("Cleaning up closed client connection")
	}

	// When connection close originates internally in the session, ensure cleanup of external resources and references.
	if err := s.matchmaker.RemoveSessionAll(s.id.String()); err != nil {
		s.logger.Warn("Failed to remove all matchmaking tickets", zap.Error(err))
	}
	if s.logger.Core().Enabled(zap.DebugLevel) {
		s.logger.Info("Cleaned up closed connection matchmaker")
	}
	s.tracker.UntrackAll(s.id, reason)
	if s.logger.Core().Enabled(zap.DebugLevel) {
		s.logger.Info("Cleaned up closed connection tracker")
	}
	s.statusRegistry.UnfollowAll(s.id)
	if s.logger.Core().Enabled(zap.DebugLevel) {
		s.logger.Info("Cleaned up closed connection status registry")
	}
	s.sessionRegistry.Remove(s.id)
	if s.logger.Core().Enabled(zap.DebugLevel) {
		s.logger.Info("Cleaned up closed connection session registry")
	}

	// Clean up internals.
	s.pingTimer.Stop()
	s.pongTimer.Stop()

	// Wait for any queued message write still in progress, which the write wait bounds. With the session stopped no
	// further queued messages are written, so final messages are always the last ones the client receives.
	s.writeMu.Lock()
	// A connection that is aborted, or failed to read or write, can no longer deliver anything to the client.
	deliverable := connUsable && s.abortCause() == nil

	// Send final messages, if any are specified.
	for _, envelope := range envelopes {
		if !deliverable {
			break
		}

		var payload []byte
		var err error
		switch s.format {
		case SessionFormatProtobuf:
			payload, err = proto.Marshal(envelope)
		case SessionFormatJson:
			fallthrough
		default:
			payload, err = s.protojsonMarshaler.Marshal(envelope)
		}
		if err != nil {
			s.logger.Warn("Could not marshal envelope", zap.Error(err))
			continue
		}

		if s.logger.Core().Enabled(zap.DebugLevel) {
			switch envelope.Message.(type) {
			case *rtapi.Envelope_Error:
				s.logger.Debug("Sending error message", zap.Binary("payload", payload))
			default:
				s.logger.Debug(fmt.Sprintf("Sending %T message", envelope.Message), zap.Any("envelope", envelope))
			}
		}

		if err := s.writeFinal(payload); err != nil {
			s.logger.Warn("Could not write message", zap.Error(err))
			deliverable = false
		}
	}
	s.writeMu.Unlock()

	if msg != "" && deliverable {
		// Server initiated close, attempt the close handshake.
		s.closeHandshake(msg)
	}

	// Close WebSocket. This only releases resources if the close handshake, the client, or an error already closed it.
	if err := s.conn.CloseNow(); err != nil && !errors.Is(err, net.ErrClosed) {
		s.logger.Debug("Could not close", zap.Error(err))
	}

	if msg != "" {
		s.logger.Debug("Closed client connection", zap.String("reason", msg))
	} else {
		s.logger.Debug("Closed client connection")
	}

	// Fire an event for session end.
	if fn := s.runtime.EventSessionEnd(); fn != nil {
		fn(s.ctx, s.userID.String(), s.Username(), s.headers, s.vars, s.expiry, s.id.String(), s.clientIP, s.clientPort, s.lang, time.Now().UTC().Unix(), msg)
	}
}

// writeFinal writes a message while the session is closing, once no queued message write can be in progress.
func (s *sessionWS) writeFinal(payload []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), s.writeWaitDuration)
	defer cancel()
	return s.conn.Write(ctx, s.wsMessageType, payload)
}

// closeHandshake sends a close message and waits for the client to acknowledge it. The WebSocket library applies its own
// fixed timeouts to the handshake, waiting at most 5 seconds for the acknowledgement, so the connection is aborted
// directly if the configured close ack wait elapses first.
func (s *sessionWS) closeHandshake(msg string) {
	ackWait := time.AfterFunc(s.closeAckWaitDuration, func() {
		_ = s.netConn.Close()
	})
	err := s.conn.Close(websocket.StatusNormalClosure, msg)
	if !ackWait.Stop() {
		s.logger.Debug("socket close ack not received", zap.Duration("close_ack_wait", s.closeAckWaitDuration))
		return
	}

	switch {
	case err == nil, errors.Is(err, websocket.ErrCloseReasonTruncated):
		s.logger.Debug("socket close ack received")
	case errors.Is(err, net.ErrClosed):
		// The connection was already closed, by the client or an earlier error.
	default:
		// This may not be possible if the socket was already fully closed by an error.
		s.logger.Debug("Could not complete close handshake", zap.Error(err))
	}
}
