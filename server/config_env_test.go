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
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
)

func TestConvertRuntimeEnv(t *testing.T) {
	testCases := []struct {
		name     string
		existing map[string]string
		merge    []string
		want     map[string]string
	}{
		{"nothing to merge", nil, nil, map[string]string{}},
		{"key and value", nil, []string{"A=b"}, map[string]string{"A": "b"}},
		{"value containing separators", nil, []string{"A=b=c"}, map[string]string{"A": "b=c"}},
		{"empty value", nil, []string{"A="}, map[string]string{"A": ""}},
		{"empty key", nil, []string{"=v"}, map[string]string{"": "v"}},
		{"existing values kept", map[string]string{"A": "1"}, []string{"B=2"}, map[string]string{"A": "1", "B": "2"}},
		{"existing value replaced", map[string]string{"A": "1"}, []string{"A=2"}, map[string]string{"A": "2"}},
		{"later value wins", nil, []string{"A=1", "A=2"}, map[string]string{"A": "2"}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, convertRuntimeEnv(zap.NewNop(), tc.existing, tc.merge))
		})
	}
}

func TestConvertRuntimeEnvDoesNotModifyExisting(t *testing.T) {
	existing := map[string]string{"A": "1"}
	_ = convertRuntimeEnv(zap.NewNop(), existing, []string{"A=2", "B=3"})
	assert.Equal(t, map[string]string{"A": "1"}, existing)
}
