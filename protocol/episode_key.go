package protocol

import (
	"fmt"
	"strconv"
	"strings"
)

// Demand-episode identity. An episode is a continuous period during which one
// place needs material, and Core enforces one open episode per place with a
// partial unique index on demand_origins(episode_key) WHERE closed_at IS NULL.
// The kinds have different identities (a loader binding, a process's need in
// one role, one changeover row), which no column tuple expresses, so identity
// is a computed string built by the constructors below, which both services
// call: a second spelling would not error, it would miss the open episode and
// mint another. The formats are a wire contract.
// PIN: TestEpisodeKeyFormats_ArePinned
const (
	// EpisodeKindThreshold is Core's ThresholdMonitor: a loader's plant-wide
	// in-loop total for a payload fell below its configured threshold.
	EpisodeKindThreshold = "threshold"
	// EpisodeKindCell is a process's material need at a cell, either direction.
	EpisodeKindCell = "cell"
	// EpisodeKindChangeover is a style transition.
	EpisodeKindChangeover = "changeover"
	// EpisodeKindKanban is Core's kanban level keeper: a node group is holding
	// fewer unclaimed empty carriers of one type than it is declared to hold.
	// Its demand is for an empty carrier, so its key carries a bin type where
	// the others carry a payload code, and one group's two declared types are
	// two episodes.
	EpisodeKindKanban = "kanban"
)

// An episode is produce or consume: the claim's own role (ClaimRole), the
// cell's standing role in its circle of material handling, not a leg's
// direction. A produce cell taking an empty in and sending a full out is one
// episode. CellEpisodeKey takes the ClaimRole off the claim, so a caller
// supplies the fact rather than naming it.
// PIN: TestCellEpisodeKey_ProcessGrainAndDirection

// Episode triggers.
const (
	// EpisodeTriggerAutoreorder is the level predicate firing on a PLC tick.
	EpisodeTriggerAutoreorder = "autoreorder"
	// EpisodeTriggerOperator is the HMI button. Distinct because neither entry
	// point checks the level: an operator can request on a node the system
	// considers fine.
	EpisodeTriggerOperator = "operator"
)

// The station is in a key exactly when the thing identified is not already
// unique at plant scope: not in the threshold key (a Core node name, UNIQUE)
// or the cell key (the Edge process name, which Core's process_styles already
// treats as plant-unique), and in the changeover key, whose id is an
// Edge-local row id.
// PIN: TestEpisodeKeys_StationScopeByKind

// ThresholdEpisodeKey identifies a Core threshold episode by the Core node
// name and the payload, with no station: nodes.name is UNIQUE, and a station
// in the key would split one loader's demand into two episode streams the
// moment a second edge reports the node (the close would find no open, and
// the first would sit until the sweep called it unattributed).
func ThresholdEpisodeKey(coreNodeName, payloadCode string) string {
	return strings.Join([]string{"thr", coreNodeName, payloadCode}, "|")
}

// CellEpisodeKey identifies an Edge cell episode. The grain is the process,
// not the node: a press-index cell spans several nodes, and an A/B pair's two
// claims on one process are one demand. The role is in the identity because
// one process can run a consume and a produce cell for one payload at once.
// processID is the Edge process name ("SNF2"), not its SQLite row id: the name
// joins demand_origins to process_styles and PlantClaimsReport, and it
// survives a reinstall, where an old row id can belong to another process.
// Renaming a process orphans an episode open at that moment; the reconciling
// sweep, which walks the open rows, closes it.
// PIN: TestCellEpisodeKey_ProcessGrainAndDirection
func CellEpisodeKey(processID, payloadCode string, role ClaimRole) string {
	return fmt.Sprintf("cell|%s|%s|%s", processID, payloadCode, role)
}

// ChangeoverEpisodeKey identifies an Edge changeover episode: one changeover
// row is one episode (to_style_id is written only at INSERT, and a redirect
// cancels the row and inserts a fresh one). The station stays in this key
// alone: processChangeoverID is an AUTOINCREMENT id in one edge's SQLite file,
// so every edge reaches 7, and without the station two edges' changeover 7
// would collide under the partial unique index, the second superseding the
// first. It is the counter space the id is drawn from, as in
// inventory_delta_dedup's station column.
// PIN: TestEpisodeKeys_StationScopeByKind
func ChangeoverEpisodeKey(station string, processChangeoverID int64) string {
	return fmt.Sprintf("co|%s|%d", station, processChangeoverID)
}

// KanbanEpisodeKey identifies a Core kanban episode: one kanban short of its
// declared level in one bin type. No station, for the threshold key's reason;
// the station its keeper's orders go to is config, and a key that changed
// with a dropdown would orphan itself mid-demand. Ids, not names: a bin type's
// code and a node's name are rewritten in place (bins.UpdateType,
// nodes.Update), and a renamed key would miss the open episode and ask again.
func KanbanEpisodeKey(kanbanNodeID, binTypeID int64) string {
	return fmt.Sprintf("mnt|%d|%d", kanbanNodeID, binTypeID)
}

