//go:build docker

package registry_test

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/registry"
)

// enrolled enrolls a station under uid: Register refuses a uid nobody enrolled.
func enrolled(t *testing.T, db *store.DB, uid string) {
	t.Helper()
	if _, err := registry.Enroll(db.DB, uid, ""); err != nil {
		t.Fatalf("Enroll %s: %v", uid, err)
	}
}

// ── No statement both creates and mutates a station row ─────────────────────

// TestCoverage_Register_UnknownStationIsRefusedAndWritesNothing pins that
// Register cannot create a station: an unknown uid is refused and no row
// appears. It asserts both, since the error alone would pass a statement that
// inserted and then complained.
//
// Scar: one upsert (INSERT ... ON CONFLICT(station_id) DO UPDATE) created and
// mutated a station from a name the Edge supplied, so two Pis configured with
// one name took turns owning one row, and `hostname = excluded.hostname`
// erased the evidence there had been two.
func TestCoverage_Register_UnknownStationIsRefusedAndWritesNothing(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	_, err := registry.Register(db.DB, "stn-never-enrolled", "some-pi", "inst-1", "v1", "", sql.NullInt64{})
	if !errors.Is(err, registry.ErrUnknownStation) {
		t.Fatalf("Register on an unenrolled uid: err = %v, want ErrUnknownStation", err)
	}
	edges, err := registry.List(db.DB)
	testutil.MustNoErr(t, err, "List")
	if len(edges) != 0 {
		t.Fatalf("a refused register created %d row(s) — the whole guard is that it CANNOT", len(edges))
	}
}

// TestCoverage_UpdateHeartbeat_UnknownStationIsRefusedAndWritesNothing pins the
// heartbeat's half of the same rule: an unknown uid is found=false and writes
// no row. A heartbeat that upserted would bring a machine refused at Register
// in on its next heartbeat anyway, with no hostname or version on the row.
func TestCoverage_UpdateHeartbeat_UnknownStationIsRefusedAndWritesNothing(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	_, found, err := registry.UpdateHeartbeat(db.DB, "stn-never-enrolled-hb", "", nil, 0, nil)
	testutil.MustNoErr(t, err, "UpdateHeartbeat")
	if found {
		t.Error("UpdateHeartbeat reported found=true for a station that was never enrolled")
	}
	edges, _ := registry.List(db.DB)
	if len(edges) != 0 {
		t.Fatalf("a heartbeat from an unenrolled station created %d row(s), want 0", len(edges))
	}
}

// TestCoverage_Enroll_MintsOnceAndRefusesTheSecond: enrolling mints, so a
// second enroll of one uid is ErrAlreadyEnrolled. Made idempotent, it would
// quietly re-mint an identity that has history hanging off it.
func TestCoverage_Enroll_MintsOnceAndRefusesTheSecond(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	uid, err := registry.NewStationUID()
	testutil.MustNoErr(t, err, "NewStationUID")
	e, err := registry.Enroll(db.DB, uid, "SPRINGFIELD / EDGE-2")
	testutil.MustNoErr(t, err, "Enroll")
	if e.StationUID != uid {
		t.Errorf("station_uid = %q, want %q", e.StationUID, uid)
	}
	if e.DisplayName != "SPRINGFIELD / EDGE-2" {
		t.Errorf("display_name = %q, want the operator's string", e.DisplayName)
	}
	if e.Status != "enrolled" {
		t.Errorf("status = %q, want enrolled — an enrolled station has not claimed to be up yet", e.Status)
	}

	if _, err := registry.Enroll(db.DB, uid, "someone else"); !errors.Is(err, registry.ErrAlreadyEnrolled) {
		t.Fatalf("second Enroll of the same uid: err = %v, want ErrAlreadyEnrolled", err)
	}
	got, err := registry.GetByUID(db.DB, uid)
	testutil.MustNoErr(t, err, "GetByUID")
	if got.DisplayName != "SPRINGFIELD / EDGE-2" {
		t.Errorf("display_name = %q — a refused enroll must not have edited the incumbent", got.DisplayName)
	}
}

