// Package doctor runs health checks on a telepane installation and prints one
// line per check. Checks are plain functions built from their dependencies, so
// adding one means writing a constructor and appending it to the list in the
// CLI.
package doctor

import (
	"context"
	"fmt"
	"io"
)

// Level is the outcome of a check.
type Level int

// Check outcomes. Only Fail makes the doctor exit non-zero.
const (
	OK Level = iota
	Warn
	Fail
)

func (l Level) String() string {
	switch l {
	case OK:
		return "ok"
	case Warn:
		return "warn"
	default:
		return "fail"
	}
}

// Result is what one check found.
type Result struct {
	Name    string
	Level   Level
	Message string
	// Hint says how to fix a Warn or Fail. It is not shown for OK.
	Hint string
}

// Check inspects one thing. It must be read-only.
type Check func(ctx context.Context) Result

// Run executes the checks in order.
func Run(ctx context.Context, checks []Check) []Result {
	results := make([]Result, 0, len(checks))
	for _, c := range checks {
		results = append(results, c(ctx))
	}
	return results
}

// Print writes one line per result, with the hint of a non-OK result on the
// line below, and reports whether any check failed.
func Print(w io.Writer, results []Result) (failed bool) {
	for _, r := range results {
		fmt.Fprintf(w, "[%-4s] %s: %s\n", r.Level, r.Name, r.Message)
		if r.Level != OK && r.Hint != "" {
			fmt.Fprintf(w, "       hint: %s\n", r.Hint)
		}
		if r.Level == Fail {
			failed = true
		}
	}
	return failed
}
