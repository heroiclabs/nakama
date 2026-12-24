// Copyright 2024 The Nakama Authors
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
	"database/sql"
	"encoding/base64"
	"encoding/gob"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func TestLocalStorageIndex_Write(t *testing.T) {
	db := NewDB(t)
	defer db.Close()

	ctx := context.Background()

	nilUid := uuid.Nil

	u1 := uuid.Must(uuid.NewV4())
	u2 := uuid.Must(uuid.NewV4())
	u3 := uuid.Must(uuid.NewV4())
	u4 := uuid.Must(uuid.NewV4())
	u5 := uuid.Must(uuid.NewV4())

	InsertUser(t, db, u1)
	InsertUser(t, db, u2)
	InsertUser(t, db, u3)
	InsertUser(t, db, u4)
	InsertUser(t, db, u5)

	indexName1 := "test_index_1"
	indexName2 := "test_index_2"
	collection1 := "test_collection_1"
	collection2 := "test_collection_2"
	key := "key"
	maxEntries1 := 10
	maxEntries2 := 3

	valueOneBytes, _ := json.Marshal(map[string]any{
		"one": 1,
	})
	valueOne := string(valueOneBytes)
	valueTwoBytes, _ := json.Marshal(map[string]any{
		"two": 2,
	})
	valueTwo := string(valueTwoBytes)
	valueThreeBytes, _ := json.Marshal(map[string]any{
		"three": 3,
	})
	valueThree := string(valueThreeBytes)

	storageIdx, err := NewLocalStorageIndex(logger, db, &StorageConfig{}, metrics)
	if err != nil {
		t.Fatal(err.Error())
	}

	if err := storageIdx.CreateIndex(ctx, indexName1, collection1, key, []string{"one", "two"}, []string{}, maxEntries1, false); err != nil {
		t.Fatal(err.Error())
	}

	// Matches all keys
	if err := storageIdx.CreateIndex(ctx, indexName2, collection1, "", []string{"three"}, []string{}, maxEntries2, false); err != nil {
		t.Fatal(err.Error())
	}

	t.Run("indexes storage objects matching configured index collection key and fields to correct indices", func(t *testing.T) {
		so1 := &StorageOpWrite{
			OwnerID: nilUid.String(),
			Object: &api.WriteStorageObject{
				Collection: collection1,
				Key:        key,
				Value:      valueOne,
			},
		}
		so2 := &StorageOpWrite{
			OwnerID: u1.String(),
			Object: &api.WriteStorageObject{
				Collection: collection1,
				Key:        "key_no_match",
				Value:      valueOne,
			},
		}
		so3 := &StorageOpWrite{
			OwnerID: u2.String(),
			Object: &api.WriteStorageObject{
				Collection: "collection_no_match",
				Key:        key,
				Value:      valueOne,
			},
		}
		so4 := &StorageOpWrite{
			OwnerID: u3.String(),
			Object: &api.WriteStorageObject{
				Collection: collection2,
				Key:        key,
				Value:      valueThree,
			},
		}
		so5 := &StorageOpWrite{
			OwnerID: u4.String(),
			Object: &api.WriteStorageObject{
				Collection: collection1,
				Key:        key,
				Value:      valueTwo,
			},
		}
		so6 := &StorageOpWrite{
			OwnerID: u5.String(),
			Object: &api.WriteStorageObject{
				Collection: collection1,
				Key:        "key2",
				Value:      valueThree,
			},
		}

		writeOps := StorageOpWrites{so1, so2, so3, so4, so5, so6}

		if _, _, err := StorageWriteObjects(context.Background(), logger, db, metrics, storageIdx, true, writeOps); err != nil {
			t.Fatal(err.Error())
		}

		entries, _, err := storageIdx.List(ctx, uuid.Nil, indexName1, "", maxEntries1, []string{}, "") // Match all
		if err != nil {
			t.Fatal(err.Error())
		}
		assert.Len(t, entries.Objects, 2, "indexed results length was not 2")

		entries, _, err = storageIdx.List(ctx, uuid.Nil, indexName2, "", maxEntries1, []string{}, "") // Match all
		if err != nil {
			t.Fatal(err.Error())
		}
		assert.Len(t, entries.Objects, 1, "indexed results length was not 1")

		delOps := make(StorageOpDeletes, 0, len(writeOps))
		for _, op := range writeOps {
			delOps = append(delOps, &StorageOpDelete{
				OwnerID: op.OwnerID,
				ObjectID: &api.DeleteStorageObjectId{
					Collection: op.Object.Collection,
					Key:        op.Object.Key,
				},
			})
		}
		if _, err = StorageDeleteObjects(ctx, logger, db, storageIdx, true, delOps); err != nil {
			t.Fatalf("Failed to teardown: %s", err.Error())
		}
	})

	t.Run("only indexes the values of matching fields", func(t *testing.T) {
		valueBytes, _ := json.Marshal(map[string]any{
			"one":   1,
			"three": 3,
		})
		value := string(valueBytes)

		so1 := &StorageOpWrite{
			OwnerID: nilUid.String(),
			Object: &api.WriteStorageObject{
				Collection: collection1,
				Key:        key,
				Value:      value,
			},
		}

		if _, _, err := StorageWriteObjects(context.Background(), logger, db, metrics, storageIdx, true, StorageOpWrites{so1}); err != nil {
			t.Fatal(err.Error())
		}

		entries, _, err := storageIdx.List(ctx, uuid.Nil, indexName1, "+value.three:3", maxEntries1, []string{}, "")
		if err != nil {
			t.Fatal(err.Error())
		}
		assert.Emptyf(t, entries.Objects, "indexed results was not empty")

		deletes := StorageOpDeletes{
			&StorageOpDelete{
				OwnerID: so1.OwnerID,
				ObjectID: &api.DeleteStorageObjectId{
					Collection: so1.Object.Collection,
					Key:        so1.Object.Key,
				},
			},
		}
		if _, err = StorageDeleteObjects(ctx, logger, db, storageIdx, true, deletes); err != nil {
			t.Fatalf("Failed to teardown: %s", err.Error())
		}
	})

	t.Run("allows concurrent writes to index", func(t *testing.T) {
		ts := time.Now()

		so1 := &api.StorageObject{
			Collection:      collection1,
			Key:             key,
			UserId:          nilUid.String(),
			Value:           valueOne,
			Version:         "some_version",
			PermissionRead:  0,
			PermissionWrite: 0,
			CreateTime:      timestamppb.New(ts),
			UpdateTime:      timestamppb.New(ts),
		}

		storageIdx, err := NewLocalStorageIndex(logger, db, &StorageConfig{}, metrics)
		if err != nil {
			t.Fatal(err.Error())
		}

		writeFn := func() {
			storageIdx.Write(ctx, []*api.StorageObject{so1})
		}
		assert.NotPanicsf(t, writeFn, "Panic running concurrent storage index writes")

		wg := sync.WaitGroup{}
		wg.Add(2)
		go func() {
			for range 1_000 {
				writeFn()
			}
			wg.Done()
		}()
		go func() {
			for range 1_000 {
				writeFn()
			}
			wg.Done()
		}()

		wg.Wait()
	})

	t.Run("evicts oldest entries after indexed count is 10% above index max entries", func(t *testing.T) {
		so1 := &StorageOpWrite{
			OwnerID: nilUid.String(),
			Object: &api.WriteStorageObject{
				Collection: collection1,
				Key:        key,
				Value:      valueThree,
			},
		}
		so2 := &StorageOpWrite{
			OwnerID: u1.String(),
			Object: &api.WriteStorageObject{
				Collection: collection1,
				Key:        collection1,
				Value:      valueThree,
			},
		}
		so3 := &StorageOpWrite{
			OwnerID: u2.String(),
			Object: &api.WriteStorageObject{
				Collection: collection1,
				Key:        key,
				Value:      valueThree,
			},
		}
		so4 := &StorageOpWrite{
			OwnerID: u3.String(),
			Object: &api.WriteStorageObject{
				Collection: collection1,
				Key:        key,
				Value:      valueThree,
			},
		}

		writeOps := StorageOpWrites{so1, so2, so3, so4}

		if _, _, err := StorageWriteObjects(context.Background(), logger, db, metrics, storageIdx, true, writeOps); err != nil {
			t.Fatal(err.Error())
		}

		entries, _, err := storageIdx.List(ctx, uuid.Nil, indexName2, "", maxEntries2, []string{}, "")
		if err != nil {
			t.Fatal(err.Error())
		}

		assert.Len(t, entries.Objects, 3, "oldest entry was not evicted from index")
		for _, e := range entries.Objects {
			assert.NotEqualf(t, e.UserId, uuid.Nil.String(), "so1 should've been evicted from the cache")
		}

		delOps := make(StorageOpDeletes, 0, len(writeOps))
		for _, op := range writeOps {
			delOps = append(delOps, &StorageOpDelete{
				OwnerID: op.OwnerID,
				ObjectID: &api.DeleteStorageObjectId{
					Collection: op.Object.Collection,
					Key:        op.Object.Key,
				},
			})
		}
		if _, err = StorageDeleteObjects(ctx, logger, db, storageIdx, true, delOps); err != nil {
			t.Fatalf("Failed to teardown: %s", err.Error())
		}
	})
}

