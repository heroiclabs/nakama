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
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/heroiclabs/nakama/v3/console/acl"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestConsoleBearerAuth(t *testing.T) {
	testConfig := NewConfig(zap.NewNop())
	signingKey := []byte(testConfig.GetConsole().SigningKey)
	sessionCache := NewLocalSessionCache(3600, 7200)
	defer sessionCache.Stop()

	userID := uuid.Must(uuid.NewV4())
	revokedUserID := uuid.Must(uuid.NewV4())
	exp := time.Now().Add(time.Hour).Unix()
	sign := func(method jwt.SigningMethod, key []byte, claims *ConsoleTokenClaims) string {
		token, err := jwt.NewWithClaims(method, claims).SignedString(key)
		require.NoError(t, err)
		return token
	}
	claims := func(id string, userAcl string, exp int64) *ConsoleTokenClaims {
		return &ConsoleTokenClaims{ID: id, Username: "user", Email: "user@example.com", Acl: userAcl, ExpiresAt: exp}
	}

	revokedToken := sign(jwt.SigningMethodHS256, signingKey, claims(revokedUserID.String(), acl.Admin().String(), exp))
	sessionCache.Remove(revokedUserID, exp, revokedToken, 0, "")

	const (
		tokenInvalid        = `{"error":"Token invalid.","message":"Token invalid.","code":16}`
		permissionDenied    = `{"error":"Unauthorized: you do not have permissions to access this resource.","message":"Unauthorized: you do not have permissions to access this resource.","code":7}`
		grpcPath            = "/nakama.console.Console/AddUser"
		httpPath            = "/v2/console/hiro/inventory/{user_id}"
		httpMethod          = http.MethodPost
		tokenInvalidMsg     = "Token invalid."
		permissionDeniedMsg = "Unauthorized: you do not have permissions to access this resource."
	)

	tests := []struct {
		name         string
		token        string
		wantCode     codes.Code
		wantMessage  string
		wantHttpCode int
		wantHttpBody string
		wantErrorLog bool
	}{
		{name: "valid", token: sign(jwt.SigningMethodHS256, signingKey, claims(userID.String(), acl.Admin().String(), exp)), wantCode: codes.OK},
		{name: "malformed", token: "not-a-token", wantCode: codes.Unauthenticated, wantMessage: tokenInvalidMsg, wantHttpCode: http.StatusUnauthorized, wantHttpBody: tokenInvalid},
		{name: "wrong signing key", token: sign(jwt.SigningMethodHS256, []byte("wrong-key"), claims(userID.String(), acl.Admin().String(), exp)), wantCode: codes.Unauthenticated, wantMessage: tokenInvalidMsg, wantHttpCode: http.StatusUnauthorized, wantHttpBody: tokenInvalid},
		{name: "wrong signing method", token: sign(jwt.SigningMethodHS512, signingKey, claims(userID.String(), acl.Admin().String(), exp)), wantCode: codes.Unauthenticated, wantMessage: tokenInvalidMsg, wantHttpCode: http.StatusUnauthorized, wantHttpBody: tokenInvalid},
		{name: "expired", token: sign(jwt.SigningMethodHS256, signingKey, claims(userID.String(), acl.Admin().String(), time.Now().Add(-time.Minute).Unix())), wantCode: codes.Unauthenticated, wantMessage: tokenInvalidMsg, wantHttpCode: http.StatusUnauthorized, wantHttpBody: tokenInvalid},
		{name: "missing expiry", token: sign(jwt.SigningMethodHS256, signingKey, claims(userID.String(), acl.Admin().String(), 0)), wantCode: codes.Unauthenticated, wantMessage: tokenInvalidMsg, wantHttpCode: http.StatusUnauthorized, wantHttpBody: tokenInvalid},
		{name: "malformed id", token: sign(jwt.SigningMethodHS256, signingKey, claims("not-a-uuid", acl.Admin().String(), exp)), wantCode: codes.Unauthenticated, wantMessage: tokenInvalidMsg, wantHttpCode: http.StatusUnauthorized, wantHttpBody: tokenInvalid},
		{name: "revoked session", token: revokedToken, wantCode: codes.Unauthenticated, wantMessage: tokenInvalidMsg, wantHttpCode: http.StatusUnauthorized, wantHttpBody: tokenInvalid},
		{name: "insufficient acl", token: sign(jwt.SigningMethodHS256, signingKey, claims(userID.String(), acl.None().String(), exp)), wantCode: codes.PermissionDenied, wantMessage: permissionDeniedMsg, wantHttpCode: http.StatusForbidden, wantHttpBody: permissionDenied},
		{name: "undecodable acl", token: sign(jwt.SigningMethodHS256, signingKey, claims(userID.String(), "!!!", exp)), wantCode: codes.Unauthenticated, wantMessage: tokenInvalidMsg, wantHttpCode: http.StatusUnauthorized, wantHttpBody: tokenInvalid, wantErrorLog: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.DebugLevel)
			logger := zap.New(core)

			ctx, err := checkAuth(context.Background(), logger, testConfig, "Bearer "+tt.token, grpcPath, sessionCache, nil)
			assert.Equal(t, tt.wantCode, status.Code(err))
			if err != nil {
				assert.Equal(t, tt.wantMessage, status.Convert(err).Message())
			} else {
				assert.Equal(t, userID, ctx.Value(ctxConsoleUserIdKey{}))
				assert.Equal(t, "user", ctx.Value(ctxConsoleUsernameKey{}))
				assert.Equal(t, "user@example.com", ctx.Value(ctxConsoleEmailKey{}))
			}

			r := httptest.NewRequest(httpMethod, "/v2/console/hiro/inventory/"+userID.String(), nil)
			r, ok, httpCode, httpBody := checkAuthCustom(r, logger, testConfig, "Bearer "+tt.token, httpMethod, httpPath, sessionCache, nil)
			assert.Equal(t, tt.wantCode == codes.OK, ok)
			assert.Equal(t, tt.wantHttpCode, httpCode)
			assert.Equal(t, tt.wantHttpBody, httpBody)
			if ok {
				assert.Equal(t, userID, r.Context().Value(ctxConsoleUserIdKey{}))
			}

			errorLogs := logs.FilterLevelExact(zapcore.ErrorLevel).Len()
			if tt.wantErrorLog {
				// Once for each of checkAuth and checkAuthCustom.
				assert.Equal(t, 2, errorLogs)
			} else {
				assert.Zero(t, errorLogs)
			}
		})
	}
}
