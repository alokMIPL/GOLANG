package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	defaultServiceName = "app"
	redactedValue      = "[REDACTED]"

	envLogLevel  = "LOG_LEVEL"
	envLogFormat = "LOG_FORMAT"
	envService   = "SERVICE_NAME"
	envVersion   = "SERVICE_VERSION"
	envEnv       = "APP_ENV"
)

// Log output formats.
const (
	formatJSON = "json"
	formatText = "text"
)

// loggerConfig describes how a logger should be built. Zero values are
// replaced with sensible defaults by newLoggerFromConfig.
type loggerConfig struct {
	Writer      io.Writer    // destination; defaults to os.Stderr
	Level       slog.Leveler // minimum level; defaults to slog.LevelInfo
	Format      string       // "json" (default) or "text"
	Service     string       // service name; defaults to defaultServiceName
	Version     string       // service version
	Environment string       // e.g. "prod", "staging"
	AddSource   bool         // include file:line of the log call
	SetDefault  bool         // install as slog's process-wide default
	RedactKeys  []string     // attribute keys whose values are masked
	UTC         bool         // force timestamps to UTC
	Extra       []slog.Attr  // additional static attributes on every record
	TimeFormat  string       // defaults to time.RFC3339Nano
	_           struct{}     // prevent unkeyed struct literals
}

// defaultLoggerConfig returns a config with the given writer and level and
// production-friendly defaults for everything else.
func defaultLoggerConfig(w io.Writer, level slog.Leveler) loggerConfig {
	return loggerConfig{
		Writer:     w,
		Level:      level,
		Format:     formatJSON,
		Service:    defaultServiceName,
		SetDefault: true,
		UTC:        true,
		RedactKeys: []string{"password", "token", "secret", "authorization", "api_key"},
	}
}

// validate checks the config for values that cannot be defaulted.
func (cfg loggerConfig) validate() error {
	switch strings.ToLower(cfg.Format) {
	case "", formatJSON, formatText:
	default:
		return fmt.Errorf("logger: unknown format %q (want %q or %q)",
			cfg.Format, formatJSON, formatText)
	}
	return nil
}

// withDefaults fills in any unset fields.
func (cfg loggerConfig) withDefaults() loggerConfig {
	if cfg.Writer == nil {
		cfg.Writer = os.Stderr
	}
	if cfg.Level == nil {
		cfg.Level = slog.LevelInfo
	}
	if cfg.Service == "" {
		cfg.Service = defaultServiceName
	}
	if cfg.Format == "" {
		cfg.Format = formatJSON
	}
	if cfg.TimeFormat == "" {
		cfg.TimeFormat = time.RFC3339Nano
	}
	cfg.Format = strings.ToLower(cfg.Format)
	return cfg
}

func makeReplaceAttr(cfg loggerConfig) func([]string, slog.Attr) slog.Attr {
	redact := make(map[string]struct{}, len(cfg.RedactKeys))
	for _, k := range cfg.RedactKeys {
		redact[strings.ToLower(k)] = struct{}{}
	}

	return func(groups []string, a slog.Attr) slog.Attr {
		if _, ok := redact[strings.ToLower(a.Key)]; ok {
			return slog.String(a.Key, redactedValue)
		}

		// Built-in keys only live at the top level.
		if len(groups) > 0 {
			return a
		}

		switch a.Key {
		case slog.TimeKey:
			t := a.Value.Time()
			if cfg.UTC {
				t = t.UTC()
			}
			return slog.String("timestamp", t.Format(cfg.TimeFormat))
		case slog.LevelKey:
			if lvl, ok := a.Value.Any().(slog.Level); ok {
				return slog.String(slog.LevelKey, strings.ToLower(lvl.String()))
			}
		case slog.SourceKey:
			if src, ok := a.Value.Any().(*slog.Source); ok {
				src.File = filepath.Base(src.File)
			}
		}
		return a
	}
}

func parseLevel(s string) (slog.Level, error) {
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(strings.TrimSpace(s))); err != nil {
		return slog.LevelInfo, fmt.Errorf("logger: invalid level %q: %w", s, err)
	}
	return lvl, nil
}

func newLoggerFromConfig(cfg loggerConfig) (*slog.Logger, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	cfg = cfg.withDefaults()

	opts := &slog.HandlerOptions{
		Level:       cfg.Level,
		AddSource:   cfg.AddSource,
		ReplaceAttr: makeReplaceAttr(cfg),
	}

	var handler slog.Handler
	switch cfg.Format {
	case formatText:
		handler = slog.NewTextHandler(cfg.Writer, opts)
	default:
		handler = slog.NewJSONHandler(cfg.Writer, opts)
	}
	handler = &contextHandler{Handler: handler}

	attrs := []any{
		"service", cfg.Service,
		"version", cfg.Version,
	}
	if cfg.Environment != "" {
		attrs = append(attrs, "env", cfg.Environment)
	}
	for _, a := range cfg.Extra {
		attrs = append(attrs, a)
	}

	logger := slog.New(handler).With(attrs...)

	if cfg.SetDefault {
		slog.SetDefault(logger)
	}
	return logger, nil
}

func newLogger(w io.Writer, level slog.Leveler) *slog.Logger {
	logger, err := newLoggerFromConfig(defaultLoggerConfig(w, level))
	if err != nil {
		return slog.New(slog.NewJSONHandler(os.Stderr, nil))
	}
	return logger
}

func newLoggerFromEnv(w io.Writer) (*slog.Logger, error) {
	cfg := defaultLoggerConfig(w, slog.LevelInfo)

	if v := os.Getenv(envLogLevel); v != "" {
		lvl, err := parseLevel(v)
		if err != nil {
			return nil, err
		}
		cfg.Level = lvl
	}
	if v := os.Getenv(envLogFormat); v != "" {
		cfg.Format = v
	}
	if v := os.Getenv(envService); v != "" {
		cfg.Service = v
	}
	cfg.Version = os.Getenv(envVersion)
	cfg.Environment = os.Getenv(envEnv)

	cfg.AddSource = cfg.Environment != "" && cfg.Environment != "prod"

	return newLoggerFromConfig(cfg)
}

type ctxKey int

const requestIDKey ctxKey = iota

func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey, id)
}

func RequestIDFrom(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(requestIDKey).(string)
	return id, ok && id != ""
}

type contextHandler struct {
	slog.Handler
}

func (h *contextHandler) Handle(ctx context.Context, r slog.Record) error {
	if id, ok := RequestIDFrom(ctx); ok {
		r.AddAttrs(slog.String("request_id", id))
	}
	return h.Handler.Handle(ctx, r)
}

func (h *contextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &contextHandler{Handler: h.Handler.WithAttrs(attrs)}
}

func (h *contextHandler) WithGroup(name string) slog.Handler {
	return &contextHandler{Handler: h.Handler.WithGroup(name)}
}
