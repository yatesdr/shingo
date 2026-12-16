package service

import (
	"fmt"
	"strings"

	"shingoedge/store/stations"
)

// LoaderBoardGap is a Core loader this edge draws no operator board for. Core
// cannot see whether a board exists (nothing reports stations up), and the
// Edge holds every input (the loaders Core sent, their windows, its screens),
// so the gap is found here. Core names the Edge that works a loader
// (bin_loaders.edge_station_uid), and the take (station_loader_take.go) acts
// on it: this Edge makes and keeps the board (CreateLoaderBoard); another
// Edge's gets nothing here; with none named, a window Core adds joins the one
// screen holding the loader's others, or a person picks the process. A screen
// with any position no loader holds is a person's, and the Edge never writes
// it or makes a second screen beside it.
type LoaderBoardGap struct {
	LoaderKey string   `json:"loader_key"`
	Name      string   `json:"name"`
	Role      string   `json:"role"`
	Layout    string   `json:"layout"`
	Windows   []string `json:"windows"`
	// ProcessID names the process already holding this loader's windows as
	// process_nodes, when exactly one does — the common "the nodes are modelled
	// but nobody made the screen" case, where the answer is not a guess. Zero
	// when no process holds them, or more than one does; then the caller must ask.
	ProcessID   int64  `json:"process_id,omitempty"`
	ProcessName string `json:"process_name,omitempty"`
}

// nodeBinding is where one core node sits on this edge.
type nodeBinding struct {
	processID   int64
	processName string
	onStation   bool
}

// LoaderBoardGaps lists Core loaders with no board on this edge: only a loader
// with none of its windows on a station counts, since a loader may have
// windows no screen here works, and a partial-binding report would complain
// forever about a correct loader. Its windows are what a board works as tiles
// (CoreLoader.BoardWindows): a dedicated loader's buffer spots are drawn from
// the loader and never counted. A loader with no windows (buffer spots only) is
// skipped: there is nothing to bind, and Core's loaders page says so.
// PIN: TestLoaderBoardGaps_PartiallyBoundIsNotAGap, TestLoaderBoardGaps_SkipsALoaderWithNoWindows
func (s *StationService) LoaderBoardGaps() ([]LoaderBoardGap, error) {
	loaders, err := s.db.ListCoreLoaders()
	if err != nil {
		return nil, fmt.Errorf("list core loaders: %w", err)
	}
	bindings, err := s.nodeBindings()
	if err != nil {
		return nil, err
	}

	var out []LoaderBoardGap
	for _, l := range loaders {
		windows := l.BoardWindows()
		if len(windows) == 0 {
			continue
		}
		// A loader Core gives another Edge is that Edge's to board.
		if f, ok := s.loaderFact(l.LoaderKey); ok && f.Case == LoaderCaseElsewhere {
			continue
		}
		gap := LoaderBoardGap{
			LoaderKey: l.LoaderKey, Name: l.Name,
			Role: l.Role, Layout: l.Layout, Windows: windows,
		}
		boarded := false
		procs := map[int64]string{}
		for _, w := range windows {
			b, ok := bindings[w]
			if !ok {
				continue
			}
			if b.onStation {
				boarded = true
				break
			}
			procs[b.processID] = b.processName
		}
		if boarded {
			continue
		}
		// Only an unambiguous answer is offered. Two processes holding one
		// loader's windows is a real (if odd) shape, and picking one for the
		// operator would be inventing the ownership decision this whole surface
		// exists to keep with them.
		if len(procs) == 1 {
			for id, name := range procs {
				gap.ProcessID, gap.ProcessName = id, name
			}
		}
		out = append(out, gap)
	}
	return out, nil
}

