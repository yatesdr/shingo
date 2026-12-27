package stationlog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"reflect"
	"slices"
	"time"

	"shingo/protocol"
	"shingocore/store/internal/helpers"
)

// verdicts.go: the page apply's judging. Each draw a stored page carries, and
// each row that moves a cart's count, is stored once in station_log_verdicts by
// its key: a draw rowVerdict (whoseParts) against the placements at its seat node, a
// hold carried onto a cart rowVerdict as a draw that charged it, a capture as the
// parts it takes off its cart. A waiting draw settles on the rows that follow
// it (settleWait) or on the heartbeat acks (expireWaits). Nothing here moves a
// cart's count: the count from the log reads the verdicts (countDraws).
// PIN: TestApplyPage_EachDrawIsJudgedOnceAcrossReplays

// The rows the judging reads, by the kind the Edge names them.
const (
	KindDraw        = "draw"
	KindCapture     = "capture"
	KindHoldCarried = "hold_carried"
)

// The verdicts station_log_verdicts.verdict holds.
const (
	VerdictStands    = "stands"
	VerdictChargedTo = "charged_to"
	VerdictWaits     = "waits"
	VerdictFlagged   = "flagged"
)

// seatAfter is a seat row's "after": the seat as the row left it.
type seatAfter struct {
	Cart int64  `json:"cart"`
	Told *int64 `json:"told"`
}

// drawBody is the part of a draw row's body the judging reads. A catch-up
// carries the seat's told stamp, cart (0 for none) and count before its stop
// (ToldBefore, CartBefore, CountBefore), which its split reads (splitOf).
type drawBody struct {
	Seat        int64                  `json:"seat"`
	Node        string                 `json:"node"`
	Rule        int                    `json:"rule"`
	In          protocol.StrokeInput   `json:"in"`
	Out         protocol.StrokeOutcome `json:"out"`
	CatchUp     string                 `json:"catch_up"`
	ToldBefore  *int64                 `json:"told_before"`
	CartBefore  int64                  `json:"cart_before"`
	CountBefore *int                   `json:"count_before"`
	Cart        int64                  `json:"cart"`
	Told        *int64                 `json:"told"`
}

// changeBody is the part of a seat row's body (a capture, a hold carried) the
// judging reads. Cart is the bin a capture names (decodeCartRow).
type changeBody struct {
	Seat  int64      `json:"seat"`
	Node  string     `json:"node"`
	Cart  int64      `json:"cart"`
	Part  string     `json:"part"`
	Parts int64      `json:"parts"`
	Count *int       `json:"count"`
	After *seatAfter `json:"after"`
}

// rowVerdict is one row's verdict as stored.
type rowVerdict struct {
	id         int64
	kind       string
	seat       int64
	node       string
	v          Verdict
	verdict    string
	cart       int64
	parts      int64
	told       *int64
	ruleAgrees *bool
	reason     string
}

// judgeRows judges the cart-moving rows of a stored page and stores each
// verdict, then settles the station's waiting draws on the rows Core now
// holds. Its statements:
//   - a page with a cart row (a draw, a hold carried, a capture): 2 (Core's
//     lowest and highest stamps, the station's acks), 1 per node its draws and
//     holds name told at or below the highest (placementsAt), and 1 per cart
//     row (its verdict);
//   - a draw charged to an arriving cart (row 5, or row 2's catch-up): 2 more
//     (arrivalCharge's fold); a row-4 row: 2 more (its seat correction,
//     helpers.WriteSeatCorrectionTx), 1 where that writes nothing; a
//     catch-up carrying its seat's cart and count before its stop: 1 more
//     (splitOf), and 1 more where record writes what its split took; a consume
//     draw on no cart at a seat a cart left: 2 more (chargeGap);
//   - every page: 1 for the waiting draws, then 1 per waiting draw and 1 more
//     where it settles (settleWaits);
//   - per cart re-placed (recountCarts: once for the page's rows, once for the
//     waits settled flagged): 1, and 3 more where the cart is still at its
//     node (its fold, its count correction);
//   - a capture naming a bin its seat did not hold: 1 (placedAt);
//   - a page that keeps a correction: 1 for its nodes' hold-or-list states
//     (pageStates), and 1 more where a waiting draw's node is outside them.
//
// So a page of one standing draw is 5, and a page of N row-4 draws on one
// seat's cart that Core lifted is 3N + 6. A draw in marked (the page's first
// counts since a close, markFirstSinceClose) is flagged at RowFirstSinceClose
// with no placements read for it. It returns the keys of the waiting draws it
// settled standing, for the count (countDraws).
func judgeRows(tx *sql.Tx, a helpers.StationApplied, era, last int64, rows []Row, marked map[int64]bool,
	record AbsorptionRecorder, s *rowSteps) ([]verdictKey, error) {
	var draws []pendingDraw
	states := &pageStates{tx: tx, station: a.Station}
	for _, r := range rows {
		d, ok, err := decodeCartRow(era, r)
		if err != nil {
			s.unread(era, r, err)
		}
		if ok {
			draws = append(draws, d)
			if d.node != "" && d.kind != KindCapture {
				states.nodes = append(states.nodes, d.node)
			}
		}
	}
	if len(draws) > 0 {
		if err := judgeDraws(tx, a.Station, era, last, draws, marked, states, record, s); err != nil {
			return nil, err
		}
	}
	return settleWaits(tx, a.Station, era, last, states, s)
}

