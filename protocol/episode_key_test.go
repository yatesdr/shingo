package protocol_test

import (
	"strings"
	"testing"

	"shingo/protocol"
)

// TestEpisodeKeyFormats_ArePinned pins each kind's key format as a literal
// string. The format is a cross-service contract: the Edge authors cell and
// changeover keys, Core stores and compares them, and Core's partial unique
// index enforces one open episode per place over the literal string, so a
// changed format splits one place into two shapes. The other tests here
// build keys with the constructors and parse them back, which stays green
// under any format change; this one makes a change show in a diff.
func TestEpisodeKeyFormats_ArePinned(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  string
		want string
	}{
		{
			name: "threshold is the plant-unique Core node and the payload — NO station",
			got:  protocol.ThresholdEpisodeKey("SLN_002", "SYN-PART07A.06"),
			want: "thr|SLN_002|SYN-PART07A.06",
		},
		{
			// The fourth component is the claim's role. Nothing re-parses a stored
			// cell key: Core parses inbound wire only, and the Edge parses stored
			// keys only for the changeover kind.
			name: "cell is keyed on the PROCESS, with the claim's ROLE in the identity — NO station",
			got:  protocol.CellEpisodeKey("SNF2", "PANEL-B", protocol.ClaimRoleConsume),
			want: "cell|SNF2|PANEL-B|consume",
		},
		{
			name: "and the produce half of the same process is a different key",
			got:  protocol.CellEpisodeKey("SNF2", "PANEL-B", protocol.ClaimRoleProduce),
			want: "cell|SNF2|PANEL-B|produce",
		},
		{
			name: "changeover is keyed on the changeover row, SCOPED by the station that counted it",
			got:  protocol.ChangeoverEpisodeKey("PLANT.LINE1", 7),
			want: "co|PLANT.LINE1|7",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.got != tc.want {
				t.Errorf("episode key format CHANGED\n got: %s\nwant: %s\n\n"+
					"This is a cross-service wire contract, not an internal string. Edge authors "+
					"these keys and Core stores them verbatim under a unique index. If this change "+
					"is intended, it needs a migration for existing demand_origins rows and "+
					"coordinated deploys — not just a new expectation here.", tc.got, tc.want)
			}
		})
	}
}

// TestEpisodeKeys_EveryKindIsParseable pins that every kind's constructor
// output parses back to its parts, all kinds rather than one representative:
// each kind has its own identity, which is why identity is a computed string
// and not a mostly-NULL column tuple.
func TestEpisodeKeys_EveryKindIsParseable(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  string
		want protocol.ParsedEpisodeKey
	}{
		{
			name: "threshold",
			key:  protocol.ThresholdEpisodeKey("SMN_001", "SYN-PART07A.06"),
			want: protocol.ParsedEpisodeKey{
				Kind:     protocol.EpisodeKindThreshold,
				CoreNode: "SMN_001", Payload: "SYN-PART07A.06",
			},
		},
		{
			name: "cell supply",
			key:  protocol.CellEpisodeKey("SNF2", "PANEL-B", protocol.ClaimRoleConsume),
			want: protocol.ParsedEpisodeKey{
				Kind: protocol.EpisodeKindCell, ProcessID: "SNF2",
				Payload: "PANEL-B", Role: protocol.ClaimRoleConsume,
			},
		},
		{
			name: "cell evacuate",
			key:  protocol.CellEpisodeKey("SNF2", "ASSY", protocol.ClaimRoleProduce),
			want: protocol.ParsedEpisodeKey{
				Kind: protocol.EpisodeKindCell, ProcessID: "SNF2",
				Payload: "ASSY", Role: protocol.ClaimRoleProduce,
			},
		},
		{
			name: "changeover",
			key:  protocol.ChangeoverEpisodeKey("line-1", 907),
			want: protocol.ParsedEpisodeKey{
				Kind: protocol.EpisodeKindChangeover, Station: "line-1", ChangeoverID: 907,
			},
		},
		{
			// The carrier type lands in BinType, NOT Payload. A kanban
			// 's demand is for an EMPTY carrier, and a reader finding
			// "45x58x32" in Payload would reasonably conclude the episode wanted
			// parts of that code in it.
			name: "kanban",
			key:  protocol.KanbanEpisodeKey(12, 34),
			want: protocol.ParsedEpisodeKey{
				Kind:         protocol.EpisodeKindKanban,
				KanbanNodeID: 12, BinTypeID: 34,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := protocol.ParseEpisodeKey(tc.key)
			if err != nil {
				t.Fatalf("ParseEpisodeKey(%q): %v", tc.key, err)
			}
			if got != tc.want {
				t.Errorf("ParseEpisodeKey(%q)\n got %+v\nwant %+v", tc.key, got, tc.want)
			}
		})
	}
}

