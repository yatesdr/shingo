package service

import (
	"context"
	"encoding/json"
	"log"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"shingo/protocol"
	"shingocore/store/inventory"
	"shingocore/store/loaders"
	"shingocore/store/orders"
	"shingocore/store/stationlog"
)

// inventory_loop.go — the /inventory page's read: a row per (loader position,
// part) the threshold monitor watches (supermarket positions), plus a row per
// claim of the running styles at a line (Lines; a line is an Edge process).
//
// NO STATEMENT PER ROW, but one per catch-up a split charged: LoopBindings,
// SystemUOPForPayload (two), LoopBins, LoopFolds (three, in one snapshot),
// LoopSeatDisagreements (two), LoopSeatParts (three), LoopRestored (the bins a
// station's restore touched), LoopCatchUps (three), LoopClaims, LoopNodeRates,
// the live orders not yet delivered, LoopNoCart and the calculator's inputs.

// Loop row states (a supermarket position's).
const (
	LoopBelow             = "below"               // in-loop UoP under the UoP threshold
	LoopAbove             = "above"               // at or over it
	LoopRefillsWhenEmpty  = "refills_when_empty"  // a one-bin home at a threshold of a pack or more
	LoopAboveHomeCapacity = "above_home_capacity" // a threshold over what a multi-bin home can hold
)

// LoopLeadDays is the calculator's default window (CalculateDays), so the
// page's suggestion and the modal's agree for the same cycle.
const LoopLeadDays = 14

// LoopView is the /inventory page's one read.
type LoopView struct {
	Rows     []LoopRow  `json:"rows"`
	Doubt    []DoubtBin `json:"doubt"`
	Marks    LoopMarks  `json:"marks"`
	LeadDays int        `json:"lead_days"`
	Safety   float64    `json:"safety"`
	// UOPRatios is each payload's UOP ratio above 1 by code
	// (PayloadService.UOPRatios), so the page shows its counts in UoP with
	// the parts beside them. Absent at a ratio-1 plant: the answer is what it
	// was. Set by the handler, not by Loop.
	UOPRatios map[string]int `json:"uop_ratios,omitempty"`
}

// LoopRow is one row of either table. Pointers are absent values (rule 4: no
// data is not zero).
type LoopRow struct {
	Key  string `json:"key"`
	Kind string `json:"kind"` // "loader" | "line"
	// Group is a position's lines (the processes whose running style consumes
	// the part), or a line row's process.
	Group          string `json:"group"`
	PayloadCode    string `json:"payload_code"`
	Description    string `json:"description,omitempty"`
	Node           string `json:"node"`
	LoaderID       int64  `json:"loader_id,omitempty"`
	LoaderName     string `json:"loader_name,omitempty"`
	Layout         string `json:"layout,omitempty"`
	PositionNodeID int64  `json:"position_node_id,omitempty"`
	Pack           int    `json:"pack"`
	State          string `json:"state"`

	// Loader rows: the in-loop sum and its two terms, and the UoP threshold.
	InLoop    *int `json:"in_loop,omitempty"`
	BinUOP    int  `json:"bin_uop"`
	BucketUOP int  `json:"bucket_uop"`
	Threshold int  `json:"threshold"`
	// HomeBins is how many bins the position (or a shared loader's windows)
	// can hold; HomeCapacity that times the pack.
	HomeBins     int `json:"home_bins"`
	HomeCapacity int `json:"home_capacity"`

	// Line rows: the claim's role, the UoP in the bin at the line (absent when
	// no bin of the part stands there) and the claim's cell reorder point
	// (read-only; the Edge sets it).
	Role         string `json:"role,omitempty"`
	InBin        *int   `json:"in_bin,omitempty"`
	ReorderPoint int    `json:"reorder_point"`

	// CoverSeconds is the time left: a position's time to empty; a line's
	// until its bin is empty (consume) or full (produce). Absent when the
	// cycle is unknown.
	CycleSeconds *float64 `json:"cycle_seconds"`
	CoverSeconds *float64 `json:"cover_seconds"`
	LeadSeconds  *float64 `json:"lead_seconds"`

	Inputs     *LoopInputs `json:"inputs,omitempty"`
	Suggested  *int        `json:"suggested"`
	Confidence string      `json:"confidence,omitempty"`
	// CompletedL1 is the position's completed threshold L1 cycles in the
	// calculator's window. Until it is 1 the row carries no suggestion: a lead
	// time from an order that never completed is not a lead time.
	CompletedL1 int `json:"completed_l1"`
	// Station names the Edge whose process setup holds a line's cell reorder
	// point (the mirror's display name, else its station id).
	Station string `json:"station,omitempty"`

	// Coming is the bins on the way: to a position, orders to it queued or in
	// transit, not yet delivered; to a line, live orders not yet delivered
	// that set a bin down at its node (protocol.OrderPlacesBinAt): a full of
	// the part at a consume spot, an empty at a produce spot.
	Coming     int         `json:"coming"`
	OffHome    []OffHome   `json:"off_home,omitempty"`
	Provenance *Provenance `json:"provenance"`

	// NoCart is a line's parts logged with no cart: when no bin of the part
	// stands at its node and no live order sets a bin of any part down there
	// (binComingAt), the parts its station drew there with no cart since
	// Core's last cart word at the node (stationlog.NoCartSince); 0 otherwise.
	// No clock and no floor: one part is enough. A swap's gap and a
	// changeover's gap (its order brings the next part) read 0.
	NoCart int `json:"no_cart,omitempty"`

	// Beyond says the row is past its threshold: a position's in-loop UoP at
	// or under its UoP threshold, or for a home that refills when it empties,
	// that home empty; a consume line's bin at or under its cell reorder
	// point, but not a spot with no bin of its part and a bin of any part on
	// its way there (binComingAt: a swap in progress); a produce line's bin
	// at or over the level its cell decides at (protocol.ClaimDemandLevel),
	// or over its pack.
	Beyond bool `json:"beyond"`
	// Look says the row shows in the table's default view. A position: beyond,
	// above home capacity, a doubtful count, or a bin on the way. A line:
	// beyond, a doubtful count, or parts logged with no bin. The rest fold.
	Look bool `json:"look"`
}

