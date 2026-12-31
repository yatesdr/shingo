// flow_compose.go — the flow composer's engine verbs: preview a draft flow
// without writing, save it in one transaction under the fingerprint it was
// previewed with, and recompute that fingerprint for a start.
//
// The composer builds a flow in memory and must see the orders it would fire
// BEFORE anything is written — save-as-you-go was killed because a half-built
// style reaches Core's sourceability feed and every station's picker flaps
// NO PARTS. So the planner has a seam that takes claims (planChangeoverFrom),
// the preview and save sit on it, and a fingerprint of the stored rows the
// preview was planned over is what save and start check.

package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingoedge/domain"
	"shingoedge/domain/flowspec"
	"shingoedge/engine/changeover"
	"shingoedge/service"
	"shingoedge/store/processes"
)

// FlowPreviewRequest is a draft to plan.
//
// NO ReplaceAll. A request carries the WHOLE flow for its style — the picture
// IS the flow, so a target-style claim the picture does not show is a
// deletion — and that was already true of all six producers on this tree.
// The option existed as `false` on paper only, and it was the one path on
// which preview and save validated different sets: with a partial request the
// preview validated the carried claims and the save never touched them, so a
// draft could preview clean and save a flow nobody had previewed.
type FlowPreviewRequest struct {
	ToStyleID int64
	Cells     []domain.FlowCell
	// Mint is flow/preview's mint form (pick-a-part U3): a recipe and parts
	// instead of cells. Set, it is the whole request — ToStyleID and Cells are
	// decided by the mint plan (engine.previewMint).
	Mint *MintRequest
	// Preflight asks Core whether the draft's parts exist. Off by default:
	// this is a network call, the edit loop makes a preview every 400 ms, and
	// only the HMI's confirm sheet reads the answer. See flowPreflight.
	Preflight bool
	// Steps asks for the draft's steady state (FlowPreview.Steady): every
	// cell's legs as its position's REQUEST would build them. Off by default,
	// like Preflight: the edit loop does not read it. Pure builders over the
	// draft, so asking costs no statement (TestPreviewFlow_ReadsOncePerRequest).
	// The setup check (noSpotFindings) reads those legs, so its warning rides
	// only a preview that asks for them.
	Steps bool
	// TakenOff is the payload codes the engineer took off this flow in the
	// draft. Request intent, not flow content: it is never stored and is not
	// in the fingerprint, which is over the stored rows. It only tells the
	// unplaced-part finding which of the parts the stored flow ran and the
	// draft does not place were taken off on purpose — see
	// domain.ValidateFlowPartsPlaced.
	TakenOff []string
}

// FlowPreflight is Core's answer about the draft's parts.
type FlowPreflight struct {
	// State is "ok", "missing" or "unchecked". Unchecked means Core could not
	// be asked — never an error for a preview, the picture stays live.
	State string `json:"state"`
	// Missing is the parts with no bin free right now; Absent is the subset
	// with no bin at all. The confirm sheet says "no bin" only of Absent.
	Missing []string `json:"missing"`
	Absent  []string `json:"absent"`
}

const (
	FlowPreflightOK        = "ok"
	FlowPreflightMissing   = "missing"
	FlowPreflightUnchecked = "unchecked"
)

// FlowPreview is what the composer renders: the orders that would fire, the
// findings that block, the nodes nothing can be planned for, Core's word on
// the parts, and the fingerprint of the stored rows this was planned over.
// The handler writes it verbatim.
type FlowPreview struct {
	Actions []changeover.PreviewAction `json:"actions"`
	// OrderCount is nil, and the field absent from the wire, when the target
	// is the style the press is RUNNING: that flow is not planned, so there
	// is no count to give. Absent and not zero, because zero is a real and
	// different answer — "this flow fires no orders" is a blocked bar, and a
	// running style whose saved changes land at the next changeover is not
	// blocked.
	OrderCount  *int                 `json:"order_count,omitempty"`
	Findings    []domain.NodeFinding `json:"findings"`
	Unresolved  []string             `json:"unresolved"`
	Preflight   FlowPreflight        `json:"preflight"`
	Fingerprint string               `json:"fingerprint"`
	// Running marks the preview of the running style: validated, fingerprinted
	// and not planned. The bar reads it rather than inferring it from a missing
	// count, which would also be true of a preview that failed to plan.
	Running bool `json:"running,omitempty"`
	// AlreadyDone names the nodes the styles change where what the incoming one
	// wants already stands (ChangeoverNodeDiff.AlreadyDone): a changeover planned again after a
	// cancel. They move nothing, so a flow whose every change is already done
	// fires no orders and is still a changeover to start — the style flips at
	// cutover — not a flow that "changes nothing".
	AlreadyDone []string `json:"already_done,omitempty"`
	// Mint is set on a mint preview: the style the parts resolve to or would
	// mint, and where each part lands.
	Mint *MintFacts `json:"mint,omitempty"`
	// Steady is set when the request asked (FlowPreviewRequest.Steps): one
	// entry per cell of the request, its steady-state orders as Core would
	// receive them (steadyCells). Carried on the running style's preview and
	// on a FlowNoOrdersError's too, since neither depends on the plan.
	Steady []SteadyCell `json:"steady,omitempty"`
}

