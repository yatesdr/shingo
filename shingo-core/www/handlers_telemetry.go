package www

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"shingo/protocol"

	"shingocore/asks"
	"shingocore/dispatch"
	"shingocore/domain"
	"shingocore/engine"
	"shingocore/fleet"
	"shingocore/kanban"
	"shingocore/service"
)

// heldPartials is the held-partials read's body: 400 with no payload, 500 on
// a failed read, else the list.
func (d *Doors) heldPartials(payload string) asks.Result {
	payload = strings.TrimSpace(payload)
	if payload == "" {
		return badRequest("payload is required")
	}
	list, err := d.engine.BinService().ListHeldPartials(payload)
	if err != nil {
		return refused(http.StatusInternalServerError, fmt.Sprintf("held partials of %s: %v", payload, err))
	}
	return accepted(list)
}

// binLoad is the LOAD's body, for the asking station. again says it runs once
// more: the bin changed while the first run looked at it
// (dispatch.ErrCartChanged), which wrote nothing, so every check is made on
// what stands now. A second such run refuses.
func (d *Doors) binLoad(station string, req protocol.BinLoadRequest, again bool) asks.Result {
	if req.NodeName == "" {
		return badRequest("node_name is required")
	}

	nodes := d.engine.NodeService()
	node, err := nodes.GetByDotName(req.NodeName)
	if err != nil {
		return d.refuseAt(req.NodeName, http.StatusNotFound, fmt.Sprintf("node %q not found", req.NodeName))
	}
	binList, err := nodes.ListBinsByNode(node.ID)
	if err != nil || len(binList) == 0 {
		return d.refuseAt(req.NodeName, http.StatusBadRequest, fmt.Sprintf("no bin at node %s", req.NodeName))
	}
	// Same resolution rule as bin-count and bin-clear: one carrier is
	// unambiguous, more than one and the caller has to name which. This took
	// binList[0] — whichever carrier the query happened to return first.
	bin := binList[0]
	switch {
	case req.BinID != 0:
		bin = nil
		for _, b := range binList {
			if b.ID == req.BinID {
				bin = b
				break
			}
		}
		if bin == nil {
			return d.refuseAt(req.NodeName, http.StatusConflict, fmt.Sprintf("bin %d is not at node %s", req.BinID, req.NodeName))
		}
	case len(binList) > 1:
		return d.refuseAt(req.NodeName, http.StatusConflict, fmt.Sprintf("node %s holds %d bins; specify bin_id to disambiguate", req.NodeName, len(binList)))
	}
	// THE CARRIER IS STILL WHAT THE SENDER READ, or nothing is loaded: its
	// generation (epoch) and what it is in the door's terms (expect), each
	// asked only when the sender asserted it. Read with the bins above, outside
	// the load's transaction, as the bin_id check is.
	if status, refusal := loadAssertionRefusal(req, bin); refusal != "" {
		return d.refuseAt(req.NodeName, status, refusal)
	}

	// The manifest stores WHICH parts. The per-line counts Edge sends are not
	// stored: a stored count goes stale as the bin is drawn down and nothing
	// rewrites it. The count is derived from uop_remaining at read time, by
	// protocol.ManifestItem's count rule.
	manifest := domain.Manifest{Items: make([]domain.ManifestEntry, len(req.Manifest))}
	for i, item := range req.Manifest {
		manifest.Items[i] = domain.ManifestEntry{PartNumber: item.PartNumber}
	}
	manifestJSON, _ := json.Marshal(manifest)

	// A missing uop_count is the standard pack, refused in a partial home and
	// for a part with none; a declared one is written as given, a 0 or a
	// negative refused; an unknown payload is refused (BinManifestService.LoadAtLine).
	// A REPLACE is the same LOAD onto a carrier whose old tote left. What
	// commits with either is engine.LoadAtWindow's.
	newEpoch, written, trip, err := d.orchestration.LoadAtWindow(
		engine.WindowTap{Station: station, NodeID: node.ID, Bin: bin, CoreSends: req.CoreSends,
			Pressed: service.PressAnchor(station, req.PressRow)},
		string(manifestJSON), req.PayloadCode, req.UOPCount, req.Expect == protocol.LoadExpectReplace)
	if err != nil {
		var carrier *service.CarrierRefusedError
		var held *service.HeldCarrierError
		switch {
		case errors.Is(err, dispatch.ErrCartChanged) && !again:
			return d.binLoad(station, req, true)
		case errors.As(err, &held):
			// A live order holds the carrier: a held bin is refused.
			// The Edge shows this sentence as the LOAD's refusal.
			return d.refuseAt(req.NodeName, http.StatusConflict, held.Error())
		case errors.As(err, &carrier):
			// A conflict between the part and the carrier standing at the
			// window, answered with what the operator does about it. The Edge
			// shows this sentence as the LOAD's refusal.
			return d.refuseAt(req.NodeName, http.StatusConflict, loaderCarrierRefusal(carrier))
		case errors.Is(err, service.ErrCountRequired):
			return d.refuseAt(req.NodeName, http.StatusConflict, err.Error()+" — enter the count on the LOAD")
		case errors.Is(err, service.ErrLoadOfZero), errors.Is(err, service.ErrNoStandardPack):
			return d.refuseAt(req.NodeName, http.StatusBadRequest, err.Error())
		case errors.Is(err, service.ErrUnknownPayload):
			return d.refuseAt(req.NodeName, http.StatusBadRequest, err.Error())
		}
		return d.refuseTap(req.NodeName, err)
	}
	uop := int64(written)

	log.Printf("telemetry: bin-load bin=%d at node=%s payload=%s uop=%d epoch=%d expect=%s trip=%s%s", bin.ID, req.NodeName, req.PayloadCode, uop, newEpoch, req.Expect, trip.Order, trip.None)
	d.hub.Broadcast("bin-update", sseJSON(map[string]any{
		"node_id": node.ID, "action": "loaded", "bin_id": bin.ID,
	}))
	return accepted(protocol.BinLoadResponse{
		Status:       "ok",
		BinID:        bin.ID,
		BinLabel:     bin.Label,
		PayloadCode:  req.PayloadCode,
		UOPRemaining: int(uop),
		DeltaEpoch:   newEpoch,
		NoTrip:       trip.None,
		SentOrder:    trip.Order,
	})
}