// pageStates is the hold-or-list state of the nodes a page's corrections
// name (helpers.CorrectionStatesTx): read once, at the page's first
// correction, for the nodes its cart rows name, and again only for a node
// outside them (a waiting draw's).
type pageStates struct {
	tx      *sql.Tx
	station string
	nodes   []string
	read    map[string]string
}

// of is node's state, read with the page's nodes when none is read yet.
func (s *pageStates) of(node string) (string, error) {
	if st, ok := s.read[node]; ok {
		return st, nil
	}
	nodes := []string{node}
	if s.read == nil {
		nodes = append(nodes, s.nodes...)
	}
	got, err := helpers.CorrectionStatesTx(s.tx, s.station, nodes)
	if err != nil {
		return "", err
	}
	if s.read == nil {
		s.read = map[string]string{}
	}
	maps.Copy(s.read, got)
	return s.read[node], nil
}

// decodeCartRow is a row the judging stores a verdict for: a draw, a hold
// carried onto a cart (judged as a draw that charged it), or a capture (the
// parts it takes off its cart, unjudged: the bin the row names, as the RELEASE
// worked it out, else the seat's after it, for a RELEASE that knew no bin and
// for a station that writes none). unheard is a capture whose named bin that
// seat did not hold, so the row's told stamp is not of that bin's stay. err:
// such a row whose body does not read.
// PIN: TestCountFromLog_ACaptureTakesItsPartsOffTheBinItNames
func decodeCartRow(era int64, r Row) (d pendingDraw, ok bool, err error) {
	switch r.Kind {
	case KindDraw:
		var b drawBody
		if err := json.Unmarshal(r.Body, &b); err != nil {
			return pendingDraw{}, false, err
		}
		return pendingDraw{id: r.ID, kind: r.Kind, seat: b.Seat, node: b.Node, facts: drawFacts(era, r.ID, b),
			role: b.In.Role, rule: b.Rule, in: b.In, out: b.Out, cartBefore: b.CartBefore,
			countBefore: b.CountBefore}, true, nil
	case KindHoldCarried:
		var b changeBody
		if err := json.Unmarshal(r.Body, &b); err != nil || b.Count == nil || *b.Count == 0 || b.After == nil ||
			b.After.Cart == 0 {
			return pendingDraw{}, false, err
		}
		f := DrawFacts{Era: era, ID: r.ID, Told: b.After.Told, Effect: EffectCart, Cart: b.After.Cart,
			Parts: []string{b.Part}}
		return pendingDraw{id: r.ID, kind: r.Kind, seat: b.Seat, node: b.Node, facts: f,
			role: protocol.ClaimRoleProduce, charge: *b.Count}, true, nil
	case KindCapture:
		var b changeBody
		if err := json.Unmarshal(r.Body, &b); err != nil || b.Parts == 0 {
			return pendingDraw{}, false, err
		}
		f := DrawFacts{Era: era, ID: r.ID, Cart: b.Cart}
		if b.After != nil {
			f.Told = b.After.Told
			if f.Cart == 0 {
				f.Cart = b.After.Cart
			}
		}
		return pendingDraw{id: r.ID, kind: r.Kind, seat: b.Seat, node: b.Node, capture: -b.Parts, facts: f,
			unheard: b.Cart != 0 && (b.After == nil || b.After.Cart != b.Cart)}, f.Cart != 0, nil
	}
	return pendingDraw{}, false, nil
}

// pendingDraw is a row the judging places: its facts, what it charged, and
// for a catch-up the seat's cart and count before its stop.
type pendingDraw struct {
	id, seat    int64
	kind, node  string
	facts       DrawFacts
	role        protocol.ClaimRole
	rule        int
	in          protocol.StrokeInput
	out         protocol.StrokeOutcome
	charge      int
	capture     int64
	unheard     bool
	cartBefore  int64
	countBefore *int
}

// drawFacts is a draw's facts but its node's placements and Core's lowest
// stamp: a catch-up carries the seat's told stamp before its stop.
func drawFacts(era, id int64, b drawBody) DrawFacts {
	effect, _ := effectOf(b.Out)
	f := DrawFacts{Era: era, ID: id, Told: b.Told, CatchUp: b.CatchUp != "", Effect: effect, Cart: b.Cart,
		Parts: append([]string{b.In.Part}, b.In.AllowedParts...)}
	if f.CatchUp {
		f.ToldBefore = b.ToldBefore
	}
	return f
}