// TestCoverage_SetDisplayName_RenamesNothingThatIsKeyed pins that a rename
// moves the display name and not the uid or the routing address.
//
// Scar: when the display name and the identity were one column, relabelling a
// station rewrote a key under orders, mission_telemetry, outbox, node_stations,
// cell_targets and the Edge's own backup manifest.
func TestCoverage_SetDisplayName_RenamesNothingThatIsKeyed(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	enrolled(t, db, "stn-rename")

	ok, err := registry.SetDisplayName(db.DB, "stn-rename", "LINE 4 / WELD")
	testutil.MustNoErr(t, err, "SetDisplayName")
	if !ok {
		t.Fatal("SetDisplayName reported no matching station")
	}
	e, err := registry.GetByUID(db.DB, "stn-rename")
	testutil.MustNoErr(t, err, "GetByUID")
	if e.DisplayName != "LINE 4 / WELD" {
		t.Errorf("display_name = %q, want LINE 4 / WELD", e.DisplayName)
	}
	if e.StationUID != "stn-rename" {
		t.Errorf("rename moved the identity: uid=%q, want stn-rename", e.StationUID)
	}
}

// ── The hostname detector ────────────────────────────────────────────────────

// TestCoverage_RegisterEdge_UpdatesAndKeepsTheFirstBinding pins that a register
// from a second hostname still writes the row and reports a Conflict, while
// bound_hostname keeps the first. A detector, not a gate: the two machines
// alternate, so refusing "the one that recurred" would refuse each in turn;
// the Edge gates nothing on registering, so a refusal would change what Core
// records, not what the second Pi does; and it would cost a replaced Pi the
// demand-registry and cell-catalog re-derive a register brings.
func TestCoverage_RegisterEdge_UpdatesAndKeepsTheFirstBinding(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	enrolled(t, db, "stn-line-1")

	conflict, err := registry.Register(db.DB, "stn-line-1", "host-a", "inst-a", "v1.0.0", "", sql.NullInt64{})
	testutil.MustNoErr(t, err, "Register initial")
	if conflict != nil {
		t.Fatalf("first register reported a conflict: %s", conflict)
	}
	e, err := registry.GetByUID(db.DB, "stn-line-1")
	testutil.MustNoErr(t, err, "GetByUID")
	if e.Hostname != "host-a" {
		t.Errorf("hostname = %q, want host-a", e.Hostname)
	}
	if e.Version != "v1.0.0" {
		t.Errorf("version = %q, want v1.0.0", e.Version)
	}
	if e.Status != "active" {
		t.Errorf("status = %q, want active", e.Status)
	}

	// A different hostname on the same station is the duplicate-edge case: the
	// update lands, the register reports it and the first hostname survives.
	conflict, err = registry.Register(db.DB, "stn-line-1", "host-b", "inst-b", "v2.0.0", "", sql.NullInt64{})
	testutil.MustNoErr(t, err, "Register update")
	if conflict == nil {
		t.Fatal("second register from host-b on host-a's station reported NO conflict — " +
			"this is the shape that has to be impossible to miss")
	}
	if conflict.Bound != "host-a" || conflict.Claimant != "host-b" || conflict.Count != 1 {
		t.Errorf("conflict = {bound:%q claimant:%q count:%d}, want {host-a host-b 1}",
			conflict.Bound, conflict.Claimant, conflict.Count)
	}
	e2, _ := registry.GetByUID(db.DB, "stn-line-1")
	if e2.Hostname != "host-b" {
		t.Errorf("hostname after update = %q, want host-b", e2.Hostname)
	}
	if e2.Version != "v2.0.0" {
		t.Errorf("version after update = %q, want v2.0.0", e2.Version)
	}
	// hostname is last-seen and is overwritten; bound_hostname is not.
	if e2.BoundHostname != "host-a" {
		t.Errorf("bound_hostname = %q, want host-a — the first claimant must survive the overwrite",
			e2.BoundHostname)
	}
	if e2.ConflictHostname != "host-b" || e2.ConflictCount != 1 {
		t.Errorf("conflict row = {%q, %d}, want {host-b, 1}", e2.ConflictHostname, e2.ConflictCount)
	}
	if e2.ConflictAt == nil {
		t.Error("conflict_at is NULL after a conflicting register")
	}
}