func TestLocalStorageIndex_List(t *testing.T) {
	t.Run("paginates correctly", func(t *testing.T) {
		db := NewDB(t)
		defer db.Close()

		ctx := context.Background()

		nilUid := uuid.Nil

		u1 := uuid.Must(uuid.NewV4())
		u2 := uuid.Must(uuid.NewV4())
		InsertUser(t, db, u1)
		InsertUser(t, db, u2)

		indexName := "test_index_only"
		collection := "test_collection"
		key := "key"
		maxEntries := 10

		valueOneBytes, _ := json.Marshal(map[string]any{
			"one": 1,
		})
		valueOne := string(valueOneBytes)
		valueTwoBytes, _ := json.Marshal(map[string]any{
			"two": 2,
		})
		valueTwo := string(valueTwoBytes)
		valueThreeBytes, _ := json.Marshal(map[string]any{
			"three": 3,
		})
		valueThree := string(valueThreeBytes)

		storageIdx, err := NewLocalStorageIndex(logger, db, &StorageConfig{}, metrics)
		if err != nil {
			t.Fatal(err.Error())
		}

		if err := storageIdx.CreateIndex(ctx, indexName, collection, key, []string{"one", "two", "three"}, []string{}, maxEntries, true); err != nil {
			t.Fatal(err.Error())
		}

		so1 := &StorageOpWrite{
			OwnerID: nilUid.String(),
			Object: &api.WriteStorageObject{
				Collection: collection,
				Key:        key,
				Value:      valueOne,
			},
		}
		so2 := &StorageOpWrite{
			OwnerID: u1.String(),
			Object: &api.WriteStorageObject{
				Collection: collection,
				Key:        key,
				Value:      valueTwo,
			},
		}
		so3 := &StorageOpWrite{
			OwnerID: u2.String(),
			Object: &api.WriteStorageObject{
				Collection: collection,
				Key:        key,
				Value:      valueThree,
			},
		}

		writeOps := StorageOpWrites{so1, so2, so3}

		if _, _, err := StorageWriteObjects(context.Background(), logger, db, metrics, storageIdx, true, writeOps); err != nil {
			t.Fatal(err.Error())
		}

		// Page 1
		entries, cursor, err := storageIdx.List(ctx, uuid.Nil, indexName, "value.one:1 value.two:2 value.three:3", 1, []string{}, "")
		if err != nil {
			t.Fatal(err.Error())
		}
		assert.Len(t, entries.Objects, 1, "indexed results did not match query params")
		assert.NotEmptyf(t, cursor, "cursor was empty when there's more results")

		// Page 2
		entries, cursor, err = storageIdx.List(ctx, uuid.Nil, indexName, "value.one:1 value.two:2 value.three:3", 1, []string{}, cursor)
		if err != nil {
			t.Fatal(err.Error())
		}
		assert.Len(t, entries.Objects, 1, "indexed results did not match query params")
		assert.NotEmptyf(t, cursor, "cursor was empty when there's more results")

		// Page 3
		entries, cursor, err = storageIdx.List(ctx, uuid.Nil, indexName, "value.one:1 value.two:2 value.three:3", 1, []string{}, cursor)
		if err != nil {
			t.Fatal(err.Error())
		}
		assert.Len(t, entries.Objects, 1, "indexed results did not match query params")
		assert.Empty(t, cursor, "cursor was not empty on last page")

		delOps := make(StorageOpDeletes, 0, len(writeOps))
		for _, op := range writeOps {
			delOps = append(delOps, &StorageOpDelete{
				OwnerID: op.OwnerID,
				ObjectID: &api.DeleteStorageObjectId{
					Collection: op.Object.Collection,
					Key:        op.Object.Key,
				},
			})
		}
		if _, err = StorageDeleteObjects(ctx, logger, db, storageIdx, true, delOps); err != nil {
			t.Fatalf("Failed to teardown: %s", err.Error())
		}
	})

	t.Run("only returns values the user has permissions to see if not the nil user", func(t *testing.T) {
		db := NewDB(t)
		defer db.Close()

		ctx := context.Background()

		nilUid := uuid.Nil

		u1 := uuid.Must(uuid.NewV4())
		u2 := uuid.Must(uuid.NewV4())

		InsertUser(t, db, u1)
		InsertUser(t, db, u2)

		indexName := "test_index_only"
		collection := "test_collection"
		key := "key"
		maxEntries := 10

		valueActiveBytes, _ := json.Marshal(map[string]any{
			"active": true,
		})
		valueActiveTrue := string(valueActiveBytes)

		storageIdx, err := NewLocalStorageIndex(logger, db, &StorageConfig{}, metrics)
		if err != nil {
			t.Fatal(err.Error())
		}

		if err := storageIdx.CreateIndex(ctx, indexName, collection, key, []string{"active"}, []string{}, maxEntries, false); err != nil {
			t.Fatal(err.Error())
		}

		so1 := &StorageOpWrite{
			OwnerID: u1.String(),
			Object: &api.WriteStorageObject{
				Collection:     collection,
				Key:            key,
				Value:          valueActiveTrue,
				PermissionRead: wrapperspb.Int32(1), // Owner Read
			},
		}
		so2 := &StorageOpWrite{
			OwnerID: nilUid.String(),
			Object: &api.WriteStorageObject{
				Collection:     collection,
				Key:            key,
				Value:          valueActiveTrue,
				PermissionRead: wrapperspb.Int32(0), // System user read only.
			},
		}
		so3 := &StorageOpWrite{
			OwnerID: u2.String(),
			Object: &api.WriteStorageObject{
				Collection:     collection,
				Key:            key,
				Value:          valueActiveTrue,
				PermissionRead: wrapperspb.Int32(1), // Owner Read
			},
		}
		so4 := &StorageOpWrite{
			OwnerID: u2.String(),
			Object: &api.WriteStorageObject{
				Collection:     collection,
				Key:            key,
				Value:          valueActiveTrue,
				PermissionRead: wrapperspb.Int32(2), // Public Read
			},
		}

		writeOps := StorageOpWrites{so1, so2, so3, so4}

		if _, _, err := StorageWriteObjects(context.Background(), logger, db, metrics, storageIdx, true, writeOps); err != nil {
			t.Fatal(err.Error())
		}

		entries, cursor, err := storageIdx.List(ctx, u1, indexName, "value.active:T", 10, []string{}, "")
		if err != nil {
			t.Fatal(err.Error())
		}
		assert.Len(t, entries.Objects, 2, "indexed results did not match query params")
		assert.Empty(t, cursor, "cursor was not empty")

		delOps := make(StorageOpDeletes, 0, len(writeOps))
		for _, op := range writeOps {
			delOps = append(delOps, &StorageOpDelete{
				OwnerID: op.OwnerID,
				ObjectID: &api.DeleteStorageObjectId{
					Collection: op.Object.Collection,
					Key:        op.Object.Key,
				},
			})
		}
		if _, err = StorageDeleteObjects(ctx, logger, db, storageIdx, true, delOps); err != nil {
			t.Fatalf("Failed to teardown: %s", err.Error())
		}
	})

	t.Run("when indexOnly is false, returns all matching results for query from the db", func(t *testing.T) {
		db := NewDB(t)
		defer db.Close()

		ctx := context.Background()

		nilUid := uuid.Nil

		u1 := uuid.Must(uuid.NewV4())
		InsertUser(t, db, u1)

		indexName := "test_index_only"
		collection := "test_collection"
		key := "key"
		maxEntries := 10

		valueOneBytes, _ := json.Marshal(map[string]any{
			"one": 1,
		})
		valueOne := string(valueOneBytes)
		valueTwoBytes, _ := json.Marshal(map[string]any{
			"two": 2,
		})
		valueTwo := string(valueTwoBytes)
		valueThreeBytes, _ := json.Marshal(map[string]any{
			"three": 3,
		})
		valueThree := string(valueThreeBytes)

		storageIdx, err := NewLocalStorageIndex(logger, db, &StorageConfig{}, metrics)
		if err != nil {
			t.Fatal(err.Error())
		}

		if err := storageIdx.CreateIndex(ctx, indexName, collection, key, []string{"one", "two", "three"}, []string{}, maxEntries, true); err != nil {
			t.Fatal(err.Error())
		}

		so1 := &StorageOpWrite{
			OwnerID: nilUid.String(),
			Object: &api.WriteStorageObject{
				Collection: collection,
				Key:        key,
				Value:      valueOne,
			},
		}
		so2 := &StorageOpWrite{
			OwnerID: u1.String(),
			Object: &api.WriteStorageObject{
				Collection: collection,
				Key:        key,
				Value:      valueTwo,
			},
		}
		so3 := &StorageOpWrite{
			OwnerID: u1.String(),
			Object: &api.WriteStorageObject{
				Collection: collection,
				Key:        key,
				Value:      valueThree,
			},
		}

		writeOps := StorageOpWrites{so1, so2, so3}

		if _, _, err := StorageWriteObjects(context.Background(), logger, db, metrics, storageIdx, true, writeOps); err != nil {
			t.Fatal(err.Error())
		}

		entries, _, err := storageIdx.List(ctx, uuid.Nil, indexName, "value.one:1 value.three:3", 10, []string{}, "")
		if err != nil {
			t.Fatal(err.Error())
		}

		assert.Len(t, entries.Objects, 2, "indexed results did not match query params")
		assert.Equal(t, valueOne, strings.ReplaceAll(entries.Objects[0].Value, " ", ""), "expected value retrieved from db did not match")
		assert.Equal(t, valueThree, strings.ReplaceAll(entries.Objects[1].Value, " ", ""), "expected value retrieved from db did not match")

		delOps := make(StorageOpDeletes, 0, len(writeOps))
		for _, op := range writeOps {
			delOps = append(delOps, &StorageOpDelete{
				OwnerID: op.OwnerID,
				ObjectID: &api.DeleteStorageObjectId{
					Collection: op.Object.Collection,
					Key:        op.Object.Key,
				},
			})
		}
		if _, err = StorageDeleteObjects(ctx, logger, db, storageIdx, true, delOps); err != nil {
			t.Fatalf("Failed to teardown: %s", err.Error())
		}
	})

	t.Run("when indexOnly is true, returns all matching results from the index", func(t *testing.T) {
		db := NewDB(t)
		defer db.Close()

		ctx := context.Background()

		nilUid := uuid.Nil

		u1 := uuid.Must(uuid.NewV4())
		InsertUser(t, db, u1)

		indexName := "test_index"
		collection := "test_collection"
		key := "key"
		maxEntries := 10

		valueOneBytes, _ := json.Marshal(map[string]any{
			"one":  1,
			"sort": 1,
		})
		valueOne := string(valueOneBytes)
		valueTwoBytes, _ := json.Marshal(map[string]any{
			"two":  2,
			"sort": 2,
		})
		valueTwo := string(valueTwoBytes)
		valueThreeBytes, _ := json.Marshal(map[string]any{
			"three": 3,
			"sort":  3,
		})
		valueThree := string(valueThreeBytes)

		storageIdx, err := NewLocalStorageIndex(logger, db, &StorageConfig{}, metrics)
		if err != nil {
			t.Fatal(err.Error())
		}

		if err := storageIdx.CreateIndex(ctx, indexName, collection, key, []string{"one", "two", "three", "sort"}, []string{"sort"}, maxEntries, true); err != nil {
			t.Fatal(err.Error())
		}

		so1 := &StorageOpWrite{
			OwnerID: nilUid.String(),
			Object: &api.WriteStorageObject{
				Collection: collection,
				Key:        key,
				Value:      valueOne,
			},
		}
		so2 := &StorageOpWrite{
			OwnerID: u1.String(),
			Object: &api.WriteStorageObject{
				Collection: collection,
				Key:        key,
				Value:      valueTwo,
			},
		}
		so3 := &StorageOpWrite{
			OwnerID: u1.String(),
			Object: &api.WriteStorageObject{
				Collection: collection,
				Key:        key,
				Value:      valueThree,
			},
		}

		writeOps := StorageOpWrites{so1, so2, so3}

		if _, _, err := StorageWriteObjects(context.Background(), logger, db, metrics, storageIdx, true, writeOps); err != nil {
			t.Fatal(err.Error())
		}

		entries, _, err := storageIdx.List(ctx, uuid.Nil, indexName, "value.one:1 value.three:3", 10, []string{}, "")
		if err != nil {
			t.Fatal(err.Error())
		}

		assert.Len(t, entries.Objects, 2, "indexed results did not match query params")
		assert.Equal(t, valueOne, entries.Objects[0].Value, "expected value retrieved from db did not match")
		assert.Equal(t, valueThree, entries.Objects[1].Value, "expected value retrieved from db did not match")

		sortEntries, _, err := storageIdx.List(ctx, uuid.Nil, indexName, "value.one:1 value.three:3", 10, []string{"value.sort"}, "")
		if err != nil {
			t.Fatal(err.Error())
		}
		assert.Len(t, sortEntries.Objects, 2, "indexed results did not match query params")
		assert.Equal(t, valueOne, sortEntries.Objects[0].Value, "expected value retrieved from db did not match")
		assert.Equal(t, valueThree, sortEntries.Objects[1].Value, "expected value retrieved from db did not match")

		sortDescEntries, _, err := storageIdx.List(ctx, uuid.Nil, indexName, "value.one:1 value.three:3", 10, []string{"-value.sort"}, "")
		if err != nil {
			t.Fatal(err.Error())
		}
		assert.Len(t, sortDescEntries.Objects, 2, "indexed results did not match query params")
		assert.Equal(t, valueOne, sortDescEntries.Objects[1].Value, "expected value retrieved from db did not match")
		assert.Equal(t, valueThree, sortDescEntries.Objects[0].Value, "expected value retrieved from db did not match")

		delOps := make(StorageOpDeletes, 0, len(writeOps))
		for _, op := range writeOps {
			delOps = append(delOps, &StorageOpDelete{
				OwnerID: op.OwnerID,
				ObjectID: &api.DeleteStorageObjectId{
					Collection: op.Object.Collection,
					Key:        op.Object.Key,
				},
			})
		}
		if _, err = StorageDeleteObjects(ctx, logger, db, storageIdx, true, delOps); err != nil {
			t.Fatalf("Failed to teardown: %s", err.Error())
		}
	})
}