// judgeDraws reads Core's lowest and highest stamps and the placements at each
// node a row told at or below the highest names, from the lowest of those told
// stamps and of a catch-up's told stamp before its stop, so a stretch with two
// swaps reads both (a row told above the highest is row 1 with none read),
// then judges each row in log order and stores its verdict: a draw charged to
// an arriving cart (rows 2 and 5) is charged what the count rule charges with
// that cart on the seat at its folded count (arrivalCharge), so a strict pack
// caps it, its lump split first (judgeOne). A draw in marked is flagged at
// RowFirstSinceClose, unjudged by the table. A capture is not judged; one
// naming a bin its seat did not hold keeps that bin's stay (placedAt), which
// the fold places it by.
// PIN: TestCatchUp_AStretchWithOneArrivalChargesItAndAnyOtherIsFlagged (two swaps)
// PIN: TestCatchUp_TheNewBinIsChargedTheLumpLessWhatTheOldBinLost
func judgeDraws(tx *sql.Tx, station string, era, last int64, draws []pendingDraw, marked map[int64]bool,
	states *pageStates, record AbsorptionRecorder, s *rowSteps) error {
	var floor, highest int64
	if err := tx.QueryRow(`SELECT COALESCE(min(seq), 0), COALESCE(max(seq), 0) FROM bin_placements`).Scan(&floor,
		&highest); err != nil {
		return fmt.Errorf("read the lowest and highest placement stamps: %w", err)
	}
	lowest := map[string]int64{}
	for _, d := range draws {
		if t := d.facts.Told; t != nil && *t <= highest && d.node != "" && d.kind != KindCapture && !marked[d.id] {
			from := *t
			if b := d.facts.ToldBefore; b != nil {
				from = min(from, *b)
			}
			if lo, ok := lowest[d.node]; !ok || from < lo {
				lowest[d.node] = from
			}
		}
	}
	at := map[string][]NodePlacement{}
	for node, t := range lowest {
		ps, err := placementsAt(tx, station, node, t)
		if err != nil {
			return err
		}
		at[node] = ps
	}
	acks, err := stationAcks(tx, station)
	if err != nil {
		return err
	}
	recount := map[int64]string{}
	for _, d := range draws {
		if _, err := s.run(verdictKey{era, d.id}, d.kind, atJudge, func() error {
			j := rowVerdict{id: d.id, kind: d.kind, seat: d.seat, node: d.node, v: Verdict{Row: -1, Stands: true},
				verdict: VerdictStands, cart: d.facts.Cart, parts: d.capture, told: d.facts.Told}
			var err error
			switch {
			case d.kind == KindDraw && marked[d.id]:
				j = place(d, Verdict{Row: RowFirstSinceClose, Flagged: true, CatchUp: true})
			case d.unheard:
				j.v.StaySeq, err = placedAt(tx, d.node, d.facts.Cart)
			case d.kind != KindCapture:
				j, err = judgeOne(tx, station, era, d, floor, at[d.node], recount, record)
			}
			if err != nil {
				return err
			}
			if err := insertVerdict(tx, station, era, acks, j); err != nil {
				return err
			}
			return seatCorrection(tx, station, era, d, j, recount, states)
		}); err != nil {
			return err
		}
	}
	return recountCarts(tx, station, era, last, recount, states, causeReplaced)
}

// judgeOne is the verdict on draw or hold d against its node's placements ps
// (whoseParts), after its split (splitOf): the rest, the parts read late less
// what the old bin's end took off, is worked out once. An arriving cart is
// charged what the count rule charges it of the rest (arrivalCharge); the
// seat's cart a release in the stretch left (split.onSeat) the rest up to the
// Edge's charge, noted in recount; on that cart a person cleared, parts left
// over flag the draw at RowCatchUp. A draw made in a gap is charged to the cart
// that left (chargeGap). A catch-up's verdict that moves no cart
// keeps the rest as its parts. What the end took off is recorded once, on
// every verdict (record; nil records nothing). One statement for the split,
// two for a gap, two for an arrival's fold, one for the record.
// PIN: TestCatchUp_TheOldBinsEndIsRecordedOnceOnEveryArm
func judgeOne(tx *sql.Tx, station string, era int64, d pendingDraw, floor int64, ps []NodePlacement,
	recount map[int64]string, record AbsorptionRecorder) (rowVerdict, error) {
	f := d.facts
	f.LowestStamp, f.Placements = floor, ps
	sp, err := splitOf(tx, station, era, d)
	if err != nil {
		return rowVerdict{}, err
	}
	rest := d.in.Parts - sp.absorbed
	v := whoseParts(f)
	sign := signOf(d.role)
	gv, n, err := chargeGap(tx, station, d, f, v)
	if err != nil {
		return rowVerdict{}, err
	}
	if n > 0 {
		j := place(d, gv)
		j.parts = sign * int64(n)
		return j, nil
	}
	onSeat := sp.onSeat(d, v)
	if onSeat && sp.cleared && rest > 0 {
		v = Verdict{Row: RowCatchUp, Flagged: true, CatchUp: true}
	}
	j := place(d, v)
	took := Absorption{Station: station, Era: era, ID: d.id, Node: d.node, Bin: sp.bin, Parts: sp.absorbed,
		Release: sp.release, Rest: rest}
	effect, charged := effectOf(d.out)
	switch {
	case v.ChargeTo != 0 && d.kind == KindDraw:
		n, err := arrivalCharge(tx, d, f, v, rest)
		if err != nil {
			return rowVerdict{}, err
		}
		j.parts = sign * int64(n)
		took.ChargedTo, took.Rest = v.ChargeTo, n
	case onSeat && v.Stands:
		n := min(rest, charged)
		j.parts = sign * int64(n)
		recount[j.cart] = d.node
		took.ChargedTo, took.Rest = j.cart, n
	case onSeat:
		j.reason = "a catch-up that counted past what its seat's cart held when a person cleared it"
		j.parts = sign * int64(rest)
	case d.kind == KindDraw && f.CatchUp && effect != EffectNone &&
		(v.Flagged || j.verdict == VerdictStands && j.cart == 0):
		j.parts = sign * int64(rest)
	}
	if took.Parts > 0 && record != nil {
		if err := record(tx, took); err != nil {
			return rowVerdict{}, err
		}
	}
	return j, nil
}

