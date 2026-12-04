package response

import (
	"log/slog"
	"net/http"
	"strings"
	"time"
)

type Option func(*Handler)

func WithFetcher(f FactFetcher) Option {
	return func(h *Handler) {
		if f != nil {
			h.fetch = f
			h.customFetch = true
		}
	}
}

func WithURL(url string) Option {
	return func(h *Handler) {
		if url = strings.TrimSpace(url); url != "" {
			h.url = url
		}
	}
}

func WithHTTPClient(c *http.Client) Option {
	return func(h *Handler) {
		if c != nil {
			h.httpClient = c
		}
	}
}

func WithTTL(d time.Duration) Option {
	return func(h *Handler) {
		if d >= 0 {
			h.ttl = d
		}
	}
}

func WithMaxStale(d time.Duration) Option {
	return func(h *Handler) {
		if d >= 0 {
			h.maxStale = d
		}
	}
}

func WithTimeout(d time.Duration) Option {
	return func(h *Handler) {
		if d > 0 {
			h.timeout = d
		}
	}
}

func WithBackoff(d time.Duration) Option {
	return func(h *Handler) {
		if d >= 0 {
			h.backoff = d
		}
	}
}

func WithRetries(n int, delay time.Duration) Option {
	return func(h *Handler) {
		if n >= 0 && delay >= 0 {
			h.retries, h.retryDelay = n, delay
		}
	}
}

func WithBackgroundRefresh(enabled bool) Option {
	return func(h *Handler) { h.bgRefresh = enabled }
}

func WithClock(now func() time.Time) Option {
	return func(h *Handler) {
		if now != nil {
			h.now = now
		}
	}
}

func WithLogger(l *slog.Logger) Option {
	return func(h *Handler) {
		if l != nil {
			h.log = l
		}
	}
}
