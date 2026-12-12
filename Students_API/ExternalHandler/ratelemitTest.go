package response

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// fakeClock is a manually advanced clock for deterministic tests.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTestLimiter(t *testing.T, limit int, window time.Duration) (*RateLimiter, *fakeClock) {
	t.Helper()
	rl := NewRateLimiter(limit, window)
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	rl.now = clk.Now
	t.Cleanup(rl.Close)
	return rl, clk
}

func TestNewRateLimiterDefaults(t *testing.T) {
	rl := NewRateLimiter(0, 0)
	defer rl.Close()
	if rl.Limit() != 1 || rl.Window() != time.Minute {
		t.Fatalf("got limit=%d window=%v, want 1 and 1m", rl.Limit(), rl.Window())
	}
}

func TestAllowsUpToLimit(t *testing.T) {
	rl, _ := newTestLimiter(t, 3, 10*time.Second)
	for i := 0; i < 3; i++ {
		if !rl.Allow("a") {
			t.Fatalf("request %d should be allowed", i+1)
		}
	}
	if rl.Allow("a") {
		t.Fatal("4th request should be denied")
	}
	if !rl.Allow("b") {
		t.Fatal("other keys must have independent budgets")
	}
}

func TestSlidingWindow(t *testing.T) {
	rl, clk := newTestLimiter(t, 2, 10*time.Second)

	rl.Allow("k") // t=0
	clk.Advance(4 * time.Second)
	rl.Allow("k") // t=4
	clk.Advance(1 * time.Second)

	d := rl.Check("k") // t=5: full
	if d.Allowed {
		t.Fatal("should be denied while both requests are in the window")
	}
	if d.RetryAfter != 5*time.Second {
		t.Fatalf("RetryAfter = %v, want 5s", d.RetryAfter)
	}

	clk.Advance(5 * time.Second) // t=10: first request expires
	d = rl.Check("k")
	if !d.Allowed {
		t.Fatal("oldest request expired, should be allowed")
	}
	if d.Remaining != 0 {
		t.Fatalf("Remaining = %d, want 0", d.Remaining)
	}
	if d.ResetAfter != 4*time.Second {
		t.Fatalf("ResetAfter = %v, want 4s (t=4 entry expires at t=14)", d.ResetAfter)
	}
}

func TestDeniedRequestsAreNotRecorded(t *testing.T) {
	rl, clk := newTestLimiter(t, 1, 10*time.Second)
	rl.Allow("k")
	for i := 0; i < 5; i++ {
		clk.Advance(time.Second)
		rl.Allow("k")
	}
	clk.Advance(5 * time.Second) // t=10
	if !rl.Allow("k") {
		t.Fatal("denied requests must not extend the window")
	}
}

func TestPeekDoesNotRecord(t *testing.T) {
	rl, _ := newTestLimiter(t, 2, time.Minute)
	for i := 0; i < 5; i++ {
		if d := rl.Peek("k"); !d.Allowed || d.Remaining != 2 {
			t.Fatalf("Peek changed state: %+v", d)
		}
	}
	rl.Allow("k")
	rl.Allow("k")
	if d := rl.Peek("k"); d.Allowed || d.RetryAfter <= 0 {
		t.Fatalf("Peek on full bucket = %+v", d)
	}
	if s := rl.Stats(); s.Allowed != 2 || s.Denied != 0 {
		t.Fatalf("Peek must not touch counters: %+v", s)
	}
}

func TestResetAndResetAll(t *testing.T) {
	rl, _ := newTestLimiter(t, 1, time.Minute)
	rl.Allow("a")
	rl.Allow("b")
	rl.Reset("a")
	if !rl.Allow("a") {
		t.Fatal("Reset should clear history")
	}
	rl.ResetAll()
	if rl.Len() != 0 {
		t.Fatalf("Len after ResetAll = %d", rl.Len())
	}
}

func TestKeysSorted(t *testing.T) {
	rl, _ := newTestLimiter(t, 1, time.Minute)
	for _, k := range []string{"c", "a", "b"} {
		rl.Allow(k)
	}
	got := rl.Keys()
	if len(got) != 3 || got[0] != "a" || got[1] != "b" || got[2] != "c" {
		t.Fatalf("Keys = %v", got)
	}
}

