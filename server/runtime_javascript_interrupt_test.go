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
	"sync"
	"testing"
	"time"

	"github.com/dop251/goja"
	"github.com/gofrs/uuid/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc/codes"
)

func newInterruptTestRuntimeJS(t *testing.T) (*RuntimeJS, map[string]goja.Callable) {
	t.Helper()

	vm := goja.New()
	_, err := vm.RunString(`
function spin() { var end = Date.now() + 5000; while (Date.now() < end) {} }
function spinCatching() { var end = Date.now() + 5000; while (Date.now() < end) { try { while (Date.now() < end) {} } catch (e) {} } }
function add(a, b) { return a + b; }
`)
	require.NoError(t, err)

	fns := make(map[string]goja.Callable, 3)
	for _, name := range []string{"spin", "spinCatching", "add"} {
		fn, ok := goja.AssertFunction(vm.Get(name))
		require.True(t, ok)
		fns[name] = fn
	}

	r := &RuntimeJS{logger: logger, vm: vm, nakamaModule: &RuntimeJavascriptNakamaModule{}}
	r.SetContext(context.Background())
	return r, fns
}

func invokeWithContext(r *RuntimeJS, ctx context.Context, fn goja.Callable, args ...goja.Value) (goja.Value, error, codes.Code) {
	r.SetContext(ctx)
	defer r.SetContext(context.Background())
	return r.invokeFunction(RuntimeExecutionModeRPC, "test", fn, args...)
}

func TestRuntimeJSInterruptOnContextDone(t *testing.T) {
	testCases := []struct {
		name   string
		fn     string
		cancel bool
		err    error
		code   codes.Code
	}{
		{name: "deadline exceeded", fn: "spin", err: context.DeadlineExceeded, code: codes.DeadlineExceeded},
		{name: "cancelled", fn: "spin", cancel: true, err: context.Canceled, code: codes.Canceled},
		{name: "not catchable", fn: "spinCatching", err: context.DeadlineExceeded, code: codes.DeadlineExceeded},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			r, fns := newInterruptTestRuntimeJS(t)

			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			if tc.cancel {
				cancel()
				ctx, cancel = context.WithCancel(context.Background())
				time.AfterFunc(100*time.Millisecond, cancel)
			}
			defer cancel()

			start := time.Now()
			_, err, code := invokeWithContext(r, ctx, fns[tc.fn])
			require.ErrorIs(t, err, tc.err)
			assert.Equal(t, tc.code, code)
			assert.Less(t, time.Since(start), 3*time.Second)
			assert.True(t, r.discard, "an interrupted runtime must be marked so it is not reused")

			// The interrupt itself is cleared once the invocation returns.
			result, err, _ := invokeWithContext(r, context.Background(), fns["add"], r.vm.ToValue(1), r.vm.ToValue(2))
			require.NoError(t, err)
			assert.EqualValues(t, 3, result.Export())
		})
	}
}

func TestRuntimeJSInvocationSkippedWhenContextAlreadyDone(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()

	testCases := []struct {
		name string
		ctx  context.Context
		err  error
		code codes.Code
	}{
		{name: "cancelled", ctx: cancelled, err: context.Canceled, code: codes.Canceled},
		{name: "deadline exceeded", ctx: expired, err: context.DeadlineExceeded, code: codes.DeadlineExceeded},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			r, fns := newInterruptTestRuntimeJS(t)

			_, err, code := invokeWithContext(r, tc.ctx, fns["spin"])
			require.ErrorIs(t, err, tc.err)
			assert.Equal(t, tc.code, code)
			assert.False(t, r.discard, "a runtime that ran nothing must stay reusable")
		})
	}
}

func TestRuntimeJSInterruptDoesNotLeakIntoNextInvocation(t *testing.T) {
	r, fns := newInterruptTestRuntimeJS(t)

	for range 50 {
		// The context is done just as an invocation returns, so the interrupt is triggered while nothing is running.
		ctx, cancel := context.WithCancel(context.Background())
		stopInterrupt := interruptOnDone(r.vm, ctx)
		cancel()
		stopInterrupt()
		// Give any interrupt still pending time to land, it must not affect the next invocation.
		time.Sleep(time.Millisecond)

		result, err, _ := invokeWithContext(r, context.Background(), fns["add"], r.vm.ToValue(1), r.vm.ToValue(2))
		require.NoError(t, err, "an earlier interrupt must not affect a later invocation")
		require.EqualValues(t, 3, result.Export())
	}
	assert.False(t, r.discard, "a runtime is only marked when an invocation is actually interrupted")
}