// refuseTap is the refusal every tap on a bin at a window can meet: 409 where
// what stands there says no (the bin has left, a robot is coming for it, or
// somebody else is tapping it), 500 for a write that failed.
func (d *Doors) refuseTap(node string, err error) asks.Result {
	var (
		away   *dispatch.NotAtSourceError
		coming *dispatch.RobotComingError
	)
	status := http.StatusInternalServerError
	if errors.As(err, &away) || errors.As(err, &coming) || errors.Is(err, dispatch.ErrCartChanged) {
		status = http.StatusConflict
	}
	return d.refuseAt(node, status, err.Error())
}

// loadAssertionRefusal is the LOAD's refusal of a carrier that is no longer
// what the sender read: 409 when its generation moved (req.Epoch) or it is not
// the carrier asserted (req.Expect: bare, no part on it; partial, more than
// none and fewer than capacity of the part being loaded; replace, more than
// none of the part being loaded), 400 for an expect the door has no term for,
// and for a replace that names no generation: a replace clears what stands
// there, so it says which carrier it read. "" when every asserted fact holds;
// nothing asserted passes.
// PIN: TestBinLoadDoor_Arms
func loadAssertionRefusal(req protocol.BinLoadRequest, b *domain.Bin) (int, string) {
	changed := b.LoadEnded(req.Epoch)
	switch req.Expect {
	case "":
	case protocol.LoadExpectBare:
		changed = changed || b.PayloadCode != ""
	case protocol.LoadExpectPartial:
		changed = changed || b.PayloadCode != req.PayloadCode || !b.Stocked() || b.UOPRemaining >= b.UOPCapacity
	case protocol.LoadExpectReplace:
		if req.Epoch == 0 {
			return http.StatusBadRequest, "a replace names the carrier's epoch"
		}
		changed = changed || b.PayloadCode != req.PayloadCode || !b.Stocked()
	default:
		return http.StatusBadRequest, fmt.Sprintf("expect %q is not a carrier the door knows: say %s, %s or %s",
			req.Expect, protocol.LoadExpectBare, protocol.LoadExpectPartial, protocol.LoadExpectReplace)
	}
	if !changed {
		return 0, ""
	}
	return http.StatusConflict, b.ChangedSentence()
}