// TestCoverage_Register_SameHostnameNeverConflicts is the false-positive guard,
// the one that catches an inverted predicate. A station's normal life is many
// registers from one machine (every Edge restart, every Core-requested
// re-registration); if those fired the alarm it would be worthless at once.
func TestCoverage_Register_SameHostnameNeverConflicts(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	enrolled(t, db, "stn-same")

	for i := range 5 {
		c, err := registry.Register(db.DB, "stn-same", "the-pi", "the-instance", "v1", "", sql.NullInt64{})
		if err != nil {
			t.Fatalf("Register %d: %v", i, err)
		}
		if c != nil {
			t.Fatalf("register %d from the same hostname reported a conflict: %s", i, c)
		}
	}
	e, _ := registry.GetByUID(db.DB, "stn-same")
	if e.BoundHostname != "the-pi" || e.ConflictCount != 0 {
		t.Errorf("after 5 clean registers: bound=%q count=%d, want the-pi/0",
			e.BoundHostname, e.ConflictCount)
	}
	if e.ConflictAt != nil {
		t.Error("conflict_at set with no conflict")
	}
}

// TestCoverage_Register_EmptyHostnameNeitherClaimsNorConflicts pins the
// unknown-hostname case.
//
// The Edge builds its register payload with `hostname, _ := os.Hostname()`
// (messaging/heartbeat.go), discarding the error — so a failure there sends "".
// An empty hostname is "I could not tell you", and it must not read either as a
// second machine (false alarm) or as a binding (which would then make the REAL
// hostname look like the intruder on the next register).
func TestCoverage_Register_EmptyHostnameNeitherClaimsNorConflicts(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	enrolled(t, db, "stn-anon")

	if _, err := registry.Register(db.DB, "stn-anon", "", "", "v1", "", sql.NullInt64{}); err != nil {
		t.Fatalf("Register with empty hostname: %v", err)
	}
	e, _ := registry.GetByUID(db.DB, "stn-anon")
	if e.BoundHostname != "" {
		t.Errorf("bound_hostname = %q after an empty-hostname register, want empty", e.BoundHostname)
	}

	// The real hostname arrives and claims the unbound station — cleanly.
	c, err := registry.Register(db.DB, "stn-anon", "real-pi", "", "v1", "", sql.NullInt64{})
	testutil.MustNoErr(t, err, "Register with real hostname")
	if c != nil {
		t.Fatalf("claiming an unbound station reported a conflict: %s", c)
	}

	// And a later empty-hostname register does not accuse the bound machine.
	c, err = registry.Register(db.DB, "stn-anon", "", "", "v1", "", sql.NullInt64{})
	testutil.MustNoErr(t, err, "Register with empty hostname after binding")
	if c != nil {
		t.Fatalf("empty hostname reported as a conflicting machine: %s", c)
	}
	e, _ = registry.GetByUID(db.DB, "stn-anon")
	if e.BoundHostname != "real-pi" || e.ConflictCount != 0 {
		t.Errorf("bound=%q count=%d, want real-pi/0", e.BoundHostname, e.ConflictCount)
	}
}

// TestCoverage_Register_ConflictCountDistinguishesFlapFromMove is the reason
// there is a COUNT and not a boolean.
//
// Two live Pis and one replaced Pi both produce "a different hostname
// registered". What separates them is what happens NEXT: two live machines keep
// taking turns, so the count keeps climbing; a replaced machine registers as
// itself from then on, so the count stops.
func TestCoverage_Register_ConflictCountDistinguishesFlapFromMove(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	enrolled(t, db, "stn-dup")

	if _, err := registry.Register(db.DB, "stn-dup", "pi-one", "inst-one", "v1", "", sql.NullInt64{}); err != nil {
		t.Fatalf("bind pi-one: %v", err)
	}
	// Two machines alternating, exactly as two edges sharing one uid do.
	for i := range 3 {
		c, err := registry.Register(db.DB, "stn-dup", "pi-two", "inst-two", "v1", "", sql.NullInt64{})
		if err != nil {
			t.Fatalf("pi-two register %d: %v", i, err)
		}
		if c == nil {
			t.Fatalf("pi-two register %d reported no conflict", i)
		}
		if _, err := registry.Register(db.DB, "stn-dup", "pi-one", "inst-one", "v1", "", sql.NullInt64{}); err != nil {
			t.Fatalf("pi-one register %d: %v", i, err)
		}
	}
	e, _ := registry.GetByUID(db.DB, "stn-dup")
	// SIX, not three, and the number is worth stating rather than fitting to.
	// After the first alternation every register is BOTH a hostname mismatch
	// and an instance recurrence; the two arms of the OR are one increment, so
	// each of the six registers after the initial bind counts once. Six is the
	// honest count of "registers that were evidence of two machines".
	if e.ConflictCount != 6 {
		t.Errorf("conflict_count = %d after 3 alternations, want 6", e.ConflictCount)
	}
	if e.BoundHostname != "pi-one" {
		t.Errorf("bound_hostname = %q, want pi-one — the binding must not drift", e.BoundHostname)
	}
}

