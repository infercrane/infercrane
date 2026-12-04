package modelapirouting

import (
	"math"
	"sync"
	"time"
)

// Default per-workspace limits for hosted Model API requests. They sit well
// above one person or one script's normal use and well below what would
// crowd out other workspaces on one control-plane machine.
const (
	DefaultWorkspaceRequestsPerMinute = 300
	DefaultWorkspaceConcurrentLimit   = 32
)

const (
	LimitReasonRate        = "rate"
	LimitReasonConcurrency = "concurrency"
)

// WorkspaceLimiter bounds hosted requests per workspace in memory: a token
// bucket for request rate (burst of one minute's worth divided by five) and a
// cap on requests in flight. It reads no database, so it is safe on the
// inference request path.
type WorkspaceLimiter struct {
	RequestsPerMinute int
	MaxConcurrent     int

	mu      sync.Mutex
	buckets map[string]*workspaceBucket
	sweptAt time.Time
}

type workspaceBucket struct {
	tokens   float64
	updated  time.Time
	inFlight int
}

// Acquire admits one request for tenant at now. When it admits, release must
// be called once the request ends. When it refuses, reason names the limit
// and retryAfter says when a request could pass.
func (l *WorkspaceLimiter) Acquire(tenant string, now time.Time) (release func(), retryAfter time.Duration, reason string, ok bool) {
	if l == nil {
		return func() {}, 0, "", true
	}
	rate, concurrent := l.RequestsPerMinute, l.MaxConcurrent
	if rate <= 0 {
		rate = DefaultWorkspaceRequestsPerMinute
	}
	if concurrent <= 0 {
		concurrent = DefaultWorkspaceConcurrentLimit
	}
	burst := math.Max(1, float64(rate)/5)
	perSecond := float64(rate) / 60
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		l.buckets = make(map[string]*workspaceBucket)
	}
	l.sweep(now, burst, perSecond)
	bucket := l.buckets[tenant]
	if bucket == nil {
		bucket = &workspaceBucket{tokens: burst, updated: now}
		l.buckets[tenant] = bucket
	}
	if elapsed := now.Sub(bucket.updated).Seconds(); elapsed > 0 {
		bucket.tokens = math.Min(burst, bucket.tokens+elapsed*perSecond)
		bucket.updated = now
	}
	if bucket.inFlight >= concurrent {
		return nil, time.Second, LimitReasonConcurrency, false
	}
	if bucket.tokens < 1 {
		wait := time.Duration((1 - bucket.tokens) / perSecond * float64(time.Second))
		if wait < time.Second {
			wait = time.Second
		}
		return nil, wait, LimitReasonRate, false
	}
	bucket.tokens--
	bucket.inFlight++
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			bucket.inFlight--
			l.mu.Unlock()
		})
	}, 0, "", true
}

// sweep drops idle, full buckets once a minute so memory follows active
// workspaces, not every workspace ever seen.
func (l *WorkspaceLimiter) sweep(now time.Time, burst, perSecond float64) {
	if now.Sub(l.sweptAt) < time.Minute {
		return
	}
	l.sweptAt = now
	for tenant, bucket := range l.buckets {
		full := bucket.tokens+now.Sub(bucket.updated).Seconds()*perSecond >= burst
		if bucket.inFlight == 0 && full {
			delete(l.buckets, tenant)
		}
	}
}