// ParsedEpisodeKey is what an episode key says about itself.
type ParsedEpisodeKey struct {
	Kind string
	// Station is set for the changeover kind only, the one key that carries
	// one (it scopes an Edge-local row id). Nothing reads it: Core takes the
	// reporting station from env.Src.Station; it is kept because ChangeoverID
	// means nothing without the space it was counted in.
	Station string
	Payload string
	// Role is the cell's standing role in its circle: produce or consume.
	Role     ClaimRole
	CoreNode string
	// ProcessID is the Edge process NAME, matching demand_origins.process_id,
	// process_styles.process_id and PlantClaimsReport.ProcessID. See
	// CellEpisodeKey for why it is not the SQLite row id.
	ProcessID    string
	ChangeoverID int64
	// KanbanNodeID and BinTypeID are set for the kanban kind only: the kanban
	// and the bin type it is short of, apart from CoreNode and Payload because
	// the demand is for an empty carrier, not for parts.
	KanbanNodeID int64
	BinTypeID    int64
}

// ParseEpisodeKey reads a key back. It is the guard behind "every mint site
// emits a parseable key": a site that builds the string by hand instead of
// calling the constructors above fails this, and the test that calls it.
func ParseEpisodeKey(key string) (ParsedEpisodeKey, error) {
	parts := strings.Split(key, "|")
	if len(parts) == 0 {
		return ParsedEpisodeKey{}, fmt.Errorf("empty episode key")
	}
	switch parts[0] {
	case "thr":
		if len(parts) != 3 {
			return ParsedEpisodeKey{}, fmt.Errorf("threshold episode key %q: want 3 parts, got %d", key, len(parts))
		}
		if parts[1] == "" {
			return ParsedEpisodeKey{}, fmt.Errorf(
				"threshold episode key %q: empty Core node name — the node IS the place here, so a "+
					"key without one identifies nothing and collides with every other such key", key)
		}
		return ParsedEpisodeKey{
			Kind: EpisodeKindThreshold, CoreNode: parts[1], Payload: parts[2],
		}, nil
	case "cell":
		if len(parts) != 4 {
			return ParsedEpisodeKey{}, fmt.Errorf("cell episode key %q: want 4 parts, got %d", key, len(parts))
		}
		// The process component is a name, so no numeric parse; an empty one
		// names no place, and two would collide under the partial unique index.
		pid := parts[1]
		if pid == "" {
			return ParsedEpisodeKey{}, fmt.Errorf(
				"cell episode key %q: empty process name — the process IS the grain here, so a "+
					"key without one identifies no place and collides with every other such key", key)
		}
		role := ClaimRole(parts[3])
		if role != ClaimRoleConsume && role != ClaimRoleProduce {
			return ParsedEpisodeKey{}, fmt.Errorf(
				"cell episode key %q: unknown role %q — an episode is produce or consume, which are the "+
					"claim's own two roles. %q and %q were the old leg-naming spelling and are retired; "+
					"a key still carrying one predates migration 87", key, parts[3], "supply", "evacuate")
		}
		return ParsedEpisodeKey{
			Kind: EpisodeKindCell, ProcessID: pid, Payload: parts[2], Role: role,
		}, nil
	case "mnt":
		if len(parts) != 3 {
			return ParsedEpisodeKey{}, fmt.Errorf("kanban episode key %q: want 3 parts, got %d", key, len(parts))
		}
		kanbanID, kerr := strconv.ParseInt(parts[1], 10, 64)
		typeID, terr := strconv.ParseInt(parts[2], 10, 64)
		if kerr != nil || terr != nil || kanbanID <= 0 || typeID <= 0 {
			return ParsedEpisodeKey{}, fmt.Errorf(
				"kanban episode key %q: want a kanban's node id and a bin type's id: a key with "+
					"neither says nothing about what is short, and collides with every other such key", key)
		}
		return ParsedEpisodeKey{Kind: EpisodeKindKanban, KanbanNodeID: kanbanID, BinTypeID: typeID}, nil
	case "co":
		if len(parts) != 3 {
			return ParsedEpisodeKey{}, fmt.Errorf("changeover episode key %q: want 3 parts, got %d", key, len(parts))
		}
		var cid int64
		if _, err := fmt.Sscanf(parts[2], "%d", &cid); err != nil {
			return ParsedEpisodeKey{}, fmt.Errorf("changeover episode key %q: changeover id %q: %w", key, parts[2], err)
		}
		return ParsedEpisodeKey{Kind: EpisodeKindChangeover, Station: parts[1], ChangeoverID: cid}, nil
	default:
		return ParsedEpisodeKey{}, fmt.Errorf("episode key %q: unknown kind prefix %q", key, parts[0])
	}
}