// ── The binding lease: the case the hostname check cannot see ───────────────

// TestCoverage_Register_InstanceRecurrenceCatchesTheSDCardClone pins the
// instance detector on the case the hostname check cannot see: two Pis
// flashed from one SD image share a hostname and the uid baked into it. The
// instance is drawn per process, so the three cases separate:
//
//	one Pi restarting     → X, Y, Z — every value brand new
//	one Pi re-registering → X, X, X — reconnects reuse the value it holds
//	two clones alive      → A, B, A — a displaced instance comes back
//
// Only the third recurs. The fixture holds the hostname constant, so only the
// instance differs.
func TestCoverage_Register_InstanceRecurrenceCatchesTheSDCardClone(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	enrolled(t, db, "stn-clone")

	const sameHost = "shingo-edge" // one image, one hostname, two machines

	if c, err := registry.Register(db.DB, "stn-clone", sameHost, "inst-A", "v1", "", sql.NullInt64{}); err != nil || c != nil {
		t.Fatalf("clone A first register: c=%v err=%v", c, err)
	}
	// Clone B comes up. Its instance has never been seen, which is
	// indistinguishable from A having restarted — so this must NOT alarm.
	if c, err := registry.Register(db.DB, "stn-clone", sameHost, "inst-B", "v1", "", sql.NullInt64{}); err != nil || c != nil {
		t.Fatalf("clone B first register alarmed, but a fresh instance is also what a "+
			"restart looks like: c=%v err=%v", c, err)
	}
	// A registers again — from a process B already displaced. A single machine
	// cannot produce this: a reboot draws a value it has never used, and a live
	// process reuses the one it holds.
	c, err := registry.Register(db.DB, "stn-clone", sameHost, "inst-A", "v1", "", sql.NullInt64{})
	testutil.MustNoErr(t, err, "clone A second register")
	if c == nil {
		t.Fatal("a displaced instance came back and nothing fired — this is the SD-card clone, " +
			"and the hostname check is blind to it by construction")
	}
	if c.Kind != "instance" {
		t.Errorf("conflict kind = %q, want instance (the hostnames are identical here)", c.Kind)
	}
	e, _ := registry.GetByUID(db.DB, "stn-clone")
	if e.ConflictCount != 1 || e.ConflictAt == nil {
		t.Errorf("persisted conflict = {count:%d at:%v}, want {1, set} — a journal rotates, "+
			"'has this ever happened here' must be answerable in SQL", e.ConflictCount, e.ConflictAt)
	}
}

// TestCoverage_Register_RestartsNeverRecur is the instance detector's
// false-positive guard: every Edge restart draws a new instance, and the lease
// moves silently on it, so an alarm does not fire on every deploy.
func TestCoverage_Register_RestartsNeverRecur(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	enrolled(t, db, "stn-restart")

	for _, inst := range []string{"boot-1", "boot-2", "boot-3", "boot-4"} {
		c, err := registry.Register(db.DB, "stn-restart", "the-pi", inst, "v1", "", sql.NullInt64{})
		if err != nil {
			t.Fatalf("register %s: %v", inst, err)
		}
		if c != nil {
			t.Fatalf("restart %s reported a conflict: %s", inst, c)
		}
		// A reconnect inside the same process reuses the instance — also clean.
		if c, err := registry.Register(db.DB, "stn-restart", "the-pi", inst, "v1", "", sql.NullInt64{}); err != nil || c != nil {
			t.Fatalf("reconnect within %s: c=%v err=%v", inst, c, err)
		}
	}
	e, _ := registry.GetByUID(db.DB, "stn-restart")
	if e.ConflictCount != 0 {
		t.Errorf("conflict_count = %d after four clean restarts, want 0", e.ConflictCount)
	}
	if e.BoundInstance != "boot-4" {
		t.Errorf("bound_instance = %q, want boot-4 — the lease follows the live process", e.BoundInstance)
	}
	if e.BoundAt == nil {
		t.Error("bound_at is NULL after the lease moved")
	}
}