// loaderCarrierRefusal is the sentence an operator reads when the carrier rule
// refuses their LOAD at a loader window: the carrier, the carriers the part may
// ride, and that nothing was written, naming the carriers the part may ride
// and nothing else.
func loaderCarrierRefusal(r *service.CarrierRefusedError) string {
	allowed := "its allowed carriers could not be read"
	if len(r.Allowed) > 0 {
		allowed = "allowed: " + strings.Join(r.Allowed, ", ")
	}
	return fmt.Sprintf("%s may not ride a %s carrier (%s). Nothing was loaded.", r.Payload, r.BinType, allowed)
}

// binCount is the count's body, for the asking station: a count that names a
// row of the station's log stands at that row (BinService.RecordCountAtLogRow),
// one that names none is made at Core, and one pressed before a person counted
// the bin at Core is refused with that count. Its reply carries the fence of
// that station's own stream (CountResult.FenceFor), the one the count's
// announcement to it carries: none for a count at its log row.
func (d *Doors) binCount(station string, req protocol.BinCountRequest) asks.Result {
	if req.NodeName == "" {
		return badRequest("node_name is required")
	}
	nodes := d.engine.NodeService()
	node, err := nodes.GetByDotName(req.NodeName)
	if err != nil {
		return d.refuseAt(req.NodeName, http.StatusNotFound, fmt.Sprintf("node %q not found", req.NodeName))
	}
	binList, err := nodes.ListBinsByNode(node.ID)
	if err != nil || len(binList) == 0 {
		return d.refuseAt(req.NodeName, http.StatusBadRequest, fmt.Sprintf("no bin at node %s", req.NodeName))
	}
	// Same resolution rule as bin-clear: one carrier is unambiguous, more than
	// one and the caller has to name which, rather than an arbitrary first.
	bin := binList[0]
	switch {
	case req.BinID != 0:
		bin = nil
		for _, b := range binList {
			if b.ID == req.BinID {
				bin = b
				break
			}
		}
		if bin == nil {
			return d.refuseAt(req.NodeName, http.StatusConflict, fmt.Sprintf("bin %d is not at node %s", req.BinID, req.NodeName))
		}
	case len(binList) > 1:
		return d.refuseAt(req.NodeName, http.StatusConflict, fmt.Sprintf("node %s holds %d bins; specify bin_id to disambiguate", req.NodeName, len(binList)))
	}
	// A COUNT BELONGS TO ONE GENERATION of the carrier. One taken under any
	// other (req.Epoch, when the sender asserts it) is not recorded: the answer
	// is the carrier's current stamp, the body a bin epoch refresh carries, for
	// the sender to adopt and count again under. The whole refusal is the
	// body, the refresh beside the sentence and the rows.
	if bin.LoadEnded(req.Epoch) {
		res := asks.Result{Status: http.StatusConflict,
			Sentence: fmt.Sprintf("bin %s changed since that count was taken — nothing was recorded", bin.Label),
			Rows:     d.engine.NodeService().BinsRows(req.NodeName)}
		res.Body = doorRefusal{
			Rows:         res.Rows,
			EpochRefresh: &protocol.BinEpochRefresh{BinID: bin.ID, CoreNodeName: req.NodeName, Epoch: bin.DeltaEpoch},
			Error:        res.Sentence,
		}
		return res
	}

	actor := cmp.Or(req.Actor, unnamedOperator)
	res, err := d.engine.BinService().RecordCountAtLogRow(bin, req.ActualUOP, actor, service.CountAnchor(station, req))
	var since *service.CountedSinceError
	if errors.As(err, &since) {
		return d.refuseAt(req.NodeName, http.StatusConflict, fmt.Sprintf(
			"bin %s was counted at %d at Core at %s, after your %d — nothing was recorded", since.Label, since.Count,
			since.At.In(plantLocation).Format("15:04"), req.ActualUOP))
	}
	if err != nil {
		return d.refuseAt(req.NodeName, http.StatusBadRequest, err.Error())
	}
	d.counted(node.ID, req.NodeName, bin.ID, res, actor)
	asOfNet, asOfSeq, asOfStation := res.FenceFor(station)
	return accepted(protocol.BinCountResponse{
		Status:       "ok",
		BinID:        bin.ID,
		BinLabel:     bin.Label,
		Expected:     res.Expected,
		UOPRemaining: res.Actual,
		Discrepancy:  res.Discrepancy,
		Warning:      res.Warning,
		DeltaEpoch:   res.Epoch,
		AsOfNet:      asOfNet,
		AsOfSeq:      asOfSeq,
		AsOfStation:  asOfStation,
	})
}

