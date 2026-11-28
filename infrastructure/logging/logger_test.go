package logging

import (
	"bytes"
	"strings"
	"log/slog"
	"testing"
)

func TestInitLogger_Development(t *testing.T) {
	logger := InitLogger("DEBUG", "development")
	if logger == nil {
		t.Fatal("expected logger, got nil")
	}
}

func TestInitLogger_Production(t *testing.T) {
	logger := InitLogger("INFO", "production")
	if logger == nil {
		t.Fatal("expected logger, got nil")
	}
}

func TestInitLoggerWithWriter_JSONOutput(t *testing.T) {
	buf := &bytes.Buffer{}
	logger := InitLoggerWithWriter("INFO", "production", buf)

	logger.Info("test message", slog.String("key", "value"))

	output := buf.String()
	if output == "" {
		t.Fatal("expected log output, got empty")
	}
	if !bytes.Contains(buf.Bytes(), []byte("test message")) {
		t.Fatalf("expected 'test message' in output, got: %s", output)
	}
}

func TestParseLogLevel(t *testing.T) {
	cases := []struct {
		level    string
		expected slog.Level
	}{
		{"DEBUG", slog.LevelDebug},
		{"INFO", slog.LevelInfo},
		{"WARN", slog.LevelWarn},
		{"ERROR", slog.LevelError},
		{"unknown", slog.LevelInfo}, // default
	}

	for _, c := range cases {
		got := parseLogLevel(c.level)
		if got != c.expected {
			t.Fatalf("expected %v for %s, got %v", c.expected, c.level, got)
		}
	}
}

func TestInitLoggerWithWriter_MasksPersonalData(t *testing.T) {
	var buf bytes.Buffer
	logger := InitLoggerWithWriter("INFO", "production", &buf)
	logger.Info("reset richiesto da mario.rossi@example.com", "ip", "93.44.12.201", "token", "abc")
	out := buf.String()
	for _, leak := range []string{"mario.rossi@example.com", "93.44.12.201", `"token":"abc"`} {
		if strings.Contains(out, leak) {
			t.Fatalf("dato non mascherato %q nel log: %s", leak, out)
		}
	}
	if !strings.Contains(out, `"app":"mana-wise"`) {
		t.Fatalf("campo app mancante: %s", out)
	}
}
