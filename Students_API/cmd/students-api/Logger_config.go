package main

import (
	"io"
	"log/slog"
	"os"
	"strings"
)

const defaultServiceName = "taskapi"

// loggerConfig holds every knob for building the logger.
type loggerConfig struct {
	Writer     io.Writer
	Level      slog.Leveler
	AddSource  bool
	Service    string
	Version    string
	SetDefault bool
}

// defaultLoggerConfig returns the settings used by newLogger.
func defaultLoggerConfig(w io.Writer, level slog.Leveler) loggerConfig {
	return loggerConfig{
		Writer:     w,
		Level:      level,
		AddSource:  false,
		Service:    defaultServiceName,
		Version:    versionString(),
		SetDefault: true,
	}
}

// levelFromEnv reads a slog level (e.g. "debug", "INFO", "warn+1") from the
// environment variable key, returning fallback if it is unset or invalid.
func levelFromEnv(key string, fallback slog.Level) slog.Level {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}

	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(raw)); err != nil {
		return fallback
	}
	return lvl
}
