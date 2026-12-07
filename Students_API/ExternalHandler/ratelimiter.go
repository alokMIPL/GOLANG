package response

import (
	"math"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const maxCleanupInterval = time.Minute

const (
	headerLimit      = "X-RateLimit-Limit"
	headerRemaining  = "X-RateLimit-Remaining"
	headerReset      = "X-RateLimit-Reset" // seconds until a slot frees up
	headerRetryAfter = "Retry-After"
)

type bucket struct {
	times []time.Time
	head  int
}

func (b *bucket) at(i int) time.Time {
	return b.times[(b.head+i)%len(b.times)]
}

func (b *bucket) newest() time.Time {
	return b.at(len(b.times) - 1)
}

func (b *bucket) windowState(now, cutoff time.Time, window time.Duration) (count int, resetAfter time.Duration) {
	n := len(b.times)
	if n == 0 {
		return 0, 0
	}
	idx := sort.Search(n, func(i int) bool { return b.at(i).After(cutoff) })
	count = n - idx
	if count == 0 {
		return 0, 0
	}
	resetAfter = b.at(idx).Add(window).Sub(now)
	if resetAfter < 0 {
		resetAfter = 0
	}
	return count, resetAfter
}

type Decision struct {
	Allowed    bool          // whether the request may proceed
	Limit      int           // max requests per window
	Remaining  int           // requests left in the current window
	RetryAfter time.Duration // when denied: how long to wait
	ResetAfter time.Duration // time until the next slot frees up
}

type Stats struct {
	Allowed uint64
	Denied  uint64
	Keys    int
}

type RateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*bucket
	limit   int
	window  time.Duration
	keyFunc func(*http.Request) string
	now     func() time.Time // replaceable in tests

	maxKeys     int                                           // 0 = unlimited
	skip        func(*http.Request) bool                      // true = bypass limiter
	onLimited   func(r *http.Request, key string, d Decision) // optional hook
	sendHeaders bool

	allowed uint64
	denied  uint64

	done chan struct{}
	once sync.Once
}

func NewRateLimiter(limit int, window time.Duration) *RateLimiter {
	if limit <= 0 {
		limit = 1
	}
	if window <= 0 {
		window = time.Minute
	}

	rl := &RateLimiter{
		buckets:     make(map[string]*bucket),
		limit:       limit,
		window:      window,
		keyFunc:     remoteIP,
		now:         time.Now,
		sendHeaders: true,
		done:        make(chan struct{}),
	}
	go rl.cleanupLoop()
	return rl
}

func (rl *RateLimiter) WithKeyFunc(fn func(*http.Request) string) *RateLimiter {
	if fn != nil {
		rl.keyFunc = fn
	}
	return rl
}

func (rl *RateLimiter) WithMaxKeys(n int) *RateLimiter {
	if n >= 0 {
		rl.maxKeys = n
	}
	return rl
}

func (rl *RateLimiter) WithSkip(fn func(*http.Request) bool) *RateLimiter {
	rl.skip = fn
	return rl
}

func (rl *RateLimiter) WithOnLimited(fn func(r *http.Request, key string, d Decision)) *RateLimiter {
	rl.onLimited = fn
	return rl
}

func (rl *RateLimiter) WithHeaders(enabled bool) *RateLimiter {
	rl.sendHeaders = enabled
	return rl
}

func (rl *RateLimiter) Close() { rl.once.Do(func() { close(rl.done) }) }

func (rl *RateLimiter) Allow(key string) bool {
	return rl.Check(key).Allowed
}

func (rl *RateLimiter) Check(key string) Decision {
	d := rl.check(key)
	if d.Allowed {
		atomic.AddUint64(&rl.allowed, 1)
	} else {
		atomic.AddUint64(&rl.denied, 1)
	}
	return d
}

// Peek reports what Check would return for key without recording a request.
func (rl *RateLimiter) Peek(key string) Decision {
	now := rl.now()
	cutoff := now.Add(-rl.window)

	rl.mu.Lock()
	defer rl.mu.Unlock()

	b := rl.buckets[key]
	if b == nil {
		return Decision{Allowed: true, Limit: rl.limit, Remaining: rl.limit}
	}
	count, reset := b.windowState(now, cutoff, rl.window)
	d := Decision{
		Allowed:    count < rl.limit,
		Limit:      rl.limit,
		Remaining:  rl.limit - count,
		ResetAfter: reset,
	}
	if !d.Allowed {
		d.RetryAfter = reset
	}
	return d
}

// Reset forgets all history for key (e.g. after a successful login or an
// admin override).
func (rl *RateLimiter) Reset(key string) {
	rl.mu.Lock()
	delete(rl.buckets, key)
	rl.mu.Unlock()
}

// Len returns the number of keys currently tracked.
func (rl *RateLimiter) Len() int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return len(rl.buckets)
}

// Stats returns a snapshot of counters.
func (rl *RateLimiter) Stats() Stats {
	return Stats{
		Allowed: atomic.LoadUint64(&rl.allowed),
		Denied:  atomic.LoadUint64(&rl.denied),
		Keys:    rl.Len(),
	}
}

