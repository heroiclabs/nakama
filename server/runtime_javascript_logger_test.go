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
	"testing"

	"github.com/dop251/goja"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/rtapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestJsLoggerInfo(t *testing.T) {
	r := goja.New()
	observer, logs := observer.New(zap.InfoLevel)

	obs := zap.New(observer)
	jsLoggerInst, err := NewJsLogger(context.Background(), r, obs)
	if err != nil {
		t.Error("Failed to instantiate jsLogger")
	}
	_ = r.Set("logger", jsLoggerInst)

	SCRIPT := `
var s = 'info';
logger.info('%s log', s);
`
	_, err = r.RunString(SCRIPT)
	if err != nil {
		t.Error("Failed to run JS script")
	}

	assert.Equal(t, 1, logs.Len())
	loggedLog := logs.TakeAll()[0]
	assert.Equal(t, loggedLog.Level, zap.InfoLevel)
	assert.Equal(t, loggedLog.Message, "info log")
}

func TestJsLoggerWarn(t *testing.T) {
	r := goja.New()
	observer, logs := observer.New(zap.WarnLevel)

	obs := zap.New(observer)
	jsLoggerInst, err := NewJsLogger(context.Background(), r, obs)
	if err != nil {
		t.Error("Failed to instantiate jsLogger")
	}
	_ = r.Set("logger", jsLoggerInst)

	SCRIPT := `
var s = 'warn';
logger.warn('%s log', s);
`
	_, err = r.RunString(SCRIPT)
	if err != nil {
		t.Error("Failed to run JS script")
	}

	assert.Equal(t, 1, logs.Len())
	loggedLog := logs.TakeAll()[0]
	assert.Equal(t, loggedLog.Level, zap.WarnLevel)
	assert.Equal(t, loggedLog.Message, "warn log")
}

func TestJsLoggerError(t *testing.T) {
	r := goja.New()
	observer, logs := observer.New(zap.ErrorLevel)

	obs := zap.New(observer)
	jsLoggerInst, err := NewJsLogger(context.Background(), r, obs)
	if err != nil {
		t.Error("Failed to instantiate jsLogger")
	}
	_ = r.Set("logger", jsLoggerInst)

	SCRIPT := `
var s = 'error';
logger.error('%s log', s);
`
	_, err = r.RunString(SCRIPT)
	if err != nil {
		t.Error("Failed to run JS script")
	}

	assert.Equal(t, 1, logs.Len())
	loggedLog := logs.TakeAll()[0]
	assert.Equal(t, loggedLog.Level, zap.ErrorLevel)
	assert.Equal(t, loggedLog.Message, "error log")
}

func TestJsLoggerDebug(t *testing.T) {
	r := goja.New()
	observer, logs := observer.New(zap.DebugLevel)

	obs := zap.New(observer)
	jsLoggerInst, err := NewJsLogger(context.Background(), r, obs)
	if err != nil {
		t.Error("Failed to instantiate jsLogger")
	}
	_ = r.Set("logger", jsLoggerInst)

	SCRIPT := `
var s = 'debug';
logger.debug('%s log', s);
`
	_, err = r.RunString(SCRIPT)
	if err != nil {
		t.Error("Failed to run JS script")
	}

	assert.Equal(t, 1, logs.Len())
	loggedLog := logs.TakeAll()[0]
	assert.Equal(t, loggedLog.Level, zap.DebugLevel)
	assert.Equal(t, loggedLog.Message, "debug log")
}

func TestJsLoggerWithField(t *testing.T) {
	r := goja.New()
	observer, logs := observer.New(zap.InfoLevel)

	obs := zap.New(observer)
	jsLoggerInst, err := NewJsLogger(context.Background(), r, obs)
	if err != nil {
		t.Error("Failed to instantiate jsLogger")
	}
	_ = r.Set("logger", jsLoggerInst)

	SCRIPT := `
var s = 'info';
var l = logger.withField('foo', 'bar');
l.info('some log')
`
	_, err = r.RunString(SCRIPT)
	if err != nil {
		t.Error("Failed to run JS script")
	}

	assert.Equal(t, 1, logs.Len())
	loggedLog := logs.TakeAll()[0]
	assert.Equal(t, loggedLog.Message, "some log")
	assert.EqualValues(t, []zap.Field{{Key: "foo", String: "bar", Type: zapcore.StringType}}, loggedLog.Context)
}

