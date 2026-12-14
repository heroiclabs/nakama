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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

const testMaxTrackedIps = 100_000

func TestIpKey(t *testing.T) {
	testCases := []struct {
		name string
		ip   string
		want string
	}{
		{"IPv4 unchanged", "203.0.113.9", "203.0.113.9"},
		{"IPv4-mapped IPv6 tracked as IPv4", "::ffff:203.0.113.9", "203.0.113.9"},
		{"IPv6 grouped by /64", "2001:db8:1:2::1", "2001:db8:1:2::/64"},
		{"other address in the same /64", "2001:db8:1:2:ffff:ffff:ffff:ffff", "2001:db8:1:2::/64"},
		{"different /64", "2001:db8:1:3::1", "2001:db8:1:3::/64"},
		{"scoped IPv6 address", "fe80::1%eth0", "fe80::/64"},
		{"invalid input unchanged", "not-an-ip", "not-an-ip"},
	}
	for _, tc := range testCases {
		assert.Equal(t, tc.want, ipKey(tc.ip), tc.name)
	}
}

func TestLoginAttemptCacheLocksIpv6Prefix(t *testing.T) {
	cache := NewLocalLoginAttemptCache(logger, testMaxTrackedIps)
	defer cache.Stop()

	// A different address within the same /64 for every failed attempt.
	var until time.Time
	for i := range maxAttemptsIp {
		_, until = cache.Add("", fmt.Sprintf("2001:db8:1:2::%x", i+1))
	}
	require.NotZero(t, until, "failures spread across one /64 lock it")

	assert.False(t, cache.Allow("", "2001:db8:1:2::ffff"), "another address in the locked /64")
	assert.True(t, cache.Allow("", "2001:db8:1:3::1"), "an address in a different /64")
}

func TestLoginAttemptCacheTrackedIpLimit(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	cache := NewLocalLoginAttemptCache(zap.New(core), testMaxTrackedIps).(*LocalLoginAttemptCache)
	defer cache.Stop()

	const trackedIp = "198.51.100.1"
	// fill tracks placeholder entries until the cache is at its limit.
	fill := func(prefix string) {
		cache.Lock()
		for i := 0; len(cache.ipCache) < testMaxTrackedIps; i++ {
			cache.ipCache[fmt.Sprintf("%s-%d", prefix, i)] = &lockoutStatus{}
		}
		cache.Unlock()
	}
	cache.Lock()
	cache.ipCache[trackedIp] = &lockoutStatus{}
	cache.Unlock()
	fill("filler")

	t.Run("new addresses are not tracked once full, and the limit is reported once", func(t *testing.T) {
		for range maxAttemptsIp {
			_, until := cache.Add("", "203.0.113.9")
			require.Zero(t, until)
		}
		cache.RLock()
		size := len(cache.ipCache)
		_, tracked := cache.ipCache["203.0.113.9"]
		cache.RUnlock()
		assert.Equal(t, testMaxTrackedIps, size, "cache size")
		assert.False(t, tracked, "new address tracked")
		assert.True(t, cache.Allow("", "203.0.113.9"))
		assert.Equal(t, 1, logs.Len(), "limit warnings")
	})

	t.Run("already tracked addresses still lock", func(t *testing.T) {
		var until time.Time
		for range maxAttemptsIp {
			_, until = cache.Add("", trackedIp)
		}
		assert.NotZero(t, until)
		assert.False(t, cache.Allow("", trackedIp))
	})

	t.Run("the limit is reported again after cleanup", func(t *testing.T) {
		cache.cleanup(time.Now())
		fill("refill")
		_, until := cache.Add("", "203.0.113.10")
		assert.Zero(t, until)
		assert.Equal(t, 2, logs.Len(), "limit warnings")
	})
}

