// Copyright 2019 The Nakama Authors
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
	"bytes"
	"context"
	"encoding/base64"
	"encoding/gob"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServer_ListFriendsOfFriends(t *testing.T) {
	ctx := context.Background()

	db := NewDB(t)

	sessionRegistry := NewLocalSessionRegistry(metrics)
	statusRegistry := NewLocalStatusRegistry(logger, cfg, sessionRegistry, protojsonMarshaler)

	// user
	uid := uuid.Must(uuid.NewV4())

	uidA1 := uuid.Must(uuid.NewV4()) // friend of uid
	uidA2 := uuid.Must(uuid.NewV4()) // friend of A1
	uidA3 := uuid.Must(uuid.NewV4()) // friend of A1

	uidB1 := uuid.Must(uuid.NewV4()) // friend of uid
	uidB2 := uuid.Must(uuid.NewV4()) // friend of B1
	uidB3 := uuid.Must(uuid.NewV4()) // friend of uid, B1

	InsertUser(t, db, uid)

	t.Run("returns empty list if the user has no friends", func(t *testing.T) {
		fof, err := ListFriendsOfFriends(ctx, logger, db, statusRegistry, uid, 100, "")
		if err != nil {
			t.Fatal(err)
		}

		assert.Empty(t, fof.FriendsOfFriends)
	})

	InsertUser(t, db, uidA1)
	InsertUser(t, db, uidA2)
	InsertUser(t, db, uidA3)
	InsertUser(t, db, uidB1)
	InsertUser(t, db, uidB2)
	InsertUser(t, db, uidB3)

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := addFriend(ctx, logger, tx, uid, uidA1.String(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := addFriend(ctx, logger, tx, uidA1, uid.String(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := addFriend(ctx, logger, tx, uidA1, uidA2.String(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := addFriend(ctx, logger, tx, uidA2, uidA1.String(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := addFriend(ctx, logger, tx, uidA1, uidA3.String(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := addFriend(ctx, logger, tx, uidA3, uidA1.String(), ""); err != nil {
		t.Fatal(err)
	}

	if _, err := addFriend(ctx, logger, tx, uid, uidB1.String(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := addFriend(ctx, logger, tx, uidB1, uid.String(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := addFriend(ctx, logger, tx, uidB1, uidB2.String(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := addFriend(ctx, logger, tx, uidB2, uidB1.String(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := addFriend(ctx, logger, tx, uidB1, uidB3.String(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := addFriend(ctx, logger, tx, uidB3, uidB1.String(), ""); err != nil {
		t.Fatal(err)
	}

	if _, err := addFriend(ctx, logger, tx, uid, uidB3.String(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := addFriend(ctx, logger, tx, uidB3, uid.String(), ""); err != nil {
		t.Fatal(err)
	}

	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}

	t.Run("returns friends of friends, excluding friends in common", func(t *testing.T) {
		fof, err := ListFriendsOfFriends(ctx, logger, db, statusRegistry, uid, 100, "")
		if err != nil {
			t.Fatal(err)
		}

		resultMap := make(map[string]*api.FriendsOfFriendsList_FriendOfFriend, len(fof.FriendsOfFriends))
		for _, u := range fof.FriendsOfFriends {
			resultMap[u.User.Id] = u
		}

		assert.Len(t, fof.FriendsOfFriends, 3)
		assert.Equal(t, resultMap[uidA2.String()].Referrer, uidA1.String())
		assert.Equal(t, resultMap[uidA3.String()].Referrer, uidA1.String())
		assert.Equal(t, resultMap[uidB2.String()].Referrer, uidB1.String())
	})

	t.Run("returns a cursor if there's more pages to fetch", func(t *testing.T) {
		limit := 1
		fof, err := ListFriendsOfFriends(ctx, logger, db, statusRegistry, uid, limit, "")
		if err != nil {
			t.Fatal(err)
		}

		assert.Len(t, fof.FriendsOfFriends, limit)
		assert.NotEmpty(t, fof.Cursor)
	})

	t.Run("returns the following page if a cursor is provided", func(t *testing.T) {
		limit := 2
		fof, err := ListFriendsOfFriends(ctx, logger, db, statusRegistry, uid, limit, "")
		if err != nil {
			t.Fatal(err)
		}

		assert.Len(t, fof.FriendsOfFriends, limit)

		fof, err = ListFriendsOfFriends(ctx, logger, db, statusRegistry, uid, limit, fof.Cursor)
		if err != nil {
			t.Fatal(err)
		}

		assert.Len(t, fof.FriendsOfFriends, 1)
		assert.Empty(t, fof.Cursor)
	})
}

func TestServer_ListFriendsOfFriendsPagination(t *testing.T) {
	ctx := context.Background()

	db := NewDB(t)

	sessionRegistry := NewLocalSessionRegistry(metrics)
	statusRegistry := NewLocalStatusRegistry(logger, cfg, sessionRegistry, protojsonMarshaler)

	newUser := func() uuid.UUID {
		id := uuid.Must(uuid.NewV4())
		InsertUser(t, db, id)
		return id
	}
	befriend := func(a, b uuid.UUID) {
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		_, err = addFriend(ctx, logger, tx, a, b.String(), "")
		require.NoError(t, err)
		_, err = addFriend(ctx, logger, tx, b, a.String(), "")
		require.NoError(t, err)
		require.NoError(t, tx.Commit())
	}
	unfriend := func(a, b uuid.UUID) {
		_, err := db.ExecContext(ctx, "DELETE FROM user_edge WHERE (source_id = $1 AND destination_id = $2) OR (source_id = $2 AND destination_id = $1)", a, b)
		require.NoError(t, err)
	}
	// Friends of friends are returned ordered by referring friend, so give the user a first and a second friend in that
	// order, each with two friends of their own. A page boundary inside the first friend's results must not lose the
	// second friend's.
	setup := func() (user, first, second uuid.UUID, fofs map[string]string) {
		user = newUser()
		first, second = newUser(), newUser()
		if bytes.Compare(first.Bytes(), second.Bytes()) > 0 {
			first, second = second, first
		}
		befriend(user, first)
		befriend(user, second)
		fofs = make(map[string]string, 4)
		for _, referrer := range []uuid.UUID{first, second} {
			for range 2 {
				fof := newUser()
				befriend(referrer, fof)
				fofs[fof.String()] = referrer.String()
			}
		}
		return user, first, second, fofs
	}

	t.Run("pages through friends of every friend", func(t *testing.T) {
		user, _, _, fofs := setup()

		seen := make(map[string]string, len(fofs))
		cursor := ""
		for page := 0; ; page++ {
			require.Less(t, page, len(fofs), "more pages than friends of friends")
			list, err := ListFriendsOfFriends(ctx, logger, db, statusRegistry, user, 1, cursor)
			require.NoError(t, err)
			require.Len(t, list.FriendsOfFriends, 1)
			fof := list.FriendsOfFriends[0]
			require.NotContains(t, seen, fof.User.Id, "friend of friend returned twice")
			seen[fof.User.Id] = fof.Referrer
			if list.Cursor == "" {
				break
			}
			cursor = list.Cursor
		}

		assert.Equal(t, fofs, seen)
	})

	t.Run("continues with later friends after the cursor's friend is removed", func(t *testing.T) {
		user, first, second, fofs := setup()

		// The cursor points at the first friend's second friend.
		list, err := ListFriendsOfFriends(ctx, logger, db, statusRegistry, user, 1, "")
		require.NoError(t, err)
		require.Len(t, list.FriendsOfFriends, 1)
		require.Equal(t, first.String(), list.FriendsOfFriends[0].Referrer)
		require.NotEmpty(t, list.Cursor)

		unfriend(user, first)

		list, err = ListFriendsOfFriends(ctx, logger, db, statusRegistry, user, 10, list.Cursor)
		require.NoError(t, err)
		got := make(map[string]string, len(list.FriendsOfFriends))
		for _, fof := range list.FriendsOfFriends {
			got[fof.User.Id] = fof.Referrer
		}
		want := make(map[string]string, 2)
		for id, referrer := range fofs {
			if referrer == second.String() {
				want[id] = referrer
			}
		}
		assert.Equal(t, want, got)
		assert.Empty(t, list.Cursor)
	})

	t.Run("rejects cursors that do not hold user IDs", func(t *testing.T) {
		user, _, _, _ := setup()

		for _, c := range []friendsOfFriendsListCursor{
			{SourceId: "not-a-uuid", DestinationId: uuid.Must(uuid.NewV4()).String()},
			{SourceId: uuid.Must(uuid.NewV4()).String(), DestinationId: "not-a-uuid"},
			{SourceId: "", DestinationId: ""},
		} {
			buf := new(bytes.Buffer)
			require.NoError(t, gob.NewEncoder(buf).Encode(&c))
			_, err := ListFriendsOfFriends(ctx, logger, db, statusRegistry, user, 1, base64.URLEncoding.EncodeToString(buf.Bytes()))
			assert.ErrorIs(t, err, runtime.ErrFriendInvalidCursor, "cursor %+v", c)
		}
	})
}
