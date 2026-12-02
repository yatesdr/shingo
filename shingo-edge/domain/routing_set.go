package domain

import (
	"strings"
	"time"

	"shingoedge/domain/flowspec"
)

// ── THE ROUTING SET ──────────────────────────────────────────────────────────
//
// A process's routing set is the nodes it may route material through that
// are not its own positions: sources, staging and destinations. The composer
// offers a press only these, never the plant. It is a table
// (process_routing_nodes), not a role column on process_nodes: process_nodes
// membership is runtime behaviour, and its writers (changeover_service.Create,
// StationService.SetNodes) know no role. One row per (process, node, role),
// so a buffer may be a source and a destination. 'waypoint' is not a role:
// a key route is validated against the vendor map.

// Routing roles — the three ways a node can take part in a process's flow.
const (
	RoutingRoleSource      = "source"
	RoutingRoleStaging     = "staging"
	RoutingRoleDestination = "destination"
)

// Routing origins — where a routing row came from.
const (
	// RoutingOriginEngineer: typed on the desktop Processes page.
	RoutingOriginEngineer = "engineer"
	// RoutingOriginBackfill: derived from live claims' source, staging and
	// destination fields. Lands enabled: the press already routes material
	// through each.
	RoutingOriginBackfill = "backfill"
)

// RoutingRoles lists the roles in the order the desktop groups them.
func RoutingRoles() []string {
	return []string{RoutingRoleSource, RoutingRoleStaging, RoutingRoleDestination}
}

// IsRoutingRole reports whether r is one of the three roles.
func IsRoutingRole(r string) bool {
	switch r {
	case RoutingRoleSource, RoutingRoleStaging, RoutingRoleDestination:
		return true
	}
	return false
}

// RoutingNode is one row of a process's routing set.
type RoutingNode struct {
	ID           int64     `json:"id"`
	ProcessID    int64     `json:"process_id"`
	CoreNodeName string    `json:"core_node_name"`
	Role         string    `json:"role"`
	Label        string    `json:"label"`
	Sequence     int       `json:"sequence"`
	Enabled      bool      `json:"enabled"`
	Origin       string    `json:"origin"`
	CalledBy     string    `json:"called_by"`
	CreatedAt    time.Time `json:"created_at"`
	// StyleCount is how many of the process's live styles name this node in
	// this role: the evidence the Routing picker puts beside a backfilled name
	// ("inbound source on 10 styles"), counted from the live claims the
	// routing read holds (CountRoutingStyles). Per role, by the predicate the
	// removal warning matches on, so a live source is not counted as a
	// destination.
	StyleCount int `json:"style_count"`
}

// RoutingFieldsFor is the claim-side rule for one role: which of a claim's
// fields name a node in that role.
//
// The one statement of the rule, read by the count and by the removal warning,
// so "10 styles route through this" and "these styles still route through
// it" answer one question.
func RoutingFieldsFor(c NodeClaim, role string) []string {
	switch role {
	case RoutingRoleSource:
		return []string{c.InboundSource}
	case RoutingRoleStaging:
		return []string{c.InboundStaging, c.OutboundStaging}
	default:
		return []string{c.OutboundDestination}
	}
}

// CountRoutingStyles fills each row's StyleCount from claims already read:
// how many DISTINCT styles name that row's node in that row's role.
//
// In Go, from the claims the caller holds: the SQL form (a correlated
// COUNT(DISTINCT) with TRIM on both sides) no index can serve. Both sides are
// trimmed: plant data carries padded names, and a row that does not match
// its claims would read as unused.
func CountRoutingStyles(rows []RoutingNode, claims []NodeClaim) {
	if len(rows) == 0 {
		return
	}
	// (role, trimmed name) -> the styles naming it.
	seen := map[string]map[int64]bool{}
	for _, c := range claims {
		for _, role := range RoutingRoles() {
			for _, field := range RoutingFieldsFor(c, role) {
				name := strings.TrimSpace(field)
				if name == "" {
					continue
				}
				key := role + "\x00" + name
				if seen[key] == nil {
					seen[key] = map[int64]bool{}
				}
				seen[key][c.StyleID] = true
			}
		}
	}
	for i := range rows {
		rows[i].StyleCount = len(seen[rows[i].Role+"\x00"+strings.TrimSpace(rows[i].CoreNodeName)])
	}
}

// RoutingNodeInput is the write shape. ProcessID comes from the URL and
// Origin / CalledBy are stamped by the server, so none of the three is
// accepted from a request body.
type RoutingNodeInput struct {
	ProcessID    int64  `json:"-"`
	CoreNodeName string `json:"core_node_name"`
	Role         string `json:"role"`
	Label        string `json:"label"`
	Sequence     int    `json:"sequence"`
	Enabled      bool   `json:"enabled"`
	Origin       string `json:"-"`
	CalledBy     string `json:"-"`
}

// RoutingGaps is the desktop's word for the fields a new row takes from the
// routing set — its inbound source and outbound destination, the lowest
// enabled row of each role (composer-model's defaultRouting, the same rule as
// lowestOfRole) — when the set has no such row, keyed by the field's wire
// name. A recipe draft draws the sentence beside the row's empty field, so the
// engineer reads where to fill it from. Nil when the set has both.
func RoutingGaps(processName string, routing []RoutingNode) map[string]string {
	var out map[string]string
	for _, g := range []struct {
		field flowspec.Field
		role  string
	}{
		{flowspec.InboundSource, RoutingRoleSource},
		{flowspec.OutboundDestination, RoutingRoleDestination},
	} {
		if lowestOfRole(routing, g.role) != "" {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[string(g.field)] = processName + "'s routing set names no " +
			strings.ToLower(flowspec.Label(g.field)) + " — add one under Routing set"
	}
	return out
}

// lowestOfRole is the default source or destination: the enabled row of that
// role with the lowest sequence, ties by name — the row composer-model's
// defaultRouting gives a new row.
func lowestOfRole(routing []RoutingNode, role string) string {
	best := -1
	for i, r := range routing {
		if r.Role != role || !r.Enabled {
			continue
		}
		if best < 0 || r.Sequence < routing[best].Sequence ||
			(r.Sequence == routing[best].Sequence && r.CoreNodeName < routing[best].CoreNodeName) {
			best = i
		}
	}
	if best < 0 {
		return ""
	}
	return routing[best].CoreNodeName
}