func TestMaxKeys(t *testing.T) {
	rl, clk := newTestLimiter(t, 5, 10*time.Second)
	rl.WithMaxKeys(2)

	rl.Allow("a")
	rl.Allow("b")
	if rl.Allow("c") {
		t.Fatal("third key should be denied at capacity")
	}
	if d := rl.Peek("c"); d.Allowed {
		t.Fatal("Peek should agree with Check at capacity")
	}
	if s := rl.Stats(); s.CapacityDenied != 1 {
		t.Fatalf("CapacityDenied = %d, want 1", s.CapacityDenied)
	}

	clk.Advance(11 * time.Second)
	if !rl.Allow("c") {
		t.Fatal("idle keys should be swept to make room")
	}
}

func TestCleanupRemovesIdleKeys(t *testing.T) {
	rl, clk := newTestLimiter(t, 1, 10*time.Second)
	rl.Allow("old")
	clk.Advance(6 * time.Second)
	rl.Allow("new")
	clk.Advance(5 * time.Second) // "old" idle for 11s, "new" for 5s

	rl.cleanup()
	if keys := rl.Keys(); len(keys) != 1 || keys[0] != "new" {
		t.Fatalf("after cleanup Keys = %v, want [new]", keys)
	}
}

func TestStats(t *testing.T) {
	rl, _ := newTestLimiter(t, 1, time.Minute)
	rl.Allow("k")
	rl.Allow("k")
	rl.Allow("k")
	s := rl.Stats()
	if s.Allowed != 1 || s.Denied != 2 || s.Keys != 1 {
		t.Fatalf("Stats = %+v", s)
	}
}

func TestWaitSucceedsImmediately(t *testing.T) {
	rl, _ := newTestLimiter(t, 1, time.Minute)
	if err := rl.Wait(context.Background(), "k"); err != nil {
		t.Fatal(err)
	}
}

func TestWaitDeadline(t *testing.T) {
	rl := NewRateLimiter(1, time.Hour)
	defer rl.Close()
	rl.Allow("k")

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := rl.Wait(ctx, "k"); !errors.Is(err, ErrWouldExceedDeadline) {
		t.Fatalf("err = %v, want ErrWouldExceedDeadline", err)
	}
}

func TestWaitCancelAndClose(t *testing.T) {
	rl := NewRateLimiter(1, time.Hour)
	rl.Allow("k")

	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	if err := rl.Wait(ctx, "k"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}

	go func() { time.Sleep(20 * time.Millisecond); rl.Close() }()
	if err := rl.Wait(context.Background(), "k"); !errors.Is(err, ErrClosed) {
		t.Fatalf("err = %v, want ErrClosed", err)
	}
}

func TestWaitActuallyWaits(t *testing.T) {
	rl := NewRateLimiter(1, 50*time.Millisecond)
	defer rl.Close()
	rl.Allow("k")
	start := time.Now()
	if err := rl.Wait(context.Background(), "k"); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 40*time.Millisecond {
		t.Fatal("Wait returned before the slot freed up")
	}
}

func TestConcurrentAccess(t *testing.T) {
	rl := NewRateLimiter(100, time.Minute)
	defer rl.Close()

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				rl.Allow("shared")
				rl.Peek("shared")
				rl.Stats()
			}
		}()
	}
	wg.Wait()

	s := rl.Stats()
	if s.Allowed != 100 || s.Denied != 400 {
		t.Fatalf("Stats = %+v, want 100 allowed / 400 denied", s)
	}
}

func okHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
}

func doRequest(h http.Handler, remote string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = remote
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestMiddlewareHeadersAnd429(t *testing.T) {
	rl, _ := newTestLimiter(t, 1, 30*time.Second)
	h := rl.Middleware(okHandler())

	rec := doRequest(h, "1.2.3.4:5000")
	if rec.Code != http.StatusOK {
		t.Fatalf("first request status = %d", rec.Code)
	}
	if rec.Header().Get(headerLimit) != "1" || rec.Header().Get(headerRemaining) != "0" {
		t.Fatalf("unexpected headers: %v", rec.Header())
	}

	rec = doRequest(h, "1.2.3.4:5001") // same IP, different port
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second request status = %d, want 429", rec.Code)
	}
	if got := rec.Header().Get(headerRetryAfter); got != "30" {
		t.Fatalf("Retry-After = %q, want 30", got)
	}
}

