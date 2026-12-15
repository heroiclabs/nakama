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
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/rtapi"
	"go.uber.org/zap"
	"google.golang.org/protobuf/encoding/protojson"
)

type Pipeline struct {
	logger               *zap.Logger
	config               Config
	db                   *sql.DB
	protojsonMarshaler   *protojson.MarshalOptions
	protojsonUnmarshaler *protojson.UnmarshalOptions
	sessionRegistry      SessionRegistry
	statusRegistry       StatusRegistry
	matchRegistry        MatchRegistry
	partyRegistry        PartyRegistry
	matchmaker           Matchmaker
	tracker              Tracker
	router               MessageRouter
	runtime              *Runtime
	metrics              Metrics
	node                 string
	processingTimeout    time.Duration
}

func NewPipeline(logger *zap.Logger, config Config, db *sql.DB, protojsonMarshaler *protojson.MarshalOptions, protojsonUnmarshaler *protojson.UnmarshalOptions, sessionRegistry SessionRegistry, statusRegistry StatusRegistry, matchRegistry MatchRegistry, partyRegistry PartyRegistry, matchmaker Matchmaker, tracker Tracker, router MessageRouter, runtime *Runtime, metrics Metrics) *Pipeline {
	return &Pipeline{
		logger:               logger,
		config:               config,
		db:                   db,
		protojsonMarshaler:   protojsonMarshaler,
		protojsonUnmarshaler: protojsonUnmarshaler,
		sessionRegistry:      sessionRegistry,
		statusRegistry:       statusRegistry,
		matchRegistry:        matchRegistry,
		partyRegistry:        partyRegistry,
		matchmaker:           matchmaker,
		tracker:              tracker,
		router:               router,
		runtime:              runtime,
		node:                 config.GetName(),
		metrics:              metrics,
		processingTimeout:    time.Duration(config.GetSocket().ProcessingTimeoutMs) * time.Millisecond,
	}
}

// rtMessageName is a real-time message type's name, as used in logs, and its before and after hook ID.
type rtMessageName struct {
	name string
	id   string
}

// rtMessageNames caches the names of the message types ProcessRequest handles, so they are not formatted per message.
var rtMessageNames MapOf[reflect.Type, rtMessageName]

func rtMessageNameOf(message any) rtMessageName {
	messageType := reflect.TypeOf(message)
	if name, ok := rtMessageNames.Load(messageType); ok {
		return name
	}
	name := fmt.Sprintf("%T", message)
	cached, _ := rtMessageNames.LoadOrStore(messageType, rtMessageName{name: name, id: strings.ToLower(name)})
	return cached
}

