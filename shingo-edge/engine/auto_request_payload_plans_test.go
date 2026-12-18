package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/internal/testdb"
	"shingoedge/store"
	"shingoedge/store/processes"
)

var updateAutoRequestPlans = flag.Bool("update-auto-request-plans", false,
	"rewrite testdata/auto-request-payload-plans.golden.txt")

// TestAutoRequestPayload_OnlyTheFingerprintMoves: auto request part moves
// nothing but the fingerprint. For every configurable swap mode and both
// roles, a process whose running and target styles both hold a value previews,
// plans and builds its steady state byte for byte as the same process with the
// field blank: the target's preview (actions, order count, findings, the
// steady steps), the running style's preview, and the desktop's changeover
// plan. The column is gone (Edge v55) and no database this build accepts holds
// it, so the golden, the blank process's answers, is what holds.
func TestAutoRequestPayload_OnlyTheFingerprintMoves(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	b.WriteString("# Every configurable mode x role: the target's preview, the running style's preview and the\n")
	b.WriteString("# desktop's changeover plan, fingerprints left out. The same with Auto request part set (asserted).\n")
	for _, mode := range protocol.ConfigurableSwapModes() {
		for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
			name := string(mode) + "/" + string(role)
			blank := autoRequestPlans(t, mode, role)
			b.WriteString("\n== " + name + "\n" + blank.text)
		}
	}
	got := []byte(b.String())
	path := filepath.Join("testdata", "auto-request-payload-plans.golden.txt")
	if *updateAutoRequestPlans {
		testutil.MustNoErr(t, os.WriteFile(path, got, 0o644), "write golden")
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("no %s (%v); regenerate with -update-auto-request-plans", path, err)
	}
	if !bytes.Equal(bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n")), got) {
		t.Errorf("%s moved: a plan, a preview or a steady step is not what it was; regenerate only for a named change", path)
	}
}

type autoRequestAnswer struct {
	text        string
	fingerprint string
}

// autoRequestPlans seeds one process in mode and role: a running style on
// PART-OLD and a target on PART-NEW at LINE (and its partner PAIR on a
// sequential line, PAIR being the press's back position on an index press),
// every required field set.
func autoRequestPlans(t *testing.T, mode protocol.SwapMode, role protocol.ClaimRole) autoRequestAnswer {
	t.Helper()
	path := testdb.Path(t)
	db, err := store.Open(path)
	testutil.MustNoErr(t, err, "open")
	pid, err := db.CreateProcess("ARP", "auto request part", "", "", false)
	testutil.MustNoErr(t, err, "process")
	for i, n := range []string{"LINE", "PAIR"} {
		id, err := db.CreateProcessNode(processes.NodeInput{ProcessID: pid, CoreNodeName: n, Code: n, Name: n, Sequence: i + 1, Enabled: true})
		testutil.MustNoErr(t, err, "node "+n)
		db.EnsureProcessNodeRuntime(id)
	}
	from, err := db.CreateStyle("ARP-RUNNING", "", pid)
	testutil.MustNoErr(t, err, "running style")
	to, err := db.CreateStyle("ARP-TARGET", "", pid)
	testutil.MustNoErr(t, err, "target style")
	testutil.MustNoErr(t, db.SetActiveStyle(pid, &from), "active style")
	claim := func(style int64, node, partner, part string) {
		in := processes.NodeClaimInput{StyleID: style, CoreNodeName: node, Role: role, SwapMode: mode, PayloadCode: part,
			InboundSource: "ARP-SRC", OutboundDestination: "ARP-DST"}
		switch mode {
		case protocol.SwapModeSingleRobot:
			in.InboundStaging, in.OutboundStaging = "ARP-STG-IN", "ARP-STG-OUT"
		case protocol.SwapModeTwoRobot:
			in.InboundStaging = "ARP-STG-IN"
		case protocol.SwapModeTwoRobotPressIndex, protocol.SwapModeSequential:
			in.PairedCoreNode = partner
		}
		_, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in)
		testutil.MustNoErr(t, err, "claim "+node)
	}
	for _, s := range []struct {
		id   int64
		part string
	}{{from, "PART-OLD"}, {to, "PART-NEW"}} {
		claim(s.id, "LINE", "PAIR", s.part)
		if mode == protocol.SwapModeSequential {
			claim(s.id, "PAIR", "LINE", s.part)
		}
	}
	t.Cleanup(func() { _ = db.Close() })

	eng := testEngine(t, db)
	coreNeverAnswers(t, eng)
	if mode == protocol.SwapModeSequential {
		// The parts ride different carriers, so the parked side's empty is not
		// one the target rides and is swapped (sequentialParkedSideReuses).
		eng.SetPayloadBinTypes([]protocol.PayloadBinTypeInfo{
			{PayloadCode: "PART-OLD", BinTypeCode: "ARP-CART-OLD"}, {PayloadCode: "PART-NEW", BinTypeCode: "ARP-CART-NEW"}})
	}
	preview := func(style int64) *FlowPreview {
		p, err := eng.PreviewFlow(context.Background(), pid, FlowPreviewRequest{ToStyleID: style, Cells: cellsOf(t, db, style), Steps: true})
		var none *FlowNoOrdersError
		if errors.As(err, &none) {
			return none.Preview
		}
		testutil.MustNoErr(t, err, "preview")
		return p
	}
	target, running := preview(to), preview(from)
	plan, err := eng.PreviewChangeoverPlan(pid, to)
	testutil.MustNoErr(t, err, "changeover plan")
	planJSON, err := json.Marshal(plan)
	testutil.MustNoErr(t, err, "marshal plan")
	return autoRequestAnswer{
		text: "target:  " + previewJSON(t, target) + "\nrunning: " + previewJSON(t, running) +
			"\nplan:    " + string(planJSON) + "\n",
		fingerprint: target.Fingerprint + running.Fingerprint,
	}
}
