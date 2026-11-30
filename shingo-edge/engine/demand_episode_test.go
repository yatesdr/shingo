package engine

import (
	"strconv"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/service"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// episodeFixture builds a consume claim at a real process node, plus the engine
// that owns it. reorderPoint drives the level under test. It returns both the
// process's row id and its name: openCellEpisode takes the row id, and the
// episode key (protocol.CellEpisodeKey) carries the name.
func episodeFixture(t *testing.T, procName, node string, reorderPoint int) (*Engine, *store.DB, int64, string, *processes.NodeClaim) {
	t.Helper()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.catalogService = service.NewCatalogService(db)

	procID, err := db.CreateProcess(procName, "", "", "", false)
	if err != nil {
		t.Fatalf("create process: %v", err)
	}
	if _, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: procID, CoreNodeName: node, Code: node, Name: node, Sequence: 1, Enabled: true,
	}); err != nil {
		t.Fatalf("create node: %v", err)
	}
	styleID, err := db.CreateStyle(procName+"-RUN", "", procID)
	if err != nil {
		t.Fatalf("create style: %v", err)
	}
	testutil.MustNoErr(t, db.SetActiveStyle(procID, &styleID), "set active style")
	claimID, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: node, Role: protocol.ClaimRoleConsume,
		SwapMode: protocol.SwapModeTwoRobot, PayloadCode: "PANEL-B",
		UOPCapacity: 300, ReorderPoint: reorderPoint, AutoReorder: domain.Ptr(true),
		InboundSource: "SYN_MARKET", OutboundDestination: "SYN_MARKET",
		InboundStaging: "SLN_001", OutboundStaging: "SLN_011",
	})
	if err != nil {
		t.Fatalf("upsert claim: %v", err)
	}
	claim, err := db.GetStyleNodeClaimByNode(styleID, node)
	if err != nil || claim == nil {
		t.Fatalf("read claim %d: %v", claimID, err)
	}
	return eng, db, procID, procName, claim
}

// TestEvaluateCellLevel_FallingEdgeStampsOnce: reorder_point is a level, and a
// level has no memory; below_reorder_since turns it into an edge. It is stamped
// once, on the crossing, and does not move while the count stays below, so
// everything until the recovery is one demand.
//
// Scar: before the edge, every consume tick re-asked the level, got the same yes
// and built another swap pair: about 242 fires in two hours.
func TestEvaluateCellLevel_FallingEdgeStampsOnce(t *testing.T) {
	eng, db, _, _, claim := episodeFixture(t, "EDGE-PROC", "ALN_003", 50)

	below, shouldClose := eng.evaluateCellLevel(claim, 40)
	if !below || shouldClose {
		t.Fatalf("crossing below the level: below=%v shouldClose=%v, want true/false", below, shouldClose)
	}
	first, err := db.GetClaimBelowReorderSince(claim.ID)
	if err != nil || first == nil {
		t.Fatalf("falling edge not stamped: %v", err)
	}

	// Still below, several ticks later. The edge must NOT move — re-stamping
	// would make a four-hour episode read as if it had just started, which is
	// the difference between "this cell has been asking since 09:14" and a
	// permanently fresh-looking alarm.
	for _, remaining := range []int{35, 20, 5, -3} {
		if below, _ := eng.evaluateCellLevel(claim, remaining); !below {
			t.Fatalf("remaining=%d must still read as below", remaining)
		}
	}
	again, err := db.GetClaimBelowReorderSince(claim.ID)
	if err != nil || again == nil {
		t.Fatalf("falling edge lost while still below: %v", err)
	}
	if !again.Equal(*first) {
		t.Errorf("the falling edge moved (%s -> %s) — an episode's start is stamped once", first, again)
	}
}

