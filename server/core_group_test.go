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
	"database/sql"
	"fmt"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newGroupWithMembers creates a group owned by a new user, and adds count other new users to it as members.
func newGroupWithMembers(t *testing.T, db *sql.DB, count int) (groupID uuid.UUID, members []uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	owner := uuid.Must(uuid.NewV4())
	InsertUser(t, db, owner)
	for range count {
		member := uuid.Must(uuid.NewV4())
		InsertUser(t, db, member)
		members = append(members, member)
	}

	group, err := CreateGroup(ctx, logger, db, owner, owner, uuid.Must(uuid.NewV4()).String(), "en", "", "", "{}", true, 100)
	require.NoError(t, err)
	groupID = uuid.Must(uuid.FromString(group.Id))
	require.NoError(t, AddGroupUsers(ctx, logger, db, &testTracker{}, &DummyMessageRouter{}, uuid.Nil, groupID, members))
	return groupID, members
}

// assertBannedFromGroup checks the user has a single banned edge from the group, and no edge to it as a member.
func assertBannedFromGroup(t *testing.T, db *sql.DB, groupID, userID uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	var state int
	err := db.QueryRowContext(ctx, "SELECT state FROM group_edge WHERE source_id = $1 AND destination_id = $2", groupID, userID).Scan(&state)
	require.NoError(t, err, "user %v has no group edge", userID)
	assert.Equal(t, BANNED_CODE, state, "user %v group edge state", userID)

	var userEdges int
	err = db.QueryRowContext(ctx, "SELECT COUNT(*) FROM group_edge WHERE source_id = $1 AND destination_id = $2", userID, groupID).Scan(&userEdges)
	require.NoError(t, err)
	assert.Zero(t, userEdges, "user %v edges to the group", userID)
}

func TestBanGroupUsersBansEveryUser(t *testing.T) {
	ctx := context.Background()
	db := NewDB(t)
	defer db.Close()

	groupID, members := newGroupWithMembers(t, db, 3)

	// Ban every member in a single call.
	require.NoError(t, BanGroupUsers(ctx, logger, db, &testTracker{}, &DummyMessageRouter{}, &testStreamManager{}, uuid.Nil, groupID, members))

	for _, member := range members {
		assertBannedFromGroup(t, db, groupID, member)
	}
}

func TestBanGroupUsersBansUsersTwice(t *testing.T) {
	ctx := context.Background()
	db := NewDB(t)
	defer db.Close()

	groupID, members := newGroupWithMembers(t, db, 2)
	ban := func(userIDs ...uuid.UUID) {
		t.Helper()
		require.NoError(t, BanGroupUsers(ctx, logger, db, &testTracker{}, &DummyMessageRouter{}, &testStreamManager{}, uuid.Nil, groupID, userIDs))
	}

	// The same user twice in one call, then every member again, including the user already banned.
	ban(members[0], members[0])
	ban(members...)

	for _, member := range members {
		assertBannedFromGroup(t, db, groupID, member)
	}
	var edgeCount int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT edge_count FROM groups WHERE id = $1", groupID).Scan(&edgeCount))
	assert.Equal(t, 1, edgeCount, "only the owner is still counted as a member")
}

// A group edge recreated between the ban's delete and its insert, as a concurrent join request would, is replaced by the
// ban rather than failing it. A trigger limited to this test's group and user stands in for the concurrent writer.
func TestBanGroupUsersReplacesEdgeRecreatedDuringBan(t *testing.T) {
	ctx := context.Background()
	db := NewDB(t)
	defer db.Close()

	groupID, members := newGroupWithMembers(t, db, 1)
	member := members[0]

	// Once the ban deletes the member's edge to the group, recreate the group's edge to the member as a join request.
	const triggerName, functionName = "test_ban_recreates_group_edge", "test_ban_recreate_group_edge"
	_, err := db.ExecContext(ctx, fmt.Sprintf(`
CREATE OR REPLACE FUNCTION %[1]s() RETURNS trigger AS $$
BEGIN
	IF OLD.source_id = '%[3]s' AND OLD.destination_id = '%[2]s' THEN
		INSERT INTO group_edge (position, state, source_id, destination_id) VALUES (0, 3, '%[2]s', '%[3]s');
	END IF;
	RETURN OLD;
END
$$ LANGUAGE plpgsql`, functionName, groupID, member))
	require.NoError(t, err)
	// Deferred after db.Close, so it runs before the connection closes.
	defer func() {
		_, err := db.ExecContext(context.Background(), "DROP FUNCTION IF EXISTS "+functionName+"() CASCADE")
		assert.NoError(t, err, "dropping the test trigger")
	}()
	_, err = db.ExecContext(ctx, fmt.Sprintf("CREATE OR REPLACE TRIGGER %s AFTER DELETE ON group_edge FOR EACH ROW EXECUTE FUNCTION %s()", triggerName, functionName))
	require.NoError(t, err)

	require.NoError(t, BanGroupUsers(ctx, logger, db, &testTracker{}, &DummyMessageRouter{}, &testStreamManager{}, uuid.Nil, groupID, []uuid.UUID{member}))
	assertBannedFromGroup(t, db, groupID, member)
}
