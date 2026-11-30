// Package sourceability computes, for every configured (process, style),
// whether the plant can source it now: green (every claim satisfiable), red (a
// payload with no available bin, listed), yellow (satisfiable, but a needed
// line projects empty within the horizon) or not_configured. It is a pure read:
// it counts what is available and held and acquires, reserves or moves
// nothing. "Available" is counted through the one sourcing predicate,
// helpers.BinSourceableSQL, the one bins.FindSourceFIFO asks; this package
// holds no spelling of it. Compute (this file) takes no database and no clock,
// so it is fixture-tested directly; read.go builds its Inputs.
package sourceability

import (
	"sort"
	"time"

	"shingo/protocol"
	"shingocore/store/plantclaims"
)

// Status is a style's sourceability verdict.
type Status string

const (
	// StatusGreen: every claim in the style can be sourced from the pool now.
	StatusGreen Status = "green"
	// StatusYellow: sourceable now, but a needed line projects empty within the
	// horizon. Only reported when the at-risk tier is enabled (see Config).
	StatusYellow Status = "yellow"
	// StatusRed: at least one payload has no available bin — the style cannot be
	// changed over to until the missing payloads are replenished.
	StatusRed Status = "red"
	// StatusNotConfigured: the style has no sourceability claims, so there is
	// nothing to net the pool against and no verdict to give. It is not green,
	// whatever the yellow gate, and the Edge's changeover picker blocks it
	// (shingo-edge www styleSourcingViewFrom).
	// PIN: TestCompute_StyleWithNoClaimsIsNotConfigured
	// PIN: TestCompute_NoClaimsStaysNotConfiguredWithYellowEnabled
	StatusNotConfigured Status = "not_configured"
)

// Config gates the at-risk (yellow) tier. YellowEnabled decides whether a style
// may report yellow and nothing else, so turning it on changes the surfaced
// status and no schema or recompute; Core's config (Sourceability.EnableAtRisk)
// has it off by default.
type Config struct {
	// YellowEnabled lets a satisfiable-but-at-risk style report YELLOW instead of
	// GREEN. Default false (green/red only).
	YellowEnabled bool
	// Horizon is the "projects empty within" threshold: a line whose
	// time-to-empty is under Horizon is at risk.
	Horizon time.Duration
}

// LineTTE is one claim's line-level time-to-empty projection, for the yellow
// decision and the kept samples (TTESample).
type LineTTE struct {
	NodeName     string
	PayloadCode  string
	UOPRemaining int
	// RatePerSec is the velocity the projection used (UOP/sec, positive) —
	// the node's own rate when RateGrain is "node", the plant-wide payload
	// rate when it is "payload" (the fallback for a node with no rows in the
	// window).
	RatePerSec float64
	// RateGrain names which grain produced RatePerSec: "node" (per-node rate
	// from RatePerNode) or "payload" (plant-wide fallback). Empty on a line
	// with no projection (Known=false), where no rate was consulted. The kept
	// sample records it, so a scored forecast can tell a per-node number from
	// a plant-wide one.
	RateGrain string
	// TimeToEmpty = UOPRemaining / RatePerSec. Meaningful only when Known is
	// true; a line with nothing staged or no consumption history has no
	// projection.
	TimeToEmpty time.Duration
	Known       bool
}

// StyleState is the sourceability verdict for one (process, style).
type StyleState struct {
	ProcessID string
	StyleID   string
	Status    Status
	// Missing is the distinct set of payloads no available bin could satisfy
	// (red), sorted. A payload with flagged stock is still missing, since every
	// sourcing reader refuses a carrier the payload does not declare;
	// UndeclaredCarriers says why.
	Missing []string

	// UndeclaredCarriers names, for each missing payload that has any, how many
	// bins stand in a carrier that payload is not declared to travel in, sorted
	// by payload. Scoped to the missing set: flagged stock of a satisfiable
	// payload is a maintenance job, not a changeover's business, and is listed
	// on /material-flags and counted on /inventory.
	// PIN: TestCompute_FindingIsScopedToTheMissingSet
	UndeclaredCarriers []PayloadCount

	// Absent is the Missing payloads with no bin anywhere, free or spoken for
	// (Inputs.Present zero). Sorted, a subset of Missing, nil unless RED.
	Absent []string
	// AtRisk is every line projecting empty within the horizon: gated output,
	// populated when the yellow tier is enabled and empty otherwise.
	AtRisk     []LineTTE
	ComputedAt time.Time
}

