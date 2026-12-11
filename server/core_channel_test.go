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
	"strings"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChannelIdToStream(t *testing.T) {
	group := uuid.Must(uuid.NewV4())
	user1 := uuid.Must(uuid.NewV4())
	user2 := uuid.Must(uuid.NewV4())

	t.Run("parses valid channel IDs", func(t *testing.T) {
		testCases := []struct {
			id   string
			want PresenceStream
		}{
			{id: "2...room", want: PresenceStream{Mode: StreamModeChannel, Label: "room"}},
			// Everything after the third separator is the room name, dots included.
			{id: "2...room.with.dots", want: PresenceStream{Mode: StreamModeChannel, Label: "room.with.dots"}},
			// Longest allowed room name.
			{id: "2..." + strings.Repeat("a", 64), want: PresenceStream{Mode: StreamModeChannel, Label: strings.Repeat("a", 64)}},
			{id: "3." + group.String() + "..", want: PresenceStream{Mode: StreamModeGroup, Subject: group}},
			{id: "4." + user1.String() + "." + user2.String() + ".", want: PresenceStream{Mode: StreamModeDM, Subject: user1, Subcontext: user2}},
		}
		for _, tc := range testCases {
			res, err := ChannelIdToStream(tc.id)
			require.NoError(t, err, "channel ID %q", tc.id)
			assert.Equal(t, tc.want, res.Stream, "channel ID %q", tc.id)
		}
	})

	t.Run("rejects invalid channel IDs", func(t *testing.T) {
		testCases := []struct {
			name string
			id   string
		}{
			{"empty", ""},
			{"no separators", "2"},
			{"too few separators", "2..room"},
			{"wrong separator", "2:::room"},
			{"empty room name", "2..."},
			{"room name too long", "2..." + strings.Repeat("a", 65)},
			{"room with a subject", "2." + group.String() + "..room"},
			{"room with a subcontext", "2.." + user1.String() + ".room"},
			{"group with a subcontext", "3." + group.String() + "." + user1.String() + "."},
			{"group with a label", "3." + group.String() + "..label"},
			{"bad group ID", "3.not-a-uuid.."},
			{"DM with a label", "4." + user1.String() + "." + user2.String() + ".label"},
			{"bad first DM user ID", "4.not-a-uuid." + user2.String() + "."},
			{"bad second DM user ID", "4." + user1.String() + ".not-a-uuid."},
			{"unknown mode", "5...room"},
			{"no mode", "...room"},
		}
		for _, tc := range testCases {
			_, err := ChannelIdToStream(tc.id)
			assert.ErrorIs(t, err, runtime.ErrChannelIDInvalid, "%s: channel ID %q", tc.name, tc.id)
		}
	})

	t.Run("parses IDs built from streams back to the same stream", func(t *testing.T) {
		for _, stream := range []PresenceStream{
			{Mode: StreamModeChannel, Label: "room"},
			{Mode: StreamModeChannel, Label: "room.with.dots"},
			{Mode: StreamModeGroup, Subject: group},
			{Mode: StreamModeDM, Subject: user1, Subcontext: user2},
		} {
			id, err := StreamToChannelId(stream)
			require.NoError(t, err)
			res, err := ChannelIdToStream(id)
			require.NoError(t, err, "channel ID %q", id)
			assert.Equal(t, stream, res.Stream, "channel ID %q", id)
		}
	})
}