// Orders is the count for a preview that planned, and 0 for one that did not.
// Callers that need the distinction read OrderCount directly.
func (p *FlowPreview) Orders() int {
	if p == nil || p.OrderCount == nil {
		return 0
	}
	return *p.OrderCount
}

// FlowSaveRequest is a flow to write. It names no station: the save writes
// a style's claims, and no part of it reads which screen it came from.
// CalledBy is the handler's (see Source below); the client never sends it.
type FlowSaveRequest struct {
	ToStyleID   int64
	Cells       []domain.FlowCell
	Fingerprint string
	// Source and CalledBy are the claim's authorship, the handler's to
	// decide, never the body's: domain.ClaimSourceAdmin with the session user
	// for a save in an authenticated session (the desktop),
	// domain.ClaimSourceHMI with the station's name for one without. An empty
	// Source is refused, not defaulted (ErrFlowSourceUnset).
	Source   string
	CalledBy string
	// SourcePresetID / SourcePresetVersion are the preset an APPLY came from
	// (U10), and nil on every other save.
	//
	// POINTER-GATED, AND THAT IS THE WHOLE DESIGN. Expand speaks these two
	// columns only when they are set, so a hand edit of a preset-applied flow
	// leaves the provenance alone and the row keeps saying where its shape
	// came from — which is exactly what makes drift computable: the claim says
	// "I came from v2", the compare says whether it still looks like v2, and
	// the two answers are independent. A save that overwrote the provenance
	// with nothing would turn every manual edit into a lost lineage.
	SourcePresetID      *int64
	SourcePresetVersion *int

	// stamp is the mint's (engine.MintStyle), never a handler's: it is
	// applied to every draft input before validation — the minted claim's
	// cell facts (containment route, curtain) that no other style lends it.
	stamp func(*domain.NodeClaimInput)
	// occupancy is SaveFlow's own: the bins copy read for a save to the
	// running style, BEFORE the transaction (runningMoveOccupancy).
	occupancy runningOccupancy
}

// runningOccupancy is what the bins copy said, before a save's transaction,
// about every node the running style names or the draft would name. The
// read is taken outside the transaction because a miss in the copy refreshes
// the watch list from the database, and on a one-connection store a read on
// the pool from inside the transaction waits on the transaction itself.
type runningOccupancy struct {
	rows map[string]protocol.NodeBinsRow
	err  error
}

// runningMoveOccupancy reads the bins copy for every node the running style's
// stored claims and the request's cells name: one claims read and one read of
// the held copy (no statement, but for a miss's rebuild of the station lists,
// binsForDecision). Only a save to the running style asks. A name the copy
// holds no row for and the watch list does not hold is put on it (watchAlso),
// so the refusal's retry after Core's answer is decided from its row.
func (e *Engine) runningMoveOccupancy(req FlowSaveRequest) runningOccupancy {
	stored, err := e.db.ListStyleNodeClaims(req.ToStyleID)
	if err != nil {
		return runningOccupancy{err: err}
	}
	names := claimPlaces(stored)
	for _, c := range req.Cells {
		in := domain.Expand(c, nil, "", "")
		for _, n := range append(in.Positions(), in.InboundStaging, in.OutboundStaging) {
			if n != "" {
				names[n] = processes.NodeClaim{}
			}
		}
	}
	list := make([]string, 0, len(names))
	for n := range names {
		list = append(list, n)
	}
	sort.Strings(list)
	rows, err := e.binsForDecision(list...)
	var unrowed []string
	for _, n := range list {
		if _, ok := rows[n]; !ok {
			unrowed = append(unrowed, n)
		}
	}
	e.watchAlso(unrowed...)
	return runningOccupancy{rows: rows, err: err}
}

// FlowSaveResult is what a save returns: the NEW fingerprint (post-save),
// which start then carries, and the row counts: Written the claims saved,
// Deleted the stored ones the request left out.
type FlowSaveResult struct {
	Fingerprint string `json:"fingerprint"`
	Written     int    `json:"written"`
	Deleted     int    `json:"deleted"`
}

var (
	// ErrFlowStale: the stored rows no longer match the fingerprint the
	// caller carries. Preview again.
	ErrFlowStale = errors.New("the flow changed since it was previewed — preview again")
	// ErrFlowComposerDisabled: the process's HMI setup is off, so the floor
	// may not write a flow. The sentence is shown to the operator as is.
	ErrFlowComposerDisabled = errors.New("HMI setup is off for this process: an engineer sets up its styles on the desktop")

	// ErrFlowSourceUnset refuses a save whose caller did not say which surface
	// made it. Refused, not defaulted: MaterializeClaim reads an empty source
	// as domain.ClaimSourceAdmin (domain/flow.go), so a caller that forgot
	// would write "a person on the desktop did this" on every claim it touched.
	ErrFlowSourceUnset = errors.New("a flow save must say which surface made it")
)

