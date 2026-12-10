// Copyright 2022 The Nakama Authors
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
	"net/netip"
	"slices"
	"sync"
	"time"

	"go.uber.org/zap"
)

const (
	maxAttemptsAccount   = 5
	lockoutPeriodAccount = time.Minute * 1
	// Repeated account lockouts double in length, starting from lockoutPeriodAccount, up to this limit.
	maxLockoutPeriodAccount = time.Hour
	// How long after an account lockout ends it still counts towards lengthening the next one.
	lockoutHistoryPeriodAccount = 24 * time.Hour

	maxAttemptsIp   = 10
	lockoutPeriodIp = time.Minute * 10

	// Maximum number of client IPs tracked at once. Beyond this, new addresses are not tracked until existing
	// entries expire, which bounds memory during attacks from many addresses. ~50MB of RAM per 100,000 tracked IPs.
	maxTrackedIps = 100_000

	// Maximum number of addresses remembered per account as having logged in successfully. Recording another
	// replaces the one used least recently.
	maxKnownIpsPerAccount = 1_000
)

type LoginAttemptCache interface {
	Stop()
	// Allow checks whether account or IP is locked out or should be allowed to attempt to authenticate. An account
	// lockout does not apply to addresses the account has previously logged in from successfully.
	Allow(account, ip string) bool
	// Add a failed attempt and return when the account and the address became locked until, each zero unless this
	// attempt started that lock. A lock already in place is neither reported again nor extended.
	Add(account, ip string) (accountLockedUntil, ipLockedUntil time.Time)
	// Reset account attempts and the address's attempts on successful login, and remember the address as one the
	// account logs in from. A lock already in place on the address is kept.
	Reset(account, ip string)
	// RecordSuccessfulIp remembers the address as one the account logs in from, without clearing the account's or the
	// address's failed attempts. Use it for frequent automated logins, such as Basic authentication and pprof, so they
	// cannot keep lifting a lockout caused by someone else.
	RecordSuccessfulIp(account, ip string)
}

type lockoutStatus struct {
	lockedUntil time.Time
	attempts    []time.Time
	// Number of recent lockouts and when the last one ended, used to lengthen repeated account lockouts.
	lockouts    int
	lastLockEnd time.Time
}

// trim drops an expired lock and attempts older than retentionPeriod, and reports whether the entry can be removed:
// no lock, no attempts, and its last lock ended at least historyPeriod ago.
func (ls *lockoutStatus) trim(now time.Time, retentionPeriod, historyPeriod time.Duration) bool {
	if ls.lockedUntil.Before(now) {
		ls.lockedUntil = time.Time{}
	}
	for i, v := range slices.Backward(ls.attempts) {
		if now.Sub(v) >= retentionPeriod {
			ls.attempts = ls.attempts[i+1:]
			break
		}
	}

	return ls.lockedUntil.IsZero() && len(ls.attempts) == 0 && now.Sub(ls.lastLockEnd) >= historyPeriod
}

// knownIps holds the addresses an account has logged in from successfully, least recently used first.
type knownIps struct {
	order []string
	set   map[string]struct{}
}

type LocalLoginAttemptCache struct {
	sync.RWMutex
	ctx         context.Context
	ctxCancelFn context.CancelFunc
	logger      *zap.Logger
	// Clock used for attempts and lockouts. Always time.Now outside of tests.
	now func() time.Time

	accountCache  map[string]*lockoutStatus
	ipCache       map[string]*lockoutStatus
	ipLimitWarned bool
	// Addresses each account has logged in from successfully. Never expired, so they last until the server restarts.
	knownIpCache map[string]*knownIps
}

func NewLocalLoginAttemptCache(logger *zap.Logger) LoginAttemptCache {
	ctx, ctxCancelFn := context.WithCancel(context.Background())

	c := &LocalLoginAttemptCache{
		accountCache: make(map[string]*lockoutStatus),
		ipCache:      make(map[string]*lockoutStatus),
		knownIpCache: make(map[string]*knownIps),

		ctx:         ctx,
		ctxCancelFn: ctxCancelFn,
		logger:      logger,
		now:         time.Now,
	}

	go func() {
		ticker := time.NewTicker(10 * time.Minute)
		for {
			select {
			case <-c.ctx.Done():
				ticker.Stop()
				return
			case t := <-ticker.C:
				c.cleanup(t)
			}
		}
	}()

	return c
}

func (c *LocalLoginAttemptCache) cleanup(now time.Time) {
	c.Lock()
	defer c.Unlock()
	for account, status := range c.accountCache {
		if status.trim(now, lockoutPeriodAccount, lockoutHistoryPeriodAccount) {
			delete(c.accountCache, account)
		}
	}
	for ip, status := range c.ipCache {
		if status.trim(now, lockoutPeriodIp, 0) {
			delete(c.ipCache, ip)
		}
	}
	c.ipLimitWarned = false
}

func (c *LocalLoginAttemptCache) Stop() {
	c.ctxCancelFn()
}

func (c *LocalLoginAttemptCache) Allow(account, ip string) bool {
	now := c.now()
	key := ipKey(ip)
	c.RLock()
	defer c.RUnlock()
	if status, found := c.accountCache[account]; found && !status.lockedUntil.IsZero() && status.lockedUntil.After(now) && !c.isKnownIp(account, key) {
		return false
	}
	if status, found := c.ipCache[key]; found && !status.lockedUntil.IsZero() && status.lockedUntil.After(now) {
		return false
	}
	return true
}