func TestLocalStorageIndex_Delete(t *testing.T) {
	db := NewDB(t)
	defer db.Close()

	ctx := context.Background()

	nilUid := uuid.Nil
	u1 := uuid.Must(uuid.NewV4())
	InsertUser(t, db, u1)

	indexName := "test_index"
	collection := "test_collection"
	maxEntries := 10

	valueOneBytes, _ := json.Marshal(map[string]any{
		"one": 1,
	})
	valueOne := string(valueOneBytes)

	storageIdx, err := NewLocalStorageIndex(logger, db, &StorageConfig{}, metrics)
	if err != nil {
		t.Fatal(err.Error())
	}

	if err := storageIdx.CreateIndex(ctx, indexName, collection, "", []string{"one"}, []string{}, maxEntries, false); err != nil {
		t.Fatal(err.Error())
	}

	so1 := &StorageOpWrite{
		OwnerID: nilUid.String(),
		Object: &api.WriteStorageObject{
			Collection: collection,
			Key:        "key1",
			Value:      valueOne,
		},
	}
	so2 := &StorageOpWrite{
		OwnerID: u1.String(),
		Object: &api.WriteStorageObject{
			Collection: collection,
			Key:        "key2",
			Value:      valueOne,
		},
	}

	writeOps := StorageOpWrites{so1, so2}

	if _, _, err := StorageWriteObjects(context.Background(), logger, db, metrics, storageIdx, true, writeOps); err != nil {
		t.Fatal(err.Error())
	}

	entries, _, err := storageIdx.List(ctx, uuid.Nil, indexName, "", 10, []string{}, "")
	if err != nil {
		t.Fatal(err.Error())
	}
	assert.Len(t, entries.Objects, 2)

	delOp := &StorageOpDelete{
		OwnerID: u1.String(),
		ObjectID: &api.DeleteStorageObjectId{
			Collection: so2.Object.Collection,
			Key:        "key2",
		},
	}
	if _, err := StorageDeleteObjects(context.Background(), logger, db, storageIdx, true, StorageOpDeletes{delOp}); err != nil {
		t.Fatal(err.Error())
	}

	entries, _, err = storageIdx.List(ctx, uuid.Nil, indexName, "", 10, []string{}, "")
	if err != nil {
		t.Fatal(err.Error())
	}
	assert.Len(t, entries.Objects, 1)
	assert.Equal(t, entries.Objects[0].UserId, nilUid.String())

	delOps := make(StorageOpDeletes, 0, len(writeOps))
	for _, op := range writeOps {
		delOps = append(delOps, &StorageOpDelete{
			OwnerID: op.OwnerID,
			ObjectID: &api.DeleteStorageObjectId{
				Collection: op.Object.Collection,
				Key:        op.Object.Key,
			},
		})
	}
	if _, err = StorageDeleteObjects(ctx, logger, db, storageIdx, true, delOps); err != nil {
		t.Fatalf("Failed to teardown: %s", err.Error())
	}
}

