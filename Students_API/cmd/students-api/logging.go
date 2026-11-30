package main

import (
	"io"
	"log/slog"
	"os"
)

// newLoggerFromConfig builds a JSON logger from cfg, filling in defaults
// for any unset fields.
func newLoggerFromConfig(cfg loggerConfig) *slog.Logger {
	if cfg.Writer == nil {
		cfg.Writer = os.Stderr
	}
	if cfg.Level == nil {
		cfg.Level = slog.LevelInfo
	}
	if cfg.Service == "" {
		cfg.Service = defaultServiceName
	}

	handler := slog.NewJSONHandler(cfg.Writer, &slog.HandlerOptions{
		Level:       cfg.Level,
		AddSource:   cfg.AddSource,
		ReplaceAttr: replaceAttr,
	})

	logger := slog.New(handler).With(
		"service", cfg.Service,
		"version", cfg.Version,
	)

	if cfg.SetDefault {
		slog.SetDefault(logger)
	}
	return logger
}

// newLogger returns a JSON logger tagged with the service name and version,
// and installs it as the process default.
func newLogger(w io.Writer, level slog.Leveler) *slog.Logger {
	return newLoggerFromConfig(defaultLoggerConfig(w, level))
}