// FlowNoOrdersError is a preview that fires nothing. It carries the preview
// so the caller can still show the findings and the unresolved nodes — the
// reason there is nothing to fire is usually one of them.
type FlowNoOrdersError struct {
	Preview *FlowPreview
}

func (e *FlowNoOrdersError) Error() string {
	reason := "the flow fires no orders: nothing changes at any position"
	if p := e.Preview; p != nil {
		var parts []string
		for _, a := range p.Actions {
			if a.Error != "" {
				parts = append(parts, a.CoreNodeName+": "+a.Error)
			}
		}
		if len(p.Unresolved) > 0 {
			parts = append(parts, "no process node for "+strings.Join(p.Unresolved, ", "))
		}
		if len(parts) > 0 {
			reason = "the flow fires no orders: " + strings.Join(parts, "; ")
		}
	}
	return reason
}

// FlowValidationError is a save refused by the claim validator: nothing was
// written.
type FlowValidationError struct {
	Findings []domain.NodeFinding
}

func (e *FlowValidationError) Error() string {
	if len(e.Findings) == 0 {
		return "invalid flow"
	}
	return e.Findings[0].CoreNodeName + ": " + e.Findings[0].Message
}

// flowDraft is a request's cells expanded over the target style's stored
// claims: one entry per cell, and the stored claims the request did not
// mention, which are deletions.
type flowDraft struct {
	cells []flowDraftCell
	// removed are the stored claims the request left out. A request carries
	// the whole flow, so that is every one of them it did not name.
	removed []processes.NodeClaim
}

type flowDraftCell struct {
	cell  domain.FlowCell
	prior *processes.NodeClaim
	input domain.NodeClaimInput
	claim processes.NodeClaim
}

// claims is the target style as the draft would leave it — what the planner
// sees.
func (d flowDraft) claims() []processes.NodeClaim {
	out := make([]processes.NodeClaim, 0, len(d.cells))
	for _, c := range d.cells {
		out = append(out, c.claim)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CoreNodeName < out[j].CoreNodeName })
	return out
}

// inputs is every effective to-claim as a write, for the validator. It is the
// cells and nothing else: there are no carried claims, because a request that
// does not name a position is deleting it.
func (d flowDraft) inputs() []domain.NodeClaimInput {
	out := make([]domain.NodeClaimInput, 0, len(d.cells))
	for _, c := range d.cells {
		out = append(out, c.input)
	}
	return out
}

func draftFlow(toStyleID int64, stored []processes.NodeClaim, cells []domain.FlowCell,
	source, calledBy string, presetID *int64, presetVersion *int) flowDraft {
	byNode := make(map[string]*processes.NodeClaim, len(stored))
	for i := range stored {
		byNode[stored[i].CoreNodeName] = &stored[i]
	}
	var d flowDraft
	seen := map[string]bool{}
	for _, cell := range cells {
		cell.CoreNodeName = strings.TrimSpace(cell.CoreNodeName)
		prior := byNode[cell.CoreNodeName]
		in := domain.Expand(cell, prior, source, calledBy)
		in.StyleID = toStyleID
		// Provenance rides along when the caller has it, and is left NIL
		// otherwise so the store's pointer-gated update does not touch the
		// columns. See FlowSaveRequest.
		in.SourcePresetID, in.SourcePresetVersion = presetID, presetVersion
		d.cells = append(d.cells, flowDraftCell{cell: cell, prior: prior, input: in, claim: domain.MaterializeClaim(in, prior)})
		seen[cell.CoreNodeName] = true
	}
	// A stored claim the request does not name is a DELETION. The request is
	// the whole flow; see FlowPreviewRequest.
	for _, c := range stored {
		if !seen[c.CoreNodeName] {
			d.removed = append(d.removed, c)
		}
	}
	return d
}

// claimContext resolves this process's validation context once per request:
// the process, every position on the Edge (a derived seat is none, so a claim
// naming another process's back position warns as it did), Core's node set
// and the plant map's points.
//
// THE ONE BUILDER, shared with www's claim doors through
// domain.NewClaimContextSet. There were two, and the second said in its own
// comment that it mirrored the first.
func (e *Engine) claimContext(processID int64) (domain.ClaimContextSet, error) {
	nodes, err := e.db.ListProcessPositions()
	if err != nil {
		// Could not look. The set stays unchecked and the validator skips the
		// membership and key-route checks rather than refusing a write on a
		// question it could not ask.
		return domain.ClaimContextSet{}, nil
	}
	in := domain.ClaimContextInput{
		StyleProcessID:   processID,
		Nodes:            make([]domain.ClaimContextNode, 0, len(nodes)),
		KnownScenePoints: e.ScenePointNames(),
	}
	for i := range nodes {
		in.Nodes = append(in.Nodes, domain.ClaimContextNode{
			CoreNodeName: nodes[i].CoreNodeName, ProcessID: nodes[i].ProcessID,
		})
	}
	if known := e.CoreNodes(); len(known) > 0 {
		in.KnownCoreNodes = make(map[string]bool, len(known))
		for name := range known {
			in.KnownCoreNodes[name] = true
		}
		in.Kinds = e.CoreNodeKinds()
	}
	return domain.NewClaimContextSet(in), nil
}