// unnamedOperator is who a station's count is by where it does not say.
const unnamedOperator = "edge-operator"

// counted says a count was written: the bin's audit row, the log and Core's open
// pages; nothing for a second copy.
func (d *Doors) counted(nodeID int64, node string, binID int64, res *service.CountResult, actor string) {
	if res == nil || res.Again {
		return
	}
	d.engine.AuditService().Append("bin", binID, "counted",
		strconv.Itoa(res.Expected), strconv.Itoa(res.Actual), actor)
	log.Printf("telemetry: bin-count bin=%d at node=%s expected=%d actual=%d actor=%s",
		binID, node, res.Expected, res.Actual, actor)
	d.hub.Broadcast("bin-update", sseJSON(map[string]any{
		"node_id": nodeID, "action": "counted", "bin_id": binID,
	}))
}

// countBrought is the count station's CLEAR or PUSH of bin brings
// (BinService.Carried), nil for none. One Core would refuse by itself is said in
// the log, and the press goes on at Core's own number.
func (d *Doors) countBrought(station string, bin *domain.Bin, c *protocol.CarriedCount) (*service.CarriedCount, error) {
	if c == nil {
		return nil, nil
	}
	c.Actor = cmp.Or(c.Actor, unnamedOperator)
	count, why, err := d.engine.BinService().Carried(bin, station, c)
	if why != "" {
		log.Printf("telemetry: bin-count bin=%d at node=%s: the count of %d brought with the next press is not taken: %s",
			bin.ID, c.NodeName, c.ActualUOP, why)
	}
	return count, err
}

// countStands is a CLEAR's or a PUSH's result; where Core refused the press, the
// count it brought is taken by itself, and the refusal's rows are read after it.
// PIN: TestWindowPressDoors_ARefusedPressLeavesItsCount
func (d *Doors) countStands(station string, c *protocol.CarriedCount, res asks.Result) asks.Result {
	if c == nil || res.Sentence == "" {
		return res
	}
	d.binCount(station, c.BinCountRequest)
	return d.refuseAt(c.NodeName, res.Status, res.Sentence)
}

