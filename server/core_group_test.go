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

	"github.com/gofrs/uuid/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBanGroupUsersBansEveryUser(t *testing.T) {
	ctx := context.Background()
	db := NewDB(t)
	defer db.Close()

	owner := uuid.Must(uuid.NewV4())
	members := []uuid.UUID{uuid.Must(uuid.NewV4()), uuid.Must(uuid.NewV4()), uuid.Must(uuid.NewV4())}
	InsertUser(t, db, owner)
	for _, member := range members {
		InsertUser(t, db, member)
	}

	group, err := CreateGroup(ctx, logger, db, owner, owner, uuid.Must(uuid.NewV4()).String(), "en", "", "", "{}", true, 100)
	require.NoError(t, err)
	groupID := uuid.Must(uuid.FromString(group.Id))
	require.NoError(t, AddGroupUsers(ctx, logger, db, &testTracker{}, &DummyMessageRouter{}, uuid.Nil, groupID, members))

	// Ban every member in a single call.
	require.NoError(t, BanGroupUsers(ctx, logger, db, &testTracker{}, &DummyMessageRouter{}, &testStreamManager{}, uuid.Nil, groupID, members))

	for _, member := range members {
		var state int
		err := db.QueryRowContext(ctx, "SELECT state FROM group_edge WHERE source_id = $1 AND destination_id = $2", groupID, member).Scan(&state)
		require.NoError(t, err, "user %v has no group edge", member)
		assert.Equal(t, BANNED_CODE, state, "user %v group edge state", member)
	}
}