// PayloadCount is a payload and a number of bins. Used for the undeclared-
// carrier finding, where the payload alone is not actionable — "resolve the bin
// type" reads very differently against one carrier and against thirty.
type PayloadCount struct {
	PayloadCode string
	Bins        int
}

// Inputs is the plant snapshot the computation reads. All DB access happens in
// read.go and fills this struct; Compute consumes it purely.
type Inputs struct {
	// Styles is every configured (process, style) — including styles with no
	// claims, which report NOT_CONFIGURED — so an all-styles recompute reports
	// every one.
	Styles []plantclaims.ProcessKey
	// Claims are the sourceability claims grouped by (process, style).
	Claims map[plantclaims.ProcessKey][]plantclaims.ClaimRow
	// Pool is the count of available bins per payload code, counted through
	// helpers.BinSourceableSQL, the one sourcing predicate, so this figure and
	// what FindSourceFIFO would pick agree.
	Pool map[string]int
	// UndeclaredCarrier is the count of bins per payload standing in a carrier
	// that payload is not declared to travel in: stock that exists and that no
	// sourcing reader fetches. Disjoint from Pool, whose bin-type arm refuses
	// these bins. A payload with no findings is absent from the map, not zero.
	UndeclaredCarrier map[string]int
	// Present is the count of bins per payload that exist as stock at all
	// (helpers.BinPresentSQL): free, spoken for, or riding a robot. A superset
	// of Pool, OnLine and UndeclaredCarrier. Zero (or no key) is Absent.
	Present map[string]int
	// OnLine is the count of bins already inside a process carrying what it
	// needs that dispatch cannot fetch (status 'staged'), keyed process to
	// payload, disjoint from Pool. A claim draws from here first: a bin at the
	// line needs no robot, and spending it leaves the pool for a claim that
	// needs a delivery. onLinePoolByProcess says why the scope is the process.
	OnLine map[string]map[string]int
	// LineUOP is the uop_remaining of the bin currently at a claim's node,
	// keyed by node name. Absent = nothing staged at that line.
	LineUOP map[string]int
	// RatePerSec is the consumption velocity per payload (UOP/sec, positive).
	RatePerSec map[string]float64
	// RatePerNode is the consumption velocity per (node name, payload)
	// (UOP/sec, positive), from the same scan as RatePerSec. A cell's line
	// TTE prefers this grain — its staged bin is one node's stock, burning at
	// that node's rate — and falls back to RatePerSec when the node has no
	// rows in the window (first cycle after a changeover). Absent key = no
	// per-node history, not a zero rate.
	RatePerNode map[nodePayload]float64
	// ProduceRatePerSec and ProduceRatePerNode are the production velocities
	// (produce_tick rows, UOP/sec, positive) at the same two grains, from the
	// same scan. They project a produce cell's need and nothing else.
	ProduceRatePerSec  map[string]float64
	ProduceRatePerNode map[nodePayload]float64
	// ActiveStyles is the style each process is running, keyed by process ID,
	// as ActiveStyles() returns it. It scopes the kept TTE samples and nothing
	// else: every configured style gets a verdict, running or not. A process
	// absent from the map contributes no samples, since Core should not guess
	// at a running style: a missing sample is a visible blind spot in the score,
	// a guessed one a wrong number nothing flags.
	// PIN: TestComputeWithSamples_NoActiveStyleSamplesNothing
	ActiveStyles map[string]string
}