// seatCorrection keeps row 4's correction of the seat to Core's cart, one
// per disagreement (helpers.WriteSeatCorrectionTx), and notes the cart a
// re-placed row moved parts to or off (the arriving cart rows 2 and 5 charge;
// the cart that left a gap's draw charges, which recountCarts finds gone; the
// Edge's cart of a flagged row that charged one) in recount, by its node.
func seatCorrection(tx *sql.Tx, station string, era int64, d pendingDraw, j rowVerdict,
	recount map[int64]string, states *pageStates) error {
	if to := j.v.CorrectTo; to != nil && d.node != "" {
		state, err := states.of(d.node)
		if err != nil {
			return err
		}
		if err := helpers.WriteSeatCorrectionTx(tx, helpers.Correction{Station: station, Seat: d.seat, Node: d.node,
			Kind: helpers.CorrectionSeat, Cart: *to, AsOfEra: era, AsOf: d.id,
			Cause: fmt.Sprintf("row %d: the seat held cart %d where Core holds %d", d.id, d.facts.Cart, *to),
			State: state}, d.facts.Cart); err != nil {
			return err
		}
	}
	switch {
	case d.node == "":
	case j.verdict == VerdictChargedTo:
		recount[j.cart] = d.node
	case j.verdict == VerdictFlagged && d.facts.Effect == EffectCart && d.facts.Cart != 0:
		recount[d.facts.Cart] = d.node
	}
	return nil
}

// causeReplaced is the cause recountCarts writes for a row the judging placed
// on another cart than the Edge's.
const causeReplaced = "a row re-placed from the Edge's cart"

// recountCarts keeps a count correction, as of the page's last row and for
// cause, for each cart in recount still at its node (Core's latest placement
// there is its): its folded count. A cart gone from the node is told nothing, and so is one
// with no count declared, logged: its fold starts from no count Core knows,
// so the seat keeps its own count until a person counts the cart. Every bin
// should be declared from its creation (store.DB.CreateBinsAt), or by v213.
// PIN: TestCorrection_ACountIsAddressedOnlyToTheCartAtTheSeat
// PIN: TestCorrection_ACartWithNoDeclarationGetsNoCount
// PIN: TestApplyPage_APageReadsItsOwnRowsNotItsStations
func recountCarts(tx *sql.Tx, station string, era, last int64, recount map[int64]string, states *pageStates,
	cause string) error {
	for cart, node := range recount {
		var at int64
		err := tx.QueryRow(`SELECT CASE WHEN p.to_node_id = n.id THEN p.bin_id ELSE 0 END
			FROM nodes n CROSS JOIN LATERAL (`+latestPlacedSQL("to", "n.id", maxID)+`
				UNION ALL `+latestPlacedSQL("from", "n.id", maxID)+`) p
			WHERE n.name = $1 ORDER BY p.seq DESC LIMIT 1`, node).Scan(&at)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && at != cart) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read the cart at %s: %w", node, err)
		}
		f, err := Fold(tx, cart)
		if err != nil {
			return err
		}
		if !f.Declared {
			log.Printf("station log %s: cart %d at %s has no count declared, so Core sends it no count correction",
				station, cart, node)
			continue
		}
		state, err := states.of(node)
		if err != nil {
			return err
		}
		n := f.Count
		if err := helpers.WriteCorrectionTx(tx, helpers.Correction{Station: station, Node: node,
			Kind: helpers.CorrectionCount, Cart: cart, Count: &n, AsOfEra: era, AsOf: last,
			Cause: cause, State: state}); err != nil {
			return err
		}
	}
	return nil
}