// validateFlowInputs runs the save-time validator over every input and
// returns its ERRORS as node findings on the to side. Warnings do not block a
// save, so they are not findings here; the ones on a routing field, which the
// composer can act on, reach the preview through flowWarnings.
func validateFlowInputs(ctx domain.ClaimContextSet, inputs []domain.NodeClaimInput) []domain.NodeFinding {
	var out []domain.NodeFinding
	for _, in := range inputs {
		for _, f := range domain.ValidateNodeClaim(in, ctx.ForNode(in.CoreNodeName)) {
			if f.Severity != domain.SeverityError {
				continue
			}
			out = append(out, domain.NodeFinding{
				CoreNodeName: in.CoreNodeName, Side: flowspec.SideTo, Field: flowspec.Field(f.Field),
				Severity: domain.SeverityError, Message: f.Message,
			})
		}
	}
	return out
}

// flowWarnings is the save-time validator's WARNINGS on a routing field, as
// node findings on the to side, for the preview alone. A routing field is a
// chip the engineer can act on, so its warning is drawn as the composer bar's
// note and never blocks the save: SaveFlow refuses on validateFlowInputs'
// errors only. One rides today: a Sequential A/B position with no partner, a
// one-node line. A warning about the node itself
// (the membership warning) or the plant map (a key route not checked) is the
// advice validateFlowInputs keeps off the composer, and stays off it.
func flowWarnings(ctx domain.ClaimContextSet, inputs []domain.NodeClaimInput) []domain.NodeFinding {
	routing := map[string]bool{}
	for _, f := range flowspec.RoutingFields() {
		routing[string(f)] = true
	}
	var out []domain.NodeFinding
	for _, in := range inputs {
		for _, f := range domain.ValidateNodeClaim(in, ctx.ForNode(in.CoreNodeName)) {
			if f.Severity != domain.SeverityWarning || !routing[f.Field] {
				continue
			}
			out = append(out, domain.NodeFinding{
				CoreNodeName: in.CoreNodeName, Side: flowspec.SideTo, Field: flowspec.Field(f.Field),
				Severity: domain.SeverityWarning, Message: f.Message,
			})
		}
	}
	return out
}

// sortFindings orders findings by node, side, field, message so two runs
// over the same claims render the same list.
func sortFindings(findings []domain.NodeFinding) []domain.NodeFinding {
	if findings == nil {
		return []domain.NodeFinding{}
	}
	sort.SliceStable(findings, func(i, j int) bool {
		a, b := findings[i], findings[j]
		if a.CoreNodeName != b.CoreNodeName {
			return a.CoreNodeName < b.CoreNodeName
		}
		if a.Side != b.Side {
			return a.Side < b.Side
		}
		if a.Field != b.Field {
			return a.Field < b.Field
		}
		return a.Message < b.Message
	})
	return findings
}

// flowPreflight asks Core about the draft's parts. Core unavailable, or a
// failed call, is unchecked: the preview stays live and says the inventory was
// not checked. PreviewFlow asks it only when the caller asks (?preflight=1),
// the one request the HMI's confirm sheet makes, not on the edit loop; every
// other preview returns FlowPreflightUnchecked. The context is the request's,
// so an operator who leaves the screen takes the Core call with them.
func (e *Engine) flowPreflight(ctx context.Context, claims []processes.NodeClaim) FlowPreflight {
	unchecked := FlowPreflight{State: FlowPreflightUnchecked, Missing: []string{}, Absent: []string{}}
	if e.preflightChecker == nil {
		return unchecked
	}
	got, err := e.preflightChecker.PreflightPayloads(ctx, service.PayloadCodesOf(claims))
	if err != nil {
		e.logFn("flow preview: inventory not checked: %v", err)
		return unchecked
	}
	if len(got.Missing) == 0 {
		return FlowPreflight{State: FlowPreflightOK, Missing: []string{}, Absent: []string{}}
	}
	absent := append([]string{}, got.Absent...)
	sort.Strings(got.Missing)
	sort.Strings(absent)
	return FlowPreflight{State: FlowPreflightMissing, Missing: got.Missing, Absent: absent}
}

