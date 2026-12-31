package liveness

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func watchWithLog() (*Watch, *[]string) {
	var lines []string
	w := New(func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) })
	w.dump = func() string { return "goroutine 1 [running]:" }
	return w, &lines
}

func TestAQuietLoopNeverAlarms(t *testing.T) {
	w, lines := watchWithLog()
	w.Loop("the inbound consumer")
	w.check(time.Now().Add(time.Hour))
	if len(*lines) != 0 || len(w.Frozen()) != 0 {
		t.Fatalf("an idle loop alarmed: %v", *lines)
	}
}

func TestALoopInsideOneTurnPastTheLimitAlarmsOnceWithTheDump(t *testing.T) {
	w, lines := watchWithLog()
	l := w.Loop("the scan lock")
	l.since.Store(time.Now().Add(-Limit - time.Second).UnixNano())

	w.check(time.Now())
	w.check(time.Now())
	if len(*lines) != 1 {
		t.Fatalf("logged %d entries, want one: %v", len(*lines), *lines)
	}
	if got := (*lines)[0]; !strings.HasPrefix(got, "FROZEN: the scan lock has not turned over for 31s") || !strings.Contains(got, "goroutine 1 [running]:") {
		t.Fatalf("the entry: %q; want the loop, how long, and the goroutine dump", got)
	}
	if f := w.Frozen(); len(f) != 1 || f[0].Loop != "the scan lock" {
		t.Fatalf("Frozen() = %v; want the scan lock", f)
	}

	l.Leave()
	w.check(time.Now())
	if len(*lines) != 2 || (*lines)[1] != "FROZEN cleared: the scan lock turned over again" {
		t.Fatalf("after the loop left its turn: %v; want one recovery line", *lines)
	}
	if f := w.Frozen(); len(f) != 0 {
		t.Fatalf("Frozen() after recovery = %v", f)
	}
}

func TestATurnUnderTheLimitIsNotFrozen(t *testing.T) {
	w, lines := watchWithLog()
	l := w.Loop("the PLC poll")
	l.Turn(func() {
		w.check(time.Now())
	})
	if len(*lines) != 0 || len(w.Frozen()) != 0 {
		t.Fatalf("a short turn alarmed: %v", *lines)
	}
}

func TestAConditionAlarmsInItsOwnWordsWhileItHolds(t *testing.T) {
	w, lines := watchWithLog()
	var held time.Duration
	w.Condition("the worker", "the worker has stopped: nothing for %s", func(time.Time) time.Duration { return held })

	w.check(time.Now())
	if len(*lines) != 0 || len(w.Frozen()) != 0 {
		t.Fatalf("a condition that does not hold alarmed: %v", *lines)
	}

	// The condition judged its own threshold: the 30 s of a turn does not apply.
	held = 2 * time.Second
	w.check(time.Now())
	w.check(time.Now())
	if len(*lines) != 1 || !strings.HasPrefix((*lines)[0], "FROZEN: the worker has stopped: nothing for 2s;") ||
		!strings.Contains((*lines)[0], "goroutine 1 [running]:") {
		t.Fatalf("logged %v; want one entry in the condition's words, with the dump", *lines)
	}
	if got := Sentences(w.Frozen()); len(got) != 1 || got[0] != "the worker has stopped: nothing for 2s" {
		t.Fatalf("the page reads %v; want the condition's words", got)
	}

	held = 0
	w.check(time.Now())
	if len(*lines) != 2 || (*lines)[1] != "FROZEN cleared: the worker turned over again" {
		t.Fatalf("after it stopped holding: %v; want one recovery line", *lines)
	}
	if f := w.Frozen(); len(f) != 0 {
		t.Fatalf("Frozen() after it cleared = %v", f)
	}
}

func TestANilWatchTakesNoCondition(t *testing.T) {
	var w *Watch
	w.Condition("the worker", "stopped for %s", func(time.Time) time.Duration { return time.Hour })
	if w.Frozen() != nil {
		t.Fatal("a nil watch reported a condition")
	}
}

func TestANilLoopMarksNothing(t *testing.T) {
	var l *Loop
	l.Enter()
	l.Leave()
	ran := false
	l.Turn(func() { ran = true })
	if !ran {
		t.Fatal("a nil loop did not run its turn")
	}
	var w *Watch
	if w.Frozen() != nil {
		t.Fatal("a nil watch reported a stall")
	}
}

// TestTheDumpMarksAGoroutineNothingCanWake: the dump of a freeze tells a
// goroutine that waits on something nobody else holds from one that waits its
// turn.
func TestTheDumpMarksAGoroutineNothingCanWake(t *testing.T) {
	turn := make(chan struct{})
	defer close(turn)
	started := make(chan struct{}, 2)
	go func() { started <- struct{}{}; waitsItsTurn(turn) }()
	go func() { started <- struct{}{}; waitsForNobody(make(chan struct{})) }()
	<-started
	<-started

	var dump string
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		dump = goroutines()
		if strings.Contains(stackOf(dump, "waitsForNobody"), "(leaked)") || time.Now().After(deadline) {
			break
		}
	}
	if got := stackOf(dump, "waitsForNobody"); !strings.Contains(got, "(leaked)") {
		t.Errorf("a goroutine nothing can wake is not marked: %q", got)
	}
	if got := stackOf(dump, "waitsItsTurn"); got == "" || strings.Contains(got, "(leaked)") {
		t.Errorf("a goroutine waiting its turn: %q; want it in the dump, unmarked", got)
	}
}

//go:noinline
func waitsItsTurn(c chan struct{}) { <-c }

//go:noinline
func waitsForNobody(c chan struct{}) { <-c }

// stackOf is the dump's entry for the goroutine blocked in fn, or "".
func stackOf(dump, fn string) string {
	for g := range strings.SplitSeq(dump, "\n\n") {
		if strings.Contains(g, "liveness."+fn+"(") {
			return g
		}
	}
	return ""
}