// LoopInputs are the calculator's inputs for the row's part, as the modal
// shows them.
type LoopInputs struct {
	L1QueueSeconds      float64 `json:"l1_queue_seconds"`
	L1TransitSeconds    float64 `json:"l1_transit_seconds"`
	L2LoadSeconds       float64 `json:"l2_load_seconds"`
	L2TransitSeconds    float64 `json:"l2_transit_seconds"`
	MarketToCellSeconds float64 `json:"market_to_cell_seconds"`
	SamplesL1           int     `json:"samples_l1"`
	SamplesRetrieve     int     `json:"samples_retrieve"`
}

// OffHome is the part's bins standing somewhere other than the row's position.
type OffHome struct {
	Node string `json:"node"` // "" = on a robot / at no node
	Bins int    `json:"bins"`
}

// Provenance is the last recorded change of a UoP threshold (audit_log).
type Provenance struct {
	Value   int       `json:"value"`
	Old     *int      `json:"old"`
	Source  string    `json:"source"` // manual | calculated
	By      string    `json:"by"`
	At      time.Time `json:"at"`
	Current bool      `json:"current"` // the recorded value is the one in force
}

// LoopMarks are the doubt list's count marks, in percent of a bin's pack
// (config display.far_below_zero_pct and display.over_range_pct), sent so the
// page names the values used.
type LoopMarks struct {
	FarBelowZeroPct float64 `json:"far_below_zero_pct"`
	OverRangePct    float64 `json:"over_range_pct"`
}

// The doubt list's reasons (DoubtBin.Reason).
const (
	DoubtBelowZero    = "below_zero"     // its count under zero
	DoubtUnconfirmed  = "unconfirmed"    // its contents not confirmed, off a produce seat
	DoubtFarBelowZero = "far_below_zero" // its folded count under its far-below-zero mark
	DoubtOverRange    = "over_range"     // its folded count over its pack and the over-its-range mark
	DoubtRetired      = "retired"        // a station's seat holds it; Core retired it
	DoubtNoCartHere   = "no_cart_here"   // a station's seat holds it; Core holds no cart there
	DoubtAnotherCart  = "another_cart"   // a station's seat holds it; Core holds another cart there
	DoubtEmptySeat    = "empty_seat"     // Core holds it at a seat whose station holds no cart
	// DoubtStationRestored: an era close of a station's log touched it (a Pi
	// restored from a backup), and no person has counted it since.
	DoubtStationRestored = "station_restored"
	// DoubtUnplaced: since its latest declared count a station charged it
	// parts Core placed on no cart (flagged verdicts but a catch-up's;
	// stationlog.Folded.Flagged), or charged another cart parts at the seat
	// where Core held it (stationlog.SeatParts): DoubtBin.Parts is both,
	// until a count is declared after them.
	DoubtUnplaced = "unplaced"
	// A catch-up's bins (stationlog.CatchUpBins), with the parts read late
	// (DoubtBin.Parts), each until its own next count, clear, load or release:
	// DoubtLateOnBin, the bin the catch-up was charged to, but where a person
	// confirmed the old bin's release its split read; DoubtLateOnNone, a bin
	// at the seat across one charged to no bin; DoubtLeftUnread, the bin that
	// left the seat in a charged one's stretch with no person confirming its
	// count.
	DoubtLateOnBin  = "late_on_bin"
	DoubtLateOnNone = "late_on_none"
	DoubtLeftUnread = "left_unread"
	// DoubtCountsApart: its stored count (DoubtBin.UOP) is not its folded
	// count (DoubtBin.Count), the two Core keeps of every bin. Neither is
	// written: the line leaves at the bin's next count, clear, load or release,
	// each of which sets the two to one number. An empty bin is named too.
	// PIN: TestDoubt_ABinWhoseTwoCountsDifferIsListedUntilItsNextCount
	DoubtCountsApart = "counts_apart"
)