func TestMiddlewareSkipAndHeadersOff(t *testing.T) {
	rl, _ := newTestLimiter(t, 1, time.Minute)
	rl.WithHeaders(false).WithSkip(func(r *http.Request) bool {
		return r.URL.Path == "/healthz"
	})
	h := rl.Middleware(okHandler())

	for i := 0; i < 3; i++ {
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatal("skipped path must never be limited")
		}
	}

	rec := doRequest(h, "9.9.9.9:1")
	if rec.Header().Get(headerLimit) != "" {
		t.Fatal("headers should be disabled")
	}
}

func TestMiddlewareHooksAndContext(t *testing.T) {
	rl, _ := newTestLimiter(t, 1, time.Minute)

	var hookKey string
	rl.WithOnLimited(func(r *http.Request, key string, d Decision) { hookKey = key })
	rl.WithDeniedHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d, ok := DecisionFromContext(r.Context())
		if !ok || d.Allowed {
			t.Error("denied handler should see the denying Decision")
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))

	var seen Decision
	h := rl.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen, _ = DecisionFromContext(r.Context())
	}))

	doRequest(h, "5.5.5.5:1")
	if !seen.Allowed || seen.Limit != 1 {
		t.Fatalf("next handler saw %+v", seen)
	}

	rec := doRequest(h, "5.5.5.5:1")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("custom denied handler not used, status = %d", rec.Code)
	}
	if hookKey != "5.5.5.5" {
		t.Fatalf("onLimited key = %q", hookKey)
	}
}

func TestHeaderKey(t *testing.T) {
	fn := HeaderKey("X-API-Key")
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "1.1.1.1:1"
	if got := fn(req); got != "1.1.1.1" {
		t.Fatalf("fallback = %q", got)
	}
	req.Header.Set("X-API-Key", "  secret ")
	if got := fn(req); got != "hdr:secret" {
		t.Fatalf("header key = %q", got)
	}
}

func TestPathAndCompositeKey(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/login", nil)
	req.RemoteAddr = "1.1.1.1:1"
	req.Header.Set("X-Tenant", "acme")

	if got := PathKey(RemoteIPKey())(req); got != "1.1.1.1|path:/login" {
		t.Fatalf("PathKey = %q", got)
	}
	tenant := func(r *http.Request) string { return r.Header.Get("X-Tenant") }
	if got := CompositeKey(tenant, RemoteIPKey())(req); got != "acme|1.1.1.1" {
		t.Fatalf("CompositeKey = %q", got)
	}
}

func TestParseCIDRsSkipsInvalid(t *testing.T) {
	nets := ParseCIDRs("10.0.0.0/8", "garbage", " 192.168.0.0/16 ")
	if len(nets) != 2 {
		t.Fatalf("got %d nets, want 2", len(nets))
	}
}

func TestTrustedProxyKey(t *testing.T) {
	fn := TrustedProxyKey(ParseCIDRs("10.0.0.0/8"))

	tests := []struct {
		name   string
		remote string
		xff    []string
		want   string
	}{
		{"untrusted peer ignores XFF", "8.8.8.8:1", []string{"1.2.3.4"}, "8.8.8.8"},
		{"trusted peer uses XFF", "10.0.0.1:1", []string{"1.2.3.4"}, "1.2.3.4"},
		{"spoofed left entry ignored", "10.0.0.1:1", []string{"6.6.6.6, 1.2.3.4"}, "1.2.3.4"},
		{"skips trusted hops", "10.0.0.1:1", []string{"1.2.3.4, 10.0.0.2"}, "1.2.3.4"},
		{"multiple headers joined", "10.0.0.1:1", []string{"6.6.6.6", "1.2.3.4"}, "1.2.3.4"},
		{"no XFF falls back to peer", "10.0.0.1:1", nil, "10.0.0.1"},
		{"garbage skipped", "10.0.0.1:1", []string{"1.2.3.4, nonsense"}, "1.2.3.4"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = tc.remote
			for _, v := range tc.xff {
				req.Header.Add("X-Forwarded-For", v)
			}
			if got := fn(req); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCeilSeconds(t *testing.T) {
	cases := map[time.Duration]int{
		0:                       1,
		-time.Second:            1,
		time.Millisecond:        1,
		time.Second:             1,
		1500 * time.Millisecond: 2,
		30 * time.Second:        30,
	}
	for in, want := range cases {
		if got := ceilSeconds(in); got != want {
			t.Errorf("ceilSeconds(%v) = %d, want %d", in, got, want)
		}
	}
}

func BenchmarkCheck(b *testing.B) {
	rl := NewRateLimiter(1000, time.Minute)
	defer rl.Close()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		rl.Check("bench")
	}
}