// afterFuncRecordingContext counts how often context.AfterFunc starts and stops watching it. It hides the values of the
// context it wraps, so context.AfterFunc uses its AfterFunc method rather than that context directly.
type afterFuncRecordingContext struct {
	context.Context
	registered, stopped int
}

func (c *afterFuncRecordingContext) Value(any) any { return nil }

func (c *afterFuncRecordingContext) AfterFunc(f func()) func() bool {
	c.registered++
	stop := context.AfterFunc(c.Context, f)
	return func() bool {
		c.stopped++
		return stop()
	}
}

func TestRuntimeJSInterruptStoppedWhenCallPanics(t *testing.T) {
	vm := goja.New()
	fn, ok := goja.AssertFunction(vm.ToValue(func(goja.FunctionCall) goja.Value { panic("native panic") }))
	require.True(t, ok)

	inner, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := &afterFuncRecordingContext{Context: inner}
	require.PanicsWithValue(t, "native panic", func() { _, _ = callInterruptible(vm, ctx, fn) })
	require.Equal(t, 1, ctx.registered, "the call watched its context")
	assert.Equal(t, 1, ctx.stopped, "the panic must not leave the context watched, or cancelling it would interrupt whatever runs next")

	// Nothing is watching the context any more, so cancelling it leaves the next invocation alone.
	cancel()
	result, err := vm.RunString("1 + 2")
	require.NoError(t, err)
	assert.EqualValues(t, 3, result.Export())
}

func TestRuntimeJSRpcInterruptedOnContextDone(t *testing.T) {
	modules := map[string]string{
		"index.js": `
function spin(ctx, logger, nk, payload) {
	var end = Date.now() + 5000;
	while (Date.now() < end) {
		try {
			while (Date.now() < end) {}
		} catch (e) {}
	}
}

var InitModule = function(ctx, logger, nk, initializer) {
	initializer.registerRpc("spin", spin);
};
`,
	}

	rt, _, err := runtimeWithModules(t, modules)
	require.NoError(t, err)

	fn := rt.Rpc("spin")
	require.NotNil(t, fn)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err, code := fn(ctx, nil, nil, "", "", "", nil, 0, "", "", "", "", "")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, codes.DeadlineExceeded, code)
	assert.Less(t, time.Since(start), 3*time.Second)
}

// newInterruptTestRuntimeProviderJS returns a pool of at most maxCount runtimes created by newRuntime, along with a count
// of the runtimes created.
func newInterruptTestRuntimeProviderJS(maxCount int, newRuntime func() *RuntimeJS) (*RuntimeProviderJS, *atomic.Int32) {
	created := atomic.NewInt32(0)
	rp := &RuntimeProviderJS{
		logger:       logger,
		metrics:      metrics,
		poolCh:       make(chan *RuntimeJS, maxCount),
		discardedCh:  make(chan struct{}, maxCount),
		maxCount:     uint32(maxCount),
		currentCount: atomic.NewUint32(0),
		newFn: func() *RuntimeJS {
			created.Inc()
			return newRuntime()
		},
	}
	return rp, created
}

func TestRuntimeProviderJSDiscardsInterruptedRuntime(t *testing.T) {
	rp, created := newInterruptTestRuntimeProviderJS(1, func() *RuntimeJS {
		r, _ := newInterruptTestRuntimeJS(t)
		return r
	})

	r, err := rp.Get(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 1, created.Load())

	// A runtime that completed normally is returned to the pool and reused.
	rp.Put(r)
	reused, err := rp.Get(t.Context())
	require.NoError(t, err)
	require.Same(t, r, reused)
	require.EqualValues(t, 1, created.Load())

	spin, ok := goja.AssertFunction(r.vm.Get("spin"))
	require.True(t, ok)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err, _ = invokeWithContext(r, ctx, spin)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// An interrupted runtime is discarded, and its place in the pool freed.
	rp.Put(r)
	assert.Empty(t, rp.poolCh)
	assert.EqualValues(t, 0, rp.currentCount.Load())

	replacement, err := rp.Get(t.Context())
	require.NoError(t, err)
	assert.NotSame(t, r, replacement)
	assert.EqualValues(t, 2, created.Load())
	assert.EqualValues(t, 1, rp.currentCount.Load())
}