// doorRefusal is a write door's refusal body: the sentence, Core's current
// bins rows for the node the request named (Rows, for the Edge to write into
// its copy before it shows the sentence), and on a count from an ended
// generation the carrier's current one. Keys alphabetical, as the replies'
// are; with nothing beyond the sentence it is the bytes jsonError writes.
type doorRefusal struct {
	EpochRefresh *protocol.BinEpochRefresh `json:"epoch_refresh,omitempty"`
	Error        string                    `json:"error"`
	Rows         []protocol.NodeBinsRow    `json:"rows,omitempty"`
}

// binClear is the CLEAR's body, for the asking station; again is binLoad's.
func (d *Doors) binClear(station string, req protocol.BinClearRequest, again bool) asks.Result {
	if req.NodeName == "" {
		return badRequest("node_name is required")
	}
	if req.Layers != nil && *req.Layers < 0 {
		return badRequest(fmt.Sprintf("layers %d is not a height", *req.Layers))
	}
	nodes := d.engine.NodeService()
	node, err := nodes.GetByDotName(req.NodeName)
	if err != nil {
		return d.refuseAt(req.NodeName, http.StatusNotFound, fmt.Sprintf("node %q not found", req.NodeName))
	}
	bins, err := nodes.ListBinsByNode(node.ID)
	if err != nil || len(bins) == 0 {
		return d.refuseAt(req.NodeName, http.StatusBadRequest, fmt.Sprintf("no bin at node %s", req.NodeName))
	}
	bin, refusal := d.binToClear(req, bins)
	if refusal != nil {
		return *refusal
	}
	if bin.LoadEnded(req.Epoch) {
		return d.refuseAt(req.NodeName, http.StatusConflict, bin.ChangedSentence())
	}

	// A HELD PARTIAL IS NOT CLEARED ON ONE TAP. An unfinished carrier standing in
	// a partial home of its own part waits there to be called back to its line
	// and finished; the clear would zero the count that makes it worth calling.
	// The person's second tap (unload) clears it, booked as any clear. A carrier
	// that is full, empty, or not in a home of its part clears as it always did.
	if !req.Unload {
		held, herr := d.engine.BinService().IsHeldPartial(bin.ID)
		if herr != nil {
			return d.refuseAt(req.NodeName, http.StatusInternalServerError, fmt.Sprintf("could not read whether bin %s is a held partial: %v", bin.Label, herr))
		}
		if held {
			return d.refuseAt(req.NodeName, http.StatusConflict, fmt.Sprintf("bin %s holds %d of %s, unfinished and held here to be called back to its line; "+
				"UNLOAD to clear it anyway", bin.Label, bin.UOPRemaining, bin.PayloadCode))
		}
	}

	stamp, refusal := d.binClearStamp(node.ID, req.NodeName, bin.BinTypeBare)
	if refusal != nil {
		return *refusal
	}

	// Resolve optional dunnage re-type. A re-type within the family is the floor's. Across it
	// is a different physical cart, and a stamp would corrupt two families' counts, so it is
	// refused here with a sentence; the admin re-type stays for a person who means it.
	var binTypeID *int64
	if req.BinTypeCode != "" && stamp == domain.StampNone {
		bt, err := d.engine.BinService().GetBinTypeByCode(req.BinTypeCode)
		if err != nil {
			return d.refuseAt(req.NodeName, http.StatusBadRequest, fmt.Sprintf("unknown bin type code %q", req.BinTypeCode))
		}
		if !kanban.SameFamily(bin.BinFamilyID, bt.FamilyID) {
			return d.refuseAt(req.NodeName, http.StatusConflict, fmt.Sprintf(
				"bin %s is a %s and cannot be set as %s, which is another bin: re-type it on the Bins page if that is meant",
				bin.Label, bin.BinTypeCode, req.BinTypeCode))
		}
		id := bt.ID
		binTypeID = &id
	}

	count, err := d.countBrought(station, bin, req.Count)
	if err != nil {
		return d.refuseTap(req.NodeName, err)
	}

	// The engine's clear, not the service's, so CMS hears it: at a CMS
	// boundary the bin's contents, at the count the CLEAR brings, are booked as
	// a departure in the clear's transaction (engine.ClearAtWindow). If those
	// rows cannot be written the clear is refused with them and the unloader
	// presses again, rather than destroying an unrecorded count.
	newEpoch, trip, err := d.orchestration.ClearAtWindow(
		engine.WindowTap{Station: station, NodeID: node.ID, Bin: bin, CoreSends: req.CoreSends, Count: count,
			Pressed: service.PressAnchor(station, req.PressRow)}, binTypeID, stamp, req.Layers)
	if errors.Is(err, dispatch.ErrCartChanged) && !again {
		return d.binClear(station, req, true)
	}
	if err != nil {
		return d.refuseTap(req.NodeName, err)
	}
	discarded := bin.UOPRemaining
	if count != nil {
		discarded = count.Held
		d.counted(node.ID, req.NodeName, bin.ID, count.Wrote, req.Count.Actor)
	}
	// Read after the commit: the stamp is decided inside the transaction. A
	// failed read costs the board its line, never the clear.
	clearedType, err := d.engine.BinService().RealTypeCode(bin.ID)
	if err != nil {
		log.Printf("telemetry: bin-clear bin=%d: read its cart type: %v", bin.ID, err)
	}
	log.Printf("telemetry: bin-clear bin=%d at node=%s bin_type=%s epoch=%d trip=%s%s", bin.ID, req.NodeName, req.BinTypeCode, newEpoch, trip.Order, trip.None)
	d.hub.Broadcast("bin-update", sseJSON(map[string]any{
		"node_id": node.ID, "action": "cleared", "bin_id": bin.ID,
	}))
	// cleared_payload_code is what the carrier held before this clear (`bin` was
	// read before the clear). The Edge logs it with the CLEAR, and a successful
	// answer is what tells it a carrier was there (the no-bin refusal above).
	return accepted(protocol.BinClearResponse{
		Status:             "ok",
		BinID:              bin.ID,
		BinLabel:           bin.Label,
		DeltaEpoch:         newEpoch,
		ClearedPayloadCode: bin.PayloadCode,
		ClearedUOP:         discarded,
		// The cart's type as an operator knows it — the carrier, never a
		// marker — for the board's CLEAR line.
		ClearedBinTypeCode: clearedType,
		NoTrip:             trip.None,
		SentOrder:          trip.Order,
	})
}

