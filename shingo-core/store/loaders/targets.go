package loaders

import (
	"sort"

	"shingo/shared/windoworder"
)

// Which nodes an inbound carrier for a loader may be delivered to, and how many
// may be inbound at once. This is the one implementation: the Edge keeps no
// copy, and every carrier a loader asks for is Core's to place
// (dispatch.ReplenishLoader). It reproduces the shared golden vectors
// (shared/loadervectors), which record what the plant ran, surprises included,
// rather than improving on them; a fix to a case is a change here and to the
// vectors. PIN: TestDeliveryTargets_GoldenVectors

// Target is one delivery node for an inbound carrier.
type Target struct {
	// NodeName is the physical node a carrier is delivered to. Names, not ids:
	// the Edge keys on names, and the orders carry them.
	NodeName string
	// PayloadCode is the payload assigned to this node (dedicated positions only).
	// Empty for a shared window, whose payload set belongs to the loader.
	PayloadCode string
}

// DeliveryTargetsInput is everything DeliveryTargets needs, already read. It
// takes assembled config rather than a database handle so the same function
// serves the live path and the golden-vector tests without a Postgres in the
// loop — the vectors are the permanent gate and must be runnable anywhere.
type DeliveryTargetsInput struct {
	// Layout, FunnelWindows: the loader's own shape.
	Layout        string
	FunnelWindows bool
	// Homes as ListHomes returns them (sort_order, then position node id).
	Homes []Home
	// NodeNames resolves each home's PositionNodeID to its node name. A home
	// whose node is missing from this map is skipped, matching BuildLoaderInfos,
	// which drops a position whose node has vanished rather than failing the
	// whole sync.
	NodeNames map[int64]string
	// Payloads is the shared allowed set (shared_window only).
	Payloads []Payload
	// Member is the member node a triggering signal named, or "" for none.
	// A dedicated loader honours it; a shared loader ignores it.
	Member string
	// PayloadCode is the payload being replenished. "" is payload-agnostic: a
	// shared loader serves it, and a dedicated one at the member named, else
	// at the first home with no payload assigned.
	PayloadCode string
}

// DeliveryTargets returns the nodes an inbound carrier for this loader may be
// delivered to, and the BUDGET — how many carriers may be inbound across that
// whole set at once.
//
// Returns (nil, 0) when the loader has no target for the payload. That is a
// normal answer meaning "not this loader", not a failure.
//
// The three shapes:
//
//   - shared_window, spreading: every window, budget = window count. One carrier
//     per window.
//   - shared_window, funnelling: the first window only, budget 1.
//   - dedicated_positions: one independent one-bin position, budget 1. Positions
//     never share a budget, so the budget is 1 no matter how many there are.
func DeliveryTargets(in DeliveryTargetsInput) (targets []Target, budget int) {
	if in.Layout == LayoutSharedWindow {
		// A blank payload is the payload-agnostic case and matches; a named one
		// must be in the shared set.
		if in.PayloadCode != "" && !servesPayload(in.Payloads, in.PayloadCode) {
			return nil, 0
		}
		windows := sharedWindows(in)
		if len(windows) == 0 {
			// A shared loader with no windows configured yet (created in the admin
			// screen, members not dragged in) has nowhere to deliver. Fails closed,
			// matching the Edge constructor, which refuses to build such a loader
			// at all.
			return nil, 0
		}
		if in.FunnelWindows {
			return windows[:1], 1
		}
		return windows, len(windows)
	}

	// Dedicated: honour the member the signal named, so a payload loaded at two
	// positions goes to the position that actually reported low rather than
	// whichever one sorts first.
	if in.Member != "" {
		for _, h := range in.Homes {
			name, ok := in.NodeNames[h.PositionNodeID]
			if !ok || name != in.Member {
				continue
			}
			if in.PayloadCode == "" || h.PayloadCode == in.PayloadCode {
				return []Target{{NodeName: name, PayloadCode: h.PayloadCode}}, 1
			}
		}
	}
	// No member named, or it named nothing that serves this payload: first match.
	for _, h := range in.Homes {
		name, ok := in.NodeNames[h.PositionNodeID]
		if !ok {
			continue
		}
		if h.PayloadCode == in.PayloadCode {
			return []Target{{NodeName: name, PayloadCode: h.PayloadCode}}, 1
		}
	}
	return nil, 0
}

// sharedWindows lists a shared loader's windows in the order the Edge sees
// them: the operator's arrangement, then a number-aware name sort, by
// shared/windoworder, which both sides import because the order is the
// delivery decision (that package's doc). A buffer slot on a shared loader
// counts as a window, a delivery target and a unit of budget, as on the Edge:
// store.DB.BuildLoaderInfos sends every home as a position and the Edge makes
// every position of a shared loader a window. A filter, if one is wanted,
// belongs in BuildLoaderInfos, where both sides would inherit it.
func sharedWindows(in DeliveryTargetsInput) []Target {
	type ordered struct {
		Target
		windoworder.Window
	}
	tmp := make([]ordered, 0, len(in.Homes))
	for _, h := range in.Homes {
		name, ok := in.NodeNames[h.PositionNodeID]
		if !ok {
			continue
		}
		// No PayloadCode: a shared window pins nothing; the loader's payload set
		// governs. Carrying the home's payload here would let a stray value on a
		// window row look like a pinned position.
		tmp = append(tmp, ordered{
			Target: Target{NodeName: name},
			Window: windoworder.Window{Ordinal: h.SortOrder, Name: name},
		})
	}
	sort.SliceStable(tmp, func(i, j int) bool { return windoworder.Less(tmp[i].Window, tmp[j].Window) })
	out := make([]Target, len(tmp))
	for i, t := range tmp {
		out[i] = t.Target
	}
	return out
}

func servesPayload(set []Payload, code string) bool {
	for _, p := range set {
		if p.PayloadCode == code {
			return true
		}
	}
	return false
}