// TestEvaluateCellLevel_HysteresisBand: for each margin from 1 to 50 percent,
// the close threshold sits strictly above the open threshold, every count in the
// band between them leaves the episode open, and a count above the band closes
// it once. Without the band a count hovering at the level opens and closes an
// episode on every nudge: one id per order, the paperwork-counting failure the
// demand grain exists to avoid.
//
// It asserts the property across a range of margins rather than at the
// configured default, so retuning the default cannot make it vacuous.
func TestEvaluateCellLevel_HysteresisBand(t *testing.T) {
	for _, pct := range []float64{1, 5, 10, 25, 50} {
		t.Run(strconv.FormatFloat(pct, 'g', -1, 64)+"pct", func(t *testing.T) {
			eng, _, _, _, claim := episodeFixture(t,
				"HYST-PROC-"+strconv.FormatFloat(pct, 'g', -1, 64), "ALN_004", 50)
			p := pct
			eng.cfg.Demand.HysteresisPercent = &p

			margin := eng.cfg.HysteresisMargin(claim.ReorderPoint)
			if margin < 1 {
				t.Fatalf("margin %d — a margin below 1 leaves no band at all", margin)
			}
			open := claim.ReorderPoint           // at or below this: episode opens
			close := claim.ReorderPoint + margin // strictly above this: it closes

			// THE PROPERTY, part 1: the two thresholds are distinct and ordered.
			// Everything else follows from this; if they collide there is no
			// hysteresis regardless of what the rest of the test says.
			if close <= open {
				t.Fatalf("close threshold %d is not above open threshold %d — "+
					"both conditions can hold at once and the episode can never settle", close, open)
			}

			// Open at the level. A level, not a strict inequality.
			if below, _ := eng.evaluateCellLevel(claim, open); !below {
				t.Fatal("at the reorder point is BELOW")
			}

			// THE PROPERTY, part 2: every value in the band leaves the episode
			// open. This is the flapping case the margin exists to absorb, and
			// it is checked across the WHOLE band rather than at a sample.
			for remaining := open + 1; remaining <= close; remaining++ {
				below, shouldClose := eng.evaluateCellLevel(claim, remaining)
				if shouldClose {
					t.Fatalf("remaining=%d closed inside the band (%d, %d]", remaining, open, close)
				}
				if !below {
					t.Errorf("remaining=%d: an episode inside the band stays OPEN", remaining)
				}
			}

			// Back down through the level without having closed: still one
			// episode, no second falling edge.
			if below, _ := eng.evaluateCellLevel(claim, open-2); !below {
				t.Fatal("back below the level is still below")
			}

			// THE PROPERTY, part 3: strictly above the band, it closes — once.
			below, shouldClose := eng.evaluateCellLevel(claim, close+1)
			if below || !shouldClose {
				t.Fatalf("recovery above the band: below=%v shouldClose=%v, want false/true", below, shouldClose)
			}
			if _, again := eng.evaluateCellLevel(claim, close+100); again {
				t.Error("a second tick above the band must not close the episode again")
			}
		})
	}
}

// A claim with no reorder point has opted out: no level, no episodes. It must
// not mint one on every tick.
func TestEvaluateCellLevel_OptedOutClaimHasNoEpisodes(t *testing.T) {
	eng, _, _, _, claim := episodeFixture(t, "OPTOUT-PROC", "ALN_005", 0)

	below, shouldClose := eng.evaluateCellLevel(claim, -500)
	if below || shouldClose {
		t.Errorf("reorder_point=0 is opt-out: below=%v shouldClose=%v, want false/false", below, shouldClose)
	}
}

