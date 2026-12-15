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
	"github.com/heroiclabs/nakama-common/rtapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// routedTestSession is a DummySession with a stable ID, so it can be registered, tracked and routed to.
type routedTestSession struct {
	*DummySession
	id uuid.UUID
}

func (s *routedTestSession) ID() uuid.UUID {
	return s.id
}

type routedTestSetup struct {
	tracker         *LocalTracker
	sessionRegistry SessionRegistry
	router          MessageRouter
}

func newRoutedTestSetup(t *testing.T) *routedTestSetup {
	t.Helper()
	sessionRegistry := NewLocalSessionRegistry(metrics)
	statusRegistry := NewLocalStatusRegistry(logger, cfg, sessionRegistry, protojsonMarshaler)
	t.Cleanup(statusRegistry.Stop)
	tracker := StartLocalTracker(logger, cfg, sessionRegistry, statusRegistry, metrics, protojsonMarshaler).(*LocalTracker)
	t.Cleanup(tracker.Stop)
	return &routedTestSetup{
		tracker:         tracker,
		sessionRegistry: sessionRegistry,
		router:          NewLocalMessageRouter(sessionRegistry, tracker, protojsonMarshaler),
	}
}

// track registers a new session and tracks it on the stream. Presences are hidden so no presence events are sent.
func (s *routedTestSetup) track(t *testing.T, stream PresenceStream) *routedTestSession {
	t.Helper()
	session := &routedTestSession{DummySession: &DummySession{uid: uuid.Must(uuid.NewV4())}, id: uuid.Must(uuid.NewV4())}
	s.sessionRegistry.Add(session)
	_, isNew := s.tracker.Track(context.Background(), session.id, stream, session.uid, PresenceMeta{Hidden: true})
	require.True(t, isNew, "presence tracked")
	return session
}

func TestTrackerListPresenceIDs(t *testing.T) {
	s := newRoutedTestSetup(t)
	stream := PresenceStream{Mode: StreamModeChannel, Subject: uuid.Must(uuid.NewV4())}
	other := PresenceStream{Mode: StreamModeChannel, Subject: uuid.Must(uuid.NewV4())}
	untracked := PresenceStream{Mode: StreamModeChannel, Subject: uuid.Must(uuid.NewV4())}

	want := make(map[uuid.UUID]struct{}, 5)
	for range 5 {
		want[s.track(t, stream).id] = struct{}{}
	}
	otherSession := s.track(t, other)

	sessionIDs := func(ids []*PresenceID) map[uuid.UUID]struct{} {
		got := make(map[uuid.UUID]struct{}, len(ids))
		for _, id := range ids {
			assert.Equal(t, s.tracker.name, id.Node)
			got[id.SessionID] = struct{}{}
		}
		return got
	}

	t.Run("single stream", func(t *testing.T) {
		ids := s.tracker.ListPresenceIDByStream(stream)
		require.Len(t, ids, 5)
		assert.Equal(t, want, sessionIDs(ids), "one distinct ID per tracked session")

		// Callers own the returned IDs: changing one must not affect the others or the tracker.
		changed := ids[0].SessionID
		ids[0].SessionID = uuid.Nil
		for _, id := range ids[1:] {
			assert.NotEqual(t, uuid.Nil, id.SessionID)
		}
		assert.Equal(t, want, sessionIDs(s.tracker.ListPresenceIDByStream(stream)))
		assert.Contains(t, want, changed)

		assert.Empty(t, s.tracker.ListPresenceIDByStream(untracked))
	})

	t.Run("multiple streams append to existing entries", func(t *testing.T) {
		existing := &PresenceID{Node: "existing", SessionID: uuid.Must(uuid.NewV4())}
		fill := map[PresenceStream][]*PresenceID{
			stream:    append(make([]*PresenceID, 0, 1), existing),
			other:     nil,
			untracked: make([]*PresenceID, 0, 1),
		}
		s.tracker.ListPresenceIDByStreams(fill)

		require.Len(t, fill[stream], 6)
		assert.Same(t, existing, fill[stream][0], "existing entry kept first")
		assert.Equal(t, want, sessionIDs(fill[stream][1:]))

		require.Len(t, fill[other], 1)
		assert.Equal(t, otherSession.id, fill[other][0].SessionID)

		assert.Empty(t, fill[untracked])
	})
}

func TestLocalMessageRouterSendToStream(t *testing.T) {
	s := newRoutedTestSetup(t)
	stream := PresenceStream{Mode: StreamModeChannel, Subject: uuid.Must(uuid.NewV4())}
	other := PresenceStream{Mode: StreamModeChannel, Subject: uuid.Must(uuid.NewV4())}

	recipients := []*routedTestSession{s.track(t, stream), s.track(t, stream), s.track(t, stream)}
	otherSession := s.track(t, other)
	// Tracked, but no longer in the session registry: skipped without stopping delivery to the rest.
	gone := s.track(t, stream)
	s.sessionRegistry.Remove(gone.id)

	s.router.SendToStream(logger, stream, &rtapi.Envelope{Cid: "routed", Message: &rtapi.Envelope_Pong{Pong: &rtapi.Pong{}}}, true)

	for i, session := range recipients {
		require.Len(t, session.messages, 1, "recipient %d", i)
		assert.Equal(t, "routed", session.messages[0].Cid)
		assert.NotNil(t, session.messages[0].GetPong())
	}
	assert.Empty(t, otherSession.messages, "session on another stream")
	assert.Empty(t, gone.messages, "session removed from the registry")
}
