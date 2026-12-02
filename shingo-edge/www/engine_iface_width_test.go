package www

import (
	"reflect"
	"testing"
)

// Interface-width tripwires for the ServiceAccess / EngineOrchestration split.
// The split exists so a CRUD handler cannot reach an orchestration verb, and
// the compiler enforces the boundary; a method added to ServiceAccess widens
// what every handler here can reach. A width change is an owner conversation,
// not a want-list edit: these tests make it visible.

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

// TestServiceAccessWidth pins ServiceAccess's method set to the want-list
// below. LocalContainment and LocalNodeBins are read-only: the containment
// page and the station view render the Edge's held copies of Core's feeds
// instead of calling Core.
func TestServiceAccessWidth(t *testing.T) {
	t.Parallel()
	want := []string{
		"AdminService",
		"AppConfig",
		"CatalogService",
		"ChangeoverService",
		"ConfigPath",
		"CoreNodes",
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

// TestEngineOrchestrationWidth pins EngineOrchestration's method set to the
// want-list below: ServiceAccess's embedded, and the verbs of its own. A verb
// sits here, not on a service, when it spans subsystems: it creates robot
// work (the release, swap, send-back and containment verbs), changes state
// another subsystem must hear of (SetProcessActiveStyle strands the piles,
// DeleteProcess closes the demand episodes), or reads the engine's own
// health (FlipAutoReorder reads the counter's read health).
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
		"StyleCATIDPinSaved",
		"ChangeoverGateStatus",
		"ChangeoverService",
		"ClearBin",
		"ClearLoaderHome",
		"ConfirmPostCutoverFlag",
		"CompleteProcessProductionCutover",
		"CreateStationCounter",
		"DeleteStationCounter",
		"ListStationCounters",
		"SetCountedAtMany",
		"StationCountables",
		"CountingSlots",
		"UpdateStationCounter",
		"ConfigPath",
		"CoreNodes",
		"CoreNodeKinds",
		"CoreSync",
		"CounterService",
		"CreateRetrieveForAPI",
		"DeleteProcess",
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
		"PushBin",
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
		"ResumeKeepStaged",
		"FlipAutoReorder",
		"SendBack",
		"CancelSendBack",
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
		"ReplanChangeoverNode",
		"SwitchOperatorStationToTarget",
		"UndoSupplyRefusal",
	}
	var iface EngineOrchestration
	assertInterfaceWidth(t, "EngineOrchestration", reflect.TypeOf(&iface).Elem(), want)
}
