package www

import (
	"reflect"
	"testing"
)

// Interface-width tripwires for the Phase 6.5 split.
//
// WIDTH CHANGES REQUIRE AN OWNER CONVERSATION. The split exists so a CRUD
// handler cannot reach an orchestration verb: h.engine is ServiceAccess,
// h.orchestration is EngineOrchestration, and the compiler enforces the
// boundary. Adding a method to ServiceAccess widens what every handler in this
// package can reach, which is the drift these tests exist to make visible.
//
// This REPLACES the tripwire that used to be cited from implementation-plan.md.
// That document is not in this repo and never was â€” it lives at
// docs/plans/implementation-plan.md in the GitHub root â€” so the ratchet it
// described could not run, and did not: edge's ServiceAccess doc comment said 16
// methods while the interface carried 19, and engine.go called the wide one
// "35 verbs" where it declares 52 of its own.
//
// Adding a method here is not the same as approving it. If a genuine addition
// lands, update the want-list AND the count in the interface's own doc comment,
// which these tests keep honest. Per SYNTH-round1 D5 the shape of this split is
// itself reopened as a design question, so treat a growing want-list as evidence
// for that study rather than as routine maintenance.
//
// Pattern copied from shingo-core/messaging/dispatcher_test.go.

func assertInterfaceWidth(t *testing.T, name string, rt reflect.Type, want []string) {
	t.Helper()
	if rt.Kind() != reflect.Interface {
		t.Fatalf("%s: kind = %v, want Interface", name, rt.Kind())
	}
	got := make(map[string]bool, rt.NumMethod())
	for i := 0; i < rt.NumMethod(); i++ {
		got[rt.Method(i).Name] = true
	}
	wantSet := make(map[string]bool, len(want))
	for _, m := range want {
		wantSet[m] = true
		if !got[m] {
			t.Errorf("%s: missing method %q â€” if it was renamed or removed, update the want-list", name, m)
		}
	}
	for m := range got {
		if !wantSet[m] {
			t.Errorf("%s: undeclared method %q â€” widening this interface needs an owner conversation, not a want-list edit", name, m)
		}
	}
	if rt.NumMethod() != len(want) {
		t.Errorf("%s: method count = %d, want %d", name, rt.NumMethod(), len(want))
	}
}

// TestServiceAccessWidth pins Edge's narrow surface at 22 methods. The
// interface's own doc comment states the same number; keep them together.
//
// The 22nd is LocalNodeBins, added 2026-10-14 with the node-bins feed (owner
// approved, read-only, as LocalContainment is): the station view stamps its
// bins from the Edge's held copy of Core's node-bins feed instead of calling
// Core on every build.
//
// The 21st is LocalContainment, added 2026-10-09 with the containment feed
// (owner approved, read-only): the containment page renders the Edge's held
// copy of Core's containment state instead of calling Core.
func TestServiceAccessWidth(t *testing.T) {
	t.Parallel()
	want := []string{
		"AdminService",
		"AppConfig",
		"CatalogService",
		"ChangeoverService",
		"ConfigPath",
		"CoreNodes",
		// Added 2026-11-11 (the member rule): every leg refusal reads this one
		// value, the list's scope included.
		"CoreNodeKinds",
		"CoreSync",
		"CounterService",
		"OrderManager",
		"OrderService",
		"PLCManager",
		"PayloadBinTypes",
		"ProcessService",
		"ScenePointNames",
		"Reconciliation",
		"LocalContainment",
		"LocalNodeBins",
		"ShiftService",
		"SourcingStateForProcess",
		"StationService",
		"StyleService",
	}
	var iface ServiceAccess
	assertInterfaceWidth(t, "ServiceAccess", reflect.TypeOf(&iface).Elem(), want)
}

