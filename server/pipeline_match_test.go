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
	"slices"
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

func TestPipelineMatchDataSendRelayedTargets(t *testing.T) {
	presence := func(s *routedTestSession) *rtapi.UserPresence {
		return &rtapi.UserPresence{UserId: s.uid.String(), SessionId: s.id.String()}
	}
	// a sends, b and c are the other members of the match, outsider is connected but not in the match.
	type sessions struct{ a, b, c, outsider *routedTestSession }

	tests := []struct {
		name      string
		sender    func(s sessions) *routedTestSession
		targets   func(s sessions) []*rtapi.UserPresence
		wantOK    bool
		receivers func(s sessions) []*routedTestSession
	}{
		{
			name:      "no targets sends to everyone but the sender",
			targets:   func(s sessions) []*rtapi.UserPresence { return nil },
			wantOK:    true,
			receivers: func(s sessions) []*routedTestSession { return []*routedTestSession{s.b, s.c} },
		},
		{
			name:      "only listed targets receive",
			targets:   func(s sessions) []*rtapi.UserPresence { return []*rtapi.UserPresence{presence(s.b)} },
			wantOK:    true,
			receivers: func(s sessions) []*routedTestSession { return []*routedTestSession{s.b} },
		},
		{
			name:      "sender receives when listed",
			targets:   func(s sessions) []*rtapi.UserPresence { return []*rtapi.UserPresence{presence(s.b), presence(s.a)} },
			wantOK:    true,
			receivers: func(s sessions) []*routedTestSession { return []*routedTestSession{s.a, s.b} },
		},
		{
			name: "targets outside the match are skipped",
			targets: func(s sessions) []*rtapi.UserPresence {
				return []*rtapi.UserPresence{presence(s.outsider), presence(s.c)}
			},
			wantOK:    true,
			receivers: func(s sessions) []*routedTestSession { return []*routedTestSession{s.c} },
		},
		{
			name: "user ID is not needed",
			targets: func(s sessions) []*rtapi.UserPresence {
				return []*rtapi.UserPresence{{SessionId: s.b.id.String()}, {UserId: "not-a-uuid", SessionId: s.c.id.String()}}
			},
			wantOK:    true,
			receivers: func(s sessions) []*routedTestSession { return []*routedTestSession{s.b, s.c} },
		},
		{
			name: "malformed session ID drops the message",
			targets: func(s sessions) []*rtapi.UserPresence {
				return []*rtapi.UserPresence{presence(s.b), {UserId: s.c.uid.String(), SessionId: "not-a-uuid"}}
			},
			wantOK: false,
		},
		{
			name:    "sender outside the match is ignored",
			sender:  func(s sessions) *routedTestSession { return s.outsider },
			targets: func(s sessions) []*rtapi.UserPresence { return []*rtapi.UserPresence{presence(s.b)} },
			wantOK:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setup := newRoutedTestSetup(t)
			pipeline := NewPipeline(logger, cfg, nil, protojsonMarshaler, protojsonUnmarshaler, setup.sessionRegistry, nil, nil, nil, nil, setup.tracker, setup.router, nil, metrics)
			matchID := uuid.Must(uuid.NewV4())
			matchStream := PresenceStream{Mode: StreamModeMatchRelayed, Subject: matchID}
			s := sessions{
				a:        setup.track(t, matchStream),
				b:        setup.track(t, matchStream),
				c:        setup.track(t, matchStream),
				outsider: setup.track(t, PresenceStream{Mode: StreamModeMatchRelayed, Subject: uuid.Must(uuid.NewV4())}),
			}
			sender := s.a
			if tc.sender != nil {
				sender = tc.sender(s)
			}

			ok, _ := pipeline.matchDataSend(t.Context(), logger, sender, &rtapi.Envelope{Message: &rtapi.Envelope_MatchDataSend{MatchDataSend: &rtapi.MatchDataSend{
				MatchId:   matchID.String() + ".",
				OpCode:    7,
				Data:      []byte("payload"),
				Presences: tc.targets(s),
			}}})
			assert.Equal(t, tc.wantOK, ok)

			var receivers []*routedTestSession
			if tc.receivers != nil {
				receivers = tc.receivers(s)
			}
			for name, session := range map[string]*routedTestSession{"a": s.a, "b": s.b, "c": s.c, "outsider": s.outsider} {
				if !slices.Contains(receivers, session) {
					assert.Empty(t, session.messages, "session %s should receive nothing", name)
					continue
				}
				require.Len(t, session.messages, 1, "session %s", name)
				data := session.messages[0].GetMatchData()
				require.NotNil(t, data, "session %s got %v", name, session.messages[0])
				assert.Equal(t, matchID.String()+".", data.MatchId)
				assert.Equal(t, int64(7), data.OpCode)
				assert.Equal(t, []byte("payload"), data.Data)
				assert.Equal(t, sender.id.String(), data.Presence.SessionId)
			}
		})
	}
}