// DoubtBin is a bin whose count makes its part's sum untrustworthy (Reason):
// below zero; its contents not confirmed (manifest_confirmed false) but at a
// produce seat, where the bin fills and is confirmed when released; its
// folded count past a mark (Count, against Mark); held at a station's seat
// where Core holds no cart or CoreCart, or retired; held by Core at a seat
// whose station holds none; touched by a station's restore and not counted
// since; with Parts not placed since its latest declared count, its own or
// its seat's (DoubtUnplaced); left in doubt by a catch-up's Parts read
// late; or stored at a UOP that is not its folded Count (DoubtCountsApart).
// Pack is its part's pack, 0 for a bin the loop does not hold.
type DoubtBin struct {
	BinID         int64  `json:"bin_id"`
	Label         string `json:"label"`
	Node          string `json:"node"`
	PayloadCode   string `json:"payload_code"`
	UOP           int    `json:"uop"`
	Reason        string `json:"reason"`
	Count         *int   `json:"count,omitempty"`
	Mark          *int   `json:"mark,omitempty"`
	Pack          int    `json:"pack,omitempty"`
	CoreCart      int64  `json:"core_cart,omitempty"`
	CoreCartLabel string `json:"core_cart_label,omitempty"`
	Parts         int    `json:"parts,omitempty"`
}

// Loop reads the page. now is Core's clock (the calculator's window end);
// rateWindow is sourceability's rate look-back, for a line's cycle; marks are
// the doubt list's count marks.
func (s *InventoryService) Loop(ctx context.Context, now time.Time, rateWindow time.Duration,
	marks LoopMarks) (LoopView, error) {
	st := s.db
	leadWindow := orders.LeadTimeRange{Start: now.AddDate(0, 0, -LoopLeadDays), End: now}
	bindings, err := st.LoopBindings(leadWindow.Start, leadWindow.End)
	if err != nil {
		return LoopView{}, err
	}
	payloads := make([]string, 0, len(bindings))
	seen := map[string]bool{}
	for _, b := range bindings {
		if b.PayloadCode != "" && !seen[b.PayloadCode] {
			seen[b.PayloadCode] = true
			payloads = append(payloads, b.PayloadCode)
		}
	}
	sums, err := s.SystemUOPForPayload(ctx, payloads)
	if err != nil {
		return LoopView{}, err
	}
	bins, err := st.LoopBins(outOfLoopFilterSQL)
	if err != nil {
		return LoopView{}, err
	}
	folds, apart, err := st.LoopFolds()
	if err != nil {
		return LoopView{}, err
	}
	seats, err := st.LoopSeatDisagreements()
	if err != nil {
		return LoopView{}, err
	}
	// The page reads without these parts when their read fails; the failure is
	// in Core's log.
	seatParts, err := st.LoopSeatParts()
	if err != nil {
		log.Printf("inventory: the doubt list is missing the parts drawn where Core held another bin: %v", err)
	}
	restored, err := st.LoopRestored()
	if err != nil {
		return LoopView{}, err
	}
	catchUps, err := st.LoopCatchUps()
	if err != nil {
		return LoopView{}, err
	}
	claims, err := st.LoopClaims()
	if err != nil {
		return LoopView{}, err
	}
	rates, err := st.LoopNodeRates(rateWindow)
	if err != nil {
		return LoopView{}, err
	}
	lineRates := make(map[string]float64, len(claims))
	for _, c := range claims {
		r := rates.Consume(c.CoreNodeName, c.PayloadCode)
		if c.Role == loaders.RoleProduce {
			r = rates.Produce(c.CoreNodeName, c.PayloadCode)
		}
		lineRates[lineKey(c)] = r
	}
	live, err := st.LoopLiveOrders()
	if err != nil {
		return LoopView{}, err
	}
	noCart, err := st.LoopNoCart(lineSeats(claims))
	if err != nil {
		return LoopView{}, err
	}
	leads, err := st.LeadTimesByPayload(leadWindow)
	if err != nil {
		return LoopView{}, err
	}
	return BuildLoopView(LoopInputsRead{
		Bindings: bindings, Sums: sums.Counts, Bins: bins, Folds: folds, Apart: apart, Seats: seats, SeatParts: seatParts,
		Restored: restored, CatchUps: catchUps, Marks: marks, Claims: claims, LineRates: lineRates, Live: live, NoCart: noCart, Leads: leads,
	}), nil
}

