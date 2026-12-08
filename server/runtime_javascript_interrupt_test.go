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
	"time"

	"github.com/dop251/goja"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	r, fns := newInterruptTestRuntimeJS(t)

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

			// The interrupted runtime is reusable.
			result, err, _ := invokeWithContext(r, context.Background(), fns["add"], r.vm.ToValue(1), r.vm.ToValue(2))
			require.NoError(t, err)
			assert.EqualValues(t, 3, result.Export())
		})
	}
}

func TestRuntimeJSInterruptDoesNotLeakIntoNextInvocation(t *testing.T) {
	r, fns := newInterruptTestRuntimeJS(t)

	for range 50 {
		// The context is done just as an invocation returns, so the interrupt is triggered while nothing is running.
		ctx, cancel := context.WithCancel(context.Background())
		stopInterrupt := r.interruptOnDone(ctx)
		cancel()
		stopInterrupt()
		// Give any interrupt still pending time to land, it must not affect the next invocation.
		time.Sleep(time.Millisecond)

		result, err, _ := invokeWithContext(r, context.Background(), fns["add"], r.vm.ToValue(1), r.vm.ToValue(2))
		require.NoError(t, err, "an earlier interrupt must not affect a later invocation")
		require.EqualValues(t, 3, result.Export())
	}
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