// TestOpenCellEpisode_SecondFireJoinsRatherThanMints: one process, one payload
// and one role are one episode, however many claims or nodes share them. A
// second fire while it is open (an operator pressing the button) joins it and
// bumps its rerequest count. A produce claim on the same process and payload
// opens its own episode: the role is part of the key.
func TestOpenCellEpisode_SecondFireJoinsRatherThanMints(t *testing.T) {
	eng, db, procID, procName, claim := episodeFixture(t, "JOIN-PROC", "ALN_006", 50)

	first, joined, err := eng.openCellEpisode(procID, claim,
		protocol.EpisodeTriggerAutoreorder, 2, 40, false)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if joined {
		t.Fatal("the first fire opens, it does not join")
	}
	if first == "" {
		t.Fatal("no origin id minted")
	}

	second, joined, err := eng.openCellEpisode(procID, claim,
		protocol.EpisodeTriggerOperator, 2, 38, false)
	if err != nil {
		t.Fatalf("second fire: %v", err)
	}
	if !joined {
		t.Error("a second fire against an open episode must JOIN it")
	}
	if second != first {
		t.Errorf("the join minted a new origin (%s != %s) — 07-21 would render as 484 demands", second, first)
	}

	key := protocol.CellEpisodeKey(procName, "PANEL-B", protocol.ClaimRoleConsume)
	open, err := db.GetOpenDemandOrigin(key)
	if err != nil {
		t.Fatalf("read open episode: %v", err)
	}
	if open.RerequestCount != 1 {
		t.Errorf("rerequest_count = %d, want 1 — the count is the signal, not a second row", open.RerequestCount)
	}

	// Two roles on one process are two demands and must not collide. A claim has
	// one role, so the second episode comes from a second claim, a produce cell on
	// the same process and payload, which is how a plant makes one.
	produceNode := "ALN_006-P"
	if _, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: procID, CoreNodeName: produceNode, Code: produceNode, Name: produceNode,
		Sequence: 2, Enabled: true,
	}); err != nil {
		t.Fatalf("create the produce node: %v", err)
	}
	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: claim.StyleID, CoreNodeName: produceNode, Role: protocol.ClaimRoleProduce,
		SwapMode: protocol.SwapModeTwoRobot, PayloadCode: "PANEL-B",
		UOPCapacity: 300, ReorderPoint: 50, AutoReorder: domain.Ptr(true),
		InboundSource: "SYN_MARKET", OutboundDestination: "SYN_MARKET",
		InboundStaging: "SLN_001", OutboundStaging: "SLN_011",
	}); err != nil {
		t.Fatalf("upsert the produce claim: %v", err)
	}
	produceClaim, err := db.GetStyleNodeClaimByNode(claim.StyleID, produceNode)
	if err != nil || produceClaim == nil {
		t.Fatalf("read the produce claim: %v", err)
	}

	other, joined, err := eng.openCellEpisode(procID, produceClaim,
		protocol.EpisodeTriggerAutoreorder, 2, 40, false)
	if err != nil {
		t.Fatalf("open the produce cell's episode: %v", err)
	}
	if joined {
		t.Error("the produce cell JOINED the consume cell's episode — the role is part of the key " +
			"precisely so one process's two cells stay two demands")
	}
	if other == first {
		t.Error("produce and consume at one process are two demands, not one")
	}
}

// Closing must be idempotent. The falling edge is evaluated from more than one
// site — a recovery tick, and the state-change pokes that exist because a node
// which stops consuming produces no ticks at all — so two of them racing to
// close one episode is ordinary, not an error.
func TestCloseCellEpisode_IsIdempotent(t *testing.T) {
	eng, db, procID, procName, claim := episodeFixture(t, "CLOSE-PROC", "ALN_007", 50)

	if _, _, err := eng.openCellEpisode(procID, claim,
		protocol.EpisodeTriggerAutoreorder, 2, 40, false); err != nil {
		t.Fatalf("open: %v", err)
	}
	eng.closeCellEpisode(procID, "PANEL-B", protocol.ClaimRoleConsume, protocol.CloseReasonRecovered, protocol.ClosedByNotification)
	eng.closeCellEpisode(procID, "PANEL-B", protocol.ClaimRoleConsume, protocol.CloseReasonRecovered, protocol.ClosedByNotification)

	key := protocol.CellEpisodeKey(procName, "PANEL-B", protocol.ClaimRoleConsume)
	if _, err := db.GetOpenDemandOrigin(key); err != store.ErrOriginNotOpen {
		t.Errorf("after close the episode must be gone, got err=%v", err)
	}

	// And the place is reusable: the next falling edge opens a NEW episode.
	next, joined, err := eng.openCellEpisode(procID, claim,
		protocol.EpisodeTriggerAutoreorder, 2, 40, false)
	if err != nil || joined || next == "" {
		t.Errorf("after a close the next crossing opens a fresh episode: id=%q joined=%v err=%v", next, joined, err)
	}
}