// lineSeats is the seats of the Lines table's claims: each line claim's node
// and the station whose process runs it. A loader's home or window is not a
// line; a claim the mirror names no station for has no log to read.
func lineSeats(claims []inventory.LoopClaim) []stationlog.Seat {
	var seats []stationlog.Seat
	for _, c := range claims {
		if !c.LoaderMember && c.StationUID != "" {
			seats = append(seats, stationlog.Seat{Station: c.StationUID, Node: c.CoreNodeName})
		}
	}
	return seats
}

// LoopInputsRead is everything Loop read, for the pure assembly.
type LoopInputsRead struct {
	Bindings []inventory.Binding
	Sums     []PayloadSystemUOP
	Bins     []inventory.LoopBin
	// Folds is each bin's folded count by its id, with the parts Core did
	// not place since the count it starts from, a catch-up's apart
	// (LoopFolds); Apart the bins whose stored count is not their fold, read
	// with them; Seats the seats whose station holds a cart Core does not hold
	// there, or none where Core holds one; Marks the count marks the folds are
	// read against.
	Folds map[int64]stationlog.Folded
	Apart []stationlog.CountApart
	Seats []stationlog.SeatDisagreement
	// SeatParts is the parts stations charged another cart where Core held
	// the bin, by its id, since its latest count (LoopSeatParts).
	SeatParts map[int64]int
	// Restored is the bins a station's restore touched, not counted since;
	// CatchUps the bins catch-ups left in doubt.
	Restored []stationlog.RestoredBin
	CatchUps []stationlog.CatchUpBin
	Marks    LoopMarks
	Claims   []inventory.LoopClaim
	// LineRates is each claim's node rate over the rate window, UoP per
	// second, keyed by lineKey: drawn at a consume spot, made at a produce
	// spot. Absent or 0 is a line that did not run.
	LineRates map[string]float64
	Live      []inventory.LiveOrder
	// NoCart is the parts each line seat's station logged with no cart since
	// Core's last cart word at its node, by node (LoopNoCart).
	NoCart map[string]int
	Leads  map[string]orders.LeadTimeInputs
}

// BuildLoopView assembles the page from its reads. Pure.
func BuildLoopView(in LoopInputsRead) LoopView {
	safety := CalculateThresholds(ThresholdCalculatorInputs{}).SafetyApplied
	idx := indexLoop(in)
	view := LoopView{Rows: []LoopRow{}, Doubt: idx.doubt, Marks: in.Marks, LeadDays: LoopLeadDays, Safety: safety}
	for _, b := range in.Bindings {
		view.Rows = append(view.Rows, loaderRow(b, idx, in.Leads))
	}
	for _, c := range in.Claims {
		if c.LoaderMember {
			continue // a loader's home or window is a supermarket position, not a line
		}
		view.Rows = append(view.Rows, lineRow(c, idx, in.Live, in.LineRates[lineKey(c)], in.NoCart[c.CoreNodeName]))
	}
	return view
}

// loopIndex is what the rows look up: the sums by part, the bins by part, the
// doubt list (and the parts and (node, part) pairs it names), and each part's
// consuming lines.
type loopIndex struct {
	sums        map[string]PayloadSystemUOP
	binsByPart  map[string][]inventory.LoopBin
	doubt       []DoubtBin
	doubtPart   map[string]bool
	doubtAtNode map[string]bool // "<node>|<part>"
	lines       map[string]map[string]bool
}