type storageWritePath struct {
	name  string
	write func(t *testing.T, storageIdx StorageIndex, ops StorageOpWrites) []*api.StorageObjectAck
}

// storageWritePaths returns each way storage writes reach both the database and the storage index.
func storageWritePaths(ctx context.Context, db *sql.DB) []storageWritePath {
	return []storageWritePath{
		{
			name: "StorageWriteObjects",
			write: func(t *testing.T, storageIdx StorageIndex, ops StorageOpWrites) []*api.StorageObjectAck {
				acks, _, err := StorageWriteObjects(ctx, logger, db, metrics, storageIdx, true, ops)
				require.NoError(t, err)
				return acks.Acks
			},
		},
		{
			name: "MultiUpdate",
			write: func(t *testing.T, storageIdx StorageIndex, ops StorageOpWrites) []*api.StorageObjectAck {
				acks, _, err := MultiUpdate(ctx, logger, db, metrics, nil, ops, nil, storageIdx, nil, false)
				require.NoError(t, err)
				return acks
			},
		},
	}
}

// deleteStorageObjectsOnCleanup deletes the objects written by ops once the test ends.
func deleteStorageObjectsOnCleanup(t *testing.T, db *sql.DB, storageIdx StorageIndex, ops StorageOpWrites) {
	t.Cleanup(func() {
		deletes := make(StorageOpDeletes, 0, len(ops))
		for _, op := range ops {
			deletes = append(deletes, &StorageOpDelete{OwnerID: op.OwnerID, ObjectID: &api.DeleteStorageObjectId{Collection: op.Object.Collection, Key: op.Object.Key}})
		}
		_, _ = StorageDeleteObjects(context.Background(), logger, db, storageIdx, true, deletes)
	})
}