func TestLoginAttemptCacheRememberedIps(t *testing.T) {
	const (
		account    = "admin"
		knownIp    = "198.51.100.1"
		attackerIp = "203.0.113.50"
		otherIp    = "203.0.113.51"
	)
	// newLockedCache returns a cache where the account has logged in from knownIp before, and is now locked by failures
	// from attackerIp.
	newLockedCache := func(t *testing.T) *LocalLoginAttemptCache {
		cache := NewLocalLoginAttemptCache(logger, testMaxTrackedIps).(*LocalLoginAttemptCache)
		t.Cleanup(cache.Stop)
		cache.Reset(account, knownIp)
		var until time.Time
		for range maxAttemptsAccount {
			until, _ = cache.Add(account, attackerIp)
		}
		require.NotZero(t, until)
		return cache
	}
	isKnown := func(cache *LocalLoginAttemptCache, ip string) bool {
		cache.RLock()
		defer cache.RUnlock()
		return cache.isKnownIp(account, ipKey(ip))
	}

	t.Run("an account lockout does not apply to remembered addresses", func(t *testing.T) {
		cache := newLockedCache(t)
		assert.True(t, cache.Allow(account, knownIp), "remembered address")
		assert.False(t, cache.Allow(account, otherIp), "unknown address")
		assert.False(t, cache.Allow(account, attackerIp), "address that caused the lockout")
	})

	t.Run("remembered IPv6 addresses cover their /64", func(t *testing.T) {
		cache := newLockedCache(t)
		cache.Reset(account, "2001:db8:1:2::1")
		assert.True(t, cache.Allow(account, "2001:db8:1:2::ffff"), "same /64")
	})

	t.Run("an IP lockout still applies to remembered addresses", func(t *testing.T) {
		cache := newLockedCache(t)
		for range maxAttemptsIp {
			cache.Add("", knownIp)
		}
		assert.False(t, cache.Allow(account, knownIp))
	})

	t.Run("recording a successful address keeps the account locked elsewhere", func(t *testing.T) {
		cache := newLockedCache(t)
		cache.RecordSuccessfulIp(account, "198.51.100.2")
		assert.True(t, cache.Allow(account, "198.51.100.2"), "newly recorded address")
		assert.False(t, cache.Allow(account, otherIp), "unknown address")
	})

	t.Run("resetting clears the lockout", func(t *testing.T) {
		cache := newLockedCache(t)
		cache.Reset(account, knownIp)
		assert.True(t, cache.Allow(account, otherIp), "unknown address")
	})

	t.Run("remembered addresses survive cleanup", func(t *testing.T) {
		cache := newLockedCache(t)
		cache.cleanup(time.Now().Add(time.Hour))
		assert.True(t, isKnown(cache, knownIp))
	})

	t.Run("the least recently used address is replaced once the limit is reached", func(t *testing.T) {
		cache := NewLocalLoginAttemptCache(logger, testMaxTrackedIps).(*LocalLoginAttemptCache)
		t.Cleanup(cache.Stop)
		addresses := make([]string, maxKnownIpsPerAccount)
		for i := range addresses {
			addresses[i] = fmt.Sprintf("10.0.%d.%d", i/256, i%256)
			cache.RecordSuccessfulIp(account, addresses[i])
		}
		// Using the oldest address again makes the second oldest the least recently used.
		cache.RecordSuccessfulIp(account, addresses[0])
		cache.RecordSuccessfulIp(account, "192.0.2.1")

		assert.True(t, isKnown(cache, addresses[0]), "oldest address, used again")
		assert.False(t, isKnown(cache, addresses[1]), "least recently used address")
		assert.True(t, isKnown(cache, addresses[2]))
		assert.True(t, isKnown(cache, "192.0.2.1"), "new address")
		cache.RLock()
		assert.Len(t, cache.knownIpCache[account].order, maxKnownIpsPerAccount)
		assert.Len(t, cache.knownIpCache[account].set, maxKnownIpsPerAccount)
		cache.RUnlock()
	})
}

// newLoginAttemptCacheWithClock returns a cache whose clock only moves when advance is called.
func newLoginAttemptCacheWithClock(t *testing.T) (cache *LocalLoginAttemptCache, start time.Time, advance func(time.Duration)) {
	cache = NewLocalLoginAttemptCache(logger, testMaxTrackedIps).(*LocalLoginAttemptCache)
	t.Cleanup(cache.Stop)
	start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := start
	cache.now = func() time.Time { return now }
	return cache, start, func(d time.Duration) { now = now.Add(d) }
}