func indexLoop(in LoopInputsRead) loopIndex {
	idx := loopIndex{sums: map[string]PayloadSystemUOP{}, binsByPart: map[string][]inventory.LoopBin{}, doubt: []DoubtBin{},
		doubtPart: map[string]bool{}, doubtAtNode: map[string]bool{}, lines: map[string]map[string]bool{}}
	for _, c := range in.Sums {
		idx.sums[c.PayloadCode] = c
	}
	// A bin at a produce seat (a line, or a loader's window) is filling: its
	// count climbs from the Edge's ticks and is confirmed when the bin is
	// released, so an unconfirmed manifest there is the fill in progress.
	filling := map[string]bool{}
	for _, c := range in.Claims {
		if c.Role == loaders.RoleProduce {
			filling[c.CoreNodeName] = true
		}
	}
	pack := map[int64]int{}
	for _, b := range in.Bins {
		pack[b.ID] = b.Pack
		idx.binsByPart[b.PayloadCode] = append(idx.binsByPart[b.PayloadCode], b)
		d := DoubtBin{BinID: b.ID, Label: b.Label, Node: b.Node, PayloadCode: b.PayloadCode, UOP: b.UOP, Pack: b.Pack}
		f, folded := in.Folds[b.ID]
		low, high := countMarks(b.Pack, in.Marks)
		judged := folded && f.Declared && b.Pack > 0
		switch {
		case judged && f.Count < low:
			d.Reason, d.Count, d.Mark = DoubtFarBelowZero, &f.Count, &low
		case judged && f.Count > high:
			d.Reason, d.Count, d.Mark = DoubtOverRange, &f.Count, &high
		case b.UOP < 0:
			d.Reason = DoubtBelowZero
		case !b.Confirmed && !filling[b.Node]:
			d.Reason = DoubtUnconfirmed
		}
		idx.addDoubt(d)
		// An item of its own, beside any reason above: the bin's parts not
		// placed and those drawn at its seat on another bin, in one.
		if parts := f.Flagged + in.SeatParts[b.ID]; parts > 0 {
			idx.addDoubt(DoubtBin{BinID: b.ID, Label: b.Label, Node: b.Node, PayloadCode: b.PayloadCode, UOP: b.UOP,
				Pack: b.Pack, Reason: DoubtUnplaced, Parts: parts})
		}
	}
	for _, b := range in.Apart {
		idx.addDoubt(DoubtBin{BinID: b.ID, Label: b.Label, Node: b.Node, PayloadCode: b.PayloadCode, UOP: b.Stored,
			Pack: pack[b.ID], Reason: DoubtCountsApart, Count: &b.Folded})
	}
	for _, s := range in.Seats {
		if s.SeatCart == 0 { // an empty seat: the item is Core's cart there
			idx.addDoubt(DoubtBin{BinID: s.Cart, Label: s.CartLabel, Node: s.Node, PayloadCode: s.CartPart,
				Reason: DoubtEmptySeat})
			continue
		}
		d := DoubtBin{BinID: s.SeatCart, Label: s.Label, Node: s.Node, PayloadCode: s.Part, CoreCart: s.Cart,
			CoreCartLabel: s.CartLabel, Reason: DoubtAnotherCart}
		switch {
		case s.Cart == 0 && s.Retired:
			d.Reason = DoubtRetired
		case s.Cart == 0:
			d.Reason = DoubtNoCartHere
		}
		idx.addDoubt(d)
	}
	for _, b := range in.Restored {
		idx.addDoubt(DoubtBin{BinID: b.ID, Label: b.Label, Node: b.Node, PayloadCode: b.PayloadCode, UOP: b.UOP,
			Pack: pack[b.ID], Reason: DoubtStationRestored})
	}
	late := map[string]string{stationlog.CatchUpCharged: DoubtLateOnBin, stationlog.CatchUpNoBin: DoubtLateOnNone,
		stationlog.CatchUpLeft: DoubtLeftUnread}
	for _, b := range in.CatchUps {
		idx.addDoubt(DoubtBin{BinID: b.ID, Label: b.Label, Node: b.Node, PayloadCode: b.PayloadCode, UOP: b.UOP,
			Pack: pack[b.ID], Reason: late[b.Kind], Parts: b.Parts})
	}
	sort.SliceStable(idx.doubt, func(i, j int) bool {
		if idx.doubt[i].Node != idx.doubt[j].Node {
			return idx.doubt[i].Node < idx.doubt[j].Node
		}
		return idx.doubt[i].Label < idx.doubt[j].Label
	})
	for _, c := range in.Claims {
		if c.Role != loaders.RoleConsume {
			continue
		}
		if idx.lines[c.PayloadCode] == nil {
			idx.lines[c.PayloadCode] = map[string]bool{}
		}
		idx.lines[c.PayloadCode][c.ProcessID] = true
	}
	return idx
}

