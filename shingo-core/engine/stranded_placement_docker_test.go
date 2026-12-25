//go:build docker

package engine

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingocore/config"
	"shingocore/fleet"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/scene"
)

// stranded_placement_docker_test.go pins the carried-bin placement: the
// reading is frozen on the first at-rest empty tick and resolved through the
// node and its scene alias, so a station field that decays as the robot drives
// on does not move the placement or the note.

// atPoint is a parked robot with an empty deck, reporting one point.
//
// Connected, because a robot in a test that does not say so is claiming to be a
// robot Core has lost — and the witness now refuses a reading from one of those.
// A fixture that leaves it false is under-specified, not a disconnected robot.
func atPoint(vehicle, point string, x, y float64) fleet.RobotStatus {
	return fleet.RobotStatus{
		VehicleID: vehicle, Connected: true, JackState: 3, LiftHeight: -0.0002,
		CurrentStation: point, LastStation: point, X: x, Y: y,
	}
}

// loadedDeck is the same robot with a bin on it.
func loadedDeck(vehicle string) fleet.RobotStatus {
	return fleet.RobotStatus{
		VehicleID: vehicle, Connected: true, JackState: 1, JackIsFull: true,
		IsLoaded: true, LiftHeight: 0.0601,
	}
}

func binNote(t *testing.T, db *store.DB, binID int64) string {
	t.Helper()
	b, err := db.GetBin(binID)
	testutil.MustNoErr(t, err, "get bin")
	return b.AnomalyNote
}

// ── The incident replay ────────────────────────────────────────────────────

// TestCarriedBin_PlacementSurvivesTheStationFieldDecaying replays the incident:
// the deck empties at AP102, the robot drives away and the station field decays
// through five more points, and the placement and the note name SMN_007 from
// the first reading. SMN_007 holds a stale record: a robot cannot set a bin
// down onto one really there, so the watched set-down is placed as a delivery
// is, on that tick, the stale record evicted to _TRANSIT and surfaced.
//
// Scar: bin 5's note, rewritten every tick from the live reading, drifted to a
// park point 12.3 m away and pointed the floor at the wrong end of the aisle;
// later a carrier was refused at its slot over a stale record and then
// credited to the next slot the robot reached.
func TestCarriedBin_PlacementSurvivesTheStationFieldDecaying(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newUnstartedEngine(t, db, simulator.New())

	dest := &nodes.Node{Name: "SMN_007", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(dest), "create SMN_007")
	testdb.SeedScenePoint(t, db, "Area-01", "SMN_007", "GeneralLocation", "AP102")
	stale := &bins.Bin{BinTypeID: mustBinType(t, db, "DECAY"), Label: "stale-decay",
		NodeID: &dest.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(stale), "create the stale record")

	bin, ord := seedStranded(t, db, "AMR-09")
	cacheRobot(eng, loadedDeck("AMR-09"))
	eng.inferStrandedTransitBin(ord.ID)
	if got := binNodeName(t, db, bin.ID); got != "_ROBOT:AMR-09" {
		t.Fatalf("setup: bin is at %q, want the carrier node", got)
	}

	// The deck reports empty at AP102: the bin is placed there, and the stale
	// record goes to _TRANSIT.
	cacheRobot(eng, atPoint("AMR-09", "AP102", 0.88, 11.82))
	eng.sweepCarriedBins()
	if got := binNodeName(t, db, bin.ID); got != "SMN_007" {
		t.Fatalf("bin is at %q, want SMN_007, where the robot set it down", got)
	}
	if got := binNodeName(t, db, stale.ID); got != "_TRANSIT" {
		t.Errorf("the stale record is at %q, want evicted to _TRANSIT", got)
	}

	// The reading decays exactly as the journal recorded it, and the robot parks
	// 12.3 m away. None of it moves the bin.
	for _, point := range []string{"LM100", "LM7", "LM8", "LM9", "PP95"} {
		cacheRobot(eng, atPoint("AMR-09", point, 0.9, 20.0))
		eng.sweepCarriedBins()
		eng.sweepStrandedBins()
	}
	if got := binNodeName(t, db, bin.ID); got != "SMN_007" {
		t.Errorf("bin is at %q, want SMN_007 — a later reading is where the robot went next", got)
	}
}