// Writes passed out of their sorted order must still be indexed with their own version, on every write path.
func TestLocalStorageIndex_WriteOutOfOrderIndexesOwnVersions(t *testing.T) {
	db := NewDB(t)
	defer db.Close()

	ctx := context.Background()

	for _, wp := range storageWritePaths(ctx, db) {
		t.Run(wp.name, func(t *testing.T) {
			collection := GenerateString()
			indexName := GenerateString()

			storageIdx, err := NewLocalStorageIndex(logger, db, &StorageConfig{}, metrics)
			require.NoError(t, err)
			// Index only, so listing returns the version stored in the index rather than one read back from the database.
			require.NoError(t, storageIdx.CreateIndex(ctx, indexName, collection, "", []string{"n"}, []string{}, 10, true))

			// Keys in reverse of the order writes are executed in.
			ops := StorageOpWrites{
				{OwnerID: uuid.Nil.String(), Object: &api.WriteStorageObject{Collection: collection, Key: "b", Value: `{"n":2}`}},
				{OwnerID: uuid.Nil.String(), Object: &api.WriteStorageObject{Collection: collection, Key: "a", Value: `{"n":1}`}},
			}
			deleteStorageObjectsOnCleanup(t, db, storageIdx, ops)

			acks := wp.write(t, storageIdx, ops)
			require.Len(t, acks, len(ops))
			ackByKey := make(map[string]*api.StorageObjectAck, len(acks))
			for i, ack := range acks {
				require.Equal(t, ops[i].Object.Key, ack.Key, "acks are in the same order as the writes")
				ackByKey[ack.Key] = ack
			}
			require.NotEqual(t, ackByKey["a"].Version, ackByKey["b"].Version)

			entries, _, err := storageIdx.List(ctx, uuid.Nil, indexName, "", 10, []string{}, "")
			require.NoError(t, err)
			require.Len(t, entries.Objects, len(ops))
			for _, obj := range entries.Objects {
				ack := ackByKey[obj.Key]
				require.NotNil(t, ack, "unexpected key %q in index", obj.Key)
				assert.Equal(t, ack.Version, obj.Version, "index version for key %q", obj.Key)
			}
		})
	}
}