func (c *LocalLoginAttemptCache) Reset(account, ip string) {
	key := ipKey(ip)

	// Most successful logins repeat the most recently used address with no recent failures, which needs no changes.
	c.RLock()
	_, hasFailures := c.accountCache[account]
	unchanged := ip == ""
	if !unchanged {
		_, hasIpFailures := c.ipCache[key]
		hasFailures = hasFailures || hasIpFailures
		unchanged = c.isMostRecentIp(account, key)
	}
	c.RUnlock()
	if !hasFailures && unchanged {
		return
	}

	c.Lock()
	defer c.Unlock()
	delete(c.accountCache, account)
	if ip == "" {
		return
	}
	// Clear the address's failures, but leave a lock in place: Allow refuses locked addresses, so a lock can only
	// have been set by other failures from the address while this login was in progress.
	if status, found := c.ipCache[key]; found && !status.lockedUntil.After(c.now()) {
		delete(c.ipCache, key)
	}
	c.rememberIp(account, key)
}

// RecordSuccessfulIp deliberately leaves the address's failed attempts in place, unlike Reset. It runs on every
// successful Basic authentication and pprof request, and the account lockout does not apply to remembered addresses,
// so the IP lockout is the only limit on someone sharing this address. Clearing it here would let a frequently
// succeeding script reset that limit continuously, leaving the other user free to guess without limit.
func (c *LocalLoginAttemptCache) RecordSuccessfulIp(account, ip string) {
	if ip == "" {
		return
	}
	key := ipKey(ip)

	// Repeated logins from the most recently used address need no changes.
	c.RLock()
	unchanged := c.isMostRecentIp(account, key)
	c.RUnlock()
	if unchanged {
		return
	}

	c.Lock()
	c.rememberIp(account, key)
	c.Unlock()
}

// rememberIp records the address key as the one the account most recently logged in from successfully. Callers must
// hold the write lock.
func (c *LocalLoginAttemptCache) rememberIp(account, key string) {
	ips, found := c.knownIpCache[account]
	if !found {
		ips = &knownIps{set: make(map[string]struct{})}
		c.knownIpCache[account] = ips
	}
	if _, known := ips.set[key]; known {
		// Move it to the end as the most recently used.
		if i := slices.Index(ips.order, key); i != len(ips.order)-1 {
			ips.order = append(slices.Delete(ips.order, i, i+1), key)
		}
		return
	}
	if len(ips.order) >= maxKnownIpsPerAccount {
		// Replace the address used least recently.
		delete(ips.set, ips.order[0])
		ips.order = slices.Delete(ips.order, 0, 1)
	}
	ips.order = append(ips.order, key)
	ips.set[key] = struct{}{}
}

// isKnownIp reports whether the account has logged in successfully from the address key. Callers must hold the lock.
func (c *LocalLoginAttemptCache) isKnownIp(account, key string) bool {
	ips, found := c.knownIpCache[account]
	if !found {
		return false
	}
	_, known := ips.set[key]
	return known
}

// isMostRecentIp reports whether the address key is the one the account most recently logged in from successfully.
// Callers must hold the lock.
func (c *LocalLoginAttemptCache) isMostRecentIp(account, key string) bool {
	ips, found := c.knownIpCache[account]
	return found && len(ips.order) > 0 && ips.order[len(ips.order)-1] == key
}

func (c *LocalLoginAttemptCache) Add(account, ip string) (accountLockedUntil, ipLockedUntil time.Time) {
	now := c.now()
	c.Lock()
	defer c.Unlock()
	if account != "" {
		status, found := c.accountCache[account]
		if !found {
			status = &lockoutStatus{}
			c.accountCache[account] = status
		}
		status.attempts = append(status.attempts, now)
		_ = status.trim(now, lockoutPeriodAccount, lockoutHistoryPeriodAccount)
		if len(status.attempts) >= maxAttemptsAccount && !status.lockedUntil.After(now) {
			if now.Sub(status.lastLockEnd) >= lockoutHistoryPeriodAccount {
				status.lockouts = 0
			}
			period := min(lockoutPeriodAccount<<status.lockouts, maxLockoutPeriodAccount)
			if period < maxLockoutPeriodAccount {
				// Stops counting at the limit, which also keeps the shift from overflowing.
				status.lockouts++
			}
			status.lockedUntil = now.Add(period)
			status.lastLockEnd = status.lockedUntil
			accountLockedUntil = status.lockedUntil
		}
	}
	if ip != "" {
		key := ipKey(ip)
		status, found := c.ipCache[key]
		if !found {
			if len(c.ipCache) >= maxTrackedIps {
				// At capacity: leave new addresses untracked rather than grow without bound. The account
				// lockout still applies to their attempts.
				if !c.ipLimitWarned {
					c.ipLimitWarned = true
					c.logger.Warn("Login attempt cache is tracking the maximum number of client IPs, new IPs are not subject to IP lockout until existing entries expire.", zap.Int("max_tracked_ips", maxTrackedIps))
				}
				return accountLockedUntil, ipLockedUntil
			}
			status = &lockoutStatus{}
			c.ipCache[key] = status
		}
		status.attempts = append(status.attempts, now)
		_ = status.trim(now, lockoutPeriodIp, 0)
		if len(status.attempts) >= maxAttemptsIp && !status.lockedUntil.After(now) {
			status.lockedUntil = now.Add(lockoutPeriodIp)
			ipLockedUntil = status.lockedUntil
		}
	}
	return accountLockedUntil, ipLockedUntil
}

// ipKey returns the cache key for a client IP. IPv6 addresses are grouped by their /64 prefix, since a single host
// usually controls a whole /64 and could otherwise use a fresh address for every attempt. IPv4 addresses, including
// IPv4-mapped IPv6 addresses, are used as they are.
func ipKey(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		// Not expected from client address extraction, but still track it as given.
		return ip
	}
	addr = addr.Unmap()
	if addr.Is4() {
		return addr.String()
	}
	prefix, err := addr.Prefix(64)
	if err != nil {
		return ip
	}
	return prefix.String()
}