func (p *Pipeline) ProcessRequest(logger *zap.Logger, session Session, in *rtapi.Envelope) bool {
	traceID := uuid.Must(uuid.NewV4()).String()
	// Most messages are processed without logging, so the field is only encoded once the logger is used.
	logger = logger.WithLazy(zap.String("trace_id", traceID))
	ctx := context.WithValue(session.Context(), ctxTraceId{}, traceID)

	if logger.Core().Enabled(zap.DebugLevel) { // remove extra heavy reflection processing
		logger.Debug(fmt.Sprintf("Received %T message", in.Message), zap.Any("message", in.Message))
	}

	if in.Message == nil {
		_ = session.Send(&rtapi.Envelope{Cid: in.Cid, Message: &rtapi.Envelope_Error{Error: &rtapi.Error{
			Code:    int32(rtapi.Error_MISSING_PAYLOAD),
			Message: "Missing message.",
		}}}, true)
		return false
	}

	var pipelineFn func(context.Context, *zap.Logger, Session, *rtapi.Envelope) (bool, *rtapi.Envelope)
	// Set for handlers that never use their context, so it only needs the processing deadline when hooks run. A handler
	// that starts using its context must drop this, or it runs without the deadline.
	var ignoresCtx bool

	switch in.Message.(type) {
	case *rtapi.Envelope_ChannelJoin:
		pipelineFn = p.channelJoin
	case *rtapi.Envelope_ChannelLeave:
		pipelineFn, ignoresCtx = p.channelLeave, true
	case *rtapi.Envelope_ChannelMessageSend:
		pipelineFn = p.channelMessageSend
	case *rtapi.Envelope_ChannelMessageUpdate:
		pipelineFn = p.channelMessageUpdate
	case *rtapi.Envelope_ChannelMessageRemove:
		pipelineFn = p.channelMessageRemove
	case *rtapi.Envelope_MatchCreate:
		pipelineFn = p.matchCreate
	case *rtapi.Envelope_MatchDataSend:
		pipelineFn, ignoresCtx = p.matchDataSend, true
	case *rtapi.Envelope_MatchJoin:
		pipelineFn = p.matchJoin
	case *rtapi.Envelope_MatchLeave:
		pipelineFn, ignoresCtx = p.matchLeave, true
	case *rtapi.Envelope_MatchmakerAdd:
		pipelineFn = p.matchmakerAdd
	case *rtapi.Envelope_MatchmakerRemove:
		pipelineFn, ignoresCtx = p.matchmakerRemove, true
	case *rtapi.Envelope_Ping:
		pipelineFn, ignoresCtx = p.ping, true
	case *rtapi.Envelope_Pong:
		pipelineFn, ignoresCtx = p.pong, true
	case *rtapi.Envelope_Rpc:
		pipelineFn = p.rpc
	case *rtapi.Envelope_StatusFollow:
		pipelineFn = p.statusFollow
	case *rtapi.Envelope_StatusUnfollow:
		pipelineFn, ignoresCtx = p.statusUnfollow, true
	case *rtapi.Envelope_StatusUpdate:
		pipelineFn = p.statusUpdate
	case *rtapi.Envelope_PartyCreate:
		pipelineFn = p.partyCreate
	case *rtapi.Envelope_PartyJoin:
		pipelineFn = p.partyJoin
	case *rtapi.Envelope_PartyLeave:
		pipelineFn, ignoresCtx = p.partyLeave, true
	case *rtapi.Envelope_PartyPromote:
		pipelineFn = p.partyPromote
	case *rtapi.Envelope_PartyAccept:
		pipelineFn = p.partyAccept
	case *rtapi.Envelope_PartyRemove:
		pipelineFn = p.partyRemove
	case *rtapi.Envelope_PartyClose:
		pipelineFn = p.partyClose
	case *rtapi.Envelope_PartyJoinRequestList:
		pipelineFn = p.partyJoinRequestList
	case *rtapi.Envelope_PartyMatchmakerAdd:
		pipelineFn = p.partyMatchmakerAdd
	case *rtapi.Envelope_PartyMatchmakerRemove:
		pipelineFn = p.partyMatchmakerRemove
	case *rtapi.Envelope_PartyDataSend:
		pipelineFn = p.partyDataSend
	case *rtapi.Envelope_PartyUpdate:
		pipelineFn = p.partyUpdate
	default:
		// If we reached this point the envelope was valid but the contents are missing or unknown.
		// Usually caused by a version mismatch, and should cause the session making this pipeline request to close.
		logger.Error("Unrecognizable payload received.", zap.Any("payload", in))
		_ = session.Send(&rtapi.Envelope{Cid: in.Cid, Message: &rtapi.Envelope_Error{Error: &rtapi.Error{
			Code:    int32(rtapi.Error_UNRECOGNIZED_PAYLOAD),
			Message: "Unrecognized message.",
		}}}, true)
		return false
	}

	var messageName string
	var beforeFn RuntimeBeforeRtFunction
	var afterFn RuntimeAfterRtFunction
	if _, isRpc := in.Message.(*rtapi.Envelope_Rpc); !isRpc {
		// No before/after hooks on RPC. RPC handles its own metrics in pipeline_rpc.go.
		name := rtMessageNameOf(in.Message)
		messageName = name.name
		beforeFn = p.runtime.BeforeRt(name.id)
		afterFn = p.runtime.AfterRt(name.id)
	}

	if !ignoresCtx || beforeFn != nil || afterFn != nil {
		var cancelFn context.CancelFunc
		ctx, cancelFn = context.WithTimeout(ctx, p.processingTimeout)
		defer cancelFn()
	}

	if beforeFn != nil {
		hookResult, hookErr := beforeFn(ctx, logger, traceID, session.UserID().String(), session.Username(), session.Vars(), session.Expiry(), session.ID().String(), session.ClientIP(), session.ClientPort(), session.Lang(), in)

		if hookErr != nil {
			// Errors from before hooks do not close the session.
			_ = session.Send(&rtapi.Envelope{Cid: in.Cid, Message: &rtapi.Envelope_Error{Error: &rtapi.Error{
				Code:    int32(rtapi.Error_RUNTIME_FUNCTION_EXCEPTION),
				Message: hookErr.Error(),
			}}}, true)
			return true
		} else if hookResult == nil {
			// If result is nil, requested resource is disabled. Sessions calling disabled resources will be closed.
			logger.Warn("Intercepted a disabled resource.", zap.String("resource", messageName))
			_ = session.Send(&rtapi.Envelope{Cid: in.Cid, Message: &rtapi.Envelope_Error{Error: &rtapi.Error{
				Code:    int32(rtapi.Error_UNRECOGNIZED_PAYLOAD),
				Message: "Requested resource was not found.",
			}}}, true)
			return false
		}

		in = hookResult
	}

	success, out := pipelineFn(ctx, logger, session, in)

	// Unsuccessful operations do not trigger after hooks.
	if success && afterFn != nil {
		_ = afterFn(ctx, logger, traceID, session.UserID().String(), session.Username(), session.Vars(), session.Expiry(), session.ID().String(), session.ClientIP(), session.ClientPort(), session.Lang(), out, in)
	}

	return true
}