// Writes without permissions are stored with the default permissions, and must be indexed with them too.
func TestLocalStorageIndex_WriteIndexesDefaultPermissions(t *testing.T) {
	db := NewDB(t)
	defer db.Close()

	ctx := context.Background()

	for _, wp := range storageWritePaths(ctx, db) {
		t.Run(wp.name, func(t *testing.T) {
			owner := uuid.Must(uuid.NewV4())
			InsertUser(t, db, owner)
			collection := GenerateString()
			indexName := GenerateString()

			storageIdx, err := NewLocalStorageIndex(logger, db, &StorageConfig{}, metrics)
			require.NoError(t, err)
			// Index only, so listing returns the permissions stored in the index rather than those read back from the database.
			require.NoError(t, storageIdx.CreateIndex(ctx, indexName, collection, "", []string{"n"}, []string{}, 10, true))

			ops := StorageOpWrites{
				{OwnerID: owner.String(), Object: &api.WriteStorageObject{Collection: collection, Key: "a", Value: `{"n":1}`}},
			}
			deleteStorageObjectsOnCleanup(t, db, storageIdx, ops)
			wp.write(t, storageIdx, ops)

			stored, err := StorageReadObjects(ctx, logger, db, uuid.Nil, []*api.ReadStorageObjectId{{Collection: collection, Key: "a", UserId: owner.String()}})
			require.NoError(t, err)
			require.Len(t, stored.Objects, 1)
			require.EqualValues(t, 1, stored.Objects[0].PermissionRead, "stored read permission")
			require.EqualValues(t, 1, stored.Objects[0].PermissionWrite, "stored write permission")

			entries, _, err := storageIdx.List(ctx, owner, indexName, "", 10, []string{}, "")
			require.NoError(t, err)
			require.Len(t, entries.Objects, 1, "the owner can list an object only they can read")
			assert.Equal(t, stored.Objects[0].PermissionRead, entries.Objects[0].PermissionRead, "indexed read permission")
			assert.Equal(t, stored.Objects[0].PermissionWrite, entries.Objects[0].PermissionWrite, "indexed write permission")

			entries, _, err = storageIdx.List(ctx, uuid.Must(uuid.NewV4()), indexName, "", 10, []string{}, "")
			require.NoError(t, err)
			assert.Empty(t, entries.Objects, "other users cannot list an object only its owner can read")
		})
	}
}