// TestCellEpisodeKey_ProcessGrainAndDirection pins the cell key's grain: the
// same process and payload in two roles are two keys, and two nodes of one
// process in one role (an A/B pair's two claims) are one key.
//
// Scar: the fourth component was once a leg's direction, "supply" or
// "evacuate", translated by hand from the claim's role. backfillCellOrigin
// hardcoded "supply" while a produce cell opens under "evacuate", so its join
// missed the open episode and every sequential backfill landed on Core as an
// orphan. The key now takes the claim's ClaimRole, which leaves no second word.
func TestCellEpisodeKey_ProcessGrainAndDirection(t *testing.T) {
	supply := protocol.CellEpisodeKey("SNF2", "PANEL-B", protocol.ClaimRoleConsume)
	evac := protocol.CellEpisodeKey("SNF2", "PANEL-B", protocol.ClaimRoleProduce)
	if supply == evac {
		t.Fatal("direction must be part of the identity — in and out are two demands")
	}

	// The A/B case: PLN_003 and PLN_004 are two claims on one process for one
	// payload. Nothing about the node enters the key, so both resolve to the
	// same episode.
	a := protocol.CellEpisodeKey("SNF2", "PANEL-B", protocol.ClaimRoleConsume)
	b := protocol.CellEpisodeKey("SNF2", "PANEL-B", protocol.ClaimRoleConsume)
	if a != b {
		t.Fatal("two claims on one process must resolve to ONE episode key")
	}

	// Different processes are different places.
	if protocol.CellEpisodeKey("SNF3", "PANEL-B", protocol.ClaimRoleConsume) == supply {
		t.Error("two processes must not share an episode")
	}
	// Two stations are not two places: a process is one place whichever edge
	// reports it, and one that moves between edges keeps its open episode
	// (TestEpisodeKeys_StationScopeByKind).
}

// TestEpisodeKeys_StationScopeByKind pins the station rule both ways: a
// qualifier belongs in a key exactly when the thing identified is not already
// plant-unique. THRESHOLD is a Core node name (nodes.name is UNIQUE) and CELL
// the Edge process name (process_styles keys on it with no station), so
// neither carries the station, which would split one place's episodes when a
// second edge reports it. CHANGEOVER is an Edge-local SQLite row id that two
// edges both reach, so the station, its counter space, stays: without it two
// edges' changeover 7 would share one key under the partial unique index.
func TestEpisodeKeys_StationScopeByKind(t *testing.T) {
	t.Run("threshold ignores the station — the node name is plant-unique", func(t *testing.T) {
		a := protocol.ThresholdEpisodeKey("SLN_002", "SYN-PART07A.06")
		b := protocol.ThresholdEpisodeKey("SLN_002", "SYN-PART07A.06")
		if a != b {
			t.Fatalf("one node+payload must be one episode: %q vs %q", a, b)
		}
		if strings.Contains(a, "|line-") || strings.Contains(a, "plant-a") {
			t.Errorf("threshold key %q still carries a station component", a)
		}
	})

	t.Run("cell ignores the station — the process name is the grain", func(t *testing.T) {
		a := protocol.CellEpisodeKey("SNF2", "PANEL-B", protocol.ClaimRoleConsume)
		b := protocol.CellEpisodeKey("SNF2", "PANEL-B", protocol.ClaimRoleConsume)
		if a != b {
			t.Fatalf("one process+payload+direction must be one episode: %q vs %q", a, b)
		}
		// The grain rule the file's own doc comment states. A process that moves
		// from one edge to another is the SAME place needing the SAME material,
		// so the close must find the open.
		if strings.Count(a, "|") != 3 {
			t.Errorf("cell key %q has %d separators, want 3 (cell|process|payload|direction)",
				a, strings.Count(a, "|"))
		}
	})

	t.Run("changeover KEEPS the station — the row id is edge-local", func(t *testing.T) {
		one := protocol.ChangeoverEpisodeKey("EDGE-1", 7)
		two := protocol.ChangeoverEpisodeKey("EDGE-2", 7)
		if one == two {
			t.Fatalf("changeover id 7 on two edges must NOT be one episode — "+
				"process_changeovers.id is an Edge-local SQLite row id and both edges reach 7. "+
				"Both keys are %q, so one plant's changeover episode would join the other's "+
				"under the partial unique index on demand_origins(episode_key).", one)
		}
	})
}