// binPush is PUSH's body, for the asking station: the window's hold off the bin
// and its trip out of the window, made if it has none; again is binLoad's. A
// push that names no window is an older station's, which files the move itself:
// the hold comes off and nothing else.
func (d *Doors) binPush(station string, req protocol.BinPushRequest, again bool) asks.Result {
	if req.BinID == 0 {
		return badRequest("bin_id is required")
	}
	if req.NodeName == "" {
		released, err := d.engine.BinService().PushBin(req.BinID)
		if err != nil {
			return refused(http.StatusInternalServerError, fmt.Sprintf("push bin %d: %v", req.BinID, err))
		}
		if released != nil {
			d.engine.EventBus().Emit(engine.HoldUnlockedEvent(*released, station))
		}
		return accepted(protocol.BinPushResponse{Status: "ok"})
	}
	node, err := d.engine.NodeService().GetByDotName(req.NodeName)
	if err != nil {
		return d.refuseAt(req.NodeName, http.StatusNotFound, fmt.Sprintf("node %q not found", req.NodeName))
	}
	bin, err := d.engine.BinService().GetBin(req.BinID)
	if err != nil {
		return d.refuseAt(req.NodeName, http.StatusNotFound, fmt.Sprintf("push bin %d: %v", req.BinID, err))
	}
	if bin.NodeID == nil || *bin.NodeID != node.ID {
		return d.refuseTap(req.NodeName, &dispatch.NotAtSourceError{BinID: bin.ID, Label: bin.Label, Source: req.NodeName})
	}
	if bin.LoadEnded(req.Epoch) {
		return d.refuseAt(req.NodeName, http.StatusConflict, bin.ChangedSentence())
	}
	count, err := d.countBrought(station, bin, req.Count)
	if err != nil {
		return d.refuseTap(req.NodeName, err)
	}
	trip, err := d.orchestration.PushAtWindow(engine.WindowTap{Station: station, NodeID: node.ID, Bin: bin, CoreSends: true, Count: count})
	if errors.Is(err, dispatch.ErrCartChanged) && !again {
		return d.binPush(station, req, true)
	}
	if err != nil {
		return d.refuseTap(req.NodeName, err)
	}
	if count != nil {
		d.counted(node.ID, req.NodeName, bin.ID, count.Wrote, req.Count.Actor)
	}
	log.Printf("telemetry: bin-push bin=%d at node=%s trip=%s%s", bin.ID, req.NodeName, trip.Order, trip.None)
	return accepted(protocol.BinPushResponse{NoTrip: trip.None, SentOrder: trip.Order, Status: "ok"})
}

