package debuglog

import (
	"bytes"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

func newTestLogger(t *testing.T) (*Logger, *bytes.Buffer) {
	t.Helper()
	l, err := New(64, nil)
	testutil.MustNoErr(t, err, "New")
	var buf bytes.Buffer
	l.SetStderr(&buf)
	return l, &buf
}

func TestStderrGate_NoFilterMirrorsEverything(t *testing.T) {
	l, buf := newTestLogger(t)

	l.Log("nodestate", "poll")
	l.Log("dispatch", "plan")

	out := buf.String()
	if !strings.Contains(out, "[nodestate] poll") || !strings.Contains(out, "[dispatch] plan") {
		t.Fatalf("default (nil filter) should mirror every subsystem, got:\n%s", out)
	}
}

// TestStderrGate_AllowListDropsOthers pins the allow-list: a subsystem off it
// does not reach stderr, which under systemd is the journal.
//
// Scar: with the mirror unconditional, Springfield's journal ran at 633,129
// lines a day, over half of it one 500 ms poll loop's two trace lines, and
// journal retention fell to about 15 days, shorter than the incidents being
// investigated.
func TestStderrGate_AllowListDropsOthers(t *testing.T) {
	l, buf := newTestLogger(t)
	l.SetStderrSubsystems([]string{"dispatch", "engine"})

	l.Log("nodestate", "poll")
	l.Log("rds", "GET /robotsStatus")
	l.Log("dispatch", "plan")

	out := buf.String()
	if strings.Contains(out, "nodestate") || strings.Contains(out, "rds") {
		t.Fatalf("muted subsystems reached stderr:\n%s", out)
	}
	if !strings.Contains(out, "[dispatch] plan") {
		t.Fatalf("allowed subsystem missing from stderr:\n%s", out)
	}
}

// TestStderrGate_RingBufferKeepsMutedSubsystems pins why the mirror is gated
// rather than the dbg() calls deleted: the browser log UI reads the ring
// buffer, so a muted subsystem's entries stay there for an incident.
func TestStderrGate_RingBufferKeepsMutedSubsystems(t *testing.T) {
	l, buf := newTestLogger(t)
	l.SetStderrSubsystems([]string{"dispatch"})

	l.Log("nodestate", "cache refresh for PLN_002")

	if strings.Contains(buf.String(), "nodestate") {
		t.Fatalf("muted subsystem reached stderr: %s", buf.String())
	}
	entries := l.Entries("nodestate")
	if len(entries) != 1 || entries[0].Message != "cache refresh for PLN_002" {
		t.Fatalf("ring buffer lost the muted entry, got %#v", entries)
	}
	if subs := l.Subsystems(); len(subs) != 1 || subs[0] != "nodestate" {
		t.Fatalf("muted subsystem missing from Subsystems(), got %v", subs)
	}
}

func TestStderrGate_EmptySliceMutesEverything(t *testing.T) {
	l, buf := newTestLogger(t)
	l.SetStderrSubsystems([]string{})

	l.Log("dispatch", "plan")

	if buf.Len() != 0 {
		t.Fatalf("empty allow-list should mute the mirror, got: %s", buf.String())
	}
	if len(l.Entries("")) != 1 {
		t.Fatal("ring buffer should still have the entry")
	}
}

func TestStderrGate_NilRestoresFullMirror(t *testing.T) {
	l, buf := newTestLogger(t)
	l.SetStderrSubsystems([]string{"dispatch"})
	l.SetStderrSubsystems(nil)

	l.Log("nodestate", "poll")

	if !strings.Contains(buf.String(), "nodestate") {
		t.Fatalf("nil should clear the restriction, got: %s", buf.String())
	}
}

func TestStderrMirrors_ReportsEffectiveGate(t *testing.T) {
	l, _ := newTestLogger(t)

	if !l.StderrMirrors("nodestate") {
		t.Fatal("nil filter: everything mirrors")
	}
	l.SetStderrSubsystems([]string{"dispatch"})
	if l.StderrMirrors("nodestate") {
		t.Fatal("nodestate is not on the allow-list")
	}
	if !l.StderrMirrors("dispatch") {
		t.Fatal("dispatch is on the allow-list")
	}
	l.SetStderr(nil)
	if l.StderrMirrors("dispatch") {
		t.Fatal("no stderr writer: nothing mirrors")
	}
}