// arrivalCharge is what the count rule charges the arriving cart a verdict
// charges a draw to (row 5's "no cart" draw, row 2's catch-up): the draw's
// input with that cart on the seat, of its arrival's part, at the cart's count
// folded so far (Fold), no hold to replay (the seat's hold reaches a cart
// by its own row), and parts in place of the draw's: judgeOne's rest, the
// draw's parts less what a catch-up's split took as used from the seat's cart
// before its stop. Two statements.
// PIN: TestFold_StrictAfterAReplacementCapsTheCharge
func arrivalCharge(tx *sql.Tx, d pendingDraw, f DrawFacts, v Verdict, parts int) (int, error) {
	folded, err := Fold(tx, v.ChargeTo)
	if err != nil {
		return 0, err
	}
	in := d.in
	in.Parts = max(parts, 0)
	in.CartPresent, in.CartClosed, in.Departed, in.CartComing = true, false, false, false
	in.CartPartRecorded, in.Count, in.Held, in.HeldPart = true, folded.Count, 0, ""
	for _, p := range f.Placements {
		if p.Seq == v.StaySeq {
			in.CartPart = p.Part
		}
	}
	out := protocol.Stroke(in)
	if out.Kind != protocol.StrokeCharged && out.Kind != protocol.StrokeStrict {
		return 0, nil
	}
	return out.Charge, nil
}

// signOf is the sign a role's charge moves a cart's count by: a consume
// stroke takes parts off, a produce stroke puts them on.
func signOf(role protocol.ClaimRole) int64 {
	if role == protocol.ClaimRoleConsume {
		return -1
	}
	return 1
}

// place is a draw's verdict as stored: the cart it moves and by how many
// parts (signed as the cart's count moves: a consume draw takes parts off, a
// produce draw puts them on), and, for a draw the table re-places that the
// Edge decided under the rule version Core runs, whether the count rule run
// again at Core agrees with the Edge's outcome (NULL under another version).
// A flagged draw moves no cart and keeps no parts here, but a first count
// since a close (RowFirstSinceClose) keeps the parts the Edge charged its
// cart, signed as a standing draw's, and judgeOne gives a catch-up that moves
// no cart its rest: a flagged verdict is read by no count.
// PIN: TestPlace_TheRuleIsRunAgainOnlyAtItsOwnVersion
// PIN: TestRestore_TheFirstCountSinceACloseIsFlaggedAndCountsNothing
func place(d pendingDraw, v Verdict) rowVerdict {
	j := rowVerdict{id: d.id, kind: d.kind, seat: d.seat, node: d.node, v: v, told: d.facts.Told}
	effect, n := effectOf(d.out)
	if d.kind == KindHoldCarried {
		effect, n = EffectCart, d.charge
	}
	sign := signOf(d.role)
	switch {
	case v.ChargeTo != 0:
		j.verdict, j.cart, j.parts = VerdictChargedTo, v.ChargeTo, sign*int64(n)
	case v.Waits:
		j.verdict, j.cart, j.parts = VerdictWaits, d.facts.Cart, sign*int64(n)
	case v.Flagged:
		j.verdict, j.cart = VerdictFlagged, d.facts.Cart
		if v.Row == RowFirstSinceClose && effect == EffectCart {
			j.parts = sign * int64(n)
		}
	default:
		j.verdict = VerdictStands
		if effect == EffectCart {
			j.cart, j.parts = d.facts.Cart, sign*int64(n)
		}
	}
	if !v.Stands && d.kind == KindDraw && d.rule == protocol.CountRuleVersion {
		agrees := reflect.DeepEqual(protocol.Stroke(d.in), d.out)
		j.ruleAgrees = &agrees
	}
	switch {
	case v.Row == 3 && v.ChargeTo != 0:
		j.reason = "made after the bin's pickup, before the next bin was set down"
	case v.Row == RowFirstSinceClose:
		j.reason = "the first count of its counter after the station's era closed"
	case v.CatchUp && v.ChargeTo != 0:
		j.reason = "a catch-up charged to the one cart that arrived while its counter was not read"
	case v.CatchUp && d.facts.ToldBefore == nil:
		j.reason = "a catch-up whose seat's told stamp before the stop the Edge did not keep"
	case v.CatchUp:
		j.reason = "a catch-up its seat's cart words or placements overtook"
	}
	return j
}

// maxID is a row id or placement stamp above every other, in SQL.
const maxID = "9223372036854775807"