// addDoubt puts d on the doubt list when it has a reason, and marks its part
// and its (node, part) in doubt.
func (idx *loopIndex) addDoubt(d DoubtBin) {
	if d.Reason == "" {
		return
	}
	idx.doubt = append(idx.doubt, d)
	idx.doubtPart[d.PayloadCode] = true
	idx.doubtAtNode[d.Node+"|"+d.PayloadCode] = true
}

// countMarks are a pack's two marks (LoopMarks): a folded count under low is
// far below zero, over high is over its range. Each is truncated toward zero,
// so a count is past a mark when it is past the exact percent: 10% of 345 is
// 34.5, and -35 is under it as it is under -34.
// PIN: TestBuildLoopView_TheMarks
func countMarks(pack int, m LoopMarks) (low, high int) {
	low = -int(math.Floor(float64(pack) * m.FarBelowZeroPct / 100))
	high = pack + int(math.Floor(float64(pack)*m.OverRangePct/100))
	return low, high
}

// loaderRow is one monitored (position, part).
func loaderRow(b inventory.Binding, idx loopIndex, leads map[string]orders.LeadTimeInputs) LoopRow {
	row := LoopRow{
		Key: "loader|" + b.CoreNodeName + "|" + b.PayloadCode, Kind: "loader",
		Group: groupOf(idx.lines[b.PayloadCode]), PayloadCode: b.PayloadCode, Description: b.Description,
		Node: b.CoreNodeName, LoaderID: b.LoaderID, LoaderName: b.LoaderName, Layout: b.Layout,
		PositionNodeID: b.PositionNodeID, Pack: b.Pack, Threshold: b.Threshold, Coming: b.Coming,
		CompletedL1: b.CompletedL1,
	}
	sum := idx.sums[b.PayloadCode]
	total := sum.TotalUOP
	row.InLoop, row.BinUOP, row.BucketUOP = &total, sum.BinUOP, sum.BucketUOP
	home := map[string]bool{b.CoreNodeName: true}
	row.HomeBins = 1
	if b.Layout == loaders.LayoutSharedWindow {
		row.HomeBins = max(b.Windows, 1)
		for _, m := range strings.Split(b.Members, ",") {
			if m != "" {
				home[m] = true
			}
		}
	}
	row.HomeCapacity = row.HomeBins * b.Pack
	row.State = loaderState(b, total, row.HomeCapacity)
	row.OffHome = offHome(idx.binsByPart[b.PayloadCode], home)
	row.Provenance = provenanceOf(b)
	lt, ok := leads[b.PayloadCode]
	if ok && lt.RatePerSec > 0 {
		cyc := 1 / lt.RatePerSec
		row.CycleSeconds = &cyc
	}
	fillTimes(&row, lt, ok, float64(max(total, 0)))
	if b.CompletedL1 == 0 {
		row.Suggested, row.Confidence = nil, "" // no completed L1 cycle at the position: no suggestion
	}
	// Past the threshold. A home that refills when it empties (one bin, a
	// threshold of a pack or more) sits at or under its threshold whenever its
	// one bin is all the part has, so the threshold says nothing about it: it
	// is past when its home is empty, no UoP of the part there.
	if row.State == LoopRefillsWhenEmpty {
		atHome := 0
		for _, x := range idx.binsByPart[b.PayloadCode] {
			if home[x.Node] {
				atHome += x.UOP
			}
		}
		row.Beyond = atHome <= 0
	} else {
		row.Beyond = total <= b.Threshold
	}
	row.Look = row.Beyond || row.State == LoopAboveHomeCapacity || idx.doubtPart[b.PayloadCode] || row.Coming > 0
	return row
}

// lineKey names a claim's row and its rate: process, node, part, role.
func lineKey(c inventory.LoopClaim) string {
	return "line|" + c.ProcessID + "|" + c.CoreNodeName + "|" + c.PayloadCode + "|" + c.Role
}

