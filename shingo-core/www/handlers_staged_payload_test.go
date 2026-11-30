//go:build docker

package www

import (
	"encoding/json"
	"net/http"
	"testing"

	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store/nodes"
	"shingocore/store/payloads"
)

// submitStaged POSTs a staged (source → staging → delivery) order through the
// operator door and returns the decoded envelope.
func submitStaged(t *testing.T, h *Handlers, source, staging, delivery, payloadCode string) (*retrieveSpecificResponse, int) {
	t.Helper()
	rec := postJSON(t, h.apiManualOrderSubmit, "/api/orders/spot",
		map[string]any{
			"order_type":    "staged",
			"source_node":   source,
			"staging_node":  staging,
			"delivery_node": delivery,
			"payload_code":  payloadCode,
			"description":   "staged payload test",
			"priority":      1,
		})
	var resp retrieveSpecificResponse
	if rec.Body.Len() > 0 {
		_ = json.NewDecoder(rec.Body).Decode(&resp)
	}
	return &resp, rec.Code
}

// TestStagedOrder_TakesThePayloadFromTheBinNotTheOperator pins that a staged
// order from a named source node carries what is in the bin there: the payload
// picks the robot group and load sequence at dispatch.
//
// Scar: the screen once asked for the payload beside the source node, and the
// order carried the operator's answer, so a mis-click sent the wrong robot to
// a real bin.
func TestStagedOrder_TakesThePayloadFromTheBinNotTheOperator(t *testing.T) {
	t.Parallel()
	sim := simulator.New()
	h, db := testHandlersWithSim(t, sim)
	sd := testdb.SetupStandardData(t, db)

	// A second real payload, so the operator's wrong answer is a valid code and
	// gets past the references check rather than being refused for not existing.
	other := &payloads.Payload{Code: "PART-B", Description: "The other part", UOPCapacity: 1000}
	if err := db.CreatePayload(other); err != nil {
		t.Fatalf("create second payload: %v", err)
	}

	staging := &nodes.Node{Name: "STAGE-FOR-PAYLOAD-TEST", Enabled: true}
	if err := db.CreateNode(staging); err != nil {
		t.Fatalf("create staging node: %v", err)
	}
	delivery := &nodes.Node{Name: "DELIV-FOR-PAYLOAD-TEST", Enabled: true}
	if err := db.CreateNode(delivery); err != nil {
		t.Fatalf("create delivery node: %v", err)
	}

	// The bin actually sitting at the source holds PART-A.
	testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "BIN-STAGED-PAYLOAD")

	// The operator says PART-B.
	resp, status := submitStaged(t, h, sd.StorageNode.Name, staging.Name, delivery.Name, other.Code)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; err=%q", status, resp.Error)
	}

	order, err := db.GetOrder(resp.OrderID)
	if err != nil {
		t.Fatalf("reload order %d: %v", resp.OrderID, err)
	}
	if order.PayloadCode != sd.Payload.Code {
		t.Errorf("order carries payload %q, want %q — the bin at %s holds %q, and that is what is being moved",
			order.PayloadCode, sd.Payload.Code, sd.StorageNode.Name, sd.Payload.Code)
	}
}