// latestPlacedSQL is the latest placement whose side ("to" or "from") names
// node, at or below stamp (SQL expressions). It asks for the latest at any node
// up to node and keeps it if it is node's, so only the side's node index can
// serve it: asked for node's alone, Postgres may read back through every node's
// placements for the last at a node quiet for long.
// PIN: TestApplyPage_APageReadsItsOwnRowsNotItsStations
func latestPlacedSQL(side, node, stamp string) string {
	return fmt.Sprintf(`SELECT l.* FROM (
			SELECT * FROM bin_placements WHERE %[1]s_node_id IS NOT NULL AND (%[1]s_node_id, seq) <= (%[2]s, %[3]s)
			 ORDER BY %[1]s_node_id DESC, seq DESC LIMIT 1) l
		 WHERE l.%[1]s_node_id = %[2]s`, side, node, stamp)
}

// placedSinceSQL is each placement whose side names node from stamp on, the
// stamp compared beside the node for latestPlacedSQL's reason.
func placedSinceSQL(side, node, stamp string) string {
	return fmt.Sprintf(`SELECT * FROM bin_placements
		 WHERE %[1]s_node_id = %[2]s AND (%[1]s_node_id, seq) >= (%[2]s, %[3]s)`, side, node, stamp)
}

// placementsAt is the placements at node from the latest arrival at or below
// stamp t (or the upgrade's row) on, in stamp order: every placement whoseParts
// reads for a draw at the node told t or later. A placement's applied row is
// the one its node's side names, recorded when that side names station. It
// reads none before that arrival. One statement.
// PIN: TestApplyPage_APageReadsItsOwnRowsNotItsStations
func placementsAt(tx *sql.Tx, station, node string, t int64) ([]NodePlacement, error) {
	rows, err := tx.Query(`WITH n AS (SELECT id FROM nodes WHERE name = $1),
		lo AS (SELECT n.id, COALESCE(
		         (SELECT max(p.seq) FROM (`+placedSinceSQL("to", "n.id", "$2")+`) p WHERE p.source = $3),
		         (SELECT p.seq FROM (`+latestPlacedSQL("to", "n.id", "$2")+`) p), 0) AS seq FROM n)
		SELECT p.seq, p.bin_id, COALESCE(b.payload_code, ''), p.source,
		       p.to_node_id IS NOT DISTINCT FROM lo.id, p.from_node_id IS NOT DISTINCT FROM lo.id,
		       CASE WHEN p.to_node_id = lo.id THEN p.to_station_uid ELSE p.from_station_uid END IS NOT DISTINCT FROM $4,
		       COALESCE(CASE WHEN p.to_node_id = lo.id THEN p.to_era ELSE p.from_era END, 0),
		       COALESCE(CASE WHEN p.to_node_id = lo.id THEN p.to_applied ELSE p.from_applied END, 0)
		  FROM lo CROSS JOIN LATERAL (`+placedSinceSQL("to", "lo.id", "lo.seq")+`
		         UNION ALL `+placedSinceSQL("from", "lo.id", "lo.seq")+` AND to_node_id IS DISTINCT FROM lo.id) p
		  LEFT JOIN bins b ON b.id = p.bin_id
		 ORDER BY p.seq`, node, t, helpers.PlacedByUpgrade, station)
	if err != nil {
		return nil, fmt.Errorf("read the placements at %s: %w", node, err)
	}
	defer rows.Close()
	var out []NodePlacement
	for rows.Next() {
		var (
			p              NodePlacement
			source         string
			arrives, leave bool
		)
		if err := rows.Scan(&p.Seq, &p.Cart, &p.Part, &source, &arrives, &leave, &p.Recorded, &p.Era, &p.Applied); err != nil {
			return nil, fmt.Errorf("read the placements at %s: %w", node, err)
		}
		p.Upgrade = source == helpers.PlacedByUpgrade
		p.Robot = slices.Contains(helpers.RobotLanded, source)
		switch {
		case arrives && (leave || source == helpers.PlacedByReseat):
			p.Side = Reseated
		case arrives:
			p.Side = Arrived
		default:
			p.Side = Left
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// placedAt is the stamp of cart's latest placement onto node, 0 for none. One
// statement.
// PIN: TestCountFromLog_ACaptureTakesItsPartsOffTheBinItNames
func placedAt(tx *sql.Tx, node string, cart int64) (int64, error) {
	var seq int64
	if err := tx.QueryRow(`SELECT COALESCE(max(p.seq), 0) FROM bin_placements p JOIN nodes n ON n.id = p.to_node_id
		WHERE p.bin_id = $1 AND n.name = $2`, cart, node).Scan(&seq); err != nil {
		return 0, fmt.Errorf("read cart %d's placement at %s: %w", cart, node, err)
	}
	return seq, nil
}

// stationAcks is the heartbeat acks Core has answered the station (its
// applied row, locked by the apply).
func stationAcks(tx *sql.Tx, station string) (int64, error) {
	var acks int64
	if err := tx.QueryRow(`SELECT acks FROM station_log_applied WHERE station_uid = $1`, station).Scan(&acks); err != nil {
		return 0, fmt.Errorf("read station %s's acks: %w", station, err)
	}
	return acks, nil
}

// insertVerdict stores one row's verdict; a row Core holds one for is
// skipped by key. One statement.
func insertVerdict(tx *sql.Tx, station string, era, acks int64, j rowVerdict) error {
	var row, correct, stay, liftSeq, liftApplied, ackMark, cart any
	if j.v.Row >= 0 {
		row = j.v.Row
	}
	if j.v.CorrectTo != nil {
		correct = *j.v.CorrectTo
	}
	if j.v.StaySeq != 0 {
		stay = j.v.StaySeq
	}
	if j.cart != 0 {
		cart = j.cart
	}
	if l := j.v.Ends; l != nil {
		liftSeq, ackMark = l.Seq, acks
		liftApplied = int64(0)
		if l.Recorded && l.Era == era {
			liftApplied = l.Applied
		}
	}
	if _, err := tx.Exec(`INSERT INTO station_log_verdicts (station_uid, era, id, kind, seat, node, m6_row, verdict,
			cart, parts, stay_seq, told, catch_up, rule_agrees, correct_to, reason, lift_seq, lift_applied, ack_mark)
		VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''), $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19)
		ON CONFLICT (station_uid, era, id) DO NOTHING`,
		station, era, j.id, j.kind, j.seat, j.node, row, j.verdict, cart, j.parts, stay, j.told, j.v.CatchUp,
		j.ruleAgrees, correct, j.reason, liftSeq, liftApplied, ackMark); err != nil {
		return fmt.Errorf("store station %s's verdict on row %d: %w", station, j.id, err)
	}
	return nil
}

// waiting is a draw waiting on its seat's next cart row.
type waiting struct {
	era, id, seat, cart, liftSeq, liftApplied int64
	node                                      string
}

// waitsSQL picks the waiting verdicts, written as idx_station_log_verdicts_waits's
// predicate: with the verdict a parameter, a plan made for any value cannot use
// that index.
// PIN: TestApplyPage_APageReadsItsOwnRowsNotItsStations
const waitsSQL = `verdict = '` + VerdictWaits + `'`

// settleWaits settles each of the station's waiting draws whose seat's next
// cart row, or seat deletion, Core now holds (settleWait): stands on its cart,
// or flagged, as one the apply left out is, its count at fault (rowSteps); it
// returns the keys of those that settled standing. One
// statement for the waits, one per wait and one more where it settles
// (settleOne), then recountCarts's for the carts settled flagged.
func settleWaits(tx *sql.Tx, station string, era, last int64, states *pageStates, s *rowSteps) ([]verdictKey, error) {
	rows, err := tx.Query(`SELECT era, id, COALESCE(seat, 0), COALESCE(node, ''), COALESCE(cart, 0), lift_seq,
		       COALESCE(lift_applied, 0)
		FROM station_log_verdicts WHERE station_uid = $1 AND `+waitsSQL+` ORDER BY era, id`, station)
	if err != nil {
		return nil, fmt.Errorf("read station %s's waiting draws: %w", station, err)
	}
	var ws []waiting
	for rows.Next() {
		var w waiting
		if err := rows.Scan(&w.era, &w.id, &w.seat, &w.node, &w.cart, &w.liftSeq, &w.liftApplied); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read station %s's waiting draws: %w", station, err)
		}
		ws = append(ws, w)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read station %s's waiting draws: %w", station, err)
	}
	recount := map[int64]string{}
	var stood []verdictKey
	for _, w := range ws {
		verdict, err := settleOne(tx, station, w, s.out[verdictKey{w.era, w.id}])
		if err != nil {
			return nil, err
		}
		switch {
		case verdict == VerdictStands:
			stood = append(stood, verdictKey{era: w.era, id: w.id})
		case verdict == VerdictFlagged && w.cart != 0 && w.node != "":
			recount[w.cart] = w.node
		}
	}
	if err := recountCarts(tx, station, era, last, recount, states, causeReplaced); err != nil {
		return nil, err
	}
	return stood, nil
}

// settleOne settles one waiting draw on the rows Core holds that bear on it
// (tailRows), and returns the verdict it settled on; "" for one still waiting,
// which is left. One left out of the count settles flagged, so no count and no
// fold reads its parts. Two statements where it settles.
// PIN: TestApplyPage_AnEarlierPagesWaitWhoseCountFaultsIsFlagged
func settleOne(tx *sql.Tx, station string, w waiting, left leftOut) (string, error) {
	tail, err := tailRows(tx, station, w.era, w.liftApplied, w.id)
	if err != nil {
		return "", err
	}
	settled, stands := settleWait(NodePlacement{Seq: w.liftSeq}, w.id, w.seat, w.node, tail)
	if !settled {
		return "", nil
	}
	verdict, reason := VerdictStands, "its cart's own lift word followed"
	switch {
	case !stands:
		verdict, reason = VerdictFlagged, "its seat's next cart row was not its cart's lift"
	case left.at != "":
		verdict, reason = VerdictFlagged, "its count failed at Core, so Core set the row aside"
	}
	if _, err := tx.Exec(`UPDATE station_log_verdicts SET verdict = $4, reason = $5, settled_at = now()
		WHERE station_uid = $1 AND era = $2 AND id = $3 AND verdict = $6`,
		station, w.era, w.id, verdict, reason, VerdictWaits); err != nil {
		return "", fmt.Errorf("settle station %s's draw %d: %w", station, w.id, err)
	}
	return verdict, nil
}

// tailRows is the rows settleWait reads for draw, in id order: the station's
// starts and "Core not heard" rows in era above row from (0 where the lift
// names no row of the era), each on its own index, and the cart words and seat
// deletions above draw, the ones it settles on. One statement.
// PIN: TestApplyPage_APageReadsItsOwnRowsNotItsStations
func tailRows(tx *sql.Tx, station string, era, from, draw int64) ([]Tail, error) {
	// maxID bounds nothing: Postgres takes a range closed at both ends for a
	// short one and goes to it by the key, and an open one for a third of the
	// log.
	rows, err := tx.Query(`SELECT id, kind, COALESCE(body->>'node', ''),
		       CASE WHEN jsonb_typeof(body->'stamp') = 'number' THEN (body->>'stamp')::numeric::bigint ELSE 0 END,
		       CASE WHEN jsonb_typeof(body->'seat') = 'number' THEN (body->>'seat')::numeric::bigint ELSE 0 END
		  FROM (SELECT * FROM station_log WHERE station_uid = $1 AND era = $2 AND id > $3
		               AND kind = '`+protocol.LogKindStart+`'
		        UNION ALL SELECT * FROM station_log WHERE station_uid = $1 AND era = $2 AND id > $3
		               AND kind IN `+coreLinkKinds+` AND kind = '`+KindCoreNotHeard+`'
		        UNION ALL SELECT * FROM station_log WHERE station_uid = $1 AND era = $2 AND id > $4 AND id <= `+maxID+`
		               AND kind IN ('`+KindTold+`', '`+KindSeatDeleted+`')) t
		 ORDER BY id`, station, era, from, draw)
	if err != nil {
		return nil, fmt.Errorf("read station %s's rows after %d: %w", station, from, err)
	}
	defer rows.Close()
	var out []Tail
	for rows.Next() {
		var r Tail
		if err := rows.Scan(&r.ID, &r.Kind, &r.Node, &r.Stamp, &r.Seat); err != nil {
			return nil, fmt.Errorf("read station %s's rows after %d: %w", station, from, err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// expireWaits settles flagged, "no cart word followed", each of the station's
// waiting draws applied WaitAcks or more acks before acks. One statement.
func expireWaits(tx *sql.Tx, station string, acks int64) error {
	if _, err := tx.Exec(`UPDATE station_log_verdicts SET verdict = $2, reason = $3, settled_at = now()
		WHERE station_uid = $1 AND `+waitsSQL+` AND ack_mark + $4 <= $5`,
		station, VerdictFlagged, "no cart word followed", WaitAcks, acks); err != nil {
		return fmt.Errorf("end station %s's waits: %w", station, err)
	}
	return nil
}

// PurgeOldVerdicts deletes the verdicts Core judged and the corrections it
// made or last moved (made_at) before keepDays ago, but every verdict its
// cart's fold may count, however old, so the purge never changes a fold: all
// of a cart never declared, and each after a declaration of the cart's latest
// stay by the fold's own test (afterDeclarationSQL). Fold starts from one of
// that stay's (laterThan orders by stamp first, then by rules the purge does
// not ask, so it keeps for each), and PurgeOldDeclarations keeps them all. A
// disagreement whose draws go on keeps its one correction. Two statements.
// PIN: TestStationLog_VerdictPurgeKeepsTheLastDays
// PIN: TestFold_ACartFoldsTheSameAfterThePurge, TestCorrection_ACorrectionIsDueOnce
func PurgeOldVerdicts(db *sql.DB, keepDays int, now time.Time) (int64, error) {
	cutoff := now.UTC().AddDate(0, 0, -keepDays)
	var purged int64
	for _, q := range []string{
		`DELETE FROM station_log_verdicts v WHERE v.decided_at < $1
		   AND (v.cart IS NULL OR EXISTS (SELECT 1 FROM bin_declarations d WHERE d.bin_id = v.cart))
		   AND NOT EXISTS (SELECT 1 FROM bin_declarations d
		        WHERE d.bin_id = v.cart
		          AND d.stamp = (SELECT max(o.stamp) FROM bin_declarations o WHERE o.bin_id = v.cart)
		          AND ` + afterDeclarationSQL + `)`,
		`DELETE FROM station_log_corrections WHERE made_at < $1`,
	} {
		res, err := db.Exec(q, cutoff)
		if err != nil {
			return purged, fmt.Errorf("purge old verdicts and corrections: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return purged, fmt.Errorf("purge old verdicts and corrections: %w", err)
		}
		purged += n
	}
	return purged, nil
}