// binToClear resolves which bin a clear names. One bin → unambiguous. More
// than one → the caller must name a bin_id, otherwise we'd silently clear an
// arbitrary one. No count/occupancy refusal: the unloader clears full finished
// bins by design, so a non-empty bin is not itself a reason to refuse. A
// refusal is returned in place of the bin.
func (d *Doors) binToClear(req protocol.BinClearRequest, atNode []*domain.Bin) (*domain.Bin, *asks.Result) {
	var refusal asks.Result
	switch {
	case req.BinID != 0:
		for _, b := range atNode {
			if b.ID == req.BinID {
				return b, nil
			}
		}
		refusal = d.refuseAt(req.NodeName, http.StatusConflict, fmt.Sprintf("bin %d is not at node %s", req.BinID, req.NodeName))
	case len(atNode) > 1:
		refusal = d.refuseAt(req.NodeName, http.StatusConflict, fmt.Sprintf("node %s holds %d bins; specify bin_id to disambiguate", req.NodeName, len(atNode)))
	default:
		return atNode[0], nil
	}
	return nil, &refusal
}

// binClearStamp decides the two-stage stamp for a clear at nodeID, before
// anything is written: a stage-1 window stamps the cart's marker (and refuses
// with 409 when the stage 1 has nowhere to send the cart); a bare cart
// elsewhere gets its carrier back; anything else stamps what it was told. A
// refusal is returned in place of the stamp.
func (d *Doors) binClearStamp(nodeID int64, nodeName string, bare bool) (domain.BareStamp, *asks.Result) {
	stageOne, sendsTo, err := d.engine.LoaderService().StageOneAt(nodeID)
	var refusal asks.Result
	switch {
	case err != nil:
		refusal = d.refuseAt(nodeName, http.StatusInternalServerError, fmt.Sprintf("read the loader at %s: %v", nodeName, err))
	case stageOne && sendsTo == "":
		refusal = d.refuseAt(nodeName, http.StatusConflict, fmt.Sprintf("this station has nowhere to send the cart: set where %s's carts go before clearing", nodeName))
	case stageOne:
		return domain.StampMarker, nil
	case bare:
		return domain.StampCarrier, nil
	default:
		return domain.StampNone, nil
	}
	return domain.StampNone, &refusal
}

// ── E-Maint Robot Telemetry ──────────────────────────────────
//
// Generates an on-demand telemetry snapshot from the in-memory robot cache.
// No persistence, no background goroutine — just reads what robotRefreshLoop
// already keeps warm (2-second freshness).

// apiEMaintRobotTelemetry returns a fleet-wide telemetry report for e-maintenance.
// GET /api/telemetry/e-maint
func (h *Handlers) apiEMaintRobotTelemetry(w http.ResponseWriter, r *http.Request) {
	report := h.buildEMaintReport()
	h.jsonOK(w, report)
}