// lineRow is one claim of a running style at a line, consume or produce: the
// bin at the line against its pack, the time left at the node's rate, the cell
// reorder point, the bins on the way, and noCart, the parts its station logged
// there with no cart since Core's last cart word. Listed, not watched: the
// threshold monitor watches loader bindings only, and the cell calls its own
// swaps.
func lineRow(c inventory.LoopClaim, idx loopIndex, live []inventory.LiveOrder, rate float64, noCart int) LoopRow {
	row := LoopRow{
		Key: lineKey(c), Kind: "line",
		Group: c.ProcessID, PayloadCode: c.PayloadCode, Node: c.CoreNodeName, Pack: c.Pack, Role: c.Role,
		ReorderPoint: c.ReorderPoint, Station: c.Station, Coming: lineComing(c, live),
	}
	fill, staged := 0, false
	for _, b := range idx.binsByPart[c.PayloadCode] {
		if b.Node == c.CoreNodeName {
			fill += b.UOP
			staged = true
		}
	}
	if staged {
		row.InBin = &fill
	}
	// A swap in progress: no bin of the part at the spot and a bin of any
	// part on its way there (binComingAt; a changeover's order counts).
	swapping := !staged && binComingAt(c.CoreNodeName, live)
	if rate > 0 {
		cyc := 1 / rate
		row.CycleSeconds = &cyc
	}
	zero := 0.0
	if c.Role == loaders.RoleProduce {
		// Until the bin is full. No bin, or no pack: nothing to fill. A full
		// bin has nothing left whatever the rate: it stops the line, so its
		// rate reads nothing while it waits for its swap.
		if staged && c.Pack > 0 {
			switch left := max(c.Pack-fill, 0); {
			case left == 0:
				row.CoverSeconds = &zero
			case row.CycleSeconds != nil:
				cover := float64(left) * *row.CycleSeconds
				row.CoverSeconds = &cover
			}
		}
		level := protocol.ClaimDemandLevel(protocol.ClaimRoleProduce, c.ReorderPoint, c.Pack)
		row.Beyond = staged && ((level > 0 && fill >= level) || (c.Pack > 0 && fill > c.Pack))
	} else {
		// Until the bin is empty. No bin at a consume spot, or an empty one, is
		// nothing left whatever the rate, and at or under any reorder point;
		// past it unless a swap is in progress, which is not a problem.
		// PIN: TestBuildLoopView_ALineRowWithABinOnTheWay, TestInventoryLoop_PartsWithNoCart
		switch {
		case fill <= 0:
			row.CoverSeconds = &zero
		case row.CycleSeconds != nil:
			cover := float64(fill) * *row.CycleSeconds
			row.CoverSeconds = &cover
		}
		row.Beyond = fill <= c.ReorderPoint && !swapping
	}
	// Left behind (design M11): no bin of the part at the seat, no bin of any
	// part on its way there (a changeover's order counts, unlike in Coming),
	// and the station drawing there with no cart since its last cart word.
	// PIN: TestInventoryLoop_PartsWithNoCart, TestBuildLoopView_PartsWithNoCart
	if !staged && !swapping {
		row.NoCart = noCart
	}
	// A bin on its way does not put a line row in the default view, as it
	// does a position's.
	// PIN: TestBuildLoopView_ALineRowWithABinOnTheWay
	row.Look = row.Beyond || idx.doubtAtNode[c.CoreNodeName+"|"+c.PayloadCode] || row.NoCart > 0
	return row
}

// lineComing counts the live orders that set a bin down at the claim's node
// (placesBinAt): at a consume spot a full of the claim's part; at a produce
// spot an empty, whatever part it is meant for.
func lineComing(c inventory.LoopClaim, live []inventory.LiveOrder) int {
	n := 0
	for _, o := range live {
		if c.Role != loaders.RoleProduce && o.PayloadCode != c.PayloadCode {
			continue
		}
		if placesBinAt(o, c.CoreNodeName) {
			n++
		}
	}
	return n
}

// binComingAt is whether any live order sets a bin down at node, whatever
// its part (placesBinAt).
func binComingAt(node string, live []inventory.LiveOrder) bool {
	for _, o := range live {
		if placesBinAt(o, node) {
			return true
		}
	}
	return false
}

// placesBinAt is whether live order o sets a bin down at node
// (protocol.OrderPlacesBinAt, the one spelling). A complex order whose steps
// do not decode does not: nothing says where it sets its bin down.
func placesBinAt(o inventory.LiveOrder, node string) bool {
	var steps []protocol.ComplexOrderStep
	if o.OrderType == protocol.OrderTypeComplex && o.StepsJSON != "" {
		if err := json.Unmarshal([]byte(o.StepsJSON), &steps); err != nil {
			return false
		}
	}
	return protocol.OrderPlacesBinAt(o.OrderType, steps, o.DeliveryNode, node)
}

