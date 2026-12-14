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
	"net"
	"testing"
	"time"

	"github.com/dgryski/dgoogauth"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/console"
	"github.com/heroiclabs/nakama/v3/console/acl"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

func TestConsoleAuthenticateMFAFailuresLockAccount(t *testing.T) {
	ctx := context.Background()
	db := NewDB(t)
	defer db.Close()

	config := NewConfig(logger)
	const password = "correct-password"

	// newServer returns a console server with its own login attempt cache, and a console user with MFA enabled.
	newServer := func(t *testing.T) (server *ConsoleServer, username, mfaSecret string) {
		username = "mfa-" + uuid.Must(uuid.NewV4()).String()
		mfaSecret, err := generateMFASecret()
		require.NoError(t, err)

		encryptionKey := []byte(config.GetMFA().StorageEncryptionKey)
		encryptedSecret, err := encrypt([]byte(mfaSecret), encryptionKey)
		require.NoError(t, err)
		encryptedRecoveryCodes, err := encrypt([]byte("12345678,23456789"), encryptionKey)
		require.NoError(t, err)
		hashedPassword, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
		require.NoError(t, err)
		aclJson, err := acl.Admin().ToJson()
		require.NoError(t, err)

		_, err = db.ExecContext(ctx, `
INSERT INTO console_user (id, username, email, acl, password, mfa_required, mfa_secret, mfa_recovery_codes)
VALUES ($1, $2, $3, $4, $5, true, $6, $7)`,
			uuid.Must(uuid.NewV4()), username, username+"@example.invalid", aclJson, hashedPassword, encryptedSecret, encryptedRecoveryCodes)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, _ = db.ExecContext(ctx, "DELETE FROM console_user WHERE username = $1", username)
		})

		loginAttemptCache := NewLocalLoginAttemptCache(logger, testMaxTrackedIps)
		t.Cleanup(loginAttemptCache.Stop)
		server = &ConsoleServer{
			logger:              logger,
			db:                  db,
			config:              config,
			loginAttemptCache:   loginAttemptCache,
			consoleSessionCache: NewLocalSessionCache(config.GetConsole().TokenExpirySec, 0),
		}
		return server, username, mfaSecret
	}

	// mfaCodes returns a currently valid MFA code, and one that is not valid in any accepted time window.
	mfaCodes := func(mfaSecret string) (valid, invalid string) {
		now := time.Now().UTC().Unix() / 30
		accepted := make(map[string]struct{}, 2*MFAWindowSize+1)
		for offset := int64(-MFAWindowSize); offset <= MFAWindowSize; offset++ {
			accepted[fmt.Sprintf("%06d", dgoogauth.ComputeCode(mfaSecret, now+offset))] = struct{}{}
		}
		valid = fmt.Sprintf("%06d", dgoogauth.ComputeCode(mfaSecret, now))
		for candidate := range 1_000_000 {
			invalid = fmt.Sprintf("%06d", candidate)
			if _, found := accepted[invalid]; !found {
				break
			}
		}
		return valid, invalid
	}

	authenticate := func(server *ConsoleServer, username, mfa string) error {
		_, err := server.Authenticate(ctx, &console.AuthenticateRequest{Username: username, Password: password, Mfa: mfa})
		return err
	}

	t.Run("wrong MFA codes with the right password lock the account", func(t *testing.T) {
		server, username, mfaSecret := newServer(t)
		valid, invalid := mfaCodes(mfaSecret)

		for range maxAttemptsAccount {
			err := authenticate(server, username, invalid)
			require.Equal(t, codes.Unauthenticated, status.Code(err), "wrong MFA code: %v", err)
		}

		// Locked out, even with the right MFA code.
		err := authenticate(server, username, valid)
		assert.Equal(t, codes.ResourceExhausted, status.Code(err), "after %d wrong MFA codes: %v", maxAttemptsAccount, err)
	})

	t.Run("a successful login clears earlier MFA failures", func(t *testing.T) {
		server, username, mfaSecret := newServer(t)
		valid, invalid := mfaCodes(mfaSecret)

		for range maxAttemptsAccount - 1 {
			require.Equal(t, codes.Unauthenticated, status.Code(authenticate(server, username, invalid)))
		}
		require.NoError(t, authenticate(server, username, valid))

		// Had the earlier failures still counted, this would lock the account.
		require.Equal(t, codes.Unauthenticated, status.Code(authenticate(server, username, invalid)))
		assert.NoError(t, authenticate(server, username, valid))
	})

	t.Run("a successful login keeps the address's failures", func(t *testing.T) {
		server, username, mfaSecret := newServer(t)
		valid, invalid := mfaCodes(mfaSecret)
		const ip = "203.0.113.9"
		ipCtx := peer.NewContext(ctx, &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP(ip), Port: 7350}})
		authenticateFromIp := func(mfa string) error {
			_, err := server.Authenticate(ipCtx, &console.AuthenticateRequest{Username: username, Password: password, Mfa: mfa})
			return err
		}

		// Failed guesses at other accounts from the same address, one short of the IP limit.
		for i := range maxAttemptsIp - 1 {
			server.loginAttemptCache.Add(fmt.Sprintf("other-%d", i), ip)
		}
		require.NoError(t, authenticateFromIp(valid))

		require.Equal(t, codes.Unauthenticated, status.Code(authenticateFromIp(invalid)))
		err := authenticateFromIp(valid)
		assert.Equal(t, codes.ResourceExhausted, status.Code(err), "address locked by failures before the login: %v", err)
	})
}

func TestRecordConsoleLoginFailureLogsEachLock(t *testing.T) {
	const (
		username = "admin"
		ip       = "203.0.113.9"
	)
	cache, start, _ := newLoginAttemptCacheWithClock(t)
	for i := range maxAttemptsAccount - 1 {
		cache.Add(username, fmt.Sprintf("198.51.100.%d", i+1))
	}
	for range maxAttemptsIp - 1 {
		cache.Add("", ip)
	}
	core, logs := observer.New(zap.InfoLevel)

	recordConsoleLoginFailure(zap.New(core), cache, username, ip)
	require.Equal(t, 2, logs.Len(), "one message per lock")
	account, address := logs.All()[0], logs.All()[1]
	assert.Equal(t, "Console account locked.", account.Message)
	assert.Equal(t, map[string]any{"username": username, "until": start.Add(lockoutPeriodAccount)}, account.ContextMap())
	assert.Equal(t, "Console IP locked.", address.Message)
	assert.Equal(t, map[string]any{"username": username, "ip": ip, "until": start.Add(lockoutPeriodIp)}, address.ContextMap())

	recordConsoleLoginFailure(zap.New(core), cache, username, ip)
	assert.Equal(t, 2, logs.Len(), "locks already in place are not logged again")
}