// A DECK THAT RELOADS DOES NOT ERASE THE ANSWER — the freeze is per bin, and
// the bin left the deck when it emptied. (The robot picking up something else
// afterwards is ordinary.)
func TestCarriedBin_FrozenReadingSurvivesTheDeckReloading(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newUnstartedEngine(t, db, simulator.New())

	dest := &nodes.Node{Name: "SMN_014", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(dest), "create dest")
	testdb.SeedScenePoint(t, db, "Area-01", "SMN_014", "GeneralLocation", "AP204")
	blocker := &bins.Bin{BinTypeID: mustBinType(t, db, "RELOAD"), Label: "resident-reload",
		NodeID: &dest.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(blocker), "create blocking bin")

	bin, ord := seedStranded(t, db, "AMR-RL")
	cacheRobot(eng, loadedDeck("AMR-RL"))
	eng.inferStrandedTransitBin(ord.ID)

	cacheRobot(eng, atPoint("AMR-RL", "AP204", 1.0, 2.0))
	eng.sweepCarriedBins() // frozen; refused, the node is occupied

	// The robot picks up a DIFFERENT bin and drives off.
	cacheRobot(eng, loadedDeck("AMR-RL"))
	eng.sweepCarriedBins()

	// It sets that one down somewhere Core cannot name, and the slot frees.
	testutil.MustNoErr(t, db.DeleteBin(blocker.ID), "remove the blocking bin")
	cacheRobot(eng, atPoint("AMR-RL", "LM77", 40.0, 40.0))
	eng.sweepCarriedBins()

	if got := binNodeName(t, db, bin.ID); got != "SMN_014" {
		t.Errorf("bin is at %q, want SMN_014 — a later load/unload cycle is a different bin's "+
			"story and must not overwrite this one's", got)
	}
}

// A SCENE SYNC THAT LANDS LATE STILL RESCUES THE BIN. This is why the RAW
// sample is frozen and not the resolution: the reading cannot be re-taken, but
// resolving it is free to re-run. The bin is stranded meanwhile — the deck read
// empty, so it is not on the robot — and the sweep re-runs the resolution.
func TestCarriedBin_LateSceneSyncResolvesAFrozenReading(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newUnstartedEngine(t, db, simulator.New())

	dest := &nodes.Node{Name: "SMN_020", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(dest), "create dest")

	bin, ord := seedStranded(t, db, "AMR-LATE")
	cacheRobot(eng, loadedDeck("AMR-LATE"))
	eng.inferStrandedTransitBin(ord.ID)

	// The deck empties at AP233 with no scene synced at all.
	cacheRobot(eng, atPoint("AMR-LATE", "AP233", -7.7, -15.6))
	eng.sweepCarriedBins()
	if got := binNodeName(t, db, bin.ID); got != "_TRANSIT" {
		t.Fatalf("bin is at %q, want stranded at _TRANSIT with no scene to resolve against", got)
	}
	if note := binNote(t, db, bin.ID); !strings.Contains(note, "never synced") {
		t.Errorf("note = %q, want the never-synced reason — that is a fact about Core, "+
			"not about the floor", note)
	}

	// The scene arrives. The robot has long since driven away, and it does not
	// matter.
	testdb.SeedScenePoint(t, db, "Area-01", "SMN_020", "GeneralLocation", "AP233")
	cacheRobot(eng, atPoint("AMR-LATE", "PP224", 60.0, 60.0))
	eng.sweepStrandedBins()

	if got := binNodeName(t, db, bin.ID); got != "SMN_020" {
		t.Errorf("bin is at %q, want SMN_020 — freezing the RESOLUTION rather than the "+
			"reading would have cemented a failure the sync could fix", got)
	}
}

// ── The restart rule ───────────────────────────────────────────────────────

// STEPHEN'S CALL, AND THE TEST FOR IT. A bin already on a carrier node with an
// already-empty deck at the first sweep tick this process ever runs was
// unloaded while Core was down. During that window an operator may have taken
// the bin off the deck by hand, so the robot's position describes the robot and
// not the bin. It declines, with that reason, and never places — even though
// every other condition is satisfied, which is exactly what makes it dangerous.
func TestCarriedBin_UnwitnessedUnloadAfterARestartIsNeverPlaced(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newUnstartedEngine(t, db, simulator.New())

	dest := &nodes.Node{Name: "SMN_021", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(dest), "create dest")
	testdb.SeedScenePoint(t, db, "Area-01", "SMN_021", "GeneralLocation", "AP198")

	// The state a restart leaves: the bin is on the carrier node already, and
	// this Engine has never seen the deck loaded.
	carrier := &nodes.Node{Name: "_ROBOT:AMR-RESTART", IsSynthetic: true, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(carrier), "create carrier node")
	bin := &bins.Bin{BinTypeID: mustBinType(t, db, "RESTART"), Label: "restart-rider",
		NodeID: &carrier.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(bin), "create bin")

	cacheRobot(eng, atPoint("AMR-RESTART", "AP198", -6.4, -15.7))
	eng.sweepCarriedBins()

	if got := binNodeName(t, db, bin.ID); got != "_TRANSIT" {
		t.Fatalf("bin is at %q, want stranded at _TRANSIT, not placed from a drop nobody watched — while Core was down an "+
			"operator may have taken it off the deck, so this reading says nothing about "+
			"where the bin is", got)
	}
	if note := binNote(t, db, bin.ID); !strings.Contains(note, "restarted") {
		t.Errorf("note = %q, want the honest restart reason", note)
	}
	// And it stays declined, however many ticks pass — with a note that does
	// NOT move as the robot drives on. This decline repeats every two seconds
	// for as long as the bin sits there, so a note carrying live coordinates
	// would be a log line every two seconds forever AND a pin an operator is
	// invited to walk to while the sentence tells them it means nothing.
	before, err := db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "get bin")
	for _, point := range []string{"LM7", "LM8", "PP95"} {
		cacheRobot(eng, atPoint("AMR-RESTART", point, 40, 40))
		eng.sweepCarriedBins()
	}
	after, err := db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "get bin again")
	if got := binNodeName(t, db, bin.ID); got != "_TRANSIT" {
		t.Errorf("a later tick placed it at %q — the reason it declined does not expire", got)
	}
	if after.AnomalyNote != before.AnomalyNote {
		t.Errorf("the note moved with the robot: %q then %q",
			before.AnomalyNote, after.AnomalyNote)
	}
	if strings.Contains(after.AnomalyNote, "x=") {
		t.Errorf("note %q offers coordinates the same sentence says are meaningless",
			after.AnomalyNote)
	}
	if !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Error("an unchanged decline still bumped bins.updated_at")
	}
}