// PreviewFlow plans a draft flow for the target style exactly as a start
// would plan the saved one, and writes nothing: no rows, no cancelled
// orders, no post-cutover flag cleared, no outbox row.
//
// Returns *FlowNoOrdersError (with the preview attached) when the plan fires
// nothing, ErrStyleAlreadyRunning / ErrChangeoverActive when the seam's gates
// refuse — the same words the desktop preview has always used.
func (e *Engine) PreviewFlow(ctx context.Context, processID int64, req FlowPreviewRequest) (*FlowPreview, error) {
	if req.Mint != nil {
		return e.previewMint(ctx, processID, req)
	}
	// ONE READ OF EACH THING. GetProcess ran three times per preview (here,
	// inside the fingerprint, and again inside the planner) and the process
	// nodes three times; the pull snapshot was walked twice. They are all
	// hoisted here and handed down.
	process, err := e.db.GetProcess(processID)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var fromClaims []processes.NodeClaim
	if process.ActiveStyleID != nil {
		if fromClaims, err = e.db.ListStyleNodeClaims(*process.ActiveStyleID); err != nil {
			return nil, fmt.Errorf("list from-style claims: %w", err)
		}
	}
	stored, err := e.db.ListStyleNodeClaims(req.ToStyleID)
	if err != nil {
		return nil, fmt.Errorf("list to-style claims: %w", err)
	}
	// The draft is stamped as the station would stamp it; the stamp is not
	// planned over and not fingerprinted, so any name will do here.
	// A preview writes nothing, so it carries no provenance: the columns are
	// not in the fingerprint (flow_fingerprint.go's column list), so a preview
	// and the save that follows it agree either way.
	draft := draftFlow(req.ToStyleID, stored, req.Cells, domain.ClaimSourceHMI, "", nil, nil)
	toClaims := draft.claims()
	// The steady state is the draft's alone, so it is taken here, ahead of the
	// running style's return and the plan.
	var steady []SteadyCell
	if req.Steps {
		steady = steadyCells(draft)
	}

	fingerprint, err := domain.FlowFingerprint(processID, process.ActiveStyleID, fromClaims, req.ToStyleID, stored)
	if err != nil {
		return nil, err
	}
	claimCtx, err := e.claimContext(processID)
	if err != nil {
		return nil, err
	}
	findings := validateFlowInputs(claimCtx, draft.inputs())
	findings = append(findings, flowWarnings(claimCtx, draft.inputs())...)
	findings = append(findings, noSpotFindings(draft, steady, e.loaders())...)
	findings = append(findings, domain.ValidateFlowPartsPlaced(stored, toClaims, req.TakenOff)...)

	// The running style is not planned: a save to it lands at the next
	// changeover, and planChangeoverFrom refuses a changeover to the running
	// style, so the preview returns the validator's findings and the
	// fingerprint only (no count, actions, preflight or readiness check).
	if process.ActiveStyleID != nil && *process.ActiveStyleID == req.ToStyleID {
		return &FlowPreview{
			Actions:     []changeover.PreviewAction{},
			Findings:    sortFindings(findings),
			Unresolved:  []string{},
			Preflight:   FlowPreflight{State: FlowPreflightUnchecked, Missing: []string{}},
			Fingerprint: fingerprint,
			Running:     true,
			Steady:      steady,
		}, nil
	}

	plan, err := e.planChangeoverFrom(processID, req.ToStyleID, fromClaims, toClaims)
	if err != nil {
		return nil, err
	}
	tooling := e.toolingWithCarryOuts(plan.tooling, plan.fromClaims, plan.toClaims, plan.nodes)
	orderPlan, skipped := BuildChangeoverPlanReporting(plan.diffs, plan.nodes, e.cfg.AutoConfirm(), plan.pulls, tooling, plan.places)

	findings = append(findings, planFindings(orderPlan, findings)...)

	count := orderPlan.OrderCount()
	preview := &FlowPreview{
		Actions:     make([]changeover.PreviewAction, 0, len(orderPlan.Actions)),
		OrderCount:  &count,
		Findings:    sortFindings(findings),
		Unresolved:  unionNames(plan.unresolvedParticipants, skipped),
		Preflight:   FlowPreflight{State: FlowPreflightUnchecked, Missing: []string{}},
		Fingerprint: fingerprint,
		Steady:      steady,
	}
	// Core is asked only when the caller says it is about to act on the
	// answer — see flowPreflight.
	if req.Preflight {
		preview.Preflight = e.flowPreflight(ctx, toClaims)
	}
	for _, a := range orderPlan.Actions {
		preview.Actions = append(preview.Actions, changeover.ToPreviewAction(a))
	}
	for _, d := range plan.diffs {
		if d.AlreadyDone {
			preview.AlreadyDone = append(preview.AlreadyDone, d.CoreNodeName)
		}
	}
	if count == 0 && len(preview.AlreadyDone) == 0 {
		return preview, &FlowNoOrdersError{Preview: preview}
	}
	return preview, nil
}