// TTESample is one claim's time-to-empty projection at one pass, kept so the
// forecast can be scored against the demand it predicted. It is taken before
// the verdict, for every claim of the running style, a red one's included: a
// sample set built from what Compute surfaced would hold only the lines
// already fine, and the line that ran dry is the one the score grades.
// StyleStatus is stamped with the verdict the same pass reached.
// PIN: TestComputeWithSamples_RedStyleIsSampled
type TTESample struct {
	ProcessID    string
	StyleID      string
	Line         LineTTE
	StyleStatus  Status
	ReorderPoint int
	// Kind names the kind of demand episode this sample is scored against, in
	// demand_origins' vocabulary: a cell sample is keyed on its process, a
	// threshold sample on its node. ScoreTTE's arms filter on it, so a cell row
	// sharing a node and payload with a monitored binding is not scored as that
	// binding's forecast: the two project different stock.
	// PIN: TestScoreTTE_CellSampleIsNotScoredAsALoaderForecast
	Kind string
}

// The sample kinds, aliased to the episode vocabulary rather than respelled.
// A sample exists to be joined to a demand_origins row of the same kind, so the
// two must not be free to drift; binding them here makes a rename a compile
// error instead of a silently empty join.
const (
	SampleKindCell      = protocol.EpisodeKindCell
	SampleKindThreshold = protocol.EpisodeKindThreshold
)

// LoaderSample is the projection for one monitored loader binding: the
// payload's whole in-loop total over the plant-wide payload rate, so RateGrain
// is "payload". A cell's projection (lineTTE) divides one node's staged stock
// by that node's rate; a binding has neither, and what it monitors is the
// payload's in-loop total against the threshold the loader replenishes at.
// Known is false on lineTTE's two conditions, no stock or no rate: "no
// projection", which a zero would misread as "empty now". Pure: the caller
// supplies the binding and the system total.
func LoaderSample(nodeName, payloadCode string, totalUOP int, ratePerSec float64, reorderPoint int) TTESample {
	lt := LineTTE{
		NodeName: nodeName, PayloadCode: payloadCode,
		UOPRemaining: totalUOP, RatePerSec: ratePerSec, RateGrain: "payload",
	}
	if totalUOP <= 0 || ratePerSec <= 0 {
		lt.RateGrain = "" // no projection: no rate was consulted, name no grain
	} else {
		lt.TimeToEmpty = time.Duration(float64(totalUOP) / ratePerSec * float64(time.Second))
		lt.Known = true
	}
	// ProcessID, StyleID and StyleStatus stay empty: a binding belongs to a
	// loader, not to a process running a style, and there is no verdict about
	// it to stamp. Writing a process here would make the cell arm's join find
	// a row that is not a cell's.
	return TTESample{Line: lt, ReorderPoint: reorderPoint, Kind: SampleKindThreshold}
}

// Compute nets the available pool against every style's claims and returns a
// verdict per (process, style); now is passed in. Netting is greedy first-fit
// by claim sequence (deterministic): each claim draws one bin of its payload,
// else of an allowed alternative, in-process stock first, and a claim that
// draws nothing puts its payload in the missing set (red). All satisfiable is
// green, yellow when cfg.YellowEnabled and a line projects empty within
// cfg.Horizon. It models contention (two claims on one payload draw two bins)
// and is not a maximum matching across allowed sets.
// PIN: TestCompute_ContentionNetsThePool
func Compute(in Inputs, cfg Config, now time.Time) []StyleState {
	states, _ := ComputeWithSamples(in, cfg, now)
	return states
}