// An object that is updated so it no longer has any indexed fields must not stay in the index with its old value.
func TestLocalStorageIndex_WriteDropsObjectsWithoutIndexedFields(t *testing.T) {
	db := NewDB(t)
	defer db.Close()

	ctx := context.Background()

	for _, indexOnly := range []bool{true, false} {
		for _, wp := range storageWritePaths(ctx, db) {
			t.Run(fmt.Sprintf("%s, index only %v", wp.name, indexOnly), func(t *testing.T) {
				collection := GenerateString()
				indexName := GenerateString()

				storageIdx, err := NewLocalStorageIndex(logger, db, &StorageConfig{}, metrics)
				require.NoError(t, err)
				require.NoError(t, storageIdx.CreateIndex(ctx, indexName, collection, "", []string{"n"}, []string{}, 10, indexOnly))

				write := func(value string) {
					ops := StorageOpWrites{
						{OwnerID: uuid.Nil.String(), Object: &api.WriteStorageObject{Collection: collection, Key: "a", Value: value}},
					}
					wp.write(t, storageIdx, ops)
				}
				deleteStorageObjectsOnCleanup(t, db, storageIdx, StorageOpWrites{
					{OwnerID: uuid.Nil.String(), Object: &api.WriteStorageObject{Collection: collection, Key: "a"}},
				})

				write(`{"n":1}`)
				entries, _, err := storageIdx.List(ctx, uuid.Nil, indexName, "+value.n:1", 10, []string{}, "")
				require.NoError(t, err)
				require.Len(t, entries.Objects, 1)

				write(`{"other":2}`)
				entries, _, err = storageIdx.List(ctx, uuid.Nil, indexName, "+value.n:1", 10, []string{}, "")
				require.NoError(t, err)
				assert.Empty(t, entries.Objects, "object no longer has the indexed field")

				write(`{"n":1}`)
				entries, _, err = storageIdx.List(ctx, uuid.Nil, indexName, "+value.n:1", 10, []string{}, "")
				require.NoError(t, err)
				assert.Len(t, entries.Objects, 1, "object is indexed again once the field is back")
			})
		}
	}
}

// Repeated writes to the same objects in one call, with more writes than sort.Sort keeps in input order, are
// acknowledged in input order, and both the database and the index keep only the last write to each object.
func TestLocalStorageIndex_WriteDuplicateObjects(t *testing.T) {
	db := NewDB(t)
	defer db.Close()

	ctx := context.Background()

	for _, wp := range storageWritePaths(ctx, db) {
		t.Run(wp.name, func(t *testing.T) {
			collection := GenerateString()
			indexName := GenerateString()

			storageIdx, err := NewLocalStorageIndex(logger, db, &StorageConfig{}, metrics)
			require.NoError(t, err)
			require.NoError(t, storageIdx.CreateIndex(ctx, indexName, collection, "", []string{"n"}, []string{}, 100, true))

			// Every key written several times, each time in reverse of the order writes are executed in.
			const keyCount, rounds = 10, 3
			ops := make(StorageOpWrites, 0, keyCount*rounds)
			for round := range rounds {
				for k := keyCount - 1; k >= 0; k-- {
					ops = append(ops, &StorageOpWrite{OwnerID: uuid.Nil.String(), Object: &api.WriteStorageObject{
						Collection: collection,
						Key:        fmt.Sprintf("k%02d", k),
						Value:      fmt.Sprintf(`{"n":%d}`, round*keyCount+k),
					}})
				}
			}
			lastWrites := make(map[string]*StorageOpWrite, keyCount)
			readIDs := make([]*api.ReadStorageObjectId, 0, keyCount)
			for _, op := range ops {
				if _, found := lastWrites[op.Object.Key]; !found {
					readIDs = append(readIDs, &api.ReadStorageObjectId{Collection: collection, Key: op.Object.Key, UserId: op.OwnerID})
				}
				lastWrites[op.Object.Key] = op
			}
			deleteStorageObjectsOnCleanup(t, db, storageIdx, ops)

			acks := wp.write(t, storageIdx, ops)
			require.Len(t, acks, len(ops))
			for i, ack := range acks {
				assert.Equal(t, ops[i].Object.Key, ack.Key, "ack %d key", i)
				assert.Equal(t, ops[i].expectedVersion(), ack.Version, "ack %d version", i)
			}

			stored, err := StorageReadObjects(ctx, logger, db, uuid.Nil, readIDs)
			require.NoError(t, err)
			require.Len(t, stored.Objects, keyCount)
			for _, obj := range stored.Objects {
				assert.JSONEq(t, lastWrites[obj.Key].Object.Value, obj.Value, "stored value for key %q", obj.Key)
			}

			entries, _, err := storageIdx.List(ctx, uuid.Nil, indexName, "", 100, []string{}, "")
			require.NoError(t, err)
			require.Len(t, entries.Objects, keyCount, "one index entry per object")
			for _, obj := range entries.Objects {
				last := lastWrites[obj.Key]
				assert.JSONEq(t, last.Object.Value, obj.Value, "index value for key %q", obj.Key)
				assert.Equal(t, last.expectedVersion(), obj.Version, "index version for key %q", obj.Key)
			}
		})
	}
}

