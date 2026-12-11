package www

import (
	"reflect"
	"testing"
)

// Interface-width tripwires for the ServiceAccess / EngineOrchestration split.
// A CRUD handler reaches h.engine (ServiceAccess) and cannot reach an
// orchestration verb on h.orchestration (EngineOrchestration); the compiler
// holds the boundary and these tests make a widening visible. A genuine
// addition updates the want-list and the count in the interface's own doc
// comment; adding a method here is not approving it.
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
			t.Errorf("%s: missing method %q — if it was renamed or removed, update the want-list", name, m)
		}
	}
	for m := range got {
		if !wantSet[m] {
			t.Errorf("%s: undeclared method %q — widening this interface needs an owner conversation, not a want-list edit", name, m)
		}
	}
	if rt.NumMethod() != len(want) {
		t.Errorf("%s: method count = %d, want %d", name, rt.NumMethod(), len(want))
	}
}

// TestServiceAccessWidth pins Core's narrow surface at 48 methods. The
// interface's own doc comment states the same number; keep them together.
func TestServiceAccessWidth(t *testing.T) {
	t.Parallel()
	want := []string{
		"AdminService",
		"AppConfig",
		"AuditService",
		"BinManifest",
		"BinService",
		"CMSTransactionService",
		"CalculatorService",
		"CarrierBindings",
		"ConfigPath",
		"DashboardService",
		"DeltaIntegrityByPayload",
		"DemandEpisodeService",
		"DeviceConfigService",
		"Dispatcher",
		"EdgeFeedFlags",
		"EventBus",
		"Fleet",
		"FootprintService",
		"GetActiveOrderWithRobotLocation",
		"GetActiveOrdersWithRobotLocation",
		"GetActiveOrdersWithRobotLocationFiltered",
		"GetAllCachedRobots",
		"GetCachedRobotStatus",
		"GetNodeOccupancy",
		"GlobalParamsService",
		"HealthService",
		"HeartbeatService",
		"InventoryDeltaService",
		"InventoryService",
		"LoaderService",
		"KanbanFamilyStates",
		"KanbanLineStates",
		"MissionService",
		"MsgClient",
		"NegativeLedgerExcursions",
		"NegativeLedgerPayloads",
		"NodeService",
		"OpenNegativeBins",
		"OrderService",
		"PayloadService",
		"Reconciliation",
		"Recovery",
		"RequestEdgeReregister",
		"RobotGroups",
		"SourceabilityEvents",
		"SourceabilityPage",
		"TestCommandService",
		"Tracker",
		"ValidateAdvancedLoadSequence",
	}
	var iface ServiceAccess
	assertInterfaceWidth(t, "ServiceAccess", reflect.TypeOf(&iface).Elem(), want)
}

// TestEngineOrchestrationWidth pins Core's wide surface at 66 methods:
// ServiceAccess's 48 embedded, plus 17 orchestration verbs of its own. Each
// verb's reason for being on the wide surface (process state, or a transaction
// across aggregates no one service owns) is its comment in engine_iface.go.
func TestEngineOrchestrationWidth(t *testing.T) {
	t.Parallel()
	want := []string{
		"AdminService",
		"AppConfig",
		"AuditService",
		"BinManifest",
		"BinService",
		"CMSFeedHealth",
		"CMSTransactionService",
		"CalculatorService",
		"CancelOrder",
		"CarrierBindings",
		"CallOver",
		"ClearForReuseStampAndBookDeparture",
		"ClearLoaderHome",
		"ConfigPath",
		"CreateBinMove",
		"DashboardService",
		"DeltaIntegrityByPayload",
		"DemandEpisodeService",
		"DeviceConfigService",
		"Dispatcher",
		"EdgeFeedFlags",
		"EventBus",
		"Fleet",
		"FootprintService",
		"GetActiveOrderWithRobotLocation",
		"GetActiveOrdersWithRobotLocation",
		"GetActiveOrdersWithRobotLocationFiltered",
		"GetAllCachedRobots",
		"GetCachedRobotStatus",
		"GetNodeOccupancy",
		"GlobalParamsService",
		"HardReleaseOrder",
		"HealthService",
		"HeartbeatService",
		"InventoryDeltaService",
		"InventoryService",
		"LoaderService",
		"KanbanFamilyStates",
		"KanbanLineStates",
		"MissionService",
		"MsgClient",
		"NegativeLedgerExcursions",
		"NegativeLedgerPayloads",
		"NodeService",
		"OpenNegativeBins",
		"OrderService",
		"PayloadService",
		"Reconciliation",
		"ReconfigureFleet",
		"ReconfigureMessaging",
		"ReconfigureNotifications",
		"Recovery",
		"ReplaceAndBookDeparture",
		"RequestEdgeReregister",
		"RobotGroups",
		"ReleaseMaintenance",
		"SaveLoader",
		"SaveMaintenanceSetup",
		"SceneSync",
		"SendDataToEdge",
		"SourceabilityEvents",
		"SourceabilityPage",
		"SyncScenePoints",
		"TestCommandService",
		"Tracker",
		"UpdateNodeZones",
		"ValidateAdvancedLoadSequence",
	}
	var iface EngineOrchestration
	assertInterfaceWidth(t, "EngineOrchestration", reflect.TypeOf(&iface).Elem(), want)
}