// check is the locked core of Check.
func (rl *RateLimiter) check(key string) Decision {
	now := rl.now()
	cutoff := now.Add(-rl.window)

	rl.mu.Lock()
	defer rl.mu.Unlock()

	b := rl.buckets[key]
	if b == nil {
		if rl.maxKeys > 0 && len(rl.buckets) >= rl.maxKeys {
			rl.sweepLocked(cutoff)
			if len(rl.buckets) >= rl.maxKeys {
				return Decision{
					Limit:      rl.limit,
					RetryAfter: rl.window,
					ResetAfter: rl.window,
				}
			}
		}
		b = &bucket{}
		rl.buckets[key] = b
	}

	if len(b.times) < rl.limit {
		// Fewer than `limit` entries ever recorded: always room.
		b.times = append(b.times, now)
	} else {
		// Ring is full: the oldest entry decides.
		oldest := b.times[b.head]
		if oldest.After(cutoff) {
			wait := oldest.Add(rl.window).Sub(now)
			return Decision{
				Limit:      rl.limit,
				Remaining:  0,
				RetryAfter: wait,
				ResetAfter: wait,
			}
		}
		// Oldest has expired, so overwrite it with this request.
		b.times[b.head] = now
		b.head = (b.head + 1) % rl.limit
	}

	count, reset := b.windowState(now, cutoff, rl.window)
	return Decision{
		Allowed:    true,
		Limit:      rl.limit,
		Remaining:  rl.limit - count,
		ResetAfter: reset,
	}
}

// ---------------------------------------------------------------------------
// Cleanup
// ---------------------------------------------------------------------------

func (rl *RateLimiter) cleanupLoop() {
	interval := rl.window
	if interval > maxCleanupInterval {
		interval = maxCleanupInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-rl.done:
			return
		case <-ticker.C:
			rl.cleanup()
		}
	}
}

// cleanup removes keys whose most recent request is outside the window.
func (rl *RateLimiter) cleanup() {
	cutoff := rl.now().Add(-rl.window)

	rl.mu.Lock()
	defer rl.mu.Unlock()
	rl.sweepLocked(cutoff)
}

// sweepLocked deletes expired keys. Caller must hold rl.mu.
func (rl *RateLimiter) sweepLocked(cutoff time.Time) {
	for key, b := range rl.buckets {
		if len(b.times) == 0 || !b.newest().After(cutoff) {
			delete(rl.buckets, key)
		}
	}
}

// ---------------------------------------------------------------------------
// HTTP middleware
// ---------------------------------------------------------------------------

// Middleware rejects requests over the limit with 429 and a Retry-After header.
func (rl *RateLimiter) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rl.skip != nil && rl.skip(r) {
			next.ServeHTTP(w, r)
			return
		}

		key := rl.keyFunc(r)
		if key == "" {
			key = remoteIP(r) // never let an empty key share one bucket by accident
		}

		d := rl.Check(key)
		if rl.sendHeaders {
			w.Header().Set(headerLimit, strconv.Itoa(d.Limit))
			w.Header().Set(headerRemaining, strconv.Itoa(d.Remaining))
			w.Header().Set(headerReset, strconv.Itoa(ceilSeconds(d.ResetAfter)))
		}

		if !d.Allowed {
			w.Header().Set(headerRetryAfter, strconv.Itoa(ceilSeconds(d.RetryAfter)))
			if rl.onLimited != nil {
				rl.onLimited(r, key, d)
			}
			_ = WriteJSON(w, http.StatusTooManyRequests, apiResponse{
				OK:    false,
				Error: "rate limit exceeded",
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ceilSeconds rounds up to whole seconds, with a floor of 1.
func ceilSeconds(d time.Duration) int {
	secs := int(math.Ceil(d.Seconds()))
	if secs < 1 {
		secs = 1
	}
	return secs
}

// ---------------------------------------------------------------------------
// Key functions
// ---------------------------------------------------------------------------

func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// HeaderKey keys on the value of a request header (e.g. "X-API-Key").
// Requests without the header fall back to the remote IP.
// Only use this for headers you authenticate or otherwise trust.
func HeaderKey(name string) func(*http.Request) string {
	return func(r *http.Request) string {
		if v := strings.TrimSpace(r.Header.Get(name)); v != "" {
			return "hdr:" + v
		}
		return remoteIP(r)
	}
}

// ParseCIDRs parses a list of CIDR strings (e.g. "10.0.0.0/8") for use with
// TrustedProxyKey. Invalid entries are skipped.
func ParseCIDRs(cidrs ...string) []*net.IPNet {
	nets := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		if _, n, err := net.ParseCIDR(strings.TrimSpace(c)); err == nil {
			nets = append(nets, n)
		}
	}
	return nets
}

// TrustedProxyKey derives the client IP from X-Forwarded-For, but only when
// the direct peer is one of the trusted proxies. It walks the header from
// right to left and returns the first address that is not itself a trusted
// proxy, which is the closest hop an attacker cannot forge.
func TrustedProxyKey(trusted []*net.IPNet) func(*http.Request) string {
	isTrusted := func(ip net.IP) bool {
		for _, n := range trusted {
			if n.Contains(ip) {
				return true
			}
		}
		return false
	}

	return func(r *http.Request) string {
		peer := remoteIP(r)
		peerIP := net.ParseIP(peer)
		if peerIP == nil || !isTrusted(peerIP) {
			return peer // direct client, or untrusted peer: ignore XFF
		}

		parts := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
		for i := len(parts) - 1; i >= 0; i-- {
			candidate := strings.TrimSpace(parts[i])
			ip := net.ParseIP(candidate)
			if ip == nil {
				continue
			}
			if !isTrusted(ip) {
				return ip.String()
			}
		}
		return peer
	}
}