// apiEMaintRobotTelemetryDownload returns the same report as a downloadable JSON file.
// GET /api/telemetry/e-maint/download
func (h *Handlers) apiEMaintRobotTelemetryDownload(w http.ResponseWriter, r *http.Request) {
	report := h.buildEMaintReport()
	filename := fmt.Sprintf("robot-telemetry-%s.json", time.Now().UTC().Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+filename+"\"")
	json.NewEncoder(w).Encode(report)
}

func (h *Handlers) buildEMaintReport() map[string]any {
	return eMaintReport(h.engine.GetAllCachedRobots(), time.Now().UTC(), uuid.New().String())
}

// eMaintReport is the E-Maint report's shape, apart from the clock and the id.
// THE SHAPE IS A CONTRACT: the downloaded file is read outside Core, so every
// key here holds.
// PIN: TestEMaintReport_ShapeIsPinned
func eMaintReport(robots []fleet.RobotStatus, now time.Time, reportID string) map[string]any {
	entries := make([]map[string]any, 0, len(robots))
	for _, r := range robots {
		entry := map[string]any{
			"vehicle_id":  r.VehicleID,
			"connected":   r.Connected,
			"snapshot_at": now.Format(time.RFC3339),
			"position": map[string]any{
				"x":               r.X,
				"y":               r.Y,
				"angle":           r.Angle,
				"current_station": r.CurrentStation,
				"current_map":     r.CurrentMap,
			},
			"odometer": map[string]any{
				"total_m": r.OdoTotal,
				"today_m": r.OdoToday,
			},
			"runtime": map[string]any{
				"session_ms": r.SessionMs,
				"total_ms":   r.TotalMs,
			},
			"lifts": map[string]any{
				"total_count":       r.LiftCount,
				"current_height_mm": r.LiftHeight,
				"error_code":        r.LiftError,
			},
			"battery": map[string]any{
				"level_pct": r.BatteryLevel,
				"charging":  r.Charging,
				"voltage_v": r.BatteryV,
				"current_a": r.BatteryA,
			},
			"controller": map[string]any{
				"temp_c":       r.CtrlTemp,
				"humidity_pct": r.CtrlHumi,
				"voltage_v":    r.CtrlVoltage,
			},
			"safety": map[string]any{
				"blocked":   r.Blocked,
				"emergency": r.Emergency,
			},
			"task": map[string]any{
				"status":  r.State(),
				"model":   r.Model,
				"version": r.Version,
			},
		}
		entries = append(entries, entry)
	}

	return map[string]any{
		"report_id":    reportID,
		"generated_at": now.Format(time.RFC3339),
		"source":       "shingo-core",
		"robot_count":  len(robots),
		"robots":       entries,
	}
}

// clearHome is a home clear's body, for station. The engine's answer is the
// door's: its status and its ClearHomeResponse whatever the status, so a
// refusal past the zero keeps the carrier's id and epoch beside the sentence;
// a refusal's rows are the ones the engine put on it.
func (d *Doors) clearHome(station string, req protocol.ClearHomeRequest) asks.Result {
	if req.HomeNode == "" || station == "" {
		return badRequest("home_node and station are required")
	}
	ans := d.orchestration.ClearLoaderHome(station, req)
	log.Printf("telemetry: clear-home %s for %s: %d %s%s", req.HomeNode, station, ans.Status, ans.Body.Arm, ans.Body.Error)
	if ans.Status == http.StatusOK && ans.Body.BinID != 0 {
		d.hub.Broadcast("bin-update", sseJSON(map[string]any{"action": "cleared", "bin_id": ans.Body.BinID}))
	}
	res := asks.Result{Status: ans.Status, Body: ans.Body, Rows: ans.Body.Rows}
	if ans.Status != http.StatusOK {
		res.Sentence = ans.Body.Error
	}
	return res
}