// TestStagedOrder_DeclaresTheStagingDropoffExclusive pins the operator door's
// staged order: its persisted steps declare the staging dropoff exclusive and
// leave the delivery dropoff undeclared. Core cannot recognise a staging node
// (a station with no parent fails storageDropoffOf), so undeclared it is
// reserved by nothing; here the request names it (staging_node, required), so
// declaring it is reading the request.
//
// Scar: the fix was first written against the Edge's builders only; this
// handler, the other author of the same five-step shape, kept the bug.
// MUTATION: drop ExclusiveSlot from apiManualOrderSubmit's staging dropoff.
func TestStagedOrder_DeclaresTheStagingDropoffExclusive(t *testing.T) {
	t.Parallel()
	sim := simulator.New()
	h, db := testHandlersWithSim(t, sim)
	sd := testdb.SetupStandardData(t, db)

	// A staging node the way the seeder builds one: a station with NO PARENT.
	// That nil parent is the defect — the role test bails on it before it ever
	// asks about LANE/NGRP.
	staging := &nodes.Node{Name: "STAGE-EXCLUSIVE-TEST", Enabled: true}
	if err := db.CreateNode(staging); err != nil {
		t.Fatalf("create staging node: %v", err)
	}
	delivery := &nodes.Node{Name: "DELIV-EXCLUSIVE-TEST", Enabled: true}
	if err := db.CreateNode(delivery); err != nil {
		t.Fatalf("create delivery node: %v", err)
	}
	testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "BIN-STAGED-EXCLUSIVE")

	resp, status := submitStaged(t, h, sd.StorageNode.Name, staging.Name, delivery.Name, sd.Payload.Code)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; err=%q", status, resp.Error)
	}
	order, err := db.GetOrder(resp.OrderID)
	if err != nil {
		t.Fatalf("reload order %d: %v", resp.OrderID, err)
	}

	// Read the PERSISTED steps. steps_json is what slotNeeds consults on every
	// scanner replay, so this is the same view the reservation actually gets —
	// not the struct the handler happened to build.
	var steps []struct {
		Action        string `json:"action"`
		Node          string `json:"node"`
		ExclusiveSlot bool   `json:"exclusive_slot"`
	}
	if err := json.Unmarshal([]byte(order.StepsJSON), &steps); err != nil {
		t.Fatalf("unmarshal steps_json %q: %v", order.StepsJSON, err)
	}

	sawStaging := false
	for i, s := range steps {
		if s.Action != "dropoff" {
			continue
		}
		switch s.Node {
		case staging.Name:
			sawStaging = true
			if !s.ExclusiveSlot {
				t.Errorf("step %d: the staging dropoff at %s is not declared exclusive.\n"+
					"Core's role test cannot see a staging node, so undeclared it is reserved by "+
					"nothing and capacity-checked by nothing — a second order takes it and the "+
					"first robot arrives to a full node holding a bin.\n"+
					"steps_json: %s", i, staging.Name, order.StepsJSON)
			}
		case delivery.Name:
			if s.ExclusiveSlot {
				t.Errorf("step %d: the DELIVERY dropoff at %s is declared exclusive. On this form "+
					"the delivery node is routinely a line node, and gating a line dropoff "+
					"re-creates the deadlock 2b05dce fixed", i, delivery.Name)
			}
		}
	}
	if !sawStaging {
		t.Fatalf("no dropoff at the staging node in steps_json %q — the plan shape changed and this "+
			"test is now vacuous", order.StepsJSON)
	}
}

// TestStagedOrder_KeepsTheOperatorsPayloadWhenTheSourceIsAGroup is the other
// half of the rule, and the reason it is not "always derive".
//
// A group source is a different question. There the payload is not a
// description of a known bin — it is the SELECTOR the resolver uses to choose
// one among the group's children (resolveStepNode in dispatch/complex_steps.go
// consults payloadCode only for synthetic NGRPs). Overwriting it would be
// answering the question the operator was actually asked.
func TestStagedOrder_KeepsTheOperatorsPayloadWhenTheSourceIsAGroup(t *testing.T) {
	t.Parallel()
	sim := simulator.New()
	h, db := testHandlersWithSim(t, sim)
	sd := testdb.SetupStandardData(t, db)

	other := &payloads.Payload{Code: "PART-B", Description: "The other part", UOPCapacity: 1000}
	if err := db.CreatePayload(other); err != nil {
		t.Fatalf("create second payload: %v", err)
	}

	svc := h.engine.NodeService()
	groupID, err := svc.CreateNodeGroup("SUPERMARKET-FOR-PAYLOAD-TEST")
	if err != nil {
		t.Fatalf("create node group: %v", err)
	}
	testdb.MarkGroup(t, db, groupID)
	group, err := db.GetNode(groupID)
	if err != nil {
		t.Fatalf("reload node group: %v", err)
	}
	laneID, err := svc.AddLane(groupID, "SUPERMARKET-FOR-PAYLOAD-TEST-L1")
	if err != nil {
		t.Fatalf("add lane: %v", err)
	}

	// One PART-B bin parked inside the group, so the selector has something to
	// select. The bin's own node is a slot in a lane, not the group itself.
	slot := &nodes.Node{Name: "SUPERMARKET-FOR-PAYLOAD-TEST-L1-S1", Enabled: true, ParentID: &laneID}
	if err := db.CreateNode(slot); err != nil {
		t.Fatalf("create group slot: %v", err)
	}
	testdb.CreateBinAtNode(t, db, other.Code, slot.ID, "BIN-STAGED-GROUP")

	staging := &nodes.Node{Name: "STAGE-FOR-GROUP-TEST", Enabled: true}
	if err := db.CreateNode(staging); err != nil {
		t.Fatalf("create staging node: %v", err)
	}
	delivery := &nodes.Node{Name: "DELIV-FOR-GROUP-TEST", Enabled: true}
	if err := db.CreateNode(delivery); err != nil {
		t.Fatalf("create delivery node: %v", err)
	}
	_ = sd

	resp, status := submitStaged(t, h, group.Name, staging.Name, delivery.Name, other.Code)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; err=%q", status, resp.Error)
	}

	order, err := db.GetOrder(resp.OrderID)
	if err != nil {
		t.Fatalf("reload order %d: %v", resp.OrderID, err)
	}
	if order.PayloadCode != other.Code {
		t.Errorf("order carries payload %q, want %q — a group source has no single bin to read, so the operator's pick is the input, not a guess to be corrected",
			order.PayloadCode, other.Code)
	}
}
