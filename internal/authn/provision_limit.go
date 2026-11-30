package authn

import (
	"math"
	"sync"
	"time"
)

// Default limits on creating workspaces from new hosted sign-ins. They leave
// room for a launch-day spike from a front-page listing and still bound a bot
// wave to a few thousand workspaces an hour.
const (
	DefaultProvisionsPerMinute      = 120
	DefaultProvisionsBurst          = 300
	DefaultProvisionsPerUserPerHour = 5
)

// ProvisionLimiter bounds how fast new hosted sign-ins create workspaces,
// in memory: a global rate and a rate per signed-in user. The control plane
// only sees its dashboard server's address, so a per-IP limit here would
// throttle everyone together. Repeated attempts for the same organization
// within ten minutes (a first page load makes several) count once.
type ProvisionLimiter struct {
	PerMinute int
	// Burst is how many new workspaces may be created at once before the
	// per-minute rate applies. Zero means DefaultProvisionsBurst with the
	// default rate, or two and a half minutes' worth of a configured rate.
	Burst          int
	PerUserPerHour int

	mu       sync.Mutex
	global   tokenBucket
	users    map[string]*tokenBucket
	admitted map[string]time.Time
	sweptAt  time.Time
	loggedAt time.Time
}

// shouldLogRefusal allows one refusal log line a minute, so a wave of
// refused sign-ins cannot flood the log.
func (l *ProvisionLimiter) shouldLogRefusal(now time.Time) bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.loggedAt) < time.Minute {
		return false
	}
	l.loggedAt = now
	return true
}

type tokenBucket struct {
	tokens  float64
	updated time.Time
	started bool
}

func (b *tokenBucket) take(now time.Time, capacity, perSecond float64) bool {
	if !b.started {
		b.tokens, b.updated, b.started = capacity, now, true
	}
	if elapsed := now.Sub(b.updated).Seconds(); elapsed > 0 {
		b.tokens = math.Min(capacity, b.tokens+elapsed*perSecond)
		b.updated = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// Allow reports whether user may provision organization now.
func (l *ProvisionLimiter) Allow(user, organization string, now time.Time) bool {
	if l == nil {
		return true
	}
	perMinute, burst, perUser := l.PerMinute, l.Burst, l.PerUserPerHour
	if perMinute <= 0 {
		perMinute = DefaultProvisionsPerMinute
	}
	if burst <= 0 {
		burst = perMinute * 5 / 2
		if l.PerMinute <= 0 {
			burst = DefaultProvisionsBurst
		}
	}
	if perUser <= 0 {
		perUser = DefaultProvisionsPerUserPerHour
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.users == nil {
		l.users = make(map[string]*tokenBucket)
		l.admitted = make(map[string]time.Time)
	}
	l.sweep(now)
	key := user + "\x00" + organization
	if at, seen := l.admitted[key]; seen && now.Sub(at) < 10*time.Minute {
		return true
	}
	userBucket := l.users[user]
	if userBucket == nil {
		userBucket = &tokenBucket{}
		l.users[user] = userBucket
	}
	// Check both before taking from either, so a refusal costs nothing.
	globalProbe, userProbe := l.global, *userBucket
	if !globalProbe.take(now, float64(burst), float64(perMinute)/60) || !userProbe.take(now, float64(perUser), float64(perUser)/3600) {
		return false
	}
	l.global, *userBucket = globalProbe, userProbe
	l.admitted[key] = now
	return true
}

func (l *ProvisionLimiter) sweep(now time.Time) {
	if now.Sub(l.sweptAt) < time.Minute {
		return
	}
	l.sweptAt = now
	for key, at := range l.admitted {
		if now.Sub(at) >= 10*time.Minute {
			delete(l.admitted, key)
		}
	}
	for user, bucket := range l.users {
		if now.Sub(bucket.updated) >= time.Hour {
			delete(l.users, user)
		}
	}
}
