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

	"github.com/heroiclabs/nakama-common/runtime"
)

type runtimeGoContext struct {
	context.Context
	n    int
	keys [15]string
	vals [15]any
}

func (c *runtimeGoContext) set(key string, value any) {
	c.keys[c.n] = key
	c.vals[c.n] = value
	c.n++
}

func (c *runtimeGoContext) Value(key any) any {
	if k, ok := key.(string); ok {
		for i := 0; i < c.n; i++ {
			if c.keys[i] == k {
				return c.vals[i]
			}
		}
	}
	return c.Context.Value(key)
}

func NewRuntimeGoContext(ctx context.Context, node, version string, env map[string]string, mode RuntimeExecutionMode, headers, queryParams map[string][]string, traceID string, sessionExpiry int64, userID, username string, vars map[string]string, sessionID, clientIP, clientPort, lang string) context.Context {
	c := &runtimeGoContext{Context: ctx}
	c.set(runtime.RUNTIME_CTX_ENV, env)
	c.set(runtime.RUNTIME_CTX_MODE, mode.String())
	c.set(runtime.RUNTIME_CTX_NODE, node)
	c.set(runtime.RUNTIME_CTX_VERSION, version)

	if headers != nil {
		c.set(runtime.RUNTIME_CTX_HEADERS, headers)
	}
	if queryParams != nil {
		c.set(runtime.RUNTIME_CTX_QUERY_PARAMS, queryParams)
	}

	if userID != "" {
		c.set(runtime.RUNTIME_CTX_USER_ID, userID)
		c.set(runtime.RUNTIME_CTX_USERNAME, username)
		if vars != nil {
			c.set(runtime.RUNTIME_CTX_VARS, vars)
		}
		c.set(runtime.RUNTIME_CTX_USER_SESSION_EXP, sessionExpiry)
		if sessionID != "" {
			c.set(runtime.RUNTIME_CTX_SESSION_ID, sessionID)
			// Lang is never reported without session ID.
			c.set(runtime.RUNTIME_CTX_LANG, lang)
		}
	}

	if clientIP != "" {
		c.set(runtime.RUNTIME_CTX_CLIENT_IP, clientIP)
	}
	if clientPort != "" {
		c.set(runtime.RUNTIME_CTX_CLIENT_PORT, clientPort)
	}

	if traceID != "" {
		c.set(runtime.RUNTIME_CTX_TRACE_ID, traceID)
	}

	return c
}
