// Package wlog is the plugin's leveled logger. The plugin sits in the
// container-creation path under a runtime-enforced request deadline and a
// node-wide allocation lock, so logging must be cheap when quiet: at the
// default info level every Debugf call reduces to one atomic load, and
// callers guard O(CPUs) diagnostic loops with DebugEnabled().
package wlog

import (
	"fmt"
	"os"
	"strings"
	"sync/atomic"
)

const (
	levelDebug int32 = iota
	levelInfo
	levelWarn
	levelError
)

var level atomic.Int32

func init() {
	level.Store(levelInfo)
}

// SetLevel configures the log level from its flag string (debug, info, warn,
// error). Unknown values keep the current level.
func SetLevel(s string) {
	switch strings.ToLower(s) {
	case "debug":
		level.Store(levelDebug)
	case "info":
		level.Store(levelInfo)
	case "warn", "warning":
		level.Store(levelWarn)
	case "error":
		level.Store(levelError)
	}
}

// DebugEnabled reports whether debug output is on; guard expensive
// diagnostics (anything O(CPUs) or O(containers)) with it.
func DebugEnabled() bool {
	return level.Load() <= levelDebug
}

func Debugf(format string, args ...any) {
	if level.Load() <= levelDebug {
		fmt.Fprintf(os.Stdout, "DEBUG: "+format+"\n", args...)
	}
}

func Infof(format string, args ...any) {
	if level.Load() <= levelInfo {
		fmt.Fprintf(os.Stdout, format+"\n", args...)
	}
}

func Warnf(format string, args ...any) {
	if level.Load() <= levelWarn {
		fmt.Fprintf(os.Stdout, "WARNING: "+format+"\n", args...)
	}
}

func Errorf(format string, args ...any) {
	if level.Load() <= levelError {
		fmt.Fprintf(os.Stdout, "ERROR: "+format+"\n", args...)
	}
}