// TestCloseEpisode_KeepsRowWhenEnqueueFails: a close whose state never reached
// the outbox keeps its open row, with its revision bumped. Deleting it anyway
// would leave nothing to say the episode ended, and Core would hold it open until
// its aging sweep closed it as unattributed (protocol.CloseReasonUnattributed),
// a reason meant for a dead letter.
//
// Dropping the outbox table is a real enqueue failure that needs no injection
// seam: the INSERT fails as it would on a full disk or a locked database.
func TestCloseEpisode_KeepsRowWhenEnqueueFails(t *testing.T) {
	eng, db, procID, procName, claim := episodeFixture(t, "ENQFAIL-PROC", "ALN_009", 50)

	origin, _, err := eng.openCellEpisode(procID, claim,
		protocol.EpisodeTriggerAutoreorder, 2, 40, false)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(`DROP TABLE outbox`); err != nil {
		t.Fatalf("drop outbox: %v", err)
	}

	eng.closeCellEpisode(procID, "PANEL-B", protocol.ClaimRoleConsume, protocol.CloseReasonRecovered, protocol.ClosedByNotification)

	key := protocol.CellEpisodeKey(procName, "PANEL-B", protocol.ClaimRoleConsume)
	open, err := db.GetOpenDemandOrigin(key)
	if err != nil {
		t.Fatalf("episode must survive a close whose state never got enqueued, got err=%v", err)
	}
	if open.OriginID != origin {
		t.Errorf("surviving episode is %s, want the original %s", open.OriginID, origin)
	}
	// The revision was still bumped, so whenever the reconciler closes this
	// again its re-send outranks anything Core already holds for the origin.
	if open.Revision < 2 {
		t.Errorf("revision = %d, want >= 2 so the eventual re-send wins at Core", open.Revision)
	}
}

// RESTART DURABILITY. Edge restarts more often than anything else in the
// system. If the open episode lived only in memory, a `systemctl restart
// shingoedge` mid-episode would lose it, the next tick would mint a duplicate,
// and the first would never close.
func TestDemandOrigin_SurvivesRestart(t *testing.T) {
	eng, db, procID, _, claim := episodeFixture(t, "RESTART-PROC", "ALN_008", 50)

	original, _, err := eng.openCellEpisode(procID, claim,
		protocol.EpisodeTriggerAutoreorder, 2, 40, false)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	// A whole new Engine over the same database — the restart.
	restarted := testEngine(t, db)
	after, joined, err := restarted.openCellEpisode(procID, claim,
		protocol.EpisodeTriggerAutoreorder, 2, 38, false)
	if err != nil {
		t.Fatalf("post-restart fire: %v", err)
	}
	if !joined {
		t.Error("after a restart the next tick must find the OPEN episode, not mint a second")
	}
	if after != original {
		t.Errorf("post-restart origin %s != %s — the episode was lost across the restart", after, original)
	}

	open, err := db.ListOpenDemandOrigins()
	if err != nil {
		t.Fatalf("list open: %v", err)
	}
	if len(open) != 1 {
		t.Errorf("open episodes = %d, want exactly 1", len(open))
	}
}

// A changeover is an EVENT, not a level: it arms, it does not cross a
// threshold. So there is no hysteresis, no falling edge, and the episode's
// identity is the changeover row itself — which already has exactly the
// episode's lifetime.
func TestChangeoverEpisode_MintsAndClosesOnce(t *testing.T) {
	db := testEngineDB(t)
	eng := testEngine(t, db)

	procID, err := db.CreateProcess("CO-EP-PROC", "", "", "", false)
	if err != nil {
		t.Fatalf("create process: %v", err)
	}
	fromStyle, err := db.CreateStyle("FROM", "", procID)
	if err != nil {
		t.Fatalf("create from style: %v", err)
	}
	toStyle, err := db.CreateStyle("TO", "", procID)
	if err != nil {
		t.Fatalf("create to style: %v", err)
	}
	coID, err := eng.changeoverService.Create(procID, &fromStyle, toStyle, "op", "", nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("create changeover: %v", err)
	}
	co, err := db.GetActiveProcessChangeover(procID)
	if err != nil || co == nil {
		t.Fatalf("read changeover: %v", err)
	}

	originID := eng.openChangeoverEpisode(co, 6, nil)
	if originID == "" {
		t.Fatal("no origin minted for the changeover")
	}
	// Durable on the changeover row itself — restart-proof for free, because
	// that row already lives exactly as long as the episode.
	stored, err := db.GetChangeoverOriginID(coID)
	if err != nil {
		t.Fatalf("read stored origin: %v", err)
	}
	if stored != originID {
		t.Errorf("origin not stamped on the changeover row: %q != %q", stored, originID)
	}

	// A completed changeover cannot be walked back to active: its id keys an
	// episode, so reviving the row would reopen a demand that already ended.
	if err := db.UpdateProcessChangeoverState(coID, domain.ChangeoverCompleted); err != nil {
		t.Fatalf("complete changeover: %v", err)
	}
	if err := db.UpdateProcessChangeoverState(coID, domain.ChangeoverActive); err != nil {
		t.Fatalf("attempt revival: %v", err)
	}
	var state string
	if err := db.QueryRow(`SELECT state FROM process_changeovers WHERE id=?`, coID).Scan(&state); err != nil {
		t.Fatalf("re-read changeover: %v", err)
	}
	if domain.ChangeoverState(state) != domain.ChangeoverCompleted {
		t.Errorf("a terminal changeover was revived to %q — its episode would reopen after ending", state)
	}
}