// The half of the restart promise that IS still kept: a deck still LOADED after
// a restart is re-read, witnessed, and placed when it later empties.
func TestCarriedBin_ARestartWithTheDeckStillLoadedStillPlacesTheBin(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newUnstartedEngine(t, db, simulator.New())

	dest := &nodes.Node{Name: "SMN_022", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(dest), "create dest")
	testdb.SeedScenePoint(t, db, "Area-01", "SMN_022", "GeneralLocation", "AP199")

	carrier := &nodes.Node{Name: "_ROBOT:AMR-LOADED", IsSynthetic: true, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(carrier), "create carrier node")
	bin := &bins.Bin{BinTypeID: mustBinType(t, db, "LOADED"), Label: "loaded-rider",
		NodeID: &carrier.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(bin), "create bin")

	// First sight after the restart: the deck is still loaded. That IS the
	// witness.
	cacheRobot(eng, loadedDeck("AMR-LOADED"))
	eng.sweepCarriedBins()

	cacheRobot(eng, atPoint("AMR-LOADED", "AP199", -5.0, -15.7))
	eng.sweepCarriedBins()

	if got := binNodeName(t, db, bin.ID); got != "SMN_022" {
		t.Errorf("bin is at %q, want SMN_022 — a deck read loaded and then empty by THIS "+
			"process is a transition it watched, restart or not", got)
	}
}

// ── The gate ───────────────────────────────────────────────────────────────

// BIN 5, PLACED. The whole path, with the audit and the log naming the intent
// that was never consulted as a gate.
func TestCarriedBin_PlacedRecordsTheIntentItDidNotConsult(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newUnstartedEngine(t, db, simulator.New())

	dest := &nodes.Node{Name: "SMN_007", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(dest), "create dest")
	testdb.SeedScenePoint(t, db, "Area-01", "SMN_007", "GeneralLocation", "AP102")

	bin, ord := seedStranded(t, db, "AMR-INTENT")
	// The cancelled order was taking it to SMN_007 — the same answer, which is
	// what makes bin 5 the easy case.
	_, err := db.DB.Exec(`UPDATE orders SET delivery_node='SMN_007' WHERE id=$1`, ord.ID)
	testutil.MustNoErr(t, err, "set delivery node")

	cacheRobot(eng, loadedDeck("AMR-INTENT"))
	eng.inferStrandedTransitBin(ord.ID)
	cacheRobot(eng, atPoint("AMR-INTENT", "AP102", 0.88, 11.82))
	eng.sweepCarriedBins()

	if got := binNodeName(t, db, bin.ID); got != "SMN_007" {
		t.Fatalf("bin is at %q, want SMN_007", got)
	}
	var actor, action, detail string
	testutil.MustNoErr(t, db.DB.QueryRow(
		`SELECT actor, action, detail FROM recovery_actions WHERE target_type='bin' AND target_id=$1
		 ORDER BY id DESC LIMIT 1`, bin.ID).Scan(&actor, &action, &detail),
		"read recovery action")
	if actor != "system:inferred" {
		t.Errorf("actor = %q, want system:inferred — an inferred placement must read as one", actor)
	}
	for _, want := range []string{"AP102", "SMN_007"} {
		if !strings.Contains(detail, want) {
			t.Errorf("audit detail %q is missing %q — the point it resolved and where the "+
				"order was going are both part of why the bin went there", detail, want)
		}
	}
}