// TestCoverage_Register_EmptyInstanceIsNeverJudged: an older Edge sends no
// instance (the field is omitempty) and a failed rand.Read sends "". Both mean
// "cannot judge" and neither takes the lease, which would make the real
// instance look like the intruder on the next register.
func TestCoverage_Register_EmptyInstanceIsNeverJudged(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	enrolled(t, db, "stn-legacy")

	if c, err := registry.Register(db.DB, "stn-legacy", "old-pi", "inst-real", "v1", "", sql.NullInt64{}); err != nil || c != nil {
		t.Fatalf("bind: c=%v err=%v", c, err)
	}
	// An old edge (or a failed draw) registers with no instance.
	if c, err := registry.Register(db.DB, "stn-legacy", "old-pi", "", "v1", "", sql.NullInt64{}); err != nil || c != nil {
		t.Fatalf("empty instance judged: c=%v err=%v", c, err)
	}
	e, _ := registry.GetByUID(db.DB, "stn-legacy")
	if e.BoundInstance != "inst-real" {
		t.Errorf("bound_instance = %q — an empty instance must not take the lease", e.BoundInstance)
	}
	// And the real one comes back without looking like an intruder.
	if c, err := registry.Register(db.DB, "stn-legacy", "old-pi", "inst-real", "v1", "", sql.NullInt64{}); err != nil || c != nil {
		t.Fatalf("the real instance was accused after an empty one: c=%v err=%v", c, err)
	}
}

// TestCoverage_Rebind_ClearsTheAlarmAndMovesTheBinding: after a box replacement
// bound_hostname names the dead machine and every register mismatches, so
// Rebind moves the binding and clears the conflict record and prev_instance,
// and the next register from the new box is quiet.
func TestCoverage_Rebind_ClearsTheAlarmAndMovesTheBinding(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	enrolled(t, db, "stn-swap")

	registry.Register(db.DB, "stn-swap", "old-pi", "inst-old", "v1", "", sql.NullInt64{}) //nolint:errcheck // fixture
	if _, err := registry.Register(db.DB, "stn-swap", "new-pi", "inst-new", "v1", "", sql.NullInt64{}); err != nil {
		t.Fatalf("register new-pi: %v", err)
	}

	ok, err := registry.Rebind(db.DB, "stn-swap", "new-pi")
	testutil.MustNoErr(t, err, "Rebind")
	if !ok {
		t.Fatal("Rebind reported no matching station")
	}

	e, _ := registry.GetByUID(db.DB, "stn-swap")
	if e.BoundHostname != "new-pi" {
		t.Errorf("bound_hostname = %q after rebind, want new-pi", e.BoundHostname)
	}
	if e.ConflictCount != 0 || e.ConflictHostname != "" || e.ConflictAt != nil {
		t.Errorf("conflict record not cleared: {%q, %d, %v}",
			e.ConflictHostname, e.ConflictCount, e.ConflictAt)
	}
	// prev_instance is cleared too, or the recurrence detector would be armed
	// against the one machine left.
	if e.PrevInstance != "" {
		t.Errorf("prev_instance = %q after rebind, want empty", e.PrevInstance)
	}

	// And the alarm stays quiet from here.
	c, err := registry.Register(db.DB, "stn-swap", "new-pi", "inst-new", "v1", "", sql.NullInt64{})
	testutil.MustNoErr(t, err, "register after rebind")
	if c != nil {
		t.Fatalf("register from the rebound host still conflicts: %s", c)
	}

	// Rebinding a station that does not exist reports so rather than creating
	// one: this is a correction to an existing binding, never an enrollment.
	ok, err = registry.Rebind(db.DB, "stn-nonexistent", "whatever")
	testutil.MustNoErr(t, err, "Rebind unknown station")
	if ok {
		t.Error("Rebind reported success for a station that does not exist")
	}
}

