package runtime

import (
	"context"
	"log"

	gen "github.com/partite-ai/particles/internal/bindings/wasi/logging/logging"
)

// LogLevel mirrors the wasi:logging/logging `level` enum. Used
// by [LogCallback] to discriminate the severity of a log
// invocation from inside a particle.
type LogLevel string

const (
	LogLevelTrace    LogLevel = "trace"
	LogLevelDebug    LogLevel = "debug"
	LogLevelInfo     LogLevel = "info"
	LogLevelWarn     LogLevel = "warn"
	LogLevelError    LogLevel = "error"
	LogLevelCritical LogLevel = "critical"
)

// LogCallback receives every wasi:logging/log call a particle
// makes. `scope` is the WIT `context` parameter (the string the
// guest passes to identify a sub-system, e.g. "fetch"); we
// rename to avoid the obvious clash with [context.Context].
//
// Callbacks should be cheap and non-blocking — the wasm guest
// is paused for the duration. Errors aren't reported back to the
// guest (wasi:logging/log has no result type); a callback that
// fails should record the failure host-side.
type LogCallback func(ctx context.Context, level LogLevel, scope, message string)

// DefaultLogCallback writes one line per call to the standard
// library's package-level logger ([log.Default]). Used as the
// fallback when [Config.Log] is left unset; also exported so a
// host can compose it (e.g., to filter low-severity calls
// before delegating).
//
// Format: `[<level>] <scope>: <message>` — or `[<level>]
// <message>` when scope is empty, which is the common case
// when wasm-rquickjs routes console.* through.
func DefaultLogCallback(_ context.Context, level LogLevel, scope, message string) {
	if scope == "" {
		log.Printf("[%s] %s", level, message)
		return
	}
	log.Printf("[%s] %s: %s", level, scope, message)
}

// loggingImpl implements wasi:logging/logging by forwarding every
// `log` call to cb. The JS runtime's bundled console.* needs the
// import satisfied whether or not the host wants the output.
// Mostly a thin shim: convert the generated [gen.Level] enum to
// our public [LogLevel] string and call cb. A nil cb is a
// no-op so the import can be satisfied without forcing every
// caller to pass a handler.
type loggingImpl struct {
	cb LogCallback
}

func (l *loggingImpl) Log(ctx context.Context, level gen.Level, scope string, message string) {
	if l.cb == nil {
		return
	}
	l.cb(ctx, levelFromGen(level), scope, message)
}

// levelFromGen maps the witgen-emitted enum back to the public
// [LogLevel] string. Returns the generated [Level.String()]
// fallback for the (impossible) unknown case rather than
// dropping the call — the callback at least sees the raw level
// name and can decide what to do.
func levelFromGen(v gen.Level) LogLevel {
	switch v {
	case gen.LevelTrace:
		return LogLevelTrace
	case gen.LevelDebug:
		return LogLevelDebug
	case gen.LevelInfo:
		return LogLevelInfo
	case gen.LevelWarn:
		return LogLevelWarn
	case gen.LevelError:
		return LogLevelError
	case gen.LevelCritical:
		return LogLevelCritical
	}
	return LogLevel(v.String())
}