// OBSERVATION WINS OVER A DISAGREEING INTENT. An operator usually cancels
// BECAUSE the plan was wrong, so the two sources disagree precisely when the
// observation is the only true answer. Intent is recorded and never votes.
func TestCarriedBin_ObservationBeatsADisagreeingIntent(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newUnstartedEngine(t, db, simulator.New())

	observed := &nodes.Node{Name: "SMN_023", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(observed), "create observed node")
	intended := &nodes.Node{Name: "SMN_033", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(intended), "create intended node")
	testdb.SeedScenePoint(t, db, "Area-01", "SMN_023", "GeneralLocation", "AP200")

	bin, ord := seedStranded(t, db, "AMR-DISAGREE")
	_, err := db.DB.Exec(`UPDATE orders SET delivery_node='SMN_033' WHERE id=$1`, ord.ID)
	testutil.MustNoErr(t, err, "set delivery node")

	cacheRobot(eng, loadedDeck("AMR-DISAGREE"))
	eng.inferStrandedTransitBin(ord.ID)
	cacheRobot(eng, atPoint("AMR-DISAGREE", "AP200", -3.8, -15.6))
	eng.sweepCarriedBins()

	if got := binNodeName(t, db, bin.ID); got != "SMN_023" {
		t.Errorf("bin is at %q, want SMN_023 — the robot's deck emptied there, and the "+
			"cancelled order's destination is a wish, not an observation", got)
	}
}

// BIN 37. The deck emptied at CP37, a charge point. It declines, and the note
// says what CP37 is, where the order had been going and how far off that is,
// and nothing of the station that stands nearest. The drop was 2.094 m from an
// unrelated station and 24.9 m from the intended one; a nearest-station figure
// would have named the wrong place confidently.
func TestCarriedBin_ChargePointDeclinesWithItsClassAndNoNearestStation(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newUnstartedEngine(t, db, simulator.New())

	near := &nodes.Node{Name: "SMN_007", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(near), "create nearby station")
	intended := &nodes.Node{Name: "SMN_033", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(intended), "create intended station")
	testdb.SeedScenePoint(t, db, "Area-01", "SMN_007", "GeneralLocation", "AP102")
	testdb.SeedScenePoint(t, db, "Area-01", "SMN_033", "GeneralLocation", "AP234")
	testdb.SeedScenePoint(t, db, "Area-01", "CP37", "ChargePoint", "")

	bin, ord := seedStranded(t, db, "AMR-11")
	_, err := db.DB.Exec(`UPDATE orders SET delivery_node='SMN_033' WHERE id=$1`, ord.ID)
	testutil.MustNoErr(t, err, "set delivery node")

	cacheRobot(eng, loadedDeck("AMR-11"))
	eng.inferStrandedTransitBin(ord.ID)
	cacheRobot(eng, atPoint("AMR-11", "CP37", 0.65, 14.59))
	eng.sweepCarriedBins()

	if got := binNodeName(t, db, bin.ID); got != "_TRANSIT" {
		t.Fatalf("bin is at %q, want stranded at _TRANSIT: a charge point is not a slot", got)
	}
	note := binNote(t, db, bin.ID)
	for _, want := range []string{"charge point", "SMN_033", "x=0.65"} {
		if !strings.Contains(note, want) {
			t.Errorf("note %q is missing %q", note, want)
		}
	}
	// ONCE. A parked robot reports the same point as CurrentStation and
	// LastStation, so describing every reported name unconditionally said it
	// twice — and this note renders on the bins page now.
	if n := strings.Count(note, "is a charge point"); n != 1 {
		t.Errorf("note says the point is a charge point %d times, want 1: %q", n, note)
	}
	if n := strings.Count(note, " m from"); n != 1 || strings.Contains(note, near.Name) {
		t.Errorf("note %q gives %d distances, want the one to SMN_033: the drop was 2.094 m from %s, "+
			"which had nothing to do with it", note, n, near.Name)
	}
}

// ── A2: the bin-type gate ──────────────────────────────────────────────────

// A mismatch declines, naming the bin's type AND what the node accepts, because
// one without the other does not tell anybody what to do.
func TestCarriedBin_BinTypeMismatchDeclinesNamingBoth(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newUnstartedEngine(t, db, simulator.New())

	dest := &nodes.Node{Name: "SMN_024", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(dest), "create dest")
	testdb.SeedScenePoint(t, db, "Area-01", "SMN_024", "GeneralLocation", "AP201")

	other := &bins.BinType{Code: "48x45x34", Description: "knockdown"}
	testutil.MustNoErr(t, db.CreateBinType(other), "create other bin type")
	testutil.MustNoErr(t, db.SetNodeProperty(dest.ID, "bin_type_mode", "specific"), "set mode")
	testutil.MustNoErr(t, db.SetNodeBinTypes(dest.ID, []int64{other.ID}), "assign bin type")

	bin, ord := seedStranded(t, db, "AMR-TYPE")
	cacheRobot(eng, loadedDeck("AMR-TYPE"))
	eng.inferStrandedTransitBin(ord.ID)
	cacheRobot(eng, atPoint("AMR-TYPE", "AP201", -2.3, -15.6))
	eng.sweepCarriedBins()

	if got := binNodeName(t, db, bin.ID); got != "_TRANSIT" {
		t.Fatalf("bin is at %q, want stranded at _TRANSIT: the node does not accept its type", got)
	}
	note := binNote(t, db, bin.ID)
	for _, want := range []string{"SMN_024", "48x45x34"} {
		if !strings.Contains(note, want) {
			t.Errorf("note %q is missing %q — the refusal must name both sides", note, want)
		}
	}
}

