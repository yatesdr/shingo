package dispatch

import (
	"fmt"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)

	"shingo/protocol/lockcheck"
	"shingocore/internal/lockorder"
	"shingocore/store/orders"
)

// WaitLines says a waiting order's per-pass debug lines once per wait. A pass
// asks every waiting order again, and an arm that refuses one writes the same
// line each time. A line is said when its text differs from what it last said
// for that order, or when the order has moved from one wait (code and cause) to
// another since, which makes all of its lines new; its first wait is no move.
// It reads nothing, so a pass issues the same statements with it; a restart
// says each line once more, and Keep forgets the orders a pass does not list.
// The zero value is ready to use, and a nil *WaitLines says every line.
// PIN: TestWaitLines_APairWaitingOnOneCauseSaysEachLineOnce
type WaitLines struct {
	mu   lockcheck.Mutex[lockorder.WaitLines]
	said map[int64]*waitSaid
}

// waitSaid is one order's lines as last said, by format, under the wait the
// order carried when they were.
type waitSaid struct {
	code, cause string
	lines       map[string]string
}

// Say writes the line to logf when it is new for the order (see WaitLines). A
// nil logf says nothing and records nothing.
func (w *WaitLines) Say(logf func(string, ...any), orderID int64, wait QueueWait, format string, args ...any) {
	if logf == nil {
		return
	}
	if w == nil || w.isNew(orderID, wait, format, fmt.Sprintf(format, args...)) {
		logf(format, args...)
	}
}

// isNew records line as the order's latest under format and reports whether it
// differs from what was said there before, under the same wait.
func (w *WaitLines) isNew(orderID int64, wait QueueWait, format, line string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.said[orderID]
	switch {
	case s == nil || (wait.Code != "" && s.code != "" && (s.code != wait.Code || s.cause != wait.Cause)): // new, or moved
		s = &waitSaid{code: wait.Code, cause: wait.Cause, lines: map[string]string{}}
		if w.said == nil {
			w.said = map[int64]*waitSaid{}
		}
		w.said[orderID] = s
	case s.code == "":
		s.code, s.cause = wait.Code, wait.Cause // its first wait, which keeps what was said
	}
	if s.lines[format] == line {
		return false
	}
	s.lines[format] = line
	return true
}

// Keep forgets every order but the waiting ones, so an order that leaves the
// waiting set says its lines again when it comes back to it.
// PIN: TestScanner_ACoordinatedWaitSaysItsLineOncePerWait
func (w *WaitLines) Keep(waiting []*orders.Order) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.said) == 0 {
		return
	}
	listed := make(map[int64]bool, len(waiting))
	for _, o := range waiting {
		listed[o.ID] = true
	}
	for id := range w.said {
		if !listed[id] {
			delete(w.said, id)
		}
	}
}

// WaitLines returns the dispatcher's: its arms say their per-pass lines through
// it, and so does the scanner, whose pass keeps it to the waiting set.
func (d *Dispatcher) WaitLines() *WaitLines { return &d.waitLines }
