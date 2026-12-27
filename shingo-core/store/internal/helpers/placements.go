package helpers

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"
)

// placements.go: where a cart stood, by stamp. A move that leaves or reaches a
// node some station claims (ClaimingStationsSQL) writes a bin_placements row
// for the stamp it drew, in its own transaction, with each node's station and
// that station's era and applied row (station_log_applied) as the move read
// them under a shared lock. A page apply locks the same row for update first,
// so a page is judged with every placement that committed before it or after
// the move that is committing. Lock order, every side: station rows in station
// order, then bins; a move and a count at Core take every station row they
// need before their first bins write (LockMovesTx, audit.LockAnchorsTx), a
// page apply its own first (LockStationForApplyTx).
// PIN: TestPlacement_APageJudgedWhileAMoveCommitsSeesItOrIsJudgedAfterIt
// PIN: TestPlacement_ALiftAndAPageApplyNeverDeadlockAndNeverLoseTheMove
// PIN: TestDeclaration_ACountAtCoreAndACountedPageNeverDeadlock

// The writers a placement row names (bin_placements.source).
const (
	PlacedByCreate           = "create"
	PlacedByRetire           = "retire"
	PlacedByHandMove         = "hand_move"
	PlacedByMove             = "move"
	PlacedByLift             = "lift"
	PlacedByRecover          = "recover"
	PlacedByArrival          = "arrival"
	PlacedByObserved         = "observed"
	PlacedByCompletionRepair = "completion_repair"
	PlacedByReseat           = "reseat"
	PlacedByUpgrade          = "upgrade"
	PlacedByClaim            = "claim"
)

// RobotLanded are the sources of a placement a robot made at its node: an
// order's drop (arrival, PlaceBinTx's own), a bin the jack watch saw a robot
// set down (observed), and a confirmed order's drop applied again
// (completion_repair). A catch-up's late parts go only on a bin one of these
// landed (stationlog's stretchArrival); a bin made at its node (create), set
// there by a person (hand_move, recover) or by BinService.Move keeps its count.
// PIN: TestSplit_ABinNoRobotLandedKeepsItsCountAndTheRestGoesOnNoBin
var RobotLanded = []string{PlacedByArrival, PlacedByObserved, PlacedByCompletionRepair}

// StationApplied is a station's log head at Core as a lock read it: its era
// and the highest row Core has applied from it (station_log_applied), 0 and 0
// for a station that has shipped nothing.
type StationApplied struct {
	Station string
	Era     int64
	Applied int64
}

// MoveIntent is one bin a transaction is about to move: BinID (0 for a bin it
// creates) to node To (0 for none, a retire).
type MoveIntent struct {
	BinID int64
	To    int64
}

// FromNode is the node a bin stood at when its move read it: ID 0 for none;
// Found false for a bin the read did not find.
type FromNode struct {
	ID    int64
	Name  string
	Found bool
}

// Moves is what a moving transaction read before its first bins write
// (LockMovesTx): each bin's node, the stations claiming every node read or
// named, and those stations' applied rows, locked FOR SHARE.
type Moves struct {
	from      map[int64]FromNode
	claimants map[int64][]string
	held      map[string]StationApplied
	pinned    map[int64]bool
}

// LockMovesTx is a move's half of the lock order, for every bin the
// transaction will move: in one statement it reads where each bin stands and
// the stations claiming each of those nodes and each destination, giving a
// station with no applied row one; then it locks those rows FOR SHARE in
// station order. A caller placing several bins locks them all here first, so
// their order is the stations' and not the instructions'. Two statements, one
// where no station claims any node read. Its writes must re-check each bin's
// node (Moves.From) in their UPDATE (Rechecked), or pin the bins first (PinTx).
func LockMovesTx(tx *sql.Tx, intents ...MoveIntent) (*Moves, error) {
	m := &Moves{from: map[int64]FromNode{}, claimants: map[int64][]string{}, held: map[string]StationApplied{},
		pinned: map[int64]bool{}}
	var binIDs, to []int64
	for _, in := range intents {
		if in.BinID != 0 {
			binIDs = append(binIDs, in.BinID)
		}
		if in.To != 0 {
			to = append(to, in.To)
		}
	}
	if err := m.read(tx, binIDs, to); err != nil {
		return nil, err
	}
	return m, nil
}