// THE DON'T-BREAK-SPRINGFIELD PIN. node_bin_types is empty plant-wide there and
// 41 of 52 physical nodes carry no mode row at all. `all` and an empty
// `inherit` are UNRESTRICTED; a gate that read either as "accepts nothing"
// would refuse every placement at the plant this fix is for.
func TestCarriedBin_AllAndEmptyInheritAreUnrestricted(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newUnstartedEngine(t, db, simulator.New())

	for i, mode := range []string{"all", "inherit", ""} {
		node := &nodes.Node{Name: "SMN_UNR" + string(rune('A'+i)), Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(node), "create dest")
		testdb.SeedScenePoint(t, db, "Area-01", node.Name, "GeneralLocation", "APU"+string(rune('A'+i)))
		if mode != "" {
			testutil.MustNoErr(t, db.SetNodeProperty(node.ID, "bin_type_mode", mode), "set mode")
		}

		vehicle := "AMR-UNR" + string(rune('A'+i))
		bin, ord := seedStranded(t, db, vehicle)
		cacheRobot(eng, loadedDeck(vehicle))
		eng.inferStrandedTransitBin(ord.ID)
		cacheRobot(eng, atPoint(vehicle, "APU"+string(rune('A'+i)), 1, 1))
		eng.sweepCarriedBins()

		if got := binNodeName(t, db, bin.ID); got != node.Name {
			t.Errorf("mode %q: bin is at %q, want %s — an empty bin-type list under this "+
				"mode means unrestricted, and reading it as a refusal would decline every "+
				"placement at Springfield", mode, got, node.Name)
		}
	}
}

// `specific` WITH NOTHING ASSIGNED is the one empty list that means "accepts
// nothing". It declines naming the CONFIG, because that is what has to change —
// nothing is wrong with the bin.
func TestCarriedBin_SpecificWithNoTypesDeclinesNamingTheConfig(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newUnstartedEngine(t, db, simulator.New())

	dest := &nodes.Node{Name: "SMN_025", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(dest), "create dest")
	testdb.SeedScenePoint(t, db, "Area-01", "SMN_025", "GeneralLocation", "AP206")
	testutil.MustNoErr(t, db.SetNodeProperty(dest.ID, "bin_type_mode", "specific"), "set mode")

	bin, ord := seedStranded(t, db, "AMR-SNF2")
	cacheRobot(eng, loadedDeck("AMR-SNF2"))
	eng.inferStrandedTransitBin(ord.ID)
	cacheRobot(eng, atPoint("AMR-SNF2", "AP206", 0.4, -15.8))
	eng.sweepCarriedBins()

	if got := binNodeName(t, db, bin.ID); got != "_TRANSIT" {
		t.Fatalf("bin is at %q, want stranded at _TRANSIT: the node's config accepts nothing", got)
	}
	if note := binNote(t, db, bin.ID); !strings.Contains(note, "configuration gap") {
		t.Errorf("note = %q, want the config named as the problem", note)
	}
}

// ── E-prime: pickup age ────────────────────────────────────────────────────

// BIN 37'S FIRST MOMENT. Order 5363 was cancelled 20 h 54 m after the pickup;
// the robot had done other work since and its position described a charging
// bay. Branch A declines — AND the test asserts terminalWithin alone would have
// let it through, which is what makes the no-op un-reintroducible.
func TestBranchA_DeclinesAStalePickupThatTheTerminalWindowWouldHaveAllowed(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newUnstartedEngine(t, db, simulator.New())

	dest := &nodes.Node{Name: "SMN_026", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(dest), "create dest")
	testdb.SeedScenePoint(t, db, "Area-01", "SMN_026", "GeneralLocation", "AP225")

	bin, ord := seedStranded(t, db, "AMR-STALE-PICKUP")
	// The order ended just now — so the terminal window passes, exactly as it
	// does on the event path where the terminal row is milliseconds old.
	strandOrderAt(t, db, ord, clock.Now().UTC())
	pickupOrderAt(t, db, ord, clock.Now().UTC().Add(-21*time.Hour))

	if _, fresh := eng.terminalWithin(ord, eng.strandedSweepWindow()); !fresh {
		t.Fatal("terminalWithin already declines this — the E-prime gate would then be " +
			"untested, and the no-op it replaced could come back unnoticed")
	}

	cacheRobot(eng, atPoint("AMR-STALE-PICKUP", "AP225", 0.63, -18.87))
	eng.inferStrandedTransitBin(ord.ID)

	if got := binNodeName(t, db, bin.ID); got != "_TRANSIT" {
		t.Errorf("bin was placed at %q from a pickup 21 h old — the robot has run other "+
			"jobs since and where it stands now is unrelated to where that bin went", got)
	}
	note := binNote(t, db, bin.ID)
	if !strings.Contains(note, "picked up over") {
		t.Errorf("note = %q, want the pickup age named", note)
	}
	if strings.Contains(note, "x=") {
		t.Errorf("note %q carries the robot's coordinates — the sentence beside them says "+
			"that position no longer describes this bin, and a pin nobody should walk to "+
			"is worse than no pin", note)
	}
}

