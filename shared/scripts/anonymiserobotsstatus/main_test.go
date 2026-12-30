package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// The golden was produced by the anonymiser this program replaced, from the
// same invented capture, and is byte-identical to its output.
func TestDerive_MatchesTheGolden(t *testing.T) {
	in, err := os.ReadFile("testdata/capture.json")
	testutil.MustNoErr(t, err, "")
	want, err := os.ReadFile("testdata/want.json")
	testutil.MustNoErr(t, err, "")
	got, err := derive(in)
	testutil.MustNoErr(t, err, "")
	if got != string(want) {
		t.Errorf("output differs from testdata/want.json:\n%s", got)
	}
}

// putBack is the flags a fixture is there for, put back as recorded after the
// derivation had made them 0: a robot on the network that a person drives.
var putBack = map[string]*strings.Replacer{
	"robotsstatus_person_driving_2026-12-23.json": strings.NewReplacer(
		`"connection_status": 1`, `"connection_status": 0`, `"type": 2`, `"type": 0`, `"unlock": 1`, `"unlock": 0`),
}

// A committed fixture regenerates from itself: the derivation is a fixed
// point, so the wire-drift fixtures can be re-derived without the capture.
// A fixture in putBack is one but for its flags.
func TestDerive_TheCommittedFixturesAreFixedPoints(t *testing.T) {
	paths, err := filepath.Glob("../../../shingo-core/fleet/seerrds/testdata/robotsstatus_*.json")
	if err != nil || len(paths) == 0 {
		t.Fatalf("no committed fixtures found (%v)", err)
	}
	for _, p := range append(paths, "testdata/want.json") {
		data, err := os.ReadFile(p)
		testutil.MustNoErr(t, err, "")
		got, err := derive(data)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		want := string(data)
		if r := putBack[filepath.Base(p)]; r != nil {
			want = r.Replace(want)
		}
		if got != want {
			t.Errorf("%s is not a fixed point", p)
		}
	}
}

// Keys are kept verbatim, so a private address used as a key survives the
// rename and must fail the run. Built here rather than committed: no tracked
// file may carry a private address (the repolint's plant-addresses rule).
func TestDerive_APrivateAddressRefuses(t *testing.T) {
	addr := strings.Join([]string{"10", "1", "2", "3"}, ".")
	_, err := derive([]byte(`{"peers": {"` + addr + `": {"rtt": 4}}}`))
	if err == nil || err.Error() != "self-check: a private IPv4 address survived" {
		t.Fatalf("err = %v", err)
	}
}

func TestRun_WritesNothingOnRefusal(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.json")
	addr := strings.Join([]string{"192", "168", "4", "2"}, ".")
	testutil.MustNoErr(t, os.WriteFile(in, []byte(`{"`+addr+`": 1}`), 0o644), "")
	out := filepath.Join(dir, "out.json")
	var sb strings.Builder
	if rc := run([]string{"--in", in, "--out", out}, &sb); rc != 1 {
		t.Fatalf("exit %d, want 1", rc)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("a refused run wrote %s", out)
	}
}