// read is LockMovesTx's two statements for binIDs and the nodes to, merged into
// m: a station not yet held is locked, one held is not read again.
func (m *Moves) read(tx *sql.Tx, binIDs, to []int64) error {
	rows, err := tx.Query(`WITH b AS (SELECT id AS bin_id, node_id FROM bins WHERE id = ANY($1::bigint[])),
		n AS (SELECT id, name FROM nodes WHERE id IN (SELECT node_id FROM b) OR id = ANY($2::bigint[])),
		c AS (SELECT n.id AS node_id, s.station_uid
		        FROM n CROSS JOIN LATERAL (`+ClaimingStationsSQL("n.name")+`) s(station_uid)),
		ins AS (INSERT INTO station_log_applied (station_uid) SELECT DISTINCT station_uid FROM c
		        ORDER BY station_uid ON CONFLICT (station_uid) DO NOTHING)
		SELECT b.bin_id, COALESCE(b.node_id, 0), COALESCE(n.name, ''), NULL::text FROM b LEFT JOIN n ON n.id = b.node_id
		UNION ALL
		SELECT 0, c.node_id, '', c.station_uid FROM c`, binIDs, to)
	if err != nil {
		return fmt.Errorf("read the nodes a move touches: %w", err)
	}
	defer rows.Close()
	for _, id := range binIDs {
		m.from[id] = FromNode{}
	}
	for _, id := range to {
		if _, ok := m.claimants[id]; !ok {
			m.claimants[id] = nil
		}
	}
	for rows.Next() {
		var (
			binID, nodeID int64
			name          string
			station       sql.NullString
		)
		if err := rows.Scan(&binID, &nodeID, &name, &station); err != nil {
			return fmt.Errorf("read the nodes a move touches: %w", err)
		}
		if !station.Valid {
			m.from[binID] = FromNode{ID: nodeID, Name: name, Found: true}
			if _, ok := m.claimants[nodeID]; !ok && nodeID != 0 {
				m.claimants[nodeID] = nil
			}
			continue
		}
		if !slices.Contains(m.claimants[nodeID], station.String) {
			m.claimants[nodeID] = append(m.claimants[nodeID], station.String)
			slices.Sort(m.claimants[nodeID])
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read the nodes a move touches: %w", err)
	}
	rows.Close()
	var lock []string
	for _, sts := range m.claimants {
		for _, st := range sts {
			if _, ok := m.held[st]; !ok && !slices.Contains(lock, st) {
				lock = append(lock, st)
			}
		}
	}
	if len(lock) == 0 {
		return nil
	}
	return m.lock(tx, lock)
}

// lock takes the applied rows of stations FOR SHARE, in station order (the
// ORDER BY sorts before the rows are locked).
func (m *Moves) lock(tx *sql.Tx, stations []string) error {
	rows, err := tx.Query(`SELECT station_uid, era, applied_id FROM station_log_applied
		WHERE station_uid = ANY($1::text[]) ORDER BY station_uid FOR SHARE`, stations)
	if err != nil {
		return fmt.Errorf("lock the stations a move concerns: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var a StationApplied
		if err := rows.Scan(&a.Station, &a.Era, &a.Applied); err != nil {
			return fmt.Errorf("lock the stations a move concerns: %w", err)
		}
		m.held[a.Station] = a
	}
	return rows.Err()
}

// From is the node binID stood at when LockMovesTx (or Reread) read it: what
// its UPDATE re-checks (NodeIsSQL) and its placement names as the node left.
func (m *Moves) From(binID int64) FromNode { return m.from[binID] }

// Claimed reports whether a station claims node nodeID (ClaimingStationsSQL),
// as LockMovesTx (or Reread) read it; false for a node it did not read.
func (m *Moves) Claimed(nodeID int64) bool { return len(m.claimants[nodeID]) > 0 }

// Reread is the one retry of a move whose bin moved since the read: it reads
// the bin's node again and locks the stations claiming it that are not held
// yet, after the ones held. The transaction must hold no bins row lock then,
// or a page apply holding one of those stations and charging that bin waits
// on it while it waits on the page (Rechecked and PinTx keep to that).
func (m *Moves) Reread(tx *sql.Tx, binID int64) (FromNode, error) {
	if err := m.read(tx, []int64{binID}, nil); err != nil {
		return FromNode{}, err
	}
	return m.from[binID], nil
}

// Rechecked runs a move's write for binID on the node m read, and when the
// write matched no row (sql.ErrNoRows: the bin moved since, or is gone) it
// reads the node once more (Reread) and runs the write again on that. It
// returns the node the last write ran on. The write is a re-checked
// statement, which locks no row it does not match, and either the
// transaction's first bins write or one on a bin PinTx locked.
func (m *Moves) Rechecked(tx *sql.Tx, binID int64, write func(FromNode) error) (FromNode, error) {
	from := m.From(binID)
	err := write(from)
	if !errors.Is(err, sql.ErrNoRows) {
		return from, err
	}
	if from, err = m.Reread(tx, binID); err != nil {
		return from, err
	}
	return from, write(from)
}

// pinRetries is how many times PinTx reads bins that keep moving again before
// it gives up.
const pinRetries = 3

// PinTx locks the rows of the bins m will move FOR UPDATE, after their
// stations, for a caller that writes other bins before a moving bin's own
// (PlaceBinTx's ghost eviction, a settle's earlier bins): each must still
// stand where m read it, and one that moved since is read again (Reread) with
// no bins row of the pin held. One bin: one statement, which locks nothing it
// does not match. Several: a savepoint and one statement, in id order, rolled
// back to the savepoint before a re-read. A pinned bin moves only by this
// transaction: a settle's own ghost eviction can take it to _TRANSIT, which no
// station claims, so a re-read of it then (Rechecked) takes no station lock.
func (m *Moves) PinTx(tx *sql.Tx, binIDs ...int64) error {
	if len(binIDs) == 0 {
		return nil
	}
	if len(binIDs) == 1 {
		id := binIDs[0]
		_, err := m.Rechecked(tx, id, func(from FromNode) error {
			var got int64
			return tx.QueryRow(`SELECT id FROM bins WHERE id = $1 AND `+NodeIsSQL("$2")+` FOR UPDATE`,
				id, NullNode(from.ID)).Scan(&got)
		})
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("bin %d moved while it was being placed", id)
		}
		if err != nil {
			return fmt.Errorf("pin bin %d: %w", id, err)
		}
		m.pinned[id] = true
		return nil
	}
	for attempt := 0; ; attempt++ {
		if _, err := tx.Exec(`SAVEPOINT placement_pin`); err != nil {
			return fmt.Errorf("pin bins %v: %w", binIDs, err)
		}
		moved, err := m.movedSince(tx, binIDs)
		if err != nil {
			return err
		}
		if len(moved) == 0 {
			for _, id := range binIDs {
				m.pinned[id] = true
			}
			return nil
		}
		if attempt == pinRetries {
			return fmt.Errorf("bins %v kept moving while they were being placed", moved)
		}
		if _, err := tx.Exec(`ROLLBACK TO SAVEPOINT placement_pin`); err != nil {
			return fmt.Errorf("pin bins %v: %w", binIDs, err)
		}
		if err := m.read(tx, moved, nil); err != nil {
			return err
		}
	}
}

// movedSince locks binIDs FOR UPDATE in id order and returns those not where
// m read them (gone included).
func (m *Moves) movedSince(tx *sql.Tx, binIDs []int64) ([]int64, error) {
	rows, err := tx.Query(`SELECT id, COALESCE(node_id, 0) FROM bins WHERE id = ANY($1::bigint[]) ORDER BY id FOR UPDATE`,
		binIDs)
	if err != nil {
		return nil, fmt.Errorf("pin bins %v: %w", binIDs, err)
	}
	defer rows.Close()
	at := map[int64]int64{}
	for rows.Next() {
		var id, node int64
		if err := rows.Scan(&id, &node); err != nil {
			return nil, fmt.Errorf("pin bins %v: %w", binIDs, err)
		}
		at[id] = node
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("pin bins %v: %w", binIDs, err)
	}
	var moved []int64
	for _, id := range binIDs {
		node, ok := at[id]
		if f := m.from[id]; !ok || !f.Found || node != f.ID {
			moved = append(moved, id)
		}
	}
	return moved, nil
}

// LockBinTx locks a bin's row as an UPDATE does, keeping no key, and returns the
// node it stands on (0 for none) and its count generation, as locked. It is the
// lock of a write that can meet an order being written for the bin: that
// order's INSERT names the bin, so it shares the bin's key, and may wait for
// this row in turn. A FOR UPDATE here, or after it, would close a cycle with it.
// PIN: TestWindowTrip_TwoTapsAtOnce, TestHandMove_ASetDownMeetsAPushOrTheHand (engine)
func LockBinTx(tx *sql.Tx, binID int64) (node, generation int64, err error) {
	err = tx.QueryRow(`SELECT COALESCE(node_id, 0), delta_epoch FROM bins WHERE id = $1 FOR NO KEY UPDATE`, binID).Scan(&node, &generation)
	if err != nil {
		return 0, 0, fmt.Errorf("lock bin %d: %w", binID, err)
	}
	return node, generation, nil
}

// HoldTx is PinTx by LockBinTx's lock. It reads nothing again: false when the
// bin has left the node m read it on.
func (m *Moves) HoldTx(tx *sql.Tx, binID int64) (bool, error) {
	at, _, err := LockBinTx(tx, binID)
	if err != nil || at != m.From(binID).ID {
		return false, err
	}
	m.pinned[binID] = true
	return true, nil
}

// Pinned reports whether PinTx or HoldTx has binID's row.
func (m *Moves) Pinned(binID int64) bool { return m.pinned[binID] }

// NodeIsSQL is the re-check a move's UPDATE carries: bins.node_id is still the
// node its read found ($n, NULL for none).
func NodeIsSQL(n string) string { return `bins.node_id IS NOT DISTINCT FROM ` + n }

// NullNode is a node id as a statement binds it: NULL for 0.
func NullNode(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

// Placement is one stamp a move drew: the cart, the node it left and the node
// it reached (0 for none), and the writer (a PlacedBy name).
type Placement struct {
	Seq    int64
	BinID  int64
	Source string
	From   int64
	To     int64
}

// WritePlacementTx writes p's bin_placements row when a station claims the
// node it left or the node it reached, naming for each node its one claiming
// station with that station's era and applied row as m locked them, or, where
// several claim it (a double claim made before one node, one station), no
// station and *_claimed_by_several true; none claiming it is no station and
// false. A move between nodes no station claims writes no row, so the stamps
// placements hold have gaps. Both nodes must have been read by m. One
// statement where it writes, none otherwise.
// PIN: TestPlacement_AMoveBetweenUnclaimedNodesDrawsAStampAndWritesNoRow
// PIN: TestPlacement_ANodeSeveralStationsClaimReadsSeveralNotNone
func WritePlacementTx(tx *sql.Tx, m *Moves, p Placement) error {
	fromSts, fromOK := m.claimants[p.From]
	toSts, toOK := m.claimants[p.To]
	if (p.From != 0 && !fromOK) || (p.To != 0 && !toOK) {
		return fmt.Errorf("placement %d of bin %d: node %d or %d was not read by the move's lock", p.Seq, p.BinID, p.From, p.To)
	}
	if len(fromSts) == 0 && len(toSts) == 0 {
		return nil
	}
	fs, fe, fa := m.only(fromSts)
	ts, te, ta := m.only(toSts)
	if _, err := tx.Exec(`INSERT INTO bin_placements (seq, bin_id, source, from_node_id, to_node_id,
			from_station_uid, from_era, from_applied, to_station_uid, to_era, to_applied,
			from_claimed_by_several, to_claimed_by_several)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
		p.Seq, p.BinID, p.Source, NullNode(p.From), NullNode(p.To), fs, fe, fa, ts, te, ta,
		len(fromSts) > 1, len(toSts) > 1); err != nil {
		return fmt.Errorf("placement %d of bin %d: %w", p.Seq, p.BinID, err)
	}
	return nil
}

// only is a node's station columns: its one claimant's uid, era and applied
// row, or three NULLs for none or several.
func (m *Moves) only(stations []string) (station, era, applied any) {
	if len(stations) != 1 {
		return nil, nil, nil
	}
	a := m.held[stations[0]]
	return a.Station, a.Era, a.Applied
}

// LockStationForApplyTx is a page apply's half of the lock order: the
// station's applied row, made if it has none and then locked FOR UPDATE, the
// first lock the apply takes, so every move that holds it shared has committed
// and every move after waits for this apply. Two statements.
func LockStationForApplyTx(tx *sql.Tx, station string) (StationApplied, error) {
	if _, err := tx.Exec(`INSERT INTO station_log_applied (station_uid) VALUES ($1)
		ON CONFLICT (station_uid) DO NOTHING`, station); err != nil {
		return StationApplied{}, fmt.Errorf("station %s's applied row: %w", station, err)
	}
	a := StationApplied{Station: station}
	if err := tx.QueryRow(`SELECT era, applied_id FROM station_log_applied WHERE station_uid = $1 FOR UPDATE`,
		station).Scan(&a.Era, &a.Applied); err != nil {
		return StationApplied{}, fmt.Errorf("lock station %s's applied row: %w", station, err)
	}
	return a, nil
}

// SetStationAppliedTx records a page's apply: the station's era and the
// highest row applied, on the row LockStationForApplyTx locked. One statement.
func SetStationAppliedTx(tx *sql.Tx, a StationApplied) error {
	if _, err := tx.Exec(`UPDATE station_log_applied SET era = $2, applied_id = $3, updated_at = now()
		WHERE station_uid = $1`, a.Station, a.Era, a.Applied); err != nil {
		return fmt.Errorf("record station %s's applied row: %w", a.Station, err)
	}
	return nil
}

// NodePlaced is the latest placement at a node: its stamp (0 for none) and the
// cart it left standing there (0: it took one off, or the node has none).
type NodePlaced struct {
	Seq   int64
	BinID int64
}

// NodePlacedAt is the latest placement that left or reached node: the one that
// put the node in the state it is in. A placement onto the node names its cart
// and ends the stay of any other cart there; one off it names none. One
// statement.
// PIN: TestPlacement_AnArrivalAtANodeHoldingAnotherCartEndsThatCartsStay
func NodePlacedAt(q QueryRower, node int64) (NodePlaced, error) {
	var p NodePlaced
	err := q.QueryRow(`SELECT seq, CASE WHEN to_node_id = $1 THEN bin_id ELSE 0 END FROM bin_placements
		WHERE from_node_id = $1 OR to_node_id = $1 ORDER BY seq DESC LIMIT 1`, node).Scan(&p.Seq, &p.BinID)
	if errors.Is(err, sql.ErrNoRows) {
		return NodePlaced{}, nil
	}
	return p, err
}

// AnotherBroughtSince reports whether a robot has landed a bin other than binID at
// node nodeID since placement stamp seq (RobotLanded). A landing of binID itself
// says the bin is the one that was there. One statement.
// PIN: TestWindowActs_ALoad (www)
func AnotherBroughtSince(q QueryRower, nodeID, binID, seq int64) (bool, error) {
	var came bool
	err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM bin_placements
		WHERE to_node_id = $1 AND seq > $2 AND bin_id <> $3 AND source = ANY($4::text[]))`,
		nodeID, seq, binID, RobotLanded).Scan(&came)
	if err != nil {
		return false, fmt.Errorf("read what robots brought to node %d since stamp %d: %w", nodeID, seq, err)
	}
	return came, nil
}

// NodesPlacedSeq is the stamp of each node's latest placement but an
// upgrade's or a claim's (PlacedByUpgrade, PlacedByClaim), by node id, for the
// bins feed's rows; a node with none is absent. Neither is a move an Edge was
// told of, each stamped above every seat's told stamp at its node, so it
// should not read as one. One statement; none for no nodes.
// PIN: TestBuildNodeBins_ARowCarriesItsNodesLatestPlacement
// PIN: TestBuildNodeBins_AClaimsPlacementIsNoMove
func NodesPlacedSeq(q RowsQuerier, nodes []int64) (map[int64]int64, error) {
	out := map[int64]int64{}
	if len(nodes) == 0 {
		return out, nil
	}
	rows, err := q.Query(`SELECT n.id, GREATEST(
		(SELECT max(seq) FROM bin_placements WHERE from_node_id = n.id AND source <> ALL($2::text[])),
		(SELECT max(seq) FROM bin_placements WHERE to_node_id = n.id AND source <> ALL($2::text[])))
		FROM unnest($1::bigint[]) AS n(id)`, nodes, []string{PlacedByUpgrade, PlacedByClaim})
	if err != nil {
		return nil, fmt.Errorf("the nodes' latest placements: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var seq sql.NullInt64
		if err := rows.Scan(&id, &seq); err != nil {
			return nil, fmt.Errorf("the nodes' latest placements: %w", err)
		}
		if seq.Valid {
			out[id] = seq.Int64
		}
	}
	return out, rows.Err()
}

// PurgeOldPlacements deletes the placements written before keepDays ago but
// the latest of each cart and the latest at each node, however old. One
// statement.
// PIN: TestPlacement_RetentionKeepsTheLatestOfEveryCartAndAtEveryNode
func PurgeOldPlacements(db *sql.DB, keepDays int, now time.Time) (int64, error) {
	res, err := db.Exec(`DELETE FROM bin_placements p
		WHERE p.placed_at < $1
		  AND EXISTS (SELECT 1 FROM bin_placements q WHERE q.bin_id = p.bin_id AND q.seq > p.seq)
		  AND (p.from_node_id IS NULL OR EXISTS (SELECT 1 FROM bin_placements q
		        WHERE q.seq > p.seq AND (q.from_node_id = p.from_node_id OR q.to_node_id = p.from_node_id)))
		  AND (p.to_node_id IS NULL OR EXISTS (SELECT 1 FROM bin_placements q
		        WHERE q.seq > p.seq AND (q.from_node_id = p.to_node_id OR q.to_node_id = p.to_node_id)))`,
		now.UTC().AddDate(0, 0, -keepDays))
	if err != nil {
		return 0, fmt.Errorf("purge old placements: %w", err)
	}
	return res.RowsAffected()
}
