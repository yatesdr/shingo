package saverules

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// regenerate is what to run when the file is not whole: each side's columns.
const regenerate = "  cd shingo-core && go test ./plantspec/ -run TestSaveRules_CoresColumn -update-save-rules\n" +
	"  cd shingo-edge && go test ./store/ -run TestSaveRules_TheEdgesColumns -update-save-rules"

// TestGolden_IsWhole: the file is in its one form, its plant and cases name
// only what they declare, its rows are every type against every case, and
// every row carries both sides' answers. Each side's test holds its own
// columns; this is what says neither side left a row blank.
func TestGolden_IsWhole(t *testing.T) {
	t.Parallel()
	g, err := Load()
	testutil.MustNoErr(t, err, "")
	b, err := g.Marshal()
	testutil.MustNoErr(t, err, "")
	if !bytes.Equal(b, Raw()) {
		t.Errorf("golden.json is not in its one form (Golden.Marshal). Regenerate it with either side:\n%s", regenerate)
	}

	kind := map[string]string{}
	for _, n := range g.Nodes {
		if _, dup := kind[n.Name]; dup {
			t.Errorf("node %s is declared twice", n.Name)
		}
		kind[n.Name] = n.Kind
	}
	for _, n := range g.Nodes {
		switch {
		case n.Kind != KindSpot && n.Kind != KindGroup && n.Kind != KindMember:
			t.Errorf("node %s is a %q; a node is a %s, a %s or a %s", n.Name, n.Kind, KindSpot, KindGroup, KindMember)
		case n.Kind == KindMember && kind[n.Group] != KindGroup:
			t.Errorf("node %s is a member of %q, which is no group in the file", n.Name, n.Group)
		case n.Kind != KindMember && n.Group != "":
			t.Errorf("node %s is a %s and names a group; only a member does", n.Name, n.Kind)
		case n.Kind == KindGroup && n.LoaderHome:
			t.Errorf("node %s is a group and a loader home; a loader home is one node", n.Name)
		}
	}
	seen := map[string]bool{}
	for _, c := range g.Cases {
		if seen[c.Name] {
			t.Errorf("case %s is declared twice", c.Name)
		}
		seen[c.Name] = true
		if strings.TrimSpace(c.Why) == "" {
			t.Errorf("case %s says nothing in why: say what the case asks", c.Name)
		}
		cl := c.Claim
		for field, name := range map[string]string{
			"core_node": cl.CoreNode, "inbound_staging": cl.InboundStaging, "outbound_staging": cl.OutboundStaging,
			"inbound_source": cl.InboundSource, "outbound_destination": cl.OutboundDestination,
			"paired_core_node": cl.PairedCoreNode, "keep_staged_node": cl.KeepStagedNode,
			"partial_destination": cl.PartialDestination,
		} {
			if name != "" && kind[name] == "" {
				t.Errorf("case %s: %s names %q, which is no node in the file: declare it in nodes", c.Name, field, name)
			}
		}
	}

	if whole := g.Rendered(func(*Row, Case) {}); !reflect.DeepEqual(whole.Rows, g.Rows) {
		t.Errorf("the rows are not every type (Modes) against every case, in that order. Regenerate both sides:\n%s",
			regenerate)
	}
	for _, r := range g.Rows {
		for _, col := range Columns() {
			a := r.Column(col)
			if a != OK && !strings.HasPrefix(a, refusedAs) {
				t.Errorf("%s / %s: %s is %q, which is no answer. Regenerate that side's column:\n%s",
					r.Mode, r.Case, col, a, regenerate)
			}
		}
	}
}

// TestAnswer_NamesEachFieldOnceSorted: the one form an answer takes, whichever
// side renders it, so the two columns compare as strings.
func TestAnswer_NamesEachFieldOnceSorted(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		refused bool
		fields  []string
		want    string
	}{
		{false, nil, OK},
		{false, []string{"inbound_staging"}, OK},
		{true, []string{"outbound_staging", "inbound_staging", "outbound_staging"}, "refused: inbound_staging, outbound_staging"},
		{true, nil, "refused: (names no claim field)"},
	} {
		if got := Answer(c.refused, c.fields); got != c.want {
			t.Errorf("Answer(%v, %v) = %q, want %q", c.refused, c.fields, got, c.want)
		}
	}
	for sentence, want := range map[string][]string{
		"two_robot with no inbound_staging waits at its inbound_source, and none is set":       {"inbound_staging", "inbound_source"},
		"outbound_staging: 1-Robot Swap inbound staging and outbound staging must be distinct": {"outbound_staging"},
		`invalid swap_mode: "simple" is not a configurable swap_mode`:                          {"swap_mode"},
		"single_robot claims require payload_code to be set":                                   {"payload_code"},
	} {
		if got := FieldsNamed(sentence); !reflect.DeepEqual(got, want) {
			t.Errorf("FieldsNamed(%q) = %v, want %v", sentence, got, want)
		}
	}
}