// ComputeWithSamples is Compute plus the per-line samples it takes on the way
// (TTESample). Compute delegates here, so there is one netting pass and one
// place a verdict is decided, and a score cannot grade a forecast the plant
// never made. The samples are a second return, not a StyleState field: another
// grain (per claim, running style only), and StyleState is on the wire, where
// nothing asks for them.
// PIN: TestComputeWithSamples_WireIsByteIdenticalToCompute
func ComputeWithSamples(in Inputs, cfg Config, now time.Time) ([]StyleState, []TTESample) {
	out := make([]StyleState, 0, len(in.Styles))
	var samples []TTESample
	for _, key := range in.Styles {
		claims := append([]plantclaims.ClaimRow(nil), in.Claims[key]...)
		sort.SliceStable(claims, func(i, j int) bool { return claims[i].Seq < claims[j].Seq })

		st := StyleState{ProcessID: key.ProcessID, StyleID: key.StyleID, ComputedAt: now}

		// No claims = nothing to net against. Report that, rather than letting
		// the style fall through every check below and emerge GREEN on the
		// strength of having satisfied zero requirements.
		if len(claims) == 0 {
			st.Status = StatusNotConfigured
			out = append(out, st)
			continue
		}

		// THE PROJECTION IS TAKEN via pendingSamples, above every exit from this
		// loop, so the RED return below cannot skip it. Only the running style is
		// sampled (see pendingSamples for why).
		pending := pendingSamples(key, claims, in)

		// keep stamps the verdict this pass reached onto the style's samples and
		// moves them to the output. Called at each verdict exit so the status a
		// sample carries is the one the same pass published.
		keep := func(status Status) {
			for i := range pending {
				pending[i].StyleStatus = status
				samples = append(samples, pending[i])
			}
		}

		// Working copy of the pool, seeded only with the payloads this style
		// touches so the map stays small at plant scale.
		avail := make(map[string]int)
		// Second working copy: what this PROCESS already has standing at its own
		// nodes. Read of a nil inner map is a zero, so a process with nothing
		// staged needs no special case.
		onLine := make(map[string]int)
		procOnLine := in.OnLine[key.ProcessID]
		seed := func(p string) {
			if p == "" {
				return
			}
			if _, ok := avail[p]; !ok {
				avail[p] = in.Pool[p]
			}
			if _, ok := onLine[p]; !ok {
				onLine[p] = procOnLine[p]
			}
		}
		for _, c := range claims {
			seed(c.PayloadCode)
			for _, a := range c.AllowedPayloadCodes {
				seed(a)
			}
		}

		missing := map[string]struct{}{}
		for _, c := range claims {
			// IN-PROCESS STOCK FIRST. A bin already standing inside the process
			// satisfies the claim without a robot move, and spending it here leaves
			// the fetchable pool for a claim that genuinely needs a delivery — so
			// preferring it is both truer and a strictly better allocation. Order
			// matters only for that; a claim satisfied either way is still GREEN.
			if drawOne(onLine, c) || drawOne(avail, c) {
				continue
			}
			need := c.PayloadCode
			if need == "" && len(c.AllowedPayloadCodes) > 0 {
				need = c.AllowedPayloadCodes[0]
			}
			if need != "" {
				missing[need] = struct{}{}
			}
		}

		if len(missing) > 0 {
			st.Status = StatusRed
			st.Missing = sortedKeys(missing)
			// THE SECOND FACT, CARRIED SEPARATELY. For each missing payload that
			// has stock standing in an undeclared carrier, say so — the operator's
			// action is "resolve the bin type", not "go and make more parts", and
			// those two must not arrive in one sentence.
			for _, p := range st.Missing {
				if n := in.UndeclaredCarrier[p]; n > 0 {
					st.UndeclaredCarriers = append(st.UndeclaredCarriers,
						PayloadCount{PayloadCode: p, Bins: n})
				}
			}
			// The third fact: which missing payloads have no bin at all. Missing
			// is "no free bin", congestion as often as dry; Absent has nothing
			// to wait for.
			for _, p := range st.Missing {
				if in.Present[p] == 0 {
					st.Absent = append(st.Absent, p)
				}
			}
			keep(StatusRed)
			out = append(out, st)
			continue
		}

		// The at-risk tier is gated at the output: with yellow off a style is
		// green with no at-risk lines, the one result every reader (wire, Edge,
		// Core page) consumes, so no two surfaces disagree.
		// PIN: TestCompute_YellowGatedAtOutput
		if cfg.YellowEnabled {
			for _, c := range claims {
				line := lineTTE(c, in)
				if line.Known && line.TimeToEmpty < cfg.Horizon {
					st.AtRisk = append(st.AtRisk, line)
				}
			}
		}
		if len(st.AtRisk) > 0 {
			st.Status = StatusYellow
		} else {
			st.Status = StatusGreen
		}
		keep(st.Status)
		out = append(out, st)
	}
	return out, samples
}