// A FRESH CANCEL IS UNAFFECTED — the ordinary case must still place.
func TestBranchA_FreshPickupStillPlaces(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newUnstartedEngine(t, db, simulator.New())

	dest := &nodes.Node{Name: "SMN_027", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(dest), "create dest")
	testdb.SeedScenePoint(t, db, "Area-01", "SMN_027", "GeneralLocation", "AP227")

	bin, ord := seedStranded(t, db, "AMR-FRESH")
	cacheRobot(eng, atPoint("AMR-FRESH", "AP227", -2.2, -18.7))
	eng.inferStrandedTransitBin(ord.ID)

	if got := binNodeName(t, db, bin.ID); got != "SMN_027" {
		t.Errorf("bin is at %q, want SMN_027 — a cancel seconds after the pickup is the "+
			"case this whole path exists for", got)
	}
}

// TestBranchA_MissingPickupRowFailsClosed pins that a bin with no pickup leg
// fails closed and blames no robot: a robot parked at a resolvable node must
// not place it, a loaded deck must not adopt it, and the note must not name
// the robot.
//
// Scar: SPR bin 146 reached _TRANSIT by a hand move, and its note blamed the
// robot whose JackLoad never finished; a bin evicted there before its order
// ran was told it had been picked up over two hours before.
func TestBranchA_MissingPickupRowFailsClosed(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newUnstartedEngine(t, db, simulator.New())

	dest := &nodes.Node{Name: "SMN_028", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(dest), "create dest")
	testdb.SeedScenePoint(t, db, "Area-01", "SMN_028", "GeneralLocation", "AP226")

	parked, parkedOrd := seedStranded(t, db, "AMR-NOPICKUP")
	loaded, loadedOrd := seedStranded(t, db, "AMR-NOPICKUP-LOADED")
	for _, ord := range []*orders.Order{parkedOrd, loadedOrd} {
		_, err := db.DB.Exec(`DELETE FROM mission_events WHERE order_id=$1`, ord.ID)
		testutil.MustNoErr(t, err, "remove the pickup leg")
	}

	cacheRobot(eng, atPoint("AMR-NOPICKUP", "AP226", -3.5, -18.6))
	cacheRobot(eng, loadedDeck("AMR-NOPICKUP-LOADED"))
	eng.inferStrandedTransitBin(parkedOrd.ID)
	eng.inferStrandedTransitBin(loadedOrd.ID)

	for _, c := range []struct {
		bin   *bins.Bin
		ord   *orders.Order
		robot string
	}{{parked, parkedOrd, "AMR-NOPICKUP"}, {loaded, loadedOrd, "AMR-NOPICKUP-LOADED"}} {
		if got := binNodeName(t, db, c.bin.ID); got != "_TRANSIT" {
			t.Errorf("%s: bin moved to %q with no record of ever being picked up", c.robot, got)
		}
		note := binNote(t, db, c.bin.ID)
		if want := fmt.Sprintf("no robot pickup on record for order %d", c.ord.ID); !strings.Contains(note, want) {
			t.Errorf("%s: note = %q, want it to say %q", c.robot, note, want)
		}
		if strings.Contains(note, c.robot) {
			t.Errorf("note %q names %s, a robot that never touched this bin", note, c.robot)
		}
	}
}

// THE FIRST NOTE OF AN EPISODE IS KEPT. The sweep crosses the pickup window
// while the terminal window is still open, and it used to replace a note
// written while the robot's position still meant something with one saying it
// no longer does (SPR bins 24, 32, 147).
func TestBranchA_AgeDoesNotOverwriteTheEpisodesFirstNote(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newUnstartedEngine(t, db, simulator.New())

	bin, ord := seedStranded(t, db, "AMR-KEEP")
	pickupOrderAt(t, db, ord, clock.Now().UTC().Add(-time.Hour))
	cacheRobot(eng, atPoint("AMR-KEEP", "PP-NOWHERE", 1.06, 29.58))
	eng.inferStrandedTransitBin(ord.ID)
	first := binNote(t, db, bin.ID)
	if !strings.Contains(first, "PP-NOWHERE") {
		t.Fatalf("setup: first note = %q, want the robot's point", first)
	}

	// Time passes: the pickup is now older than the window.
	pickupOrderAt(t, db, ord, clock.Now().UTC().Add(-3*time.Hour))
	eng.inferStrandedTransitBin(ord.ID)
	if got := binNote(t, db, bin.ID); got != first {
		t.Errorf("note was overwritten: %q -> %q", first, got)
	}
}

