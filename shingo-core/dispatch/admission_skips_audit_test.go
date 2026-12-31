package dispatch

import (
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// A caller may skip a physical admission question only if it is answered
// elsewhere on the caller's path, named in the skip set's doc, and the refusal
// it would otherwise make has a named releaser (admission.go). These tests
// make the cheap half structural: the shape of admissionSkips, and a
// justification beside every skip set. Whether a cited site really answers the
// question is a reviewer's call.

// TestAdmissionSkips_OnlyConditionalSkipIsOccupancyWhenGated pins admissionSkips'
// fields to reachability and entryWhenGated. reachability is a claim about what
// the caller knows (the finder answered it); entryWhenGated is a claim about
// the lane, the only skip whose effect depends on state read at decision time,
// so the only conditional one. A new field is a new way not to ask a physical
// question, so changing this list is deliberate.
func TestAdmissionSkips_OnlyConditionalSkipIsOccupancyWhenGated(t *testing.T) {
	t.Parallel()

	typ := reflect.TypeFor[admissionSkips]()
	got := make([]string, 0, typ.NumField())
	for field := range typ.Fields() {
		got = append(got, field.Name)
	}
	want := []string{"reachability", "entryWhenGated"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("admissionSkips fields = %v, want %v.\n"+
			"A new field is a new way for a lane-entry path to not ask a physical question. It needs "+
			"an answering symbol and a named releaser on every caller that sets it (the audit rule in "+
			"admission.go), and this test updated deliberately — not to make it pass.", got, want)
	}

	// The zero value asks everything. This is the forgetting-is-safe property the
	// whole file is built on, and it is one line to check.
	var zero admissionSkips
	if zero.reachability || zero.entryWhenGated {
		t.Error("the zero admissionSkips skips something — a caller that forgets the field would " +
			"silently fail open, which is the shape this type exists to make unreachable")
	}
}

// TestAdmissionSkips_EverySetHasItsJustification reads admission.go's source:
// each declared skip set's contiguous // doc block names the question it skips
// and cites where it is answered (a file or a function). The prose is what is
// audited; a set with no doc block is a skip nobody had to explain.
func TestAdmissionSkips_EverySetHasItsJustification(t *testing.T) {
	t.Parallel()

	src := readRepoFile(t, filepath.Join("shingo-core", "dispatch", "admission.go"))

	// Every declared skip set, and the word its justification must contain. The
	// word is the question being skipped: a set that skips reachability has to
	// say the word somewhere in its own doc block.
	sets := map[string]string{
		"skipsForPlainEntry":      "reachability",
		"skipsForComplexEntry":    "reachability",
		"skipsForGatedStoreEntry": "occupancy",
	}
	for name, mustMention := range sets {
		decl := "var " + name + " = admissionSkips{"
		before, _, ok := strings.Cut(src, decl)
		if !ok {
			t.Errorf("skip set %s is gone. If it was deleted deliberately, delete its entry here too; "+
				"if it was renamed, the audit rule follows the name", name)
			continue
		}
		doc := docBlockBefore(before)
		if doc == "" {
			t.Errorf("%s has no doc block. Every skip set states what answers the questions it does "+
				"not ask, at a named symbol — that is the audit rule, and a set with no prose has "+
				"nothing to audit", name)
			continue
		}
		if !strings.Contains(strings.ToLower(doc), mustMention) {
			t.Errorf("%s's justification never mentions %q, which is the question it turns off",
				name, mustMention)
		}
		// A justification cites where the question is answered: a file (".go") or
		// a function ("()").
		if !strings.Contains(doc, ".go") && !strings.Contains(doc, "()") {
			t.Errorf("%s's justification cites no file or function — it has to name WHERE the skipped question "+
				"is answered, not assert that it is", name)
		}
	}
}

// docBlockBefore returns the contiguous run of // comment lines immediately
// preceding the end of src.
func docBlockBefore(src string) string {
	lines := strings.Split(src, "\n")
	// The last element is the partial line the declaration starts on.
	if len(lines) > 0 {
		lines = lines[:len(lines)-1]
	}
	var out []string
	for _, line := range slices.Backward(lines) {
		l := strings.TrimSpace(line)
		if !strings.HasPrefix(l, "//") {
			break
		}
		out = append([]string{l}, out...)
	}
	return strings.Join(out, "\n")
}