func TestRuntimeProviderJSDiscardsPanickedRuntime(t *testing.T) {
	rp, created := newInterruptTestRuntimeProviderJS(1, func() *RuntimeJS {
		r, _ := newInterruptTestRuntimeJS(t)
		return r
	})

	r, err := rp.Get(t.Context())
	require.NoError(t, err)

	fn, ok := goja.AssertFunction(r.vm.ToValue(func(goja.FunctionCall) goja.Value { panic("native panic") }))
	require.True(t, ok)
	var result goja.Value
	var code codes.Code
	require.NotPanics(t, func() { result, err, code = invokeWithContext(r, t.Context(), fn) })
	assert.Nil(t, result)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "native panic", "panic details must not reach the client")
	assert.Equal(t, codes.Internal, code)
	assert.True(t, r.discard, "a runtime that panicked must be marked so it is not reused")

	rp.Put(r)
	assert.Empty(t, rp.poolCh)
	assert.EqualValues(t, 0, rp.currentCount.Load())

	replacement, err := rp.Get(t.Context())
	require.NoError(t, err)
	assert.NotSame(t, r, replacement)
	assert.EqualValues(t, 2, created.Load())
}

func TestRuntimeProviderJSDiscardWakesWaitingCaller(t *testing.T) {
	rp, created := newInterruptTestRuntimeProviderJS(1, func() *RuntimeJS { return &RuntimeJS{} })

	r, err := rp.Get(t.Context())
	require.NoError(t, err)

	// The pool is at capacity, so this caller waits for a runtime.
	got := make(chan *RuntimeJS, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		waited, _ := rp.Get(ctx)
		got <- waited
	}()
	time.Sleep(100 * time.Millisecond)

	r.discard = true
	rp.Put(r)

	select {
	case replacement := <-got:
		require.NotNil(t, replacement, "a waiting caller must be able to allocate a replacement for a discarded runtime")
		assert.NotSame(t, r, replacement)
	case <-time.After(5 * time.Second):
		t.Fatal("a waiting caller was not woken when a runtime was discarded")
	}
	assert.EqualValues(t, 2, created.Load())
	assert.EqualValues(t, 1, rp.currentCount.Load())
}

func TestRuntimeProviderJSCapacityUnderConcurrentDiscards(t *testing.T) {
	const maxCount = 4
	rp, _ := newInterruptTestRuntimeProviderJS(maxCount, func() *RuntimeJS { return &RuntimeJS{} })

	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			for j := range 200 {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				r, err := rp.Get(ctx)
				cancel()
				if !assert.NoError(t, err) {
					return
				}
				assert.LessOrEqual(t, rp.currentCount.Load(), uint32(maxCount))
				r.discard = (i+j)%3 == 0
				rp.Put(r)
			}
		})
	}
	wg.Wait()

	// Every runtime still counted is idle in the pool, so discarded runtimes did not permanently shrink it.
	assert.EqualValues(t, len(rp.poolCh), rp.currentCount.Load())
	assert.LessOrEqual(t, rp.currentCount.Load(), uint32(maxCount))
	for range maxCount {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := rp.Get(ctx)
		cancel()
		require.NoError(t, err, "the pool must still provide its full capacity")
	}
}

const interruptTestMatchModule = `
function spin(ms) {
	var end = Date.now() + ms;
	while (Date.now() < end) {
		try {
			while (Date.now() < end) {}
		} catch (e) {}
	}
}
function matchInit(ctx, logger, nk, params) {
	return { state: {}, tickRate: 10, label: "" };
}
function matchJoinAttempt(ctx, logger, nk, dispatcher, tick, state, presence, metadata) {
	return { state: state, accept: true };
}
function matchJoin(ctx, logger, nk, dispatcher, tick, state, presences) {
	return { state: state };
}
function matchLeave(ctx, logger, nk, dispatcher, tick, state, presences) {
	return { state: state };
}
function matchLoop(ctx, logger, nk, dispatcher, tick, state, messages) {
	logger.info("match loop started");
	spin(10000);
	return { state: state };
}
function matchTerminate(ctx, logger, nk, dispatcher, tick, state, graceSeconds) {
	spin(300);
	return { state: state };
}
function matchSignal(ctx, logger, nk, dispatcher, tick, state, data) {
	logger.info("match signal started");
	spin(10000);
	return { state: state, data: data };
}
`