// BRANCH B IGNORES PICKUP AGE. The jack is the jack: a deck that reports empty
// has set its bin down, however long the bin has been riding.
func TestCarriedBin_PickupAgeDoesNotGateTheJackWatch(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newUnstartedEngine(t, db, simulator.New())

	dest := &nodes.Node{Name: "SMN_029", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(dest), "create dest")
	testdb.SeedScenePoint(t, db, "Area-01", "SMN_029", "GeneralLocation", "AP228")

	bin, ord := seedStranded(t, db, "AMR-LONGRIDE")
	cacheRobot(eng, loadedDeck("AMR-LONGRIDE"))
	eng.inferStrandedTransitBin(ord.ID)
	if got := binNodeName(t, db, bin.ID); got != "_ROBOT:AMR-LONGRIDE" {
		t.Fatalf("setup: bin is at %q", got)
	}

	// Age both windows well past their limits, then unload.
	strandOrderAt(t, db, ord, clock.Now().UTC().Add(-9*time.Hour))
	pickupOrderAt(t, db, ord, clock.Now().UTC().Add(-9*time.Hour))
	cacheRobot(eng, atPoint("AMR-LONGRIDE", "AP228", -5.0, -18.6))
	eng.sweepCarriedBins()

	if got := binNodeName(t, db, bin.ID); got != "SMN_029" {
		t.Errorf("bin is at %q, want SMN_029 — the watch saw this deck empty, which is a "+
			"fact about NOW whatever the order's age", got)
	}
}

// ── The write, and the log ─────────────────────────────────────────────────

// AN UNCHANGED NOTE WRITES NOTHING. The sweep re-marks every stranded bin every
// two seconds; identical bytes must not bump bins.updated_at, which is
// otherwise the obvious "when did this bin last do something" proxy.
func TestDeclinedBin_UnchangedNoteDoesNotTouchUpdatedAt(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newUnstartedEngine(t, db, simulator.New())

	testdb.SeedScenePoint(t, db, "Area-01", "SMN_030", "GeneralLocation", "AP229")
	testdb.SeedScenePoint(t, db, "Area-01", "CP41", "ChargePoint", "")

	bin, ord := seedStranded(t, db, "AMR-CHURN")
	cacheRobot(eng, loadedDeck("AMR-CHURN"))
	eng.inferStrandedTransitBin(ord.ID)
	cacheRobot(eng, atPoint("AMR-CHURN", "CP41", 3.0, 4.0))
	eng.sweepCarriedBins()

	b, err := db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "get bin")
	first := b.UpdatedAt

	for i := 0; i < 5; i++ {
		eng.sweepCarriedBins()
	}

	b, err = db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "get bin again")
	if !b.UpdatedAt.Equal(first) {
		t.Errorf("updated_at moved from %s to %s across five identical re-marks — the note "+
			"is frozen now, so the write has nothing to say", first, b.UpdatedAt)
	}
}

// The carrier node goes when the bin leaves it, and the frozen sample goes with
// it — neither is allowed to accumulate one row per vehicle that ever carried
// something.
func TestCarriedBin_PlacementDiscardsTheFrozenSampleAndTheCarrierNode(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newUnstartedEngine(t, db, simulator.New())

	dest := &nodes.Node{Name: "SMN_031", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(dest), "create dest")
	testdb.SeedScenePoint(t, db, "Area-01", "SMN_031", "GeneralLocation", "AP230")

	bin, ord := seedStranded(t, db, "AMR-PRUNE")
	cacheRobot(eng, loadedDeck("AMR-PRUNE"))
	eng.inferStrandedTransitBin(ord.ID)
	cacheRobot(eng, atPoint("AMR-PRUNE", "AP230", -7.9, -18.6))
	eng.sweepCarriedBins()

	if got := binNodeName(t, db, bin.ID); got != "SMN_031" {
		t.Fatalf("bin is at %q", got)
	}
	// The frozen sample is discarded by the placement itself; the seen-loaded
	// mark is pruned against the CARRIED LIST, and on the placing tick the bin
	// was still on that list. One more tick is when it goes — which is the
	// point of pruning against the real population rather than by hand.
	eng.sweepCarriedBins()
	eng.dropObsMu.Lock()
	_, frozen := eng.dropObs[bin.ID]
	_, seen := eng.deckSeenLoaded[bin.ID]
	eng.dropObsMu.Unlock()
	if frozen {
		t.Error("the frozen sample outlived the placement it produced")
	}
	if seen {
		t.Error("the seen-loaded mark outlived the bin's time on the deck")
	}
	var n int
	testutil.MustNoErr(t, db.DB.QueryRow(
		`SELECT count(*) FROM nodes WHERE name='_ROBOT:AMR-PRUNE'`).Scan(&n), "count carrier node")
	if n != 0 {
		t.Error("the carrier node survived with no bins on it")
	}
}