// fillTimes derives a position's cover (on hand x cycle, when the cycle is
// known: time to empty), and from the part's calculator inputs (haveLeads) the
// lead time and the suggestion the calculator opens with.
func fillTimes(row *LoopRow, lt orders.LeadTimeInputs, haveLeads bool, onHand float64) {
	if row.CycleSeconds != nil {
		cover := onHand * *row.CycleSeconds
		row.CoverSeconds = &cover
	}
	if !haveLeads {
		return
	}
	row.Inputs = &LoopInputs{
		L1QueueSeconds: lt.L1QueueSeconds, L1TransitSeconds: lt.L1TransitSeconds, L2LoadSeconds: lt.L2LoadSeconds,
		MarketToCellSeconds: lt.MarketToCellSeconds, SamplesL1: lt.SamplesL1, SamplesRetrieve: lt.SamplesRetrieve,
	}
	lead := lt.L1QueueSeconds + lt.L1TransitSeconds + lt.L2LoadSeconds // + L2 transit, 0: no store orders exist
	if lead <= 0 || row.CoverSeconds == nil {
		if lead > 0 {
			row.LeadSeconds = &lead
		}
		return
	}
	row.LeadSeconds = &lead
	out := CalculateThresholds(ThresholdCalculatorInputs{
		CycleSeconds: *row.CycleSeconds, L1QueueSeconds: lt.L1QueueSeconds, L1TransitSeconds: lt.L1TransitSeconds,
		L2LoadSeconds: lt.L2LoadSeconds, MarketToCellSeconds: lt.MarketToCellSeconds,
	})
	sug := out.L1Threshold
	row.Suggested = &sug
	row.Confidence = scoreConfidence(LoopLeadDays, lt.SamplesL1, 0, lt.SamplesRetrieve)
}

// loaderState classifies a monitored row. A one-bin home at a threshold of a
// pack or more can never be met by the home alone: it refills the home when
// it empties, and is not read as below. A threshold over what a multi-bin
// home can hold is flagged and is not read as below either.
func loaderState(b inventory.Binding, inLoop, homeCapacity int) string {
	if b.Pack > 0 {
		if b.Layout == loaders.LayoutDedicatedPositions && b.Threshold >= b.Pack {
			return LoopRefillsWhenEmpty
		}
		if b.Layout == loaders.LayoutSharedWindow && b.Threshold > homeCapacity {
			return LoopAboveHomeCapacity
		}
	}
	if inLoop < b.Threshold {
		return LoopBelow
	}
	return LoopAbove
}

// groupOf names a loader row's line: the processes whose running style
// consumes the part.
func groupOf(lines map[string]bool) string {
	if len(lines) == 0 {
		return ""
	}
	names := make([]string, 0, len(lines))
	for l := range lines {
		names = append(names, l)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// offHome counts a part's bins standing anywhere but the row's home.
func offHome(bins []inventory.LoopBin, home map[string]bool) []OffHome {
	by := map[string]int{}
	var order []string
	for _, b := range bins {
		if home[b.Node] {
			continue
		}
		if _, ok := by[b.Node]; !ok {
			order = append(order, b.Node)
		}
		by[b.Node]++
	}
	sort.Strings(order)
	out := make([]OffHome, 0, len(order))
	for _, n := range order {
		out = append(out, OffHome{Node: n, Bins: by[n]})
	}
	return out
}

// provenanceOf parses the binding's last uop_threshold audit row:
// old "<payload> <n>", new "<payload> <n> <source>".
func provenanceOf(b inventory.Binding) *Provenance {
	if !b.ProvNew.Valid {
		return nil
	}
	f := strings.Fields(strings.TrimPrefix(b.ProvNew.String, b.PayloadCode+" "))
	if len(f) < 2 {
		return nil
	}
	v, err := strconv.Atoi(f[0])
	if err != nil {
		return nil
	}
	p := &Provenance{Value: v, Source: f[1], By: b.ProvActor.String, Current: v == b.Threshold}
	if b.ProvAt.Valid {
		p.At = b.ProvAt.Time
	}
	if of := strings.Fields(strings.TrimPrefix(b.ProvOld.String, b.PayloadCode+" ")); len(of) > 0 {
		if o, err := strconv.Atoi(of[0]); err == nil {
			p.Old = &o
		}
	}
	return p
}

// ThresholdAuditValues are a threshold change's audit_log old and new values.
func ThresholdAuditValues(payloadCode string, old, new int, source string) (string, string) {
	return payloadCode + " " + strconv.Itoa(old), payloadCode + " " + strconv.Itoa(new) + " " + source
}
