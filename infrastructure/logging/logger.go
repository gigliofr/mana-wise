package logging

import (
	"github.com/gigliofr/gokit/logx"
	"io"
	"log/slog"
	"os"
	"strings"
)

// InitLogger initializes a structured logger based on environment.
// logLevel: DEBUG, INFO, WARN, ERROR (default: INFO)
// environment: development, production (affects output format)
//
// Usa gokit/logx: JSON in produzione, testo in sviluppo, campi app/env e
// mascheramento automatico di email, IP, token e credenziali negli URI.
func InitLogger(logLevel, environment string) *slog.Logger {
	return InitLoggerWithWriter(logLevel, environment, os.Stdout)
}

// InitLoggerWithWriter creates a logger that writes to the given writer.
func InitLoggerWithWriter(logLevel, environment string, w io.Writer) *slog.Logger {
	return logx.New(logx.Options{
		App:    "mana-wise",
		Env:    strings.ToLower(strings.TrimSpace(environment)),
		Level:  parseLogLevel(logLevel),
		JSON:   strings.ToLower(environment) == "production",
		Output: w,
	})
}

func parseLogLevel(level string) slog.Level {
	switch strings.ToUpper(strings.TrimSpace(level)) {
	case "DEBUG":
		return slog.LevelDebug
	case "INFO":
		return slog.LevelInfo
	case "WARN":
		return slog.LevelWarn
	case "ERROR":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