// TestEpisodeKeys_KindsDoNotCollide pins that keys of different kinds never
// share a string: a shared key would put two unrelated demands under one
// partial unique index entry, and the second would be refused as a duplicate.
func TestEpisodeKeys_KindsDoNotCollide(t *testing.T) {
	// Threshold and changeover are both three-part keys, so the prefix alone
	// keeps them apart.
	keys := map[string]string{
		"threshold":  protocol.ThresholdEpisodeKey("N1", "P"),
		"cell":       protocol.CellEpisodeKey("P1", "P", protocol.ClaimRoleConsume),
		"changeover": protocol.ChangeoverEpisodeKey("line-1", 1),
		// kanban is a three-part key like threshold and changeover, and it is
		// keyed on a NODE NAME exactly as threshold is — so "thr" vs "mnt" is
		// the only thing separating a group's level episode from a threshold
		// episode on a node of the same name. That is a real shape: a loader
		// anchored at a node named like a group is not forbidden anywhere.
		"kanban": protocol.KanbanEpisodeKey(1, 2),
	}
	seen := map[string]string{}
	for kind, key := range keys {
		if other, dup := seen[key]; dup {
			t.Errorf("%s and %s produce the same key %q", kind, other, key)
		}
		seen[key] = kind
	}
}

// TestParseEpisodeKey_RejectsMalformed pins that a key built by hand rather
// than by the constructors is refused, not half understood: at the database a
// mismatched key does not error, it misses the open episode and mints another.
// An empty process, node, kanban or type names no place and would collide
// with every other such key, so each is refused.
func TestParseEpisodeKey_RejectsMalformed(t *testing.T) {
	for _, bad := range []string{
		"",
		"cell|SNF2|PANEL-B",          // missing direction
		"cell||PANEL-B|supply",       // no process — names no place
		"cell|SNF2|PANEL-B|sideways", // direction is not a direction
		"thr|SMN_001",                // missing payload
		"mnt|12",                     // missing bin type
		"mnt||34",                    // no kanban — names no place
		"mnt|12|",                    // no type — cannot say what it is short OF
		"mnt|12|34|56",               // one part too many
		"mnt|SYN_EMPTIES|45x58",      // names, which a rename rewrites out from under the key
		"thr||SYN-PART07A.06",        // no Core node — names no place
		"co|line-1",                  // missing id
		"threshold|SMN_001|P",        // the kind's NAME, not its prefix
		"SMN_001|P",                  // a bare bindingKey with no kind

		// The older five- and four-part shapes, with a station: a service of
		// an older version can still emit one, and parsed it would put
		// "plant-a.line-1" in ProcessID, a process that does not exist.
		"cell|plant-a.line-1|SNF2|PANEL-B|supply",
		"thr|plant-a.line-1|SLN_002|SYN-PART07A.06",
	} {
		if got, err := protocol.ParseEpisodeKey(bad); err == nil {
			t.Errorf("ParseEpisodeKey(%q) accepted a malformed key as %+v", bad, got)
		}
	}
}