func TestLoginAttemptCacheAccountLockout(t *testing.T) {
	const account = "admin"
	// fail records count failed attempts for the account, each from a different address so no IP lockout applies.
	fail := func(cache *LocalLoginAttemptCache, count int) (until time.Time) {
		for i := range count {
			until, _ = cache.Add(account, fmt.Sprintf("203.0.113.%d", i+1))
		}
		return until
	}

	t.Run("locks after the maximum failures within a minute", func(t *testing.T) {
		cache, start, _ := newLoginAttemptCacheWithClock(t)
		until := fail(cache, maxAttemptsAccount-1)
		require.Zero(t, until)
		require.True(t, cache.Allow(account, ""), "one failure short of the limit")

		until, _ = cache.Add(account, "198.51.100.1")
		assert.Equal(t, start.Add(lockoutPeriodAccount), until)
		assert.False(t, cache.Allow(account, ""))
	})

	t.Run("failures older than a minute no longer count", func(t *testing.T) {
		cache, _, advance := newLoginAttemptCacheWithClock(t)
		fail(cache, maxAttemptsAccount-1)
		advance(lockoutPeriodAccount)

		require.Zero(t, fail(cache, maxAttemptsAccount-1), "earlier failures expired")
		until, _ := cache.Add(account, "198.51.100.1")
		assert.NotZero(t, until, "recent failures reach the limit")
	})

	t.Run("the lock lasts a minute", func(t *testing.T) {
		cache, _, advance := newLoginAttemptCacheWithClock(t)
		require.NotZero(t, fail(cache, maxAttemptsAccount))

		advance(lockoutPeriodAccount - time.Second)
		assert.False(t, cache.Allow(account, ""), "just before the lock ends")
		advance(time.Second)
		assert.True(t, cache.Allow(account, ""), "once the lock ends")
	})

	t.Run("accounts are locked independently", func(t *testing.T) {
		cache, _, _ := newLoginAttemptCacheWithClock(t)
		fail(cache, maxAttemptsAccount)
		assert.False(t, cache.Allow(account, ""))
		assert.True(t, cache.Allow("other", ""))
	})

	t.Run("failures without an account are not tracked by account", func(t *testing.T) {
		cache, _, _ := newLoginAttemptCacheWithClock(t)
		for i := range maxAttemptsAccount {
			accountUntil, _ := cache.Add("", fmt.Sprintf("203.0.113.%d", i+1))
			require.Zero(t, accountUntil)
		}
		cache.RLock()
		defer cache.RUnlock()
		assert.Empty(t, cache.accountCache)
	})

	t.Run("a reset clears earlier failures", func(t *testing.T) {
		cache, _, _ := newLoginAttemptCacheWithClock(t)
		fail(cache, maxAttemptsAccount-1)
		cache.Reset(account, "")
		until, _ := cache.Add(account, "198.51.100.1")
		assert.Zero(t, until)
	})

	t.Run("cleanup keeps accounts until their lock, failures and lockout history have expired", func(t *testing.T) {
		cache, start, _ := newLoginAttemptCacheWithClock(t)
		fail(cache, maxAttemptsAccount)
		lockEnd := start.Add(lockoutPeriodAccount)
		tracked := func() bool {
			cache.RLock()
			defer cache.RUnlock()
			_, found := cache.accountCache[account]
			return found
		}

		cache.cleanup(start.Add(lockoutPeriodAccount / 2))
		assert.True(t, tracked(), "while locked")
		cache.cleanup(lockEnd.Add(time.Second))
		assert.True(t, tracked(), "after the lock and failures expired")
		cache.cleanup(lockEnd.Add(lockoutHistoryPeriodAccount - time.Second))
		assert.True(t, tracked(), "just before the lockout history expires")
		cache.cleanup(lockEnd.Add(lockoutHistoryPeriodAccount))
		assert.False(t, tracked(), "once the lockout history expires")
	})
}

