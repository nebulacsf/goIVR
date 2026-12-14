package cli

import (
	"log/slog"
	"testing"
)

// resolveLogLevel is the only place where the precedence between --debug and
// --log-level lives, so it is worth pinning down: --debug must win over every
// value of --log-level, and without it the default is now error, which is what
// keeps a normal `run` silent while it dials.
func TestResolveLogLevel(t *testing.T) {
	tests := []struct {
		name     string
		debug    bool
		level    string
		expected slog.Level
	}{
		{name: "debug flag with default level", debug: true, level: "error", expected: slog.LevelDebug},
		{name: "debug flag with info", debug: true, level: "info", expected: slog.LevelDebug},
		{name: "debug flag with warn", debug: true, level: "warn", expected: slog.LevelDebug},
		{name: "debug flag with error", debug: true, level: "error", expected: slog.LevelDebug},
		{name: "debug flag with empty level", debug: true, level: "", expected: slog.LevelDebug},
		{name: "info", level: "info", expected: slog.LevelInfo},
		{name: "empty defaults to error", level: "", expected: slog.LevelError},
		{name: "unrecognised value defaults to error", level: "chatty", expected: slog.LevelError},
		{name: "debug", level: "debug", expected: slog.LevelDebug},
		{name: "warn", level: "warn", expected: slog.LevelWarn},
		{name: "warning alias", level: "warning", expected: slog.LevelWarn},
		{name: "error", level: "error", expected: slog.LevelError},
		{name: "case and spaces are ignored", level: "  INFO ", expected: slog.LevelInfo},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveLogLevel(tc.debug, tc.level); got != tc.expected {
				t.Fatalf("resolveLogLevel(%v, %q) = %v, want %v", tc.debug, tc.level, got, tc.expected)
			}
		})
	}
}

// The flag default is what a plain `goivr run` gets, so it must stay at error.
func TestDefaultLogLevelIsError(t *testing.T) {
	root := newRootCommand()
	flag := root.PersistentFlags().Lookup("log-level")
	if flag == nil {
		t.Fatal("--log-level flag is missing")
	}
	if flag.DefValue != "error" {
		t.Fatalf("--log-level default = %q, want %q", flag.DefValue, "error")
	}
	if root.PersistentFlags().Lookup("debug") == nil {
		t.Fatal("--debug flag is missing")
	}
}