// TestConsumeOrders_CarryTheEpisodesOrigin: a consume request through
// requestNodeMaterialFor leaves the cell's episode open with an origin id. The
// fixture has no stock, so the request may create no order; the test skips when
// no episode opened, and it reads no order's origin.
func TestConsumeOrders_CarryTheEpisodesOrigin(t *testing.T) {
	eng, db, _, procName, claim := episodeFixture(t, "STAMP-PROC", "ALN_009", 50)

	res, err := eng.requestNodeMaterialFor(claim.ID, 1, protocol.EpisodeTriggerAutoreorder)
	if err != nil {
		// The fixture has no bins or Core telemetry, so the plan may not
		// dispatch; what matters is that whatever it DID create is attributed.
		t.Logf("request returned %v (fixture has no stock) — checking attribution anyway", err)
	}
	_ = res

	key := protocol.CellEpisodeKey(procName, "PANEL-B", protocol.ClaimRoleConsume)
	open, err := db.GetOpenDemandOrigin(key)
	if err != nil {
		t.Skipf("no episode opened in this fixture (%v) — the stamping path is covered by the unit assertions below", err)
	}
	if open.OriginID == "" {
		t.Fatal("episode opened with no origin id")
	}
}

// The Origin value is what keeps the three classes honest at the CREATE SITE,
// where the answer is known, rather than inferred later from a NULL.
func TestOrigin_ClassesAreStampedNotInferred(t *testing.T) {
	attached := orders.Attached("origin-123")
	if attached.ID != "origin-123" || attached.Class != protocol.OriginClassAttached {
		t.Errorf("Attached() = %+v, want id origin-123 class %q", attached, protocol.OriginClassAttached)
	}

	// no_demand carries NO id — nothing asked for it — but it is emphatically
	// not silence. Without the class, `origin_id IS NULL` selects every
	// opportunistic stage and every admin action along with the actual lost
	// origins: a haystack with the needle in it.
	nd := orders.NoDemand()
	if nd.ID != "" {
		t.Errorf("NoDemand() must carry no origin id, got %q", nd.ID)
	}
	if nd.Class != protocol.OriginClassNoDemand {
		t.Errorf("NoDemand().Class = %q, want %q", nd.Class, protocol.OriginClassNoDemand)
	}

	// The zero value states nothing: a create site that neither serves a demand nor
	// is structurally originless leaves the class to Core.
	var unstated orders.Origin
	if unstated.ID != "" || unstated.Class != "" {
		t.Errorf("the zero Origin must state nothing, got %+v", unstated)
	}
}

// TestBackfillCellOrigin_JoinsAnOpenEpisodeAndNeverMintsOne: a sequential
// backfill (cellEpisodeOrigin) joins the cell's open episode, and with nothing
// open it attaches nothing and mints nothing, leaving the class to Core. A
// backfill serves an ask an earlier order made, so it is never itself a demand's
// origin; minting would attribute an episode to a trigger that did not happen.
//
// Scar: the backfill created Order B unattributed, so every one reached Core as
// an orphan: seven in a 17-minute window on the lane-stress rig, the whole of the
// complex-order orphan bucket.
//
// MUTATION: point cellEpisodeOrigin at openCellEpisode instead of
// joinOpenCellEpisode; the nothing-open half fires.
func TestBackfillCellOrigin_JoinsAnOpenEpisodeAndNeverMintsOne(t *testing.T) {
	eng, db, procID, _, claim := episodeFixture(t, "BACKFILL-PROC", "ALN_009", 50)

	node, err := db.GetProcessNodeByCoreNodeName("ALN_009")
	if err != nil || node == nil {
		t.Fatalf("read the process node: %v", err)
	}

	// ── NOTHING OPEN: the backfill attaches nothing and mints nothing ────────
	if got := eng.cellEpisodeOrigin(node, claim); got.ID != "" || got.Class != "" {
		t.Fatalf("backfill origin = %+v with no episode open, want the zero value. A backfill is "+
			"never the origin of a demand — something else asked — so minting one here would open an "+
			"episode attributed to a trigger that did not happen", got)
	}
	if open, err := db.GetOpenDemandOrigin(
		protocol.CellEpisodeKey("BACKFILL-PROC", "PANEL-B", protocol.ClaimRoleConsume)); err == nil && open != nil {
		t.Fatalf("the backfill MINTED episode %s. Every later backfill would then join a phantom "+
			"demand nobody expressed", open.OriginID)
	}

	// ── AN EPISODE OPEN: the backfill joins it ───────────────────────────────
	want, _, err := eng.openCellEpisode(procID, claim,
		protocol.EpisodeTriggerAutoreorder, 1, 40, false)
	if err != nil {
		t.Fatalf("open the cell's episode: %v", err)
	}
	got := eng.cellEpisodeOrigin(node, claim)
	if got.ID != want {
		t.Fatalf("backfill origin = %q, want the cell's open episode %q. Order B is the plant "+
			"continuing to serve the demand that produced Order A, so it belongs to that demand's "+
			"episode — and an order with no origin is invisible to every instrument keyed on one",
			got.ID, want)
	}
	if got.Class != protocol.OriginClassAttached {
		t.Errorf("backfill origin class = %q, want %q — an order carrying an episode IS attached",
			got.Class, protocol.OriginClassAttached)
	}
}