// planFindings is the save preview's pair check: the planner's own answer for
// the running style into the draft, as findings, so the screen and START
// cannot disagree. A position it cannot plan is an error on the field and the
// side it names (cannotPlanError), any other refusal an error on the position
// (START refuses on either, rule 13; SaveFlow plans nothing, so each is marked
// FindingStartCheck); a position it plans by rule 8's direct trip is a
// warning, which refuses nothing. A blank that said already names as an error
// is not said again: the save's sentence is the one that stops the save too.
func planFindings(plan changeover.Plan, said []domain.NodeFinding) []domain.NodeFinding {
	var out []domain.NodeFinding
	for _, a := range plan.Actions {
		switch {
		case a.Err != nil:
			f := domain.NodeFinding{CoreNodeName: a.CoreNodeName, Severity: domain.SeverityError, Message: a.Err.Error(),
				Check: domain.FindingStartCheck}
			if c, ok := errors.AsType[*cannotPlanError](a.Err); ok {
				f.Side, f.Field = c.Side, c.Field
				if slices.ContainsFunc(said, func(s domain.NodeFinding) bool {
					return s.Severity == domain.SeverityError && s.CoreNodeName == f.CoreNodeName && s.Side == f.Side && s.Field == f.Field
				}) {
					continue
				}
			}
			out = append(out, f)
		case a.Warning != "":
			out = append(out, domain.NodeFinding{CoreNodeName: a.CoreNodeName, Severity: domain.SeverityWarning,
				Message: a.CoreNodeName + ": " + a.Warning})
		}
	}
	return out
}