// mustBinType creates a bin type and returns its id.
func mustBinType(t *testing.T, db *store.DB, code string) int64 {
	t.Helper()
	bt := &bins.BinType{Code: "PL-" + code, Description: "tote"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "create bin type")
	return bt.ID
}

// TestCarriedBin_TheNoteLeadsWithHowFarFromWhereItWasGoing: the note of a bin
// set down where no spot's name can be read opens with the distance to the spot
// its order was taking it to, the robot and the plant's clock. It gives no
// distance when the scene does not hold that one spot, or the robot never had a
// place, and never names the spot that happens to be nearest.
func TestCarriedBin_TheNoteLeadsWithHowFarFromWhereItWasGoing(t *testing.T) {
	t.Parallel()
	const goingX, goingY = -7.50, -17.79
	cases := []struct {
		name  string
		areas []string // the areas whose scene holds the spot it was going to
		place [2]float64
		lead  func(going string) string
	}{
		{"beside the spot", []string{"Area-01"}, [2]float64{goingX + 0.48, goingY - 0.64},
			func(going string) string { return "set down 0.8 m from " + going + ", where it was going" }},
		{"the scene does not hold the spot", nil, [2]float64{goingX, goingY},
			func(going string) string { return "set down, bound for " + going }},
		{"two areas hold a spot of that name", []string{"Area-01", "Area-02"}, [2]float64{goingX, goingY},
			func(going string) string { return "set down, bound for " + going }},
		{"the robot never had a place", []string{"Area-01"}, [2]float64{},
			func(going string) string { return "set down, bound for " + going }},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			db := testdb.Open(t)
			eng := newUnstartedEngineWith(t, db, simulator.New(), func(cfg *config.Config) { cfg.Timezone = "America/Chicago" })
			robot := fmt.Sprintf("AMR-LEAD%d", i)
			going := "PRESS-" + robot // where seedCarried's order was taking it
			bin := seedCarried(t, db, robot, "")
			for _, area := range c.areas {
				testutil.MustNoErr(t, db.UpsertScenePoint(&scene.Point{AreaName: area, InstanceName: going,
					ClassName: "GeneralLocation", PosX: goingX, PosY: goingY, PropertiesJSON: "[]"}), "the spot")
			}
			testutil.MustNoErr(t, db.UpsertScenePoint(&scene.Point{AreaName: "Area-01", InstanceName: "NEAREST",
				ClassName: "GeneralLocation", PosX: c.place[0], PosY: c.place[1], PropertiesJSON: "[]"}), "a nearer spot")

			at := time.Date(2026, 12, 23, 7, 12, 0, 0, time.UTC)
			eng.placeInferred(bin.ID, robot, observeDrop(robot, atPoint(robot, "", c.place[0], c.place[1]), at), true)

			note := binNote(t, db, bin.ID)
			if want := c.lead(going) + "; " + robot + ", Dec 23 at 01:12 CST; "; !strings.HasPrefix(note, want) {
				t.Errorf("note %q, want it to open with %q", note, want)
			}
			if strings.Contains(note, "NEAREST") {
				t.Errorf("note %q names the nearest spot, which is no evidence", note)
			}
		})
	}
}

// TestStrandedBin_IsNeverBookedAtTheRobotsLastStation: a robot that sets a bin
// down away from any spot names no point, and still gives the last one it
// passed: with none on its way, the spot it lifted the bin from. A robot on a
// spot always names it, so the bin is lost, with the note, whether Core saw it
// come down or finds the deck empty after its order.
func TestStrandedBin_IsNeverBookedAtTheRobotsLastStation(t *testing.T) {
	t.Parallel()
	for _, watched := range []bool{true, false} {
		t.Run(fmt.Sprintf("watched=%v", watched), func(t *testing.T) {
			t.Parallel()
			db := testdb.Open(t)
			eng := newUnstartedEngine(t, db, simulator.New())
			testutil.MustNoErr(t, db.CreateNode(&nodes.Node{Name: "MKT-LIFTED", Enabled: true}), "the spot it was lifted from")
			bin, ord := seedStranded(t, db, "AMR-BESIDE")
			down := atPoint("AMR-BESIDE", "", 12.5, 3.25)
			down.LastStation = "MKT-LIFTED"
			if watched {
				cacheRobot(eng, loadedDeck("AMR-BESIDE"))
				eng.inferStrandedTransitBin(ord.ID)
				cacheRobot(eng, down)
				eng.sweepCarriedBins()
			} else {
				cacheRobot(eng, down)
				eng.inferStrandedTransitBin(ord.ID)
			}
			if got := binNodeName(t, db, bin.ID); got != "_TRANSIT" {
				t.Errorf("the bin is booked at %q, a spot its robot had left", got)
			}
			if note := binNote(t, db, bin.ID); !strings.Contains(note, "reported no station") || !strings.Contains(note, "x=12.50 y=3.25") {
				t.Errorf("the note reads %q, want that it named no station, and where it stood", note)
			}
		})
	}
}