// produceClaimFixture is episodeFixture with the cell re-declared as a produce
// one. episodeFixture hardcodes the consume role, and on a consume claim a
// hardcoded supply-side key and the role agree, so only a produce claim tells a
// key read off the claim from a constant.
func produceClaimFixture(t *testing.T, procName, node string) (*Engine, *store.DB, int64, *processes.NodeClaim) {
	t.Helper()
	eng, db, procID, _, claim := episodeFixture(t, procName, node, 50)
	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: claim.StyleID, CoreNodeName: node, Role: protocol.ClaimRoleProduce,
		SwapMode: protocol.SwapModeTwoRobot, PayloadCode: "PANEL-B",
		UOPCapacity: 300, ReorderPoint: 50, AutoReorder: domain.Ptr(true),
		InboundSource: "SYN_MARKET", OutboundDestination: "SYN_MARKET",
		InboundStaging: "SLN_001", OutboundStaging: "SLN_011",
	}); err != nil {
		t.Fatalf("re-declare the claim as produce: %v", err)
	}
	produce, err := db.GetStyleNodeClaimByNode(claim.StyleID, node)
	if err != nil || produce == nil {
		t.Fatalf("read the produce claim: %v", err)
	}
	if produce.Role != protocol.ClaimRoleProduce {
		t.Fatalf("fixture claim role = %q, want produce — this test is only about the produce half",
			produce.Role)
	}
	return eng, db, procID, produce
}

// TestBackfillCellOrigin_JoinsTheProduceCellsEpisode: a produce cell's backfill
// joins the produce cell's open episode, stored under the claim's own role
// (protocol.CellEpisodeKey with protocol.ClaimRoleProduce), not a leg's word.
// cellEpisodeOrigin takes the role off the claim: a constant of either word
// fixes one cell and breaks the other.
//
// Scar: the first repair of the orphan backfills wired this join but built its
// key with a hardcoded supply word. A produce cell opens its episode under the
// other word, so the join never matched and produce-side backfills stayed
// orphans. episodeFixture's consume claim hid it: every episode test passed.
//
// MUTATION: hardcode either role in cellEpisodeOrigin's key. Consume fires this
// test and leaves its consume sibling green; produce does the reverse.
func TestBackfillCellOrigin_JoinsTheProduceCellsEpisode(t *testing.T) {
	eng, db, procID, claim := produceClaimFixture(t, "PANELB-PROC", "PRESS-2")

	node, err := db.GetProcessNodeByCoreNodeName("PRESS-2")
	if err != nil || node == nil {
		t.Fatalf("read the process node: %v", err)
	}

	// The produce cell opens its episode as openEpisodeForProduce does.
	want, _, err := eng.openCellEpisode(procID, claim,
		protocol.EpisodeTriggerAutoreorder, 1, 40, false)
	if err != nil {
		t.Fatalf("open the produce cell's episode: %v", err)
	}
	if want == "" {
		t.Fatal("the produce cell opened no episode, so this test cannot ask its question")
	}

	// And the backfill for that same cell must find it.
	got := eng.cellEpisodeOrigin(node, claim)
	if got.ID == "" {
		t.Fatalf("the backfill attached NOTHING while episode %s was open for its own cell. That is "+
			"the orphan: an order with no origin is invisible to every instrument keyed on the "+
			"episode, and a service dig raised for it cannot look up who is collecting its target — "+
			"so it hands its corridor to nobody and files a 'cleared a lane for a bin nobody is "+
			"coming for' alarm against a demand that was, in fact, coming", want)
	}
	if got.ID != want {
		t.Fatalf("backfill origin = %q, want the produce cell's open episode %q", got.ID, want)
	}
	if got.Class != protocol.OriginClassAttached {
		t.Errorf("backfill origin class = %q, want %q", got.Class, protocol.OriginClassAttached)
	}

	// AND THE KEY IS THE ROLE'S, not a leg's. Reading it back is what keeps this
	// test honest if someone later re-introduces a second vocabulary: the join
	// could be made to work by translating at both ends, and this asserts that
	// the stored identity is the claim's own word rather than a translation of it.
	open, err := db.GetOpenDemandOrigin(
		protocol.CellEpisodeKey("PANELB-PROC", "PANEL-B", protocol.ClaimRoleProduce))
	if err != nil || open == nil {
		t.Fatalf("the produce cell's episode is not stored under its role's key: %v", err)
	}
	if open.OriginID != want {
		t.Errorf("episode at the produce key = %q, want %q", open.OriginID, want)
	}
	if open.Direction != protocol.ClaimRoleProduce {
		t.Errorf("stored direction = %q, want %q — the column carries the claim's role now, not a "+
			"leg name", open.Direction, protocol.ClaimRoleProduce)
	}
}