// unionNames is a ∪ b in order, deduped, never nil.
func unionNames(a, b []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, list := range [][]string{a, b} {
		for _, n := range list {
			if n == "" || seen[n] {
				continue
			}
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

// FlowFingerprint is the fingerprint of the stored rows a preview of
// toStyleID would be planned over right now. Recomputed on every check,
// never stored.
func (e *Engine) FlowFingerprint(processID, toStyleID int64) (string, error) {
	return flowFingerprintOn(e.db.DB, processID, toStyleID)
}

func flowFingerprintOn(db processes.DBTX, processID, toStyleID int64) (string, error) {
	_, _, fp, err := flowRowsAndFingerprint(db, processID, toStyleID)
	return fp, err
}

// flowRowsAndFingerprint reads the rows a fingerprint is over and returns
// both — the claims AND the hash, from one pass.
//
// THE CALLER NEEDS THE ROWS TOO. The save read the to-side claims to compute
// the fingerprint, threw them away, and immediately re-read the same rows to
// build the draft; and then, after the transaction had committed, read all of
// them a third time to report the new fingerprint. Returning what was already
// read is the whole fix.
func flowRowsAndFingerprint(db processes.DBTX, processID, toStyleID int64) (from, to []processes.NodeClaim, fingerprint string, err error) {
	process, err := processes.Get(db, processID)
	if err != nil {
		return nil, nil, "", err
	}
	if process.ActiveStyleID != nil {
		if from, err = processes.ListClaims(db, *process.ActiveStyleID); err != nil {
			return nil, nil, "", fmt.Errorf("list from-style claims: %w", err)
		}
	}
	if to, err = processes.ListClaims(db, toStyleID); err != nil {
		return nil, nil, "", fmt.Errorf("list to-style claims: %w", err)
	}
	fingerprint, err = domain.FlowFingerprint(processID, process.ActiveStyleID, from, toStyleID, to)
	if err != nil {
		return nil, nil, "", err
	}
	return from, to, fingerprint, nil
}

// keptSpots is the spots a style's stored claims keep, for the dedicated-spot
// check to compare with what a save leaves.
func keptSpots(stored []processes.NodeClaim) []processes.KeptSpot {
	var out []processes.KeptSpot
	for _, c := range stored {
		if c.KeepStagedNode != "" {
			out = append(out, processes.KeptSpot{StyleID: c.StyleID, Line: c.CoreNodeName, Spot: c.KeepStagedNode})
		}
	}
	return out
}

// ErrRunningPositionMove refuses the one mid-run edit the runtime cannot
// follow: moving the RUNNING style off a position while its bin is on it.
// THE SENTINEL LIVES IN domain, where the store can raise it. This alias is
// what www's status mapping and the engine's own callers already match on.
var ErrRunningPositionMove = domain.ErrRunningPositionMove

// refuseRunningPositionMove is the one gate on a save to the running style
// (docs/data-model.md, "Saving the running style's flow"). Sources,
// destinations and routes save freely and take effect on the next trip. A
// position may change only when no bin is left behind: the diff runs over
// every node every claim names (claimPlaces: head, paired position,
// stagings), and a node that stops being named while it holds a bin is
// refused, as is a newly named node holding another part's bin. The occupancy
// is read before the transaction (runningMoveOccupancy) and handed in, so this
// is pure; a copy that cannot answer is the Edge waiting on Core
// (BinsNotCurrent), and a node Core has not said about is named as not known.
// PIN: TestRunningMove_ABareLeavingPositionSaves, TestRunningMove_ALeavingPositionHoldingABinIsRefusedWithTheCoreFirstWords, TestRunningMove_AMoveOntoAnotherPartsBinIsRefused, TestRunningMove_AStagingChangeThatUnnamesACarrierIsRefused, TestRunningMove_NoCopyIsARetryNotAGuess
func refuseRunningPositionMove(stored []processes.NodeClaim, draft flowDraft, occ runningOccupancy) error {
	was := claimPlaces(stored)
	now := claimPlaces(draft.claims())
	var leaving, arriving []string
	for n := range was {
		if _, ok := now[n]; !ok {
			leaving = append(leaving, n)
		}
	}
	for n := range now {
		if _, ok := was[n]; !ok {
			arriving = append(arriving, n)
		}
	}
	if len(leaving) == 0 && len(arriving) == 0 {
		return nil
	}
	sort.Strings(leaving)
	sort.Strings(arriving)
	rows, err := occ.rows, occ.err
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRunningPositionMove, &BinsNotCurrent{
			Node: strings.Join(append(append([]string(nil), leaving...), arriving...), ", "), Why: binsWhy(err)})
	}
	var problems []string
	for _, n := range leaving {
		r, ok := rows[n]
		switch {
		case !ok || (r.State != protocol.BinsStateEmpty && r.State != protocol.BinsStateOccupied):
			problems = append(problems, fmt.Sprintf("Core has not said yet whether %s holds a bin.", n))
		case r.Occupied:
			move := "Move the bin in Core first (Bins → Move)"
			if len(arriving) == 1 {
				move = "Move the bin in Core first (Bins → Move to " + arriving[0] + ")"
			}
			problems = append(problems, fmt.Sprintf("%s holds %s. %s, then change the position here.", n, binName(r), move))
		}
	}
	for _, n := range arriving {
		r, ok := rows[n]
		switch {
		case !ok || (r.State != protocol.BinsStateEmpty && r.State != protocol.BinsStateOccupied):
			problems = append(problems, fmt.Sprintf("Core has not said yet whether %s holds a bin.", n))
		case r.Occupied && r.PayloadCode != "" && r.PayloadCode != now[n].PayloadCode:
			problems = append(problems, fmt.Sprintf("%s holds %s of %s, which the position moving there does not run. Move it off in Core first (Bins → Move), then change the position here.",
				n, binName(r), r.PayloadCode))
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrRunningPositionMove, strings.Join(problems, " "))
}

// claimPlaces is every node a set of claims names — head, paired, second
// paired, inbound and outbound staging — each with the claim that names it
// (the first, when two do).
func claimPlaces(claims []processes.NodeClaim) map[string]processes.NodeClaim {
	out := map[string]processes.NodeClaim{}
	for _, c := range claims {
		for _, n := range append(c.Positions(), c.InboundStaging, c.OutboundStaging) {
			if _, taken := out[n]; n != "" && !taken {
				out[n] = c
			}
		}
	}
	return out
}

// binName is the bin the refusal names: its label, or "a bin" when the copy
// carries none.
func binName(r protocol.NodeBinsRow) string {
	if r.BinLabel != "" {
		return r.BinLabel
	}
	return "a bin"
}

// gateRefusal is the HMI setup gate, for operators only: flow_composer_enabled
// opens this cell's setup to the floor, and the desktop is never gated. Off,
// the floor writes no flow at all, a first one from a recipe included, so a
// cell not set up collects no style per experiment. It runs inside the
// transaction, with the save's other refusals, so their order stays the same.
func gateRefusal(process *processes.Process, req FlowSaveRequest, _ []processes.NodeClaim) error {
	if req.Source != domain.ClaimSourceHMI || process.FlowComposerEnabled {
		return nil
	}
	return ErrFlowComposerDisabled
}

// SaveFlow writes a flow to the target style in one transaction. It refuses,
// with no side effect, when a changeover is active (the seam's words), the save
// is the HMI's and HMI setup is off (ErrFlowComposerDisabled, gateRefusal),
// the target is the running style and the draft moves a position
// (ErrRunningPositionMove, refuseRunningPositionMove), the fingerprint re-read
// inside the transaction differs (ErrFlowStale), or a cell fails
// ValidateNodeClaim (*FlowValidationError). Saving the running style writes the
// rows and starts nothing. Every cell goes through UpsertClaim with the
// request's Source and CalledBy, every stored claim the request left out
// through DeleteClaim.
func (e *Engine) SaveFlow(processID int64, req FlowSaveRequest) (*FlowSaveResult, error) {
	if req.Source != domain.ClaimSourceHMI && req.Source != domain.ClaimSourceAdmin {
		return nil, fmt.Errorf("%w: got %q", ErrFlowSourceUnset, req.Source)
	}
	process, err := e.db.GetProcess(processID)
	if err != nil {
		return nil, err
	}
	// THE GATE IS CHECKED INSIDE THE TRANSACTION NOW — see gateRefusal below
	// for what it costs and what it buys.
	if _, err := e.db.GetActiveProcessChangeover(processID); err == nil {
		return nil, ErrChangeoverActive
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	style, err := e.db.GetStyle(req.ToStyleID)
	if err != nil {
		return nil, err
	}
	if style.ProcessID != processID {
		return nil, fmt.Errorf("target style %d does not belong to process %d", req.ToStyleID, processID)
	}
	// Read before the transaction: on a one-connection store a read on the
	// pool from inside the tx would wait on the tx itself.
	claimCtx, err := e.claimContext(processID)
	if err != nil {
		return nil, err
	}
	// The running style's position guard reads the bins copy, and reads it
	// here for the same reason (runningOccupancy).
	if process.ActiveStyleID != nil && *process.ActiveStyleID == req.ToStyleID {
		req.occupancy = e.runningMoveOccupancy(req)
	}

	// The transaction holds the claims reads (the staleness guarantee: a
	// fingerprint compared with rows that moved since the read checks
	// nothing) and the writes, nothing else, since every board's poll
	// queues behind it. The new fingerprint comes from the rows it holds.
	var result *FlowSaveResult
	var cleared []processes.KeptSpot
	err = e.db.Transaction(func(tx *sql.Tx) error {
		var err error
		result, cleared, err = e.saveFlowTx(tx, process, *style, claimCtx, req)
		return err
	})
	if err != nil {
		return nil, err
	}
	// A spot this save moved or cleared may still hold a spare nothing keeps
	// now; it is decided after the commit (spotsCleared).
	e.spotsCleared(cleared)
	// The claims' places are seats, made after the commit and outside its
	// exclusive hold (deriveSeats).
	e.deriveSeats(processID)
	return result, nil
}

// saveFlowTx is SaveFlow's transaction body, and MintStyle's: the fingerprint
// check, the gate, the running-position refusal, the validator, the writes,
// the dedicated-spot check and the new fingerprint, all on tx. One engine
// write for both requests (pick-a-part O-7) — the mint creates the style row
// first, in the same transaction, and then saves through here.
func (e *Engine) saveFlowTx(tx *sql.Tx, process *processes.Process, style processes.Style,
	claimCtx domain.ClaimContextSet, req FlowSaveRequest) (*FlowSaveResult, []processes.KeptSpot, error) {
	processID := process.ID
	var result FlowSaveResult
	fromClaims, stored, current, err := flowRowsAndFingerprint(tx, processID, req.ToStyleID)
	if err != nil {
		return nil, nil, err
	}
	if current != req.Fingerprint {
		return nil, nil, ErrFlowStale
	}
	if err := gateRefusal(process, req, stored); err != nil {
		return nil, nil, err
	}
	draft := draftFlow(req.ToStyleID, stored, req.Cells, req.Source, req.CalledBy,
		req.SourcePresetID, req.SourcePresetVersion)
	if req.stamp != nil {
		for i := range draft.cells {
			req.stamp(&draft.cells[i].input)
		}
	}
	if running := process.ActiveStyleID != nil && *process.ActiveStyleID == req.ToStyleID; running {
		if err := refuseRunningPositionMove(stored, draft, req.occupancy); err != nil {
			return nil, nil, err
		}
	}
	cellInputs := make([]domain.NodeClaimInput, 0, len(draft.cells))
	for _, c := range draft.cells {
		cellInputs = append(cellInputs, c.input)
	}
	findings := append(validateFlowInputs(claimCtx, cellInputs), armingFindings(process, draft)...)
	if len(findings) > 0 {
		return nil, nil, &FlowValidationError{Findings: sortFindings(findings)}
	}
	for _, c := range draft.cells {
		if _, err := processes.UpsertClaim(tx, claimCtx.Kinds(), c.input); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", c.cell.CoreNodeName, err)
		}
		result.Written++
		// Turning a claim's auto-reorder on is a person restarting it at its
		// position (processes.RestartAutoReorderAtCoreNode), in the save's own
		// transaction. Only the turn: a save that leaves it on says nothing.
		if armsAutoReorder(c) {
			if err := processes.RestartAutoReorderAtCoreNode(tx, processID, c.cell.CoreNodeName, clock.Now()); err != nil {
				return nil, nil, err
			}
		}
	}
	for _, c := range draft.removed {
		if err := processes.DeleteClaim(tx, c.ID); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", c.CoreNodeName, err)
		}
		result.Deleted++
	}
	// The dedicated-spot check, AFTER the deletes: the upserts above run
	// first, so a spot moved from one cell to another in this save is named
	// by both until the old cell's row goes. The spots the style kept
	// before the save are the stored rows already in hand.
	cleared, err := processes.CheckKeepStagedSpots(tx, keptSpots(stored))
	if err != nil {
		return nil, nil, err
	}
	// The new fingerprint, computed inside the transaction: only the side
	// just written is read back, because the fingerprint covers id and
	// sequence, which the store assigns on insert; one built from the draft
	// would carry id 0 and turn the next save into ErrFlowStale.
	written, err := processes.ListClaims(tx, req.ToStyleID)
	if err != nil {
		return nil, nil, fmt.Errorf("read back to-style claims: %w", err)
	}
	// A save cannot move the running style's claims unless the running
	// style IS the target, and then the side just read is both sides.
	if process.ActiveStyleID != nil && *process.ActiveStyleID == req.ToStyleID {
		fromClaims = written
	}
	result.Fingerprint, err = domain.FlowFingerprint(processID, process.ActiveStyleID, fromClaims, req.ToStyleID, written)
	if err != nil {
		return nil, nil, err
	}
	return &result, cleared, nil
}
