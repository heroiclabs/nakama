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

func TestServer_BanGroupUsersMultiple(t *testing.T) {
	ctx := context.Background()
	db := NewDB(t)
	defer db.Close()

	router := &DummyMessageRouter{}
	sessionRegistry := NewLocalSessionRegistry(metrics)
	tracker := &LocalTracker{sessionRegistry: sessionRegistry}

	superadminID := uuid.Must(uuid.NewV4())
	userA := uuid.Must(uuid.NewV4())
	userB := uuid.Must(uuid.NewV4())
	userC := uuid.Must(uuid.NewV4())

	InsertUser(t, db, superadminID)
	InsertUser(t, db, userA)
	InsertUser(t, db, userB)
	InsertUser(t, db, userC)

	group, err := CreateGroup(ctx, logger, db, superadminID, superadminID, "ban-test-"+GenerateString(), "en", "", "", "{}", true, 10)
	require.NoError(t, err)
	groupID := uuid.Must(uuid.FromString(group.Id))

	for _, uid := range []uuid.UUID{userA, userB, userC} {
		require.NoError(t, JoinGroup(ctx, logger, db, tracker, router, groupID, uid, uid.String()))
	}

	// Ban all three users in a single request.
	err = BanGroupUsers(ctx, logger, db, tracker, router, nil, superadminID, groupID, []uuid.UUID{userA, userB, userC})
	require.NoError(t, err)

	// Verify all three users have a banned edge (state = 4).
	assertBannedEdges := func() {
		rows, err := db.QueryContext(ctx, "SELECT destination_id, state FROM group_edge WHERE source_id = $1::UUID AND destination_id = ANY($2::UUID[])", groupID, []uuid.UUID{userA, userB, userC})
		require.NoError(t, err)
		defer rows.Close()

		states := make(map[uuid.UUID]int)
		for rows.Next() {
			var dst uuid.UUID
			var state int
			require.NoError(t, rows.Scan(&dst, &state))
			states[dst] = state
		}
		require.NoError(t, rows.Err())

		assert.Equal(t, map[uuid.UUID]int{
			userA: 4,
			userB: 4,
			userC: 4,
		}, states)
	}
	assertBannedEdges()

	// Verify edge_count reflects only the superadmin remaining.
	var edgeCount int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT edge_count FROM groups WHERE id = $1::UUID", groupID).Scan(&edgeCount))
	assert.Equal(t, 1, edgeCount)

	// Attempting to rejoin the open group must leave all three banned, not re-admitted as members.
	for _, uid := range []uuid.UUID{userA, userB, userC} {
		require.NoError(t, JoinGroup(ctx, logger, db, tracker, router, groupID, uid, uid.String()))
	}
	assertBannedEdges()

	require.NoError(t, db.QueryRowContext(ctx, "SELECT edge_count FROM groups WHERE id = $1::UUID", groupID).Scan(&edgeCount))
	assert.Equal(t, 1, edgeCount)
}

func TestServer_BanGroupUsersMultipleAsAdmin(t *testing.T) {
	ctx := context.Background()
	db := NewDB(t)
	defer db.Close()

	router := &DummyMessageRouter{}
	sessionRegistry := NewLocalSessionRegistry(metrics)
	tracker := &LocalTracker{sessionRegistry: sessionRegistry}

	superadminID := uuid.Must(uuid.NewV4())
	adminID := uuid.Must(uuid.NewV4())
	userA := uuid.Must(uuid.NewV4())
	userB := uuid.Must(uuid.NewV4())

	InsertUser(t, db, superadminID)
	InsertUser(t, db, adminID)
	InsertUser(t, db, userA)
	InsertUser(t, db, userB)

	group, err := CreateGroup(ctx, logger, db, superadminID, superadminID, "ban-admin-test-"+GenerateString(), "en", "", "", "{}", true, 10)
	require.NoError(t, err)
	groupID := uuid.Must(uuid.FromString(group.Id))

	for _, uid := range []uuid.UUID{adminID, userA, userB} {
		require.NoError(t, JoinGroup(ctx, logger, db, tracker, router, groupID, uid, uid.String()))
	}
	require.NoError(t, PromoteGroupUsers(ctx, logger, db, router, superadminID, groupID, []uuid.UUID{adminID}))

	// Admin bans userA, self (should be skipped), and userB in a single request.
	err = BanGroupUsers(ctx, logger, db, tracker, router, nil, adminID, groupID, []uuid.UUID{userA, adminID, userB})
	require.NoError(t, err)

	rows, err := db.QueryContext(ctx, "SELECT destination_id, state FROM group_edge WHERE source_id = $1::UUID AND destination_id = ANY($2::UUID[])", groupID, []uuid.UUID{adminID, userA, userB})
	require.NoError(t, err)
	defer rows.Close()

	states := make(map[uuid.UUID]int)
	for rows.Next() {
		var dst uuid.UUID
		var state int
		require.NoError(t, rows.Scan(&dst, &state))
		states[dst] = state
	}
	require.NoError(t, rows.Err())

	assert.Equal(t, map[uuid.UUID]int{
		adminID: 1,
		userA:   4,
		userB:   4,
	}, states)

	var edgeCount int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT edge_count FROM groups WHERE id = $1::UUID", groupID).Scan(&edgeCount))
	assert.Equal(t, 2, edgeCount)
}