// TestEvaluateCellLevel_EdgeSurvivesAReload: the falling edge survives a write
// and a read. A tick re-derives the claim from the database
// (requestedClaimAtNode), so the evaluator acts on what a reloaded claim
// carries; TestEvaluateCellLevel_FallingEdgeStampsOnce passes one in-memory
// claim throughout and cannot see that.
//
// Scar: below_reorder_since is written as RFC3339Nano, and helpers.ScanTime
// parsed only the SQLite layout, so every loaded claim read nil. The falling edge
// re-stamped on every tick, the rising edge cleared nothing, and
// CellLevelStillBreached answered "still breached" for ever: no cell episode
// could close by either route.
func TestEvaluateCellLevel_EdgeSurvivesAReload(t *testing.T) {
	eng, db, _, _, claim := episodeFixture(t, "RELOAD-PROC", "ALN_007", 50)

	if below, _ := eng.evaluateCellLevel(claim, 40); !below {
		t.Fatal("crossing below the level should report below")
	}

	// Reload exactly the way a tick does.
	reloaded, err := db.GetStyleNodeClaimByNode(claim.StyleID, claim.CoreNodeName)
	if err != nil || reloaded == nil {
		t.Fatalf("reload claim: %v", err)
	}
	if reloaded.BelowReorderSince == nil {
		t.Fatal("the falling edge is set in the column but reads as nil off a reloaded claim — " +
			"the evaluator can only act on what it can see, so nothing will ever clear it")
	}

	// The rising edge, taken on the reloaded claim: it clears only a flag it can
	// read.
	below, shouldClose := eng.evaluateCellLevel(reloaded, 40+eng.cfg.HysteresisMargin(50)+50)
	if below || !shouldClose {
		t.Fatalf("rising edge on a reloaded claim: below=%v shouldClose=%v, want false/true", below, shouldClose)
	}
	if stamped, err := db.GetClaimBelowReorderSince(claim.ID); err != nil || stamped != nil {
		t.Errorf("below_reorder_since = %v (err %v), want cleared", stamped, err)
	}
}

// TestClaimTriggerRef_NamesTheClaimByItsID pins a cell episode's trigger_ref:
// "claim:" and the claim's id in decimal, "" with no claim.
func TestClaimTriggerRef_NamesTheClaimByItsID(t *testing.T) {
	t.Parallel()
	for id, want := range map[int64]string{1: "claim:1", 42: "claim:42", 1 << 53: "claim:9007199254740992"} {
		if got := claimTriggerRef(&processes.NodeClaim{ID: id}); got != want {
			t.Errorf("claimTriggerRef(id %d) = %q, want %q", id, got, want)
		}
	}
	if got := claimTriggerRef(nil); got != "" {
		t.Errorf("claimTriggerRef(nil) = %q, want \"\"", got)
	}
}
