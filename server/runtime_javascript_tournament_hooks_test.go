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

	"github.com/dop251/goja"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestRuntimeJSTournamentHooksJoinRequired(t *testing.T) {
	vm := goja.New()
	_, err := vm.RunString(`
function checkTournament(ctx, logger, nk, tournament, end, reset) {
    if (tournament.joinRequired !== (tournament.id === "must-join")) {
        throw new Error("unexpected joinRequired for " + tournament.id + ": " + tournament.joinRequired);
    }
}
`)
	require.NoError(t, err)

	logger := zap.NewNop()
	provider := &RuntimeProviderJS{logger: logger, poolCh: make(chan *RuntimeJS, 1)}
	provider.poolCh <- &RuntimeJS{
		logger:       logger,
		vm:           vm,
		env:          vm.NewObject(),
		nkInst:       goja.Undefined(),
		nakamaModule: &RuntimeJavascriptNakamaModule{},
		callbacks: &RuntimeJavascriptCallbacks{
			TournamentEnd:   "checkTournament",
			TournamentReset: "checkTournament",
		},
	}

	for _, hook := range []struct {
		name string
		run  func(context.Context, *api.Tournament, int64, int64) error
	}{
		{"end", provider.TournamentEnd},
		{"reset", provider.TournamentReset},
	} {
		t.Run(hook.name, func(t *testing.T) {
			tournament := &api.Tournament{
				Id:           "must-join",
				JoinRequired: true,
				Metadata:     "{}",
				CreateTime:   &timestamppb.Timestamp{Seconds: 1700000000},
				StartTime:    &timestamppb.Timestamp{Seconds: 1700000100},
			}
			require.NoError(t, hook.run(t.Context(), tournament, 1700000200, 1700000300))

			tournament.Id = "open"
			tournament.JoinRequired = false
			require.NoError(t, hook.run(t.Context(), tournament, 1700000200, 1700000300))
		})
	}
}
