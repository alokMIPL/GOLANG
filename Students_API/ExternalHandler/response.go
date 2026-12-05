// Package response serves a cat fact over HTTP, backed by a small in-memory
// cache in front of the catfact.ninja API.
//
// The cache has two time windows:
//
//   - TTL: how long a fact is considered fresh and served without any
//     upstream call.
//   - MaxStale: how long an expired fact may still be served, either while it
//     refreshes in the background or as a fallback when upstream is failing.
//
// Concurrent refreshes are coalesced into one upstream call, failed calls can
// be retried with exponential backoff, and after a failure the handler leaves
// upstream alone for a configurable cool-down period.
package response

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

const (
	defaultTTL      = 30 * time.Second
	defaultMaxStale = 5 * time.Minute
	defaultTimeout  = 5 * time.Second
	defaultBackoff  = 2 * time.Second
	defaultRetries  = 0
	defaultURL      = "https://catfact.ninja/fact"
	factSource      = "catfact.ninja"
	loggerName      = "response"

	// maxBodyBytes caps how much of an upstream body is ever read.
	maxBodyBytes = 1 << 20
)

// CatFactResponse is the upstream payload.
type CatFactResponse struct {
	Fact   string `json:"fact"`
	Length int    `json:"length"`
}

// FactFetcher retrieves one fact from upstream. Implementations must honour
// ctx cancellation.
type FactFetcher func(ctx context.Context) (*CatFactResponse, error)

// UpstreamError reports an unexpected HTTP status from upstream.
type UpstreamError struct {
	StatusCode int
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("upstream returned HTTP %d (%s)", e.StatusCode, http.StatusText(e.StatusCode))
}

// Retryable reports whether trying again could plausibly succeed.
func (e *UpstreamError) Retryable() bool {
	return e.StatusCode == http.StatusTooManyRequests || e.StatusCode >= 500
}

// BackoffError is returned while the handler is cooling down after a failure
// and has no usable cached fact to serve instead.
type BackoffError struct {
	RetryAfter time.Duration
	Cause      error
}

func (e *BackoffError) Error() string {
	return fmt.Sprintf("upstream cooling down for %s after failure: %v", e.RetryAfter.Round(time.Millisecond), e.Cause)
}

func (e *BackoffError) Unwrap() error { return e.Cause }

// CacheState describes how a request was satisfied.
type CacheState string

const (
	StateHit   CacheState = "HIT"   // fresh cached fact
	StateStale CacheState = "STALE" // expired fact served within MaxStale
	StateMiss  CacheState = "MISS"  // fetched from upstream for this request
)

// entry is one cached fact.
type entry struct {
	fact      CatFactResponse
	fetchedAt time.Time
}

// call is one in-flight upstream refresh shared by every waiter.
type call struct {
	done chan struct{}
	res  *CatFactResponse
	err  error
}

// Handler is an http.Handler that serves cached cat facts. Build it with
// NewHandler; the zero value is not usable.
type Handler struct {
	// configuration, immutable after NewHandler
	fetch       FactFetcher
	customFetch bool
	url         string
	httpClient  *http.Client
	ttl         time.Duration
	maxStale    time.Duration
	timeout     time.Duration
	backoff     time.Duration
	retries     int
	retryDelay  time.Duration
	bgRefresh   bool
	now         func() time.Time
	log         *slog.Logger

	// mutable state, guarded by mu
	mu       sync.Mutex
	cached   *entry
	lastFail time.Time
	lastErr  error
	inflight *call
}

var _ http.Handler = (*Handler)(nil)

