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
	"context"
	"testing"

	"github.com/heroiclabs/nakama-common/rtapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestPipelineProcessRequestHooks(t *testing.T) {
	type hookCall struct {
		hasDeadline bool
		ctxTraceID  string
		hookTraceID string
	}
	// Ping ignores its context, so the processing deadline must still be set up for its hooks.
	const pingHookID = "*rtapi.envelope_ping"

	newPipeline := func(before RuntimeBeforeRtFunction, after RuntimeAfterRtFunction) (*Pipeline, *zap.Logger, *observer.ObservedLogs) {
		core, logs := observer.New(zapcore.DebugLevel)
		testLogger := zap.New(core)
		rt := &Runtime{
			beforeRtFunctions: map[string]RuntimeBeforeRtFunction{pingHookID: before},
			afterRtFunctions:  map[string]RuntimeAfterRtFunction{},
		}
		if after != nil {
			rt.afterRtFunctions[pingHookID] = after
		}
		return NewPipeline(testLogger, NewConfig(testLogger), nil, protojsonMarshaler, protojsonUnmarshaler, nil, nil, nil, nil, nil, nil, nil, rt, metrics), testLogger, logs
	}
	inspect := func(ctx context.Context, logger *zap.Logger, traceID, hook string) hookCall {
		logger.Info(hook)
		_, hasDeadline := ctx.Deadline()
		ctxTraceID, _ := ctx.Value(ctxTraceId{}).(string)
		return hookCall{hasDeadline: hasDeadline, ctxTraceID: ctxTraceID, hookTraceID: traceID}
	}

	t.Run("before and after hooks", func(t *testing.T) {
		var calls []hookCall
		pipeline, testLogger, logs := newPipeline(
			func(ctx context.Context, logger *zap.Logger, traceID, _, _ string, _ map[string]string, _ int64, _, _, _, _ string, in *rtapi.Envelope) (*rtapi.Envelope, error) {
				calls = append(calls, inspect(ctx, logger, traceID, "before hook"))
				return in, nil
			},
			func(ctx context.Context, logger *zap.Logger, traceID, _, _ string, _ map[string]string, _ int64, _, _, _, _ string, _, _ *rtapi.Envelope) error {
				calls = append(calls, inspect(ctx, logger, traceID, "after hook"))
				return nil
			},
		)
		session := &DummySession{}

		ok := pipeline.ProcessRequest(testLogger.WithLazy(zap.String("cid", "7")), session, &rtapi.Envelope{Cid: "7", Message: &rtapi.Envelope_Ping{Ping: &rtapi.Ping{}}})

		require.True(t, ok)
		require.Len(t, session.messages, 1)
		assert.NotNil(t, session.messages[0].GetPong())
		require.Len(t, calls, 2, "before and after hooks both run")
		traceID := calls[0].hookTraceID
		require.NotEmpty(t, traceID)
		for _, call := range calls {
			assert.True(t, call.hasDeadline, "hooks get the processing deadline")
			assert.Equal(t, traceID, call.ctxTraceID, "the hook context carries the trace ID")
			assert.Equal(t, traceID, call.hookTraceID, "both hooks get the same trace ID")
		}

		// Lazily added logger fields are still recorded, by the pipeline and by hooks.
		for _, message := range []string{"Received *rtapi.Envelope_Ping message", "before hook", "after hook"} {
			entries := logs.FilterMessage(message).All()
			require.Len(t, entries, 1, message)
			assert.Equal(t, traceID, entries[0].ContextMap()["trace_id"], message)
			assert.Equal(t, "7", entries[0].ContextMap()["cid"], message)
		}
	})

	t.Run("disabled by before hook", func(t *testing.T) {
		pipeline, testLogger, logs := newPipeline(
			func(context.Context, *zap.Logger, string, string, string, map[string]string, int64, string, string, string, string, *rtapi.Envelope) (*rtapi.Envelope, error) {
				return nil, nil
			},
			nil,
		)
		session := &DummySession{}

		ok := pipeline.ProcessRequest(testLogger, session, &rtapi.Envelope{Cid: "8", Message: &rtapi.Envelope_Ping{Ping: &rtapi.Ping{}}})

		assert.False(t, ok, "calling a disabled resource closes the session")
		require.Len(t, session.messages, 1)
		assert.Equal(t, int32(rtapi.Error_UNRECOGNIZED_PAYLOAD), session.messages[0].GetError().GetCode())
		warnings := logs.FilterMessage("Intercepted a disabled resource.").All()
		require.Len(t, warnings, 1)
		assert.Equal(t, "*rtapi.Envelope_Ping", warnings[0].ContextMap()["resource"])
		assert.NotEmpty(t, warnings[0].ContextMap()["trace_id"])
	})
}
