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
	"github.com/heroiclabs/nakama-common/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetAccountDevicesAndProviders(t *testing.T) {
	ctx := context.Background()
	db := NewDB(t)
	defer db.Close()

	userID := uuid.Must(uuid.NewV4())
	InsertUser(t, db, userID)
	deviceID := uuid.Must(uuid.NewV4()).String()
	providerUserID := uuid.Must(uuid.NewV4()).String()
	_, err := db.ExecContext(ctx, "INSERT INTO user_device (id, user_id) VALUES ($1, $2)", deviceID, userID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "INSERT INTO user_device (id, user_id, provider) VALUES ($1, $2, $3)", providerUserID, userID, "example")
	require.NoError(t, err)

	assertDevices := func(t *testing.T, account *api.Account) {
		t.Helper()
		require.Len(t, account.Devices, 1)
		assert.Equal(t, deviceID, account.Devices[0].Id)
		require.Len(t, account.Providers, 1)
		assert.Equal(t, "example", account.Providers[0].Provider)
		assert.Equal(t, providerUserID, account.Providers[0].ProviderUserId)
	}

	account, err := GetAccount(ctx, logger, db, nil, userID)
	require.NoError(t, err)
	assertDevices(t, account)

	accounts, err := GetAccounts(ctx, logger, db, nil, []string{userID.String()}, nil)
	require.NoError(t, err)
	require.Len(t, accounts, 1)
	assertDevices(t, accounts[0])
}