func TestCoverage_UpdateHeartbeat_FoundThenNewer(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	enrolled(t, db, "stn-fresh")

	name, found, err := registry.UpdateHeartbeat(db.DB, "stn-fresh", "", nil, 0, nil)
	testutil.MustNoErr(t, err, "UpdateHeartbeat first")
	if !found {
		t.Fatal("heartbeat for an ENROLLED station reported found=false")
	}
	// Enroll with no name names the station by its uid; the heartbeat reads it back.
	if name != "stn-fresh" {
		t.Errorf("UpdateHeartbeat read back display_name %q, want the enrolled name %q", name, "stn-fresh")
	}
	e, _ := registry.GetByUID(db.DB, "stn-fresh")
	if e.LastHeartbeat == nil {
		t.Fatal("last_heartbeat should be set")
	}
	firstBeat := e.LastHeartbeat
	// The second heartbeat must record a later timestamp.
	time.Sleep(10 * time.Millisecond)
	if _, _, err := registry.UpdateHeartbeat(db.DB, "stn-fresh", "", nil, 0, nil); err != nil {
		t.Fatalf("UpdateHeartbeat second: %v", err)
	}
	e2, _ := registry.GetByUID(db.DB, "stn-fresh")
	if e2.LastHeartbeat != nil && firstBeat != nil && !e2.LastHeartbeat.After(*firstBeat) {
		t.Errorf("second heartbeat should be newer")
	}
}

// TestCoverage_MarkStaleEdges marks two heartbeating edges stale with no sleep
// and a zero threshold, and a second pass marks none. It rests on transaction
// order: the heartbeats were written by earlier transactions, so their NOW()
// is below the sweep's for every threshold down to zero, with no margin to tune.
//
// Scar: MarkStale took its cutoff from the host's clock against a heartbeat
// stamped on the database's; this test slept 5 ms on a 1 ns threshold and
// failed when its container ran a few milliseconds ahead. At a plant a
// database behind Core's host by the threshold would mark every edge stale on
// every 60-second tick.
func TestCoverage_MarkStaleEdges(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	enrolled(t, db, "stn-stale-1")
	enrolled(t, db, "stn-stale-2")
	registry.Register(db.DB, "stn-stale-1", "h1", "i1", "v", "", sql.NullInt64{}) //nolint:errcheck // fixture
	registry.UpdateHeartbeat(db.DB, "stn-stale-1", "", nil, 0, nil)               //nolint:errcheck // fixture
	registry.Register(db.DB, "stn-stale-2", "h2", "i2", "v", "", sql.NullInt64{}) //nolint:errcheck // fixture
	registry.UpdateHeartbeat(db.DB, "stn-stale-2", "", nil, 0, nil)               //nolint:errcheck // fixture
	stale, err := registry.MarkStale(db.DB, 0)
	testutil.MustNoErr(t, err, "MarkStale")
	if len(stale) != 2 {
		t.Fatalf("stale ids len = %d, want 2", len(stale))
	}
	seen := map[string]bool{}
	for _, s := range stale {
		seen[s] = true
	}
	if !seen["stn-stale-1"] || !seen["stn-stale-2"] {
		t.Errorf("stale ids = %+v, want both", stale)
	}
	for _, uid := range []string{"stn-stale-1", "stn-stale-2"} {
		e, _ := registry.GetByUID(db.DB, uid)
		if e.Status != "stale" {
			t.Errorf("edge %s status = %q, want stale", uid, e.Status)
		}
	}
	again, err := registry.MarkStale(db.DB, 0)
	testutil.MustNoErr(t, err, "MarkStale second")
	if len(again) != 0 {
		t.Errorf("second MarkStale len = %d, want 0", len(again))
	}
}

// TestCoverage_MarkStaleEdges_EnrolledButNeverStartedIsNotStale: a station
// enrolled and not yet stood up carries status 'enrolled' and a NULL heartbeat,
// and the sweep leaves it. A station reported down is one somebody is sent to
// look at, so "stale" is not a cosmetic label.
func TestCoverage_MarkStaleEdges_EnrolledButNeverStartedIsNotStale(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	enrolled(t, db, "stn-not-yet")

	stale, err := registry.MarkStale(db.DB, 0)
	testutil.MustNoErr(t, err, "MarkStale")
	for _, s := range stale {
		if s == "stn-not-yet" {
			t.Fatal("an enrolled-but-never-started station was swept stale")
		}
	}
	e, _ := registry.GetByUID(db.DB, "stn-not-yet")
	if e.Status != "enrolled" {
		t.Errorf("status = %q, want enrolled", e.Status)
	}
}