// drawOne consumes one available bin for the claim: its primary payload first,
// then each allowed alternative in order. Returns false when nothing is
// available (the claim is unsatisfiable).
func drawOne(avail map[string]int, c plantclaims.ClaimRow) bool {
	if c.PayloadCode != "" && avail[c.PayloadCode] > 0 {
		avail[c.PayloadCode]--
		return true
	}
	for _, a := range c.AllowedPayloadCodes {
		if a != "" && avail[a] > 0 {
			avail[a]--
			return true
		}
	}
	return false
}

// pendingSamples takes the per-line projection for one style's claims. Only
// the running style is sampled: in.Styles carries every configured style, and
// sampling all of them would multiply the rows by the styles-per-process
// without adding a line anyone is running dry on.
func pendingSamples(key plantclaims.ProcessKey, claims []plantclaims.ClaimRow, in Inputs) []TTESample {
	if key.StyleID == "" || in.ActiveStyles[key.ProcessID] != key.StyleID {
		return nil
	}
	pending := make([]TTESample, 0, len(claims))
	for _, c := range claims {
		pending = append(pending, TTESample{
			ProcessID:    key.ProcessID,
			StyleID:      key.StyleID,
			Line:         lineTTE(c, in),
			ReorderPoint: c.ReorderPoint,
			Kind:         SampleKindCell,
		})
	}
	return pending
}

// lineTTE projects one line's time-to-empty from the bin staged there and the
// rate at the grain that line burns (lineRate): the node's when it has rows in
// the window, since its staged bin is one node's stock, else the plant-wide
// payload rate (the first cycle after a changeover). Known is false when
// nothing is staged, the line is empty or the rate is not positive: "no
// projection", not "at risk", and RateGrain is empty with it.
// PIN: TestLineTTE_NoProjectionNamesNoGrain
func lineTTE(c plantclaims.ClaimRow, in Inputs) LineTTE {
	uop, staged := in.LineUOP[c.CoreNodeName]
	rate, grain := lineRate(c, in)
	lt := LineTTE{NodeName: c.CoreNodeName, PayloadCode: c.PayloadCode, UOPRemaining: uop,
		RatePerSec: rate, RateGrain: grain}
	if !staged || uop <= 0 || rate <= 0 {
		lt.RateGrain = "" // no projection: no rate was consulted, name no grain
		return lt
	}
	lt.TimeToEmpty = time.Duration(float64(uop) / rate * float64(time.Second))
	lt.Known = true
	return lt
}

func sortedKeys(set map[string]struct{}) []string {
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// lineRate is the rate a line burns at: its node's when the node has rows in
// the window, else the payload's plant-wide rate (lineTTE's rule).
func lineRate(c plantclaims.ClaimRow, in Inputs) (float64, string) {
	if nodeRate := in.RatePerNode[nodePayload{Node: c.CoreNodeName, Payload: c.PayloadCode}]; nodeRate > 0 {
		return nodeRate, "node"
	}
	return in.RatePerSec[c.PayloadCode], "payload"
}

// ProduceLineRate is the rate a produce line fills at: its node's when the node
// has produce rows in the window, else the payload's plant-wide production.
func ProduceLineRate(c plantclaims.ClaimRow, in Inputs) float64 {
	if nodeRate := in.ProduceRatePerNode[nodePayload{Node: c.CoreNodeName, Payload: c.PayloadCode}]; nodeRate > 0 {
		return nodeRate
	}
	return in.ProduceRatePerSec[c.PayloadCode]
}

// LineRate is lineRate's figure, for the forecaster's projection.
func LineRate(c plantclaims.ClaimRow, in Inputs) float64 {
	r, _ := lineRate(c, in)
	return r
}