func TestLoginAttemptCacheAccountLockoutEscalation(t *testing.T) {
	const account = "admin"
	// lock records enough failed attempts to lock the account, each from a different address, and returns how long
	// the lock lasts.
	lock := func(t *testing.T, cache *LocalLoginAttemptCache) time.Duration {
		t.Helper()
		var until time.Time
		for i := range maxAttemptsAccount {
			until, _ = cache.Add(account, fmt.Sprintf("203.0.113.%d", i+1))
		}
		require.NotZero(t, until, "account locked")
		return until.Sub(cache.now())
	}

	t.Run("repeated lockouts double in length up to an hour", func(t *testing.T) {
		cache, _, advance := newLoginAttemptCacheWithClock(t)
		for _, want := range []time.Duration{
			time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 32 * time.Minute,
			time.Hour, time.Hour,
		} {
			got := lock(t, cache)
			require.Equal(t, want, got)
			advance(got)
		}
	})

	t.Run("a lockout less than a day after the previous one ended is longer", func(t *testing.T) {
		cache, _, advance := newLoginAttemptCacheWithClock(t)
		advance(lock(t, cache) + lockoutHistoryPeriodAccount - time.Second)
		assert.Equal(t, 2*time.Minute, lock(t, cache))
	})

	t.Run("a lockout a day after the previous one ended lasts a minute again", func(t *testing.T) {
		cache, _, advance := newLoginAttemptCacheWithClock(t)
		advance(lock(t, cache))
		advance(lock(t, cache) + lockoutHistoryPeriodAccount)
		assert.Equal(t, time.Minute, lock(t, cache))
	})

	t.Run("a successful login makes the next lockout last a minute", func(t *testing.T) {
		cache, _, advance := newLoginAttemptCacheWithClock(t)
		advance(lock(t, cache))
		cache.Reset(account, "")
		assert.Equal(t, time.Minute, lock(t, cache))
	})

	t.Run("an automated login keeps lengthening lockouts", func(t *testing.T) {
		cache, _, advance := newLoginAttemptCacheWithClock(t)
		advance(lock(t, cache))
		cache.RecordSuccessfulIp(account, "198.51.100.1")
		assert.Equal(t, 2*time.Minute, lock(t, cache))
	})

	t.Run("cleanup keeps a lock that outlasts its failures, and the lockout history", func(t *testing.T) {
		cache, _, advance := newLoginAttemptCacheWithClock(t)
		advance(lock(t, cache))
		second := lock(t, cache)
		require.Equal(t, 2*time.Minute, second)

		// The failures that started the second lock expire a minute before it ends.
		advance(second - time.Second)
		cache.cleanup(cache.now())
		assert.False(t, cache.Allow(account, ""), "still locked after cleanup")

		// Once the lock has ended and its failures have expired, only the lockout history keeps the entry.
		advance(time.Second + lockoutPeriodAccount)
		cache.cleanup(cache.now())
		require.True(t, cache.Allow(account, ""), "lock ended")
		assert.Equal(t, 4*time.Minute, lock(t, cache), "history kept through cleanup")
	})
}

func TestLoginAttemptCacheIpLockout(t *testing.T) {
	const ip = "203.0.113.9"
	fail := func(cache *LocalLoginAttemptCache, count int) (until time.Time) {
		for range count {
			_, until = cache.Add("", ip)
		}
		return until
	}

	t.Run("locks after the maximum failures within ten minutes, for ten minutes", func(t *testing.T) {
		cache, start, advance := newLoginAttemptCacheWithClock(t)
		require.Zero(t, fail(cache, maxAttemptsIp-1))
		require.True(t, cache.Allow("admin", ip), "one failure short of the limit")

		assert.Equal(t, start.Add(lockoutPeriodIp), fail(cache, 1))
		assert.False(t, cache.Allow("admin", ip), "any account from the locked address")

		advance(lockoutPeriodIp - time.Second)
		assert.False(t, cache.Allow("admin", ip), "just before the lock ends")
		advance(time.Second)
		assert.True(t, cache.Allow("admin", ip), "once the lock ends")
	})

	t.Run("failures older than ten minutes no longer count", func(t *testing.T) {
		cache, _, advance := newLoginAttemptCacheWithClock(t)
		fail(cache, maxAttemptsIp-1)
		advance(lockoutPeriodIp)

		require.Zero(t, fail(cache, maxAttemptsIp-1), "earlier failures expired")
		assert.NotZero(t, fail(cache, 1), "recent failures reach the limit")
	})

	t.Run("a successful login keeps the address's failures", func(t *testing.T) {
		cache, _, _ := newLoginAttemptCacheWithClock(t)
		fail(cache, maxAttemptsIp-2)
		// The first login is from an address new to the account, the second takes the fast path as it repeats the
		// account's most recent address.
		cache.Reset("admin", ip)
		require.Zero(t, fail(cache, 1))
		cache.Reset("admin", ip)

		assert.NotZero(t, fail(cache, 1), "failures before the logins still count")
	})

	t.Run("a successful login with account failures keeps the address's failures", func(t *testing.T) {
		cache, _, _ := newLoginAttemptCacheWithClock(t)
		cache.Reset("admin", ip)
		for range maxAttemptsIp - 1 {
			cache.Add("admin", ip)
		}
		cache.Reset("admin", ip)

		cache.RLock()
		_, accountTracked := cache.accountCache["admin"]
		cache.RUnlock()
		assert.False(t, accountTracked, "account failures cleared")
		assert.NotZero(t, fail(cache, 1), "address failures still count")
	})

	t.Run("a successful login keeps a lock already in place", func(t *testing.T) {
		cache, _, _ := newLoginAttemptCacheWithClock(t)
		fail(cache, maxAttemptsIp)
		cache.Reset("admin", ip)
		assert.False(t, cache.Allow("other", ip))
	})

	t.Run("recording an automated login keeps the address's failures", func(t *testing.T) {
		cache, _, _ := newLoginAttemptCacheWithClock(t)
		fail(cache, maxAttemptsIp-1)
		cache.RecordSuccessfulIp("admin", ip)
		assert.NotZero(t, fail(cache, 1))
	})
}

