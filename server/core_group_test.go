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
	"fmt"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBanGroupUsers_MultipleUsers(t *testing.T) {
	ctx := context.Background()
	db := NewDB(t)
	router := &DummyMessageRouter{}
	tracker := &testTracker{}
	streamManager := testStreamManager{}

	creatorID := uuid.Must(uuid.NewV4())
	userAID := uuid.Must(uuid.NewV4())
	userBID := uuid.Must(uuid.NewV4())

	InsertUser(t, db, creatorID)
	InsertUser(t, db, userAID)
	InsertUser(t, db, userBID)

	group, err := CreateGroup(ctx, logger, db, creatorID, creatorID, fmt.Sprintf("ban-test-%s", uuid.Must(uuid.NewV4()).String()[:8]), "en", "", "", "{}", true, 100)
	require.NoError(t, err)
	require.NotNil(t, group)
	groupID, err := uuid.FromString(group.Id)
	require.NoError(t, err)

	require.NoError(t, AddGroupUsers(ctx, logger, db, tracker, router, creatorID, groupID, []uuid.UUID{userAID, userBID}))

	require.NoError(t, BanGroupUsers(ctx, logger, db, tracker, router, streamManager, creatorID, groupID, []uuid.UUID{userAID, userBID}))

	for _, uid := range []uuid.UUID{userAID, userBID} {
		var state int
		var count int
		err := db.QueryRowContext(ctx, `SELECT count(*), COALESCE(max(state), -1) FROM group_edge WHERE source_id = $1 AND destination_id = $2 AND state = $3`, groupID, uid, BANNED_CODE).Scan(&count, &state)
		require.NoError(t, err)
		assert.Equalf(t, 1, count, "expected banned edge (state=%d) for user %s", BANNED_CODE, uid)
		var nonBanned int
		require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM group_edge WHERE source_id = $1 AND destination_id = $2 AND state != $3`, groupID, uid, BANNED_CODE).Scan(&nonBanned))
		assert.Equalf(t, 0, nonBanned, "expected no non-banned edge for user %s", uid)
	}

	var positions []int64
	rows, err := db.QueryContext(ctx, `SELECT position FROM group_edge WHERE source_id = $1 AND state = $2 ORDER BY position`, groupID, BANNED_CODE)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var p int64
		require.NoError(t, rows.Scan(&p))
		positions = append(positions, p)
	}
	require.NoError(t, rows.Err())
	assert.Len(t, positions, 2, "expected 2 banned edges")
	if len(positions) == 2 {
		assert.Less(t, positions[0], positions[1], "banned positions must be strictly increasing")
	}
}
