package cli

import (
	"log/slog"
	"testing"
)

// resolveLogLevel is the only place where the precedence between --debug and
// --log-level lives, so it is worth pinning down: --debug must win over every
// value of --log-level, and without it the historical mapping must not change.
func TestResolveLogLevel(t *testing.T) {
	tests := []struct {
		name     string
		debug    bool
		level    string
		expected slog.Level
	}{
		{name: "debug flag with default level", debug: true, level: "info", expected: slog.LevelDebug},
		{name: "debug flag with warn", debug: true, level: "warn", expected: slog.LevelDebug},
		{name: "debug flag with error", debug: true, level: "error", expected: slog.LevelDebug},
		{name: "debug flag with empty level", debug: true, level: "", expected: slog.LevelDebug},
		{name: "info", level: "info", expected: slog.LevelInfo},
		{name: "empty defaults to info", level: "", expected: slog.LevelInfo},
		{name: "unknown defaults to info", level: "chatty", expected: slog.LevelInfo},
		{name: "debug", level: "debug", expected: slog.LevelDebug},
		{name: "warn", level: "warn", expected: slog.LevelWarn},
		{name: "warning alias", level: "warning", expected: slog.LevelWarn},
		{name: "error", level: "error", expected: slog.LevelError},
		{name: "case and spaces are ignored", level: "  WARN ", expected: slog.LevelWarn},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveLogLevel(tc.debug, tc.level); got != tc.expected {
				t.Fatalf("resolveLogLevel(%v, %q) = %v, want %v", tc.debug, tc.level, got, tc.expected)
			}
		})
	}
}