// nodeBindings maps every live position's core node name to where it sits; a
// derived seat (processes.Node.Derived) is no position and sits nowhere here.
func (s *StationService) nodeBindings() (map[string]nodeBinding, error) {
	rows, err := s.db.Query(`SELECT n.core_node_name, n.process_id, p.name,
		CASE WHEN n.operator_station_id IS NULL THEN 0 ELSE 1 END
		FROM process_nodes n
		JOIN processes p ON p.id = n.process_id
		WHERE n.deleted_at IS NULL AND n.derived = 0 AND n.core_node_name <> ''`)
	if err != nil {
		return nil, fmt.Errorf("node bindings: %w", err)
	}
	defer rows.Close()
	out := map[string]nodeBinding{}
	for rows.Next() {
		var name, procName string
		var procID int64
		var onStation int
		if err := rows.Scan(&name, &procID, &procName, &onStation); err != nil {
			return nil, fmt.Errorf("node bindings: %w", err)
		}
		// A node already seen ON a station wins: UNIQUE(process_id,
		// core_node_name) is per process, so one Core node can legitimately be
		// modelled in two processes and only one of them may carry the screen.
		if prev, ok := out[name]; ok && prev.onStation {
			continue
		}
		out[name] = nodeBinding{processID: procID, processName: procName, onStation: onStation == 1}
	}
	return out, rows.Err()
}

// CreateLoaderBoard makes the operator screen for a Core loader and binds its
// windows to it, in that order, as one action. The screen names the loader
// (core_loader_key). "Make a screen" calls it, and so does the take when Core
// names this Edge; it refuses a loader Core names another Edge for.
//
// Its windows, not its buffer spots (CoreLoader.BoardWindows): the board draws
// those from the loader, and a bound one would be a second tile with no part.
// One call, since a screen with no nodes looks configured and does nothing;
// the binding goes through SetNodes, so names are checked against Core's and
// an existing process_node is adopted.
// PIN: TestCreateLoaderBoard_PutsTheHomesOnTheScreenNotTheBufferSpots, TestCreateLoaderBoard_RollsBackTheScreenWhenBindingFails
func (s *StationService) CreateLoaderBoard(loaderKey string, processID int64) (int64, error) {
	if strings.TrimSpace(loaderKey) == "" {
		return 0, fmt.Errorf("loader_key is required")
	}
	if processID <= 0 {
		return 0, fmt.Errorf("process_id is required: a board belongs to one process on one edge")
	}
	l, err := s.db.GetCoreLoader(loaderKey)
	if err != nil {
		return 0, fmt.Errorf("loader %s: %w", loaderKey, err)
	}
	if l == nil {
		return 0, fmt.Errorf("loader %s: not in this edge's Core loader cache", loaderKey)
	}
	windows := l.BoardWindows()
	if len(windows) == 0 {
		return 0, fmt.Errorf("loader %s has no windows to bind: give it members on Core first (a buffer spot is drawn from the loader, never bound)", loaderKey)
	}
	if f, ok := s.loaderFact(loaderKey); ok && f.Case == LoaderCaseElsewhere {
		return 0, fmt.Errorf("loader %s: Core names %s to work it, and that Edge makes its screen (set it on Core, under Loaders)", loaderKey, edgeName(f))
	}

	name := strings.TrimSpace(l.Name)
	if name == "" {
		name = loaderKey
	}
	stationID, err := s.db.CreateOperatorStation(stations.Input{
		ProcessID: processID,
		Name:      name,
		Enabled:   true,
		// The screen is this loader's from here on, by its key: a later
		// take finds it even after every window has come off it.
		CoreLoaderKey: loaderKey,
	})
	if err != nil {
		return 0, fmt.Errorf("create board for loader %s: %w", loaderKey, err)
	}
	if _, err := s.SetNodes(stationID, windows); err != nil {
		// Roll the screen back by hand: SetNodes refuses for reasons the operator
		// can act on (a window Core does not know), and leaving an empty screen
		// behind would be the half-applied state this function exists to avoid.
		if delErr := s.db.DeleteOperatorStation(stationID); delErr != nil {
			return 0, fmt.Errorf("bind windows for loader %s: %w (and rolling back the screen failed: %v)", loaderKey, err, delErr)
		}
		return 0, fmt.Errorf("bind windows for loader %s: %w", loaderKey, err)
	}
	return stationID, nil
}

// edgeName is how a page names the Edge Core picked: its display name, else
// its station uid.
func edgeName(f LoaderFacts) string {
	if strings.TrimSpace(f.EdgeName) != "" {
		return f.EdgeName
	}
	return f.EdgeUID
}
