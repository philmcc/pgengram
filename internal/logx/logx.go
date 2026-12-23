// Package logx provides structured JSON logging to stderr. Events use
// snake_case names, and every error carries a fix_suggestion. Connection
// strings, passwords and stored memory content are never logged.
package logx

import (
	"io"
	"log/slog"
	"os"
)

// New returns a JSON logger writing to stderr (stdout is reserved for
// protocol and command output).
func New() *slog.Logger { return NewTo(os.Stderr) }

// NewTo returns a JSON logger writing to the given writer.
func NewTo(writer io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(writer, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

// Failure logs an error event with a mandatory fix suggestion.
func Failure(logger *slog.Logger, eventName string, err error, fixSuggestion string, attributes ...any) {
	fields := append([]any{"error", err.Error(), "fix_suggestion", fixSuggestion}, attributes...)
	logger.Error(eventName, fields...)
}