func TestLoginAttemptCacheLockReporting(t *testing.T) {
	const (
		account = "admin"
		ip      = "203.0.113.9"
	)
	// failAccount records count failed attempts for the account, each from a different address so no IP lockout applies.
	failAccount := func(cache *LocalLoginAttemptCache, count int) {
		for i := range count {
			cache.Add(account, fmt.Sprintf("198.51.100.%d", i+1))
		}
	}
	failIp := func(cache *LocalLoginAttemptCache, count int) {
		for range count {
			cache.Add("", ip)
		}
	}

	t.Run("a failure that starts both locks reports both", func(t *testing.T) {
		cache, start, _ := newLoginAttemptCacheWithClock(t)
		failAccount(cache, maxAttemptsAccount-1)
		failIp(cache, maxAttemptsIp-1)

		accountUntil, ipUntil := cache.Add(account, ip)
		assert.Equal(t, start.Add(lockoutPeriodAccount), accountUntil)
		assert.Equal(t, start.Add(lockoutPeriodIp), ipUntil)
	})

	t.Run("failures during an account lock neither report nor extend it", func(t *testing.T) {
		cache, _, advance := newLoginAttemptCacheWithClock(t)
		failAccount(cache, maxAttemptsAccount)

		advance(lockoutPeriodAccount / 2)
		accountUntil, _ := cache.Add(account, "203.0.113.1")
		assert.Zero(t, accountUntil)
		advance(lockoutPeriodAccount / 2)
		assert.True(t, cache.Allow(account, ""), "the lock ends at its original time")
	})

	t.Run("failures during an IP lock neither report nor extend it", func(t *testing.T) {
		cache, _, advance := newLoginAttemptCacheWithClock(t)
		failIp(cache, maxAttemptsIp)

		advance(lockoutPeriodIp / 2)
		_, ipUntil := cache.Add("", ip)
		assert.Zero(t, ipUntil)
		advance(lockoutPeriodIp / 2)
		assert.True(t, cache.Allow("", ip), "the lock ends at its original time")
	})

	t.Run("a new lock can start as soon as the previous one ends", func(t *testing.T) {
		cache, start, advance := newLoginAttemptCacheWithClock(t)
		failAccount(cache, maxAttemptsAccount)
		// Failures during the lock, such as from an address the account has logged in from, still count.
		advance(lockoutPeriodAccount / 2)
		failAccount(cache, maxAttemptsAccount-1)

		advance(lockoutPeriodAccount / 2)
		accountUntil, _ := cache.Add(account, "203.0.113.1")
		// The second lock in a row lasts twice as long.
		assert.Equal(t, start.Add(lockoutPeriodAccount+2*lockoutPeriodAccount), accountUntil)
	})
}