func TestJsLoggerWithFields(t *testing.T) {
	r := goja.New()
	observer, logs := observer.New(zap.InfoLevel)

	obs := zap.New(observer)
	jsLoggerInst, err := NewJsLogger(context.Background(), r, obs)
	if err != nil {
		t.Error("Failed to instantiate jsLogger")
	}
	_ = r.Set("logger", jsLoggerInst)

	SCRIPT := `
var s = 'info';

var l1 = logger.withField('logger', 'l1');
var l2 = logger.withFields({logger: 'l2', n: 1});
l1.info('logger one')
l2.info('logger two')
`
	_, err = r.RunString(SCRIPT)
	if err != nil {
		t.Error("Failed to run JS script")
	}

	assert.Equal(t, 2, logs.Len())
	firstLog := logs.All()[0]
	assert.Equal(t, firstLog.Message, "logger one")
	assert.EqualValues(t, []zap.Field{
		{Key: "logger", String: "l1", Type: zapcore.StringType},
	}, firstLog.Context)

	secondLog := logs.All()[1]
	assert.Equal(t, secondLog.Message, "logger two")
	assert.Len(t, secondLog.Context, 2)
	assert.Contains(t, secondLog.Context,
		zap.Field{Key: "logger", String: "l2", Type: zapcore.StringType})
	assert.Contains(t, secondLog.Context,
		zap.Field{Key: "n", Integer: 1, Type: zapcore.Int64Type})
}

// JavaScript hooks log through the request logger they are given, which already carries the trace ID and the request
// fields, so their logs carry each of those exactly once.
func TestJsHookLoggerUsesRequestLogger(t *testing.T) {
	rt, _, err := runtimeWithModules(t, map[string]string{
		"index.js": `
function beforeChannelJoin(ctx, logger, nk, envelope) { logger.info('hook'); return envelope; }
function afterChannelJoin(ctx, logger, nk, output, input) { logger.info('hook'); }
function beforeGetAccount(ctx, logger, nk) { logger.info('hook'); }
function afterGetAccount(ctx, logger, nk, account) { logger.info('hook'); }
var InitModule = function(ctx, logger, nk, initializer) {
	initializer.registerRtBefore("ChannelJoin", beforeChannelJoin);
	initializer.registerRtAfter("ChannelJoin", afterChannelJoin);
	initializer.registerBeforeGetAccount(beforeGetAccount);
	initializer.registerAfterGetAccount(afterGetAccount);
};
`,
	})
	require.NoError(t, err)

	const rtID = "*rtapi.envelope_channeljoin"
	traceID := uuid.Must(uuid.NewV4()).String()
	userID := uuid.Must(uuid.NewV4()).String()
	sessionID := uuid.Must(uuid.NewV4()).String()
	ctx := context.WithValue(context.Background(), ctxTraceId{}, traceID)
	envelope := &rtapi.Envelope{Message: &rtapi.Envelope_ChannelJoin{ChannelJoin: &rtapi.ChannelJoin{Target: "room", Type: 1}}}

	hooks := []struct {
		name string
		call func(logger *zap.Logger) error
	}{
		{"BeforeRt", func(logger *zap.Logger) error {
			_, err := rt.BeforeRt(rtID)(ctx, logger, traceID, userID, "user", nil, 0, sessionID, "", "", "", envelope)
			return err
		}},
		{"AfterRt", func(logger *zap.Logger) error {
			return rt.AfterRt(rtID)(ctx, logger, traceID, userID, "user", nil, 0, sessionID, "", "", "", envelope, envelope)
		}},
		{"BeforeReq", func(logger *zap.Logger) error {
			err, _ := rt.BeforeGetAccount()(ctx, logger, traceID, userID, "user", nil, 0, "", "")
			return err
		}},
		{"AfterReq", func(logger *zap.Logger) error {
			return rt.AfterGetAccount()(ctx, logger, traceID, userID, "user", nil, 0, "", "", &api.Account{User: &api.User{Id: userID}})
		}},
	}

	for _, hook := range hooks {
		t.Run(hook.name, func(t *testing.T) {
			core, logs := observer.New(zap.InfoLevel)
			// As built by the pipeline or an API handler: trace ID and request fields already attached.
			requestLogger := zap.New(core).With(zap.String("trace_id", traceID), zap.String("request", "fields"))

			require.NoError(t, hook.call(requestLogger))

			entries := logs.FilterMessage("hook").All()
			require.Len(t, entries, 1, "hook logs through the request logger")
			fieldCount := make(map[string]int)
			for _, field := range entries[0].Context {
				fieldCount[field.Key]++
			}
			assert.Equal(t, 1, fieldCount["trace_id"], "trace_id fields")
			assert.Equal(t, 1, fieldCount["request"], "request fields")
			assert.Equal(t, 1, fieldCount["api_id"], "api_id fields")
		})
	}
}