// TestCoverage_MarkStaleEdges_ThresholdIsHonoured pins that the threshold is a
// bound. The zero-threshold test would pass if MarkStale ignored its argument
// or pgInterval rendered the wrong unit (15 minutes sent as "900
// microseconds" would mark every edge on the first tick). Both timestamps are
// set by the database, so it carries no host clock.
func TestCoverage_MarkStaleEdges_ThresholdIsHonoured(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	enrolled(t, db, "stn-recent")
	enrolled(t, db, "stn-old")
	registry.Register(db.DB, "stn-recent", "h", "i", "v", "", sql.NullInt64{}) //nolint:errcheck // fixture
	registry.Register(db.DB, "stn-old", "h", "i", "v", "", sql.NullInt64{})    //nolint:errcheck // fixture
	if _, err := db.DB.Exec(
		`UPDATE edge_registry SET last_heartbeat = NOW() - interval '10 seconds' WHERE station_uid = 'stn-recent'`,
	); err != nil {
		t.Fatalf("backdate stn-recent: %v", err)
	}
	if _, err := db.DB.Exec(
		`UPDATE edge_registry SET last_heartbeat = NOW() - interval '10 minutes' WHERE station_uid = 'stn-old'`,
	); err != nil {
		t.Fatalf("backdate stn-old: %v", err)
	}

	stale, err := registry.MarkStale(db.DB, 5*time.Minute)
	testutil.MustNoErr(t, err, "MarkStale")
	if len(stale) != 1 || stale[0] != "stn-old" {
		t.Fatalf("stale = %+v, want exactly [stn-old]", stale)
	}
	for uid, want := range map[string]string{"stn-recent": "active", "stn-old": "stale"} {
		e, err := registry.GetByUID(db.DB, uid)
		if err != nil {
			t.Fatalf("GetByUID %s: %v", uid, err)
		}
		if e.Status != want {
			t.Errorf("edge %s status = %q, want %q", uid, e.Status, want)
		}
	}
}

// TestPlacementSeq_ABootMovesItAboveEveryStationsToldStamp: a Core restored to
// placement stamp 10 whose registry holds the told stamps 500 and 80 of two
// stations (edge_registry.placed_seq_high, as their heartbeats left it; a
// third named none) moves the sequence to 500 at boot, before any heartbeat,
// so its first move draws 501: above every told stamp Core has stored. A
// second boot moves nothing. A heartbeat keeps the highest stamp it names and
// never lowers it.
func TestPlacementSeq_ABootMovesItAboveEveryStationsToldStamp(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	storage, line, bp := testdb.SetupTestData(t, db)
	bin := testdb.CreateBinAtNode(t, db, bp.Code, storage.ID, "BIN-TOLD-STAMP")
	for _, uid := range []string{"stn-told-a", "stn-told-b", "stn-told-none"} {
		enrolled(t, db, uid)
	}
	for uid, told := range map[string]int64{"stn-told-a": 500, "stn-told-b": 80} {
		_, _, err := registry.UpdateHeartbeat(db.DB, uid, "", nil, told, nil)
		testutil.MustNoErr(t, err, "a heartbeat naming a told stamp")
	}
	_, _, err := registry.UpdateHeartbeat(db.DB, "stn-told-a", "", nil, 70, nil)
	testutil.MustNoErr(t, err, "a heartbeat naming a lower stamp")
	_, err = db.Exec(`SELECT setval('bin_placement_seq', 10)`)
	testutil.MustNoErr(t, err, "a Core restored to stamp 10")

	high, from, moved, err := db.CatchUpPlacementSeqToStations()
	testutil.MustNoErr(t, err, "the boot's catch-up")
	if high != 500 || from != 10 || !moved {
		t.Errorf("the boot's catch-up: highest told stamp %d, from %d, moved %v; want 500, from 10, moved", high, from, moved)
	}
	_, err = service.NewBinService(db, nil).Move(bin, line.ID)
	testutil.MustNoErr(t, err, "the first move")
	var drawn int64
	testutil.MustNoErr(t, db.QueryRow(`SELECT last_value FROM bin_placement_seq`).Scan(&drawn), "the stamp drawn")
	if drawn != 501 {
		t.Errorf("the first move after the boot drew stamp %d, want 501, above the told stamp 500", drawn)
	}
	if _, _, moved, err := db.CatchUpPlacementSeqToStations(); err != nil || moved {
		t.Errorf("a second boot moved the sequence (%v, %v), want nothing moved", moved, err)
	}
}
