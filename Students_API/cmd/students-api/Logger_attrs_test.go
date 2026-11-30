package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// logOnce runs fn against a logger that uses newAttrReplacer(opts) and
// returns the single JSON line it produced.
func logOnce(t *testing.T, opts attrOptions, fn func(l *slog.Logger)) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	h := slog.NewJSONHandler(&buf, &slog.HandlerOptions{
		Level:       levelTrace,
		ReplaceAttr: newAttrReplacer(opts),
	})
	fn(slog.New(h))

	var m map[string]any
	if err := json.Unmarshal(buf.Bytes(), &m); err != nil {
		t.Fatalf("invalid JSON %q: %v", buf.String(), err)
	}
	return m
}

func TestBuiltInKeysRenamed(t *testing.T) {
	m := logOnce(t, defaultAttrOptions(), func(l *slog.Logger) { l.Info("hello") })

	if _, ok := m["time"]; ok {
		t.Error("time key should have been renamed")
	}
	ts, ok := m["timestamp"].(string)
	if !ok {
		t.Fatalf("missing timestamp: %v", m)
	}
	if !strings.HasSuffix(ts, "Z") {
		t.Errorf("timestamp %q should be UTC", ts)
	}
	if m["message"] != "hello" || m["level"] != "info" {
		t.Errorf("unexpected output: %v", m)
	}
}

func TestCustomLevels(t *testing.T) {
	cases := map[slog.Level]string{
		levelTrace:     "trace",
		slog.LevelWarn: "warn",
		levelFatal:     "fatal",
	}
	for lvl, want := range cases {
		m := logOnce(t, defaultAttrOptions(), func(l *slog.Logger) {
			l.Log(context.Background(), lvl, "x")
		})
		if m["level"] != want {
			t.Errorf("level %d: got %v, want %q", lvl, m["level"], want)
		}
	}
}

func TestRedaction(t *testing.T) {
	m := logOnce(t, defaultAttrOptions(), func(l *slog.Logger) {
		l.Info("login",
			"Password", "hunter2",
			slog.Group("req", slog.String("token", "abc"), slog.String("path", "/x")),
		)
	})
	if m["Password"] != "[REDACTED]" {
		t.Errorf("top-level redaction failed: %v", m["Password"])
	}
	req := m["req"].(map[string]any)
	if req["token"] != "[REDACTED]" {
		t.Errorf("nested redaction failed: %v", req["token"])
	}
	if req["path"] != "/x" {
		t.Errorf("non-sensitive value changed: %v", req["path"])
	}
}

func TestDurationAsMillis(t *testing.T) {
	m := logOnce(t, defaultAttrOptions(), func(l *slog.Logger) {
		l.Info("done", "elapsed", 1500*time.Millisecond)
	})
	if got, ok := m["elapsed_ms"].(float64); !ok || got != 1500 {
		t.Errorf("elapsed_ms = %v, want 1500", m["elapsed_ms"])
	}
	if _, ok := m["elapsed"]; ok {
		t.Error("original duration key should be gone")
	}
}

func TestErrorValue(t *testing.T) {
	m := logOnce(t, defaultAttrOptions(), func(l *slog.Logger) {
		l.Error("failed", "err", errors.New("boom"))
	})
	if m["err"] != "boom" {
		t.Errorf("err = %v, want boom", m["err"])
	}
}

func TestTruncation(t *testing.T) {
	opts := defaultAttrOptions()
	opts.MaxStringRunes = 5

	m := logOnce(t, opts, func(l *slog.Logger) { l.Info("x", "s", "héllo wörld") })
	if m["s"] != "héllo…" {
		t.Errorf("s = %q, want %q", m["s"], "héllo…")
	}

	m = logOnce(t, opts, func(l *slog.Logger) { l.Info("x", "s", "short") })
	if m["s"] != "short" {
		t.Errorf("short strings must be untouched, got %q", m["s"])
	}
}

func TestShortSource(t *testing.T) {
	var buf bytes.Buffer
	h := slog.NewJSONHandler(&buf, &slog.HandlerOptions{
		AddSource:   true,
		ReplaceAttr: newAttrReplacer(defaultAttrOptions()),
	})
	slog.New(h).Info("where")

	var m map[string]any
	if err := json.Unmarshal(buf.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	src, _ := m["source"].(string)
	if !strings.HasPrefix(src, "logger_attrs_test.go:") {
		t.Errorf("source = %q, want logger_attrs_test.go:<line>", src)
	}
}
