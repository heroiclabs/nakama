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
	"strconv"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/gofrs/uuid/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/heroiclabs/nakama-common/rtapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func sendMatchJoinToken(t *testing.T, conn *websocket.Conn, cid, token string) {
	t.Helper()
	data, err := protojsonMarshaler.Marshal(&rtapi.Envelope{Cid: cid, Message: &rtapi.Envelope_MatchJoin{MatchJoin: &rtapi.MatchJoin{Id: &rtapi.MatchJoin_Token{Token: token}}}})
	require.NoError(t, err)
	require.NoError(t, conn.Write(t.Context(), websocket.MessageText, data))
}

func TestPipelineMatchJoinToken(t *testing.T) {
	server := newSessionWSTestServer(t, nil)
	conn := server.dial(t, "", nil)

	key := server.config.GetSession().EncryptionKey
	sign := func(method jwt.SigningMethod, signingKey string, claims jwt.MapClaims) string {
		token, err := jwt.NewWithClaims(method, claims).SignedString([]byte(signingKey))
		require.NoError(t, err)
		return token
	}
	matchID := uuid.Must(uuid.NewV4()).String() + "."
	exp := time.Now().Add(time.Minute).Unix()
	// Session tokens are signed with the same key as match tokens.
	sessionToken, _ := generateToken(server.config, uuid.Must(uuid.NewV4()).String(), time.Now().Unix(), uuid.Must(uuid.NewV4()).String(), "user", nil)

	invalid := []struct {
		name  string
		token string
	}{
		{name: "session token", token: sessionToken},
		{name: "match ID not a string", token: sign(jwt.SigningMethodHS256, key, jwt.MapClaims{"mid": 1, "exp": exp})},
		{name: "no expiry", token: sign(jwt.SigningMethodHS256, key, jwt.MapClaims{"mid": matchID})},
		{name: "expired", token: sign(jwt.SigningMethodHS256, key, jwt.MapClaims{"mid": matchID, "exp": time.Now().Add(-time.Minute).Unix()})},
		{name: "other signing method", token: sign(jwt.SigningMethodHS512, key, jwt.MapClaims{"mid": matchID, "exp": exp})},
		{name: "other key", token: sign(jwt.SigningMethodHS256, key+"x", jwt.MapClaims{"mid": matchID, "exp": exp})},
	}

	for i, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			cid := strconv.Itoa(i)
			sendMatchJoinToken(t, conn, cid, tc.token)

			envelope := readEnvelope(t, conn)
			assert.Equal(t, cid, envelope.Cid)
			require.NotNil(t, envelope.GetError())
			assert.Equal(t, int32(rtapi.Error_BAD_INPUT), envelope.GetError().Code)
			assert.Equal(t, "Invalid match token", envelope.GetError().Message)
		})
	}

	// A token as issued by the matchmaker is accepted, on the same session that was sent all the invalid tokens.
	sendMatchJoinToken(t, conn, "valid", sign(jwt.SigningMethodHS256, key, jwt.MapClaims{"mid": matchID, "exp": exp}))
	envelope := readEnvelope(t, conn)
	assert.Equal(t, "valid", envelope.Cid)
	require.NotNil(t, envelope.GetMatch(), "expected a match, got %v", envelope)
	assert.Equal(t, matchID, envelope.GetMatch().MatchId)

	select {
	case reason := <-server.ended:
		t.Fatalf("session ended: %q", reason)
	default:
	}
}