// NewHandler builds a Handler with sensible defaults, then applies opts in
// order. Nil options are skipped.
func NewHandler(opts ...Option) *Handler {
	h := &Handler{
		ttl:      defaultTTL,
		maxStale: defaultMaxStale,
		timeout:  defaultTimeout,
		backoff:  defaultBackoff,
		retries:  defaultRetries,
		url:      defaultURL,
		now:      time.Now,
		log:      slog.Default(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}

	if !h.customFetch {
		h.fetch = NewCatFactFetcher(h.httpClient, h.url)
	}
	// A stale window shorter than the TTL makes no sense; clamp it.
	if h.maxStale < h.ttl {
		h.maxStale = h.ttl
	}
	h.log = h.log.With("component", loggerName, "source", factSource)

	return h
}

// Get returns a fact together with how it was obtained and when it was
// originally fetched. It is the programmatic counterpart of ServeHTTP.
func (h *Handler) Get(ctx context.Context) (CatFactResponse, CacheState, time.Time, error) {
	now := h.now()

	h.mu.Lock()
	cached := h.cached
	lastFail, lastErr := h.lastFail, h.lastErr
	h.mu.Unlock()

	var (
		haveUsable bool
		age        time.Duration
	)
	if cached != nil {
		age = now.Sub(cached.fetchedAt)
		haveUsable = age <= h.maxStale
	}

	// 1. Fresh: no upstream involved.
	if haveUsable && age < h.ttl {
		return cached.fact, StateHit, cached.fetchedAt, nil
	}

	inBackoff := !lastFail.IsZero() && now.Sub(lastFail) < h.backoff

	// 2. Expired but usable, and background refresh is on: answer now,
	// refresh behind the scenes (unless we are cooling down).
	if haveUsable && h.bgRefresh {
		if !inBackoff {
			h.start()
		}
		return cached.fact, StateStale, cached.fetchedAt, nil
	}

	// 3. Cooling down after a failure: do not hammer upstream.
	if inBackoff {
		if haveUsable {
			return cached.fact, StateStale, cached.fetchedAt, nil
		}
		return CatFactResponse{}, "", time.Time{}, &BackoffError{
			RetryAfter: h.backoff - now.Sub(lastFail),
			Cause:      lastErr,
		}
	}

	// 4. Synchronous refresh, falling back to stale data on error.
	res, err := h.wait(ctx, h.start())
	if err != nil {
		if haveUsable && ctx.Err() == nil {
			h.log.Warn("serving stale fact after refresh failure", "error", err, "age", age)
			return cached.fact, StateStale, cached.fetchedAt, nil
		}
		return CatFactResponse{}, "", time.Time{}, err
	}
	return *res, StateMiss, h.now(), nil
}

// start begins an upstream refresh, or joins the one already running. The
// refresh runs on its own context so one impatient client cannot cancel it
// for everybody else.
func (h *Handler) start() *call {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.inflight != nil {
		return h.inflight
	}
	c := &call{done: make(chan struct{})}
	h.inflight = c
	go h.run(c)
	return c
}

func (h *Handler) run(c *call) {
	ctx, cancel := context.WithTimeout(context.Background(), h.timeout)
	defer cancel()

	started := h.now()
	res, err := h.fetchWithRetry(ctx)
	if err == nil && (res == nil || res.Fact == "") {
		err = errors.New("upstream returned an empty fact")
	}

	h.mu.Lock()
	if err != nil {
		h.lastFail, h.lastErr = h.now(), err
	} else {
		h.cached = &entry{fact: *res, fetchedAt: h.now()}
		h.lastFail, h.lastErr = time.Time{}, nil
	}
	h.inflight = nil
	h.mu.Unlock()

	if err != nil {
		h.log.Error("refresh failed", "error", err, "elapsed", h.now().Sub(started))
	} else {
		h.log.Debug("refresh succeeded", "elapsed", h.now().Sub(started))
	}

	c.res, c.err = res, err
	close(c.done)
}

// wait blocks until c finishes or ctx is done.
func (h *Handler) wait(ctx context.Context, c *call) (*CatFactResponse, error) {
	select {
	case <-c.done:
		return c.res, c.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// fetchWithRetry calls the fetcher, retrying transient failures with a
// doubling delay. All attempts share ctx's deadline.
func (h *Handler) fetchWithRetry(ctx context.Context) (*CatFactResponse, error) {
	delay := h.retryDelay
	for attempt := 0; ; attempt++ {
		res, err := h.fetch(ctx)
		if err == nil {
			return res, nil
		}
		if attempt >= h.retries || !retryable(err) || ctx.Err() != nil {
			return nil, err
		}

		h.log.Warn("upstream call failed, retrying",
			"attempt", attempt+1, "of", h.retries+1, "delay", delay, "error", err)

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("%w (last error: %v)", ctx.Err(), err)
		case <-timer.C:
		}
		delay *= 2
	}
}

func retryable(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	var ue *UpstreamError
	if errors.As(err, &ue) {
		return ue.Retryable()
	}
	return true
}