// TestEngineOrchestrationWidth pins Edge's wide surface at 78 methods -
// ServiceAccess's 22 embedded, plus 56 orchestration verbs of its own.
// (2026-11-11: +1, DismissPostCutoverFlag, the owner's ask for the HK P400
// banner's Dismiss. The want-list below is 93 entries with it; the 78 above
// had already drifted, and is left for the width study rather than re-derived.)
// (2026-11-14: +1, FlipAutoReorder, a line's auto-reorder switch from
// Processes and the station board, POST /processes/{id}/auto-reorder and
// /operator-stations/{id}/auto-reorder (the reorder-idle build brief, E4). An
// orchestration verb because turning it on reads the engine's counter read
// health. 94 entries. Not owner-approved yet: the stage report asks.)
// (2026-11-14: -1, UpdateCellReorder, with the Replenishment page it backed
// (the reorder-idle build brief, E5): Processes writes the reorder point and
// auto-reorder, and the line's switch is FlipAutoReorder. 93 entries.)
// (2026-11-26: +1, ReplanChangeoverNode, a changeover node's Retry, the
// owner's R216 ruling (brief J J2). 94 entries.)
// (2026-11-26: -3, StageNodeChangeoverMaterial, EvacuateNode and
// DeliverNewMaterialForChangeover, with the hand-walked changeover buttons
// and their routes (brief J J2). 91 entries.)
// (2026-10-23: 76 -> 78, SendBack and CancelSendBack, the owner's ruling in
// the press tranche 2 brief: the tote press's SEND BACK and its CANCEL,
// POST /process-nodes/{id}/send-back and /send-back/cancel.)
// (2026-10-17: 75 -> 76, ClearLoaderHome back for the home clear's tap,
// POST /process-nodes/{id}/clear-loader-home; this header said 75 until
// 2026-10-18.)
// (2026-10-14: 74 -> 75 with ServiceAccess's LocalNodeBins, embedded.)
// (2026-10-09: 74 -> 75 with ServiceAccess's LocalContainment, embedded.)
//
// 2026-10-14 (owner approved): EnrichHomeBufferPartials
// was REMOVED, the count 75 -> 74. It was the station view's second Core read
// of a board's bins, made for the buffer spots alone; the view now reads its
// tiles, buffer spots and outbound-group members in one node-bins call
// (StationService.BinNodes, StationService.StampBins) and no engine verb is
// left on the view's path.
//
// 2026-09-27 (fact-owners Lane G): FlipABNode and SetActivePullSide were
// REMOVED — two entries, the count 77 → 75. The release trunk flips the
// pair itself (releasing a sequential position is the operator saying the
// line has moved), so the two www doors onto the pair (POST
// /process-nodes/{id}/flip-ab and /set-active-pull) closed with their
// handlers; neither ever had an originator in the UI. The header's own rule
// applies in reverse: the want-list edit follows the conversation. The
// SetActivePullSide entry was itself added 2026-08-28 under the earlier
// owner ruling; both removals are counted rather than carried forward.
//
// 2026-09-28 (fact-owners Lane D): CleanupReportingPointTag went with the
// /reporting-points CRUD routes, its only caller, and ManageReportingPointTag
// left the interface with them: its one live caller is the engine's own
// counter sync (warlink.go), not www. The count 75 -> 73.
//
// 2026-10-08 (owner, SPR FG trial): ResumeKeepStaged was ADDED, the count
// 73 -> 74. Any cancel of a keep-staged order pauses the line's keeper, and the
// only resumes were a REQUEST (a swap the operator did not want), a changeover
// start or a desktop claim save. The board's paused chip calls it
// (POST /process-nodes/{id}/keep-staged/resume).
//
// 52-54 are PreviewFlow, SaveFlow and FlowFingerprint, added 2026-09-03 for
// the HMI flow composer (design ruling SYNTH-round2 R-S3, brief U7): the two
// composer routes and the start handler's fingerprint check call them, and
// each is an orchestration verb for the same reason PreviewChangeoverPlan
// and StartProcessChangeover are.
//
// The 55th is DeleteProcess, added 2026-09-20 with the S0 demand-loop
// groundwork. It is a MOVE rather than a widening: apiDeleteProcess used to
// call ProcessService().Delete, and the verb came up here because the delete
// now has to close the process's open demand episodes through the engine's
// close writer first — a composition the service layer cannot express, since
// engine imports service and not the other way round.
//
// 2026-09-24, the lineside pile level: BackfillBucketsForStation and
// BucketBackfillNeeded went with the boot probe (the boot re-sends every pile's
// level instead), AdminAdjustLinesideBucket became AdminClearLinesideBucket
// (the qty edit is gone), and SetProcessActiveStyle is a MOVE like
// DeleteProcess: apiSetActiveStyle called ProcessService().SetActiveStyle, and
// an admin style flip now strands the process's piles through the engine.
//
// 55-57 are the quality-containment trio (SendBinToQualityHold,
// ReleaseFromContainment, RecallContainedPayload), added 2026-09-14: the
// station hold action, the containment screen's Verify Good, and the recall -
// each creates robot work keyed on claims, so orchestration for the same
// reason the release verbs are.
func TestEngineOrchestrationWidth(t *testing.T) {
	t.Parallel()
	want := []string{
		"AbandonChangeoverSupply",
		"AckSupplyRefusal",
		"AdminClearLinesideBucket",
		"AdminService",
		"AppConfig",
		"ApplyWarLinkConfig",
		"CancelProcessChangeover",
		"CancelProcessChangeoverRedirect",
		"CatalogService",
		"AddStyleCATID",
		"CatidHealth",
		"CatidHealthSummary",
		"ChargeCatidHold",
		"PreviewCatidHold",
		"WriteOffCatidHold",
		"CheckStyleCATIDPin",
		// Added 2026-11-06 (trim F-C): the style save's pin change pokes the
		// CATID monitor; the style write itself is the service's.
		"StyleCATIDPinSaved",
		"ChangeoverGateStatus",
		"ChangeoverService",
		"ClearBin",
		"ClearLoaderHome",
		"ConfirmPostCutoverFlag",
		// Removed 2026-11-06: CutOverNow and CutoverNowOffer, with the
		// station's prompt-mode one-tap and its two routes.
		"CompleteProcessProductionCutover",
		"CreateStationCounter",
		"DeleteStationCounter",
		"ListStationCounters",
		"SetCountedAtMany",
		// Added 2026-11-07 (precise counting P2): the station card's dry run,
		// the binding's rules without the write; one read for the whole line
		// since 2026-11-14, GET /api/processes/{id}/countable.
		"StationCountables",
		// Added 2026-11-07 (precise counting P5), narrowed 2026-11-08 to the
		// Counting block's MES slots (decision 55 deleted the end of the
		// line): GET /api/processes/{id}/counting-slots.
		"CountingSlots",
		"UpdateStationCounter",
		"ConfigPath",
		"CoreNodes",
		// Added 2026-11-11 (the member rule): every leg refusal reads this one
		// value, the list's scope included.
		"CoreNodeKinds",
		"CoreSync",
		"CounterService",
		"CreateRetrieveForAPI",
		"DeleteProcess",
		// Added 2026-11-11 (owner, HK P400): the post-cutover banner's Dismiss,
		// POST /processes/{id}/post-cutover-flag/dismiss.
		"DismissPostCutoverFlag",
		"EditProcessCounter",
		"EnsureTagPublished",
		"FetchMarketBins",
		"FlowFingerprint",
		"LoadBin",
		"LocalContainment",
		"LocalNodeBins",
		"OrderManager",
		"OrderService",
		"PLCManager",
		"PayloadBinTypes",
		"PostCutoverFlag",
		"PreviewChangeoverPlan",
		"PreviewFlow",
		"ProcessService",
		"PullFromMarket",
		"PushEmptyOut",
		"Reconciliation",
		"ReconnectKafka",
		"RecordBinCount",
		"RefuseSupply",
		"ReleaseNodeEmpty",
		"ReleaseNodePartial",
		"ReleaseNodeWithRemainingUOP",
		"ReleaseOrderWithLineside",
		"ReleaseStagedOrders",
		// Added 2026-10-08: the board's RESUME on a paused keep-staged line.
		"ResumeKeepStaged",
		// Added 2026-11-14: a line's auto-reorder switch (Processes, station).
		"FlipAutoReorder",
		// Added 2026-10-23: a tote press's SEND BACK and its CANCEL.
		"SendBack",
		"CancelSendBack",
		// Added 2026-08-25 with the changeover-wide release BUTTON, which is the
		// condition its predecessor was retired for failing: the route exists
		// because the operator UI calls it. See apiReleaseChangeoverProcess.
		"ReleaseChangeoverWaitFor",
		"ReleaseFromContainment",
		"RequestCatalogSync",
		"RequestEmptyBin",
		"RequestFullBin",
		"RequestNodeMaterial",
		"RequestNodeSync",
		"RequestProduceSwap",
		"RecallContainedPayload",
		"SaveFlow",
		"MintStyle",
		"ScenePointNames",
		"SendBinToQualityHold",
		"SendEnvelope",
		"SetProcessActiveStyle",
		"ShiftService",
		"SourcingStateForProcess",
		"StartProcessChangeover",
		"StationService",
		"StyleService",
		"SwitchNodeToTarget",
		// Added 2026-11-26 (brief J J2, the owner's R216 "yes get rid" of the
		// hand-walked changeover buttons): a changeover node's Retry, POST
		// /processes/{id}/changeover/replan-node/{nodeID}.
		"ReplanChangeoverNode",
		"SwitchOperatorStationToTarget",
		"UndoSupplyRefusal",
	}
	var iface EngineOrchestration
	assertInterfaceWidth(t, "EngineOrchestration", reflect.TypeOf(&iface).Elem(), want)
}