func newInterruptTestMatchCore(t *testing.T, matchLogger *zap.Logger, matchRegistry MatchRegistry, id uuid.UUID, stopped *atomic.Bool) RuntimeMatchCore {
	t.Helper()

	program, err := goja.Compile(JsEntrypointFilename, interruptTestMatchModule, true)
	require.NoError(t, err)
	modCache := &RuntimeJSModuleCache{Names: make([]string, 0, 1), Modules: make(map[string]*RuntimeJSModule, 1)}
	modCache.Add(&RuntimeJSModule{Name: JsEntrypointFilename, Program: program})

	handlers := &jsMatchHandlers{
		initFn:        "matchInit",
		joinAttemptFn: "matchJoinAttempt",
		joinFn:        "matchJoin",
		leaveFn:       "matchLeave",
		loopFn:        "matchLoop",
		terminateFn:   "matchTerminate",
		signalFn:      "matchSignal",
	}

	core, err := NewRuntimeJavascriptMatchCore(matchLogger, "interrupt_test", nil, protojsonMarshaler, protojsonUnmarshaler, NewConfig(matchLogger), nil, nil, nil, nil, nil, nil, nil, nil, matchRegistry, nil, nil, metrics, nil, &testMessageRouter{}, nil, nil, nil, nil, nil, id, "node", "", stopped, handlers, modCache, nil)
	require.NoError(t, err)
	return core
}

func TestRuntimeJSMatchHandlerInterruptedWhenMatchStops(t *testing.T) {
	obsCore, logs := observer.New(zap.InfoLevel)
	core := newInterruptTestMatchCore(t, zap.New(obsCore), nil, uuid.Must(uuid.NewV4()), atomic.NewBool(false))

	type result struct {
		err     error
		elapsed time.Duration
	}
	done := make(chan result, 1)
	go func() {
		start := time.Now()
		_, _, err := core.MatchSignal(0, map[string]any{}, "")
		done <- result{err: err, elapsed: time.Since(start)}
	}()
	require.Eventually(t, func() bool {
		return logs.FilterMessage("match signal started").Len() > 0
	}, 5*time.Second, 10*time.Millisecond)

	core.Cancel()

	select {
	case res := <-done:
		require.ErrorIs(t, res.err, errMatchStopped)
		assert.Less(t, res.elapsed, 5*time.Second)
	case <-time.After(5 * time.Second):
		t.Fatal("match handler was not interrupted when the match stopped")
	}
}

func TestRuntimeJSMatchHandlerNotRunWhenInvokedAfterMatchStops(t *testing.T) {
	core := newInterruptTestMatchCore(t, logger, nil, uuid.Must(uuid.NewV4()), atomic.NewBool(false))
	core.Cancel()

	// A handler that returns at once would otherwise usually finish before the asynchronous interrupt lands.
	_, err := core.MatchJoin(0, map[string]any{"key": "value"}, nil)
	require.ErrorIs(t, err, errMatchStopped, "a short handler invoked once the match has stopped must not run")

	_, err = core.MatchTerminate(0, map[string]any{"key": "value"}, 1)
	require.ErrorIs(t, err, errMatchStopped, "a long handler invoked once the match has stopped must not run")
}

func TestRuntimeJSMatchStuckHandlerStoppedWithMatch(t *testing.T) {
	obsCore, logs := observer.New(zap.InfoLevel)
	testLogger := zap.New(obsCore)
	config := NewConfig(testLogger)
	config.Match.LabelUpdateIntervalMs = int(time.Hour / time.Millisecond)

	matchRegistry := NewLocalMatchRegistry(testLogger, testLogger, config, &testSessionRegistry{}, &testTracker{}, &testMessageRouter{}, metrics, "node")
	createFn := func(_ context.Context, matchLogger *zap.Logger, id uuid.UUID, _ string, stopped *atomic.Bool, _ string) (RuntimeMatchCore, error) {
		return newInterruptTestMatchCore(t, matchLogger, matchRegistry, id, stopped), nil
	}

	_, err := matchRegistry.CreateMatch(t.Context(), createFn, "interrupt_test", nil)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return logs.FilterMessage("match loop started").Len() > 0
	}, 5*time.Second, 10*time.Millisecond)

	// Stopping without a grace period stops the match while its loop is stuck, and the loop is interrupted.
	matchRegistry.Stop(0)

	require.Eventually(t, func() bool {
		return logs.FilterMessage("Stopping match after error from match_loop execution").Len() > 0
	}, 5*time.Second, 10*time.Millisecond)
	entry := logs.FilterMessage("Stopping match after error from match_loop execution").All()[0]
	assert.Equal(t, errMatchStopped.Error(), entry.ContextMap()["error"])
}
