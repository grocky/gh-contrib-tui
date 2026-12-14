// Package logging defines the minimal logging contract shared between the
// business-logic packages and whatever front end is driving them.
package logging

import (
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
)

// Logf receives human-readable progress messages. The TUI renders them into a
// log pane; tests and headless callers can pass Nop.
type Logf func(format string, args ...any)

// Nop discards all messages. Use it instead of a nil Logf.
func Nop(string, ...any) {}

// OrNop returns logf, or Nop when logf is nil, so callers never need a nil check.
func OrNop(logf Logf) Logf {
	if logf == nil {
		return Nop
	}
	return logf
}

// markup matches the colour tags the log pane renders: a name in brackets, and
// [-] to close it.
var markup = regexp.MustCompile(`\[(?:[a-z]+|-)\]`)

// Notable writes warnings and errors to w as plain lines, one per message, and
// drops the diagnostic detail the log pane shows in gray. It is the logger for
// running without a log pane, where every line competes for attention.
func Notable(w io.Writer) Logf {
	var mu sync.Mutex
	return func(format string, args ...any) {
		if strings.HasPrefix(format, "[gray]") {
			return
		}
		line := markup.ReplaceAllString(fmt.Sprintf(format, args...), "")
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintln(w, line)
	}
}