func TestLocalStorageIndex_ListStableCursor(t *testing.T) {
	ctx := context.Background()
	u := uuid.Must(uuid.NewV4()).String()

	tests := []struct {
		name      string
		query     string
		order     []string
		deleteKey string
		writeKey  string
		writeN    int
		expected  []string
	}{
		{name: "delete seen", query: "*", deleteKey: "k0", expected: []string{"k0", "k1", "k2", "k3", "k4", "k5"}},
		{name: "delete cursor object", query: "*", deleteKey: "k1", expected: []string{"k0", "k1", "k2", "k3", "k4", "k5"}},
		{name: "update seen", query: "*", writeKey: "k0", expected: []string{"k0", "k1", "k2", "k3", "k4", "k5"}},
		{name: "update seen explicit order", query: "*", order: []string{"value.n"}, writeKey: "k0", expected: []string{"k0", "k1", "k2", "k3", "k4", "k5"}},
		{name: "add ahead explicit order", query: "*", order: []string{"value.n"}, writeKey: "ka", writeN: -1, expected: []string{"k0", "k1", "k2", "k3", "k4", "k5"}},
		{name: "score boundary", query: "value.n:0 value.g:1", deleteKey: "k1", expected: []string{"k1", "k3", "k5", "k0", "k2", "k4"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			si, _ := NewLocalStorageIndex(logger, nil, &StorageConfig{}, metrics)
			if err := si.CreateIndex(ctx, "idx", "c", "", []string{"n", "g"}, []string{"n"}, 100, true); err != nil {
				t.Fatal(err)
			}
			objects := make([]*api.StorageObject, 0, 6)
			for i := range 6 {
				objects = append(objects, &api.StorageObject{Collection: "c", Key: fmt.Sprintf("k%d", i), UserId: u, Value: fmt.Sprintf(`{"n":0,"g":%d}`, i%2)})
			}
			si.Write(ctx, objects)

			keys := make([]string, 0, len(tc.expected))
			cursor := ""
			for page := 0; page < 10; page++ {
				list, next, err := si.List(ctx, uuid.Nil, "idx", tc.query, 2, tc.order, cursor)
				if err != nil {
					t.Fatal(err)
				}
				for _, o := range list.Objects {
					keys = append(keys, o.Key)
				}
				if page == 0 && tc.deleteKey != "" {
					si.Delete(ctx, StorageOpDeletes{{OwnerID: u, ObjectID: &api.DeleteStorageObjectId{Collection: "c", Key: tc.deleteKey}}})
				}
				if page == 0 && tc.writeKey != "" {
					si.Write(ctx, []*api.StorageObject{{Collection: "c", Key: tc.writeKey, UserId: u, Value: fmt.Sprintf(`{"n":%d,"g":0}`, tc.writeN)}})
				}
				if next == "" {
					break
				}
				cursor = next
			}

			assert.Equal(t, tc.expected, keys)
		})
	}

	t.Run("legacy offset cursor rejected", func(t *testing.T) {
		si, _ := NewLocalStorageIndex(logger, nil, &StorageConfig{}, metrics)
		if err := si.CreateIndex(ctx, "idx", "c", "", []string{"n"}, []string{"n"}, 100, true); err != nil {
			t.Fatal(err)
		}

		// Cursor shape issued before search-after cursors.
		oldCursorBuf := new(bytes.Buffer)
		if err := gob.NewEncoder(oldCursorBuf).Encode(struct {
			Query  string
			Offset int
			Limit  int
			Order  []string
		}{Query: "*", Offset: 2, Limit: 2}); err != nil {
			t.Fatal(err)
		}

		_, _, err := si.List(ctx, uuid.Nil, "idx", "*", 2, nil, base64.RawURLEncoding.EncodeToString(oldCursorBuf.Bytes()))
		assert.ErrorIs(t, err, ErrBadInput)
	})
}
