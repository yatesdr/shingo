package www

import (
	"cmp"
	"database/sql"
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

// heldPartials is the held-partials read's body.
func (d *Doors) heldPartials(payload string) asks.Result {
	payload = strings.TrimSpace(payload)
	if payload == "" {
		return badRequest("payload is required")
	}
	list, err := d.engine.BinService().ListHeldPartials(payload)
	if err != nil {
		return asks.CouldNot("read the partials kept of "+payload, err)
	}
	return accepted(list)
}

// binLoad is the LOAD's body, for p. again says it runs once more: the bin
// changed while the first run looked at it (dispatch.ErrCartChanged), which wrote
// nothing, so every check is made on what stands now. A second such run refuses.
func (d *Doors) binLoad(p press, req protocol.BinLoadRequest, again bool) asks.Result {
	nodeID, bin, refusal := d.binAt(req.NodeName, req.BinID)
	if refusal != nil {
		return *refusal
	}
	// THE CARRIER IS STILL WHAT THE SENDER READ, or nothing is loaded: its
	// generation (epoch) and what it is in the door's terms (expect), each
	// asked only when the sender asserted it. Read with the bins above, outside
	// the load's transaction, as the bin_id check is.
	if status, refusal := loadAssertionRefusal(req, bin, p.judgedByLoad(req.Epoch)); refusal != "" {
		return d.refuseAt(req.NodeName, status, refusal)
	}
	receives, err := d.received(p, dispatch.TapLoad, nodeID, bin.ID)
	if err != nil {
		return d.couldNotAt(req.NodeName, "read "+req.NodeName+"'s loader", err)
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
	var loaded protocol.BinLoadResponse
	_, err = d.orchestration.LoadAtWindow(
		engine.WindowTap{Station: p.station, NodeID: nodeID, Bin: bin, CoreSends: req.CoreSends,
			Pressed: p.at(nil), Receives: receives,
			Then: func(tx *sql.Tx, trip dispatch.Trip, w service.Written) error {
				loaded = protocol.BinLoadResponse{
					Status:       "ok",
					BinID:        bin.ID,
					BinLabel:     bin.Label,
					PayloadCode:  req.PayloadCode,
					UOPRemaining: w.Told,
					DeltaEpoch:   w.Epoch,
					NoTrip:       trip.None,
					SentOrder:    trip.Order,
				}
				return p.taken(tx, loaded, &w.Told, w.AsOf)
			}},
		string(manifestJSON), req.PayloadCode, req.UOPCount, req.Expect == protocol.LoadExpectReplace)
	if err != nil {
		var carrier *service.CarrierRefusedError
		var held *service.HeldCarrierError
		var since *service.CountedSinceError
		switch {
		case errors.Is(err, dispatch.ErrCartChanged) && !again:
			return d.binLoad(p, req, true)
		case errors.As(err, &since):
			return d.refuseAt(req.NodeName, http.StatusConflict, countedSince(since, "LOAD", "loaded"))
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
		return d.refuseTap(req.NodeName, "load "+bin.Label, err)
	}

	log.Printf("telemetry: bin-load bin=%d at node=%s payload=%s uop=%d epoch=%d expect=%s trip=%s%s", bin.ID, req.NodeName, req.PayloadCode,
		loaded.UOPRemaining, loaded.DeltaEpoch, req.Expect, loaded.SentOrder, loaded.NoTrip)
	d.hub.Broadcast("bin-update", sseJSON(map[string]any{
		"node_id": nodeID, "action": "loaded", "bin_id": bin.ID,
	}))
	return accepted(loaded)
}

// countedSince refuses a press made before a person counted its bin at Core:
// pressed is the press as the person knows it, done what it would have been.
func countedSince(since *service.CountedSinceError, pressed, done string) string {
	return fmt.Sprintf("bin %s was counted at %d at Core at %s, after your %s — nothing was %s", since.Label, since.Count,
		since.At.In(plantLocation).Format("15:04"), pressed, done)
}

// refuseTap is the answer of a tap on a bin at a window that was not taken:
// refused where what stands there or its setup says no, else what the tap could
// not do.
func (d *Doors) refuseTap(node, what string, err error) asks.Result {
	var (
		away    *dispatch.NotAtSourceError
		coming  *dispatch.RobotComingError
		held    *dispatch.CartHeldError
		changed *dispatch.BinChangedError
		noWay   *dispatch.NoWayOutError
	)
	switch {
	case errors.As(err, &away), errors.As(err, &coming), errors.As(err, &held), errors.As(err, &changed), errors.As(err, &noWay),
		errors.Is(err, dispatch.ErrCartChanged), errors.Is(err, service.ErrBareMarkerTaken):
		return d.refuseAt(node, http.StatusConflict, err.Error())
	}
	return d.couldNotAt(node, what, err)
}

// binAt is the bin a LOAD, a COUNT or a CLEAR at node is for, and the node's id:
// the bin there, or the one binID names. Two there and none named is refused:
// the first the query returns is nobody's choice. Holding parts is not a reason
// here, for an unloader clears full bins. Where there is no such bin, the answer
// is returned in its place.
func (d *Doors) binAt(node string, binID int64) (int64, *domain.Bin, *asks.Result) {
	no := func(res asks.Result) (int64, *domain.Bin, *asks.Result) { return 0, nil, &res }
	if node == "" {
		return no(badRequest("node_name is required"))
	}
	nodes := d.engine.NodeService()
	n, err := nodes.GetByDotName(node)
	if err != nil {
		return no(d.noNode(node, err))
	}
	there, err := nodes.ListBinsByNode(n.ID)
	switch {
	case err != nil:
		return no(d.couldNotAt(node, "read what stands at "+node, err))
	case binID == 0 && len(there) == 0:
		return no(d.refuseAt(node, http.StatusBadRequest, "no bin at node "+node))
	case binID == 0 && len(there) > 1:
		return no(d.refuseAt(node, http.StatusConflict, fmt.Sprintf("node %s holds %d bins; specify bin_id to disambiguate", node, len(there))))
	case binID == 0:
		return n.ID, there[0], nil
	}
	for _, b := range there {
		if b.ID == binID {
			return n.ID, b, nil
		}
	}
	return no(d.binNotHere(node, binID))
}

// noNode is the answer where err is what looking node up by its name said:
// refused where Core has none by it, else a "could not".
func (d *Doors) noNode(node string, err error) asks.Result {
	if errors.Is(err, sql.ErrNoRows) {
		return d.refuseAt(node, http.StatusNotFound, fmt.Sprintf("node %q not found", node))
	}
	return d.couldNotAt(node, "read "+node, err)
}

// noBin is noNode for the bin a request at node names.
func (d *Doors) noBin(node string, err error) asks.Result {
	if errors.Is(err, sql.ErrNoRows) {
		return d.refuseAt(node, http.StatusNotFound, "the bin is not known to Core — nothing was done")
	}
	return d.couldNotAt(node, "read the bin at "+node, err)
}

// notAt refuses a request at node for a bin that Core has somewhere else, on a robot,
// or nowhere it can say. The person may well stand before it (a Core put back from an
// older copy), so it says where Core has the bin and what helps then.
// PIN: TestBinCountDoor_Arms
func (d *Doors) notAt(node string, bin *domain.Bin) asks.Result {
	robot := strings.TrimPrefix(bin.NodeName, carrierNodePrefix)
	has := "Core has bin " + bin.Label + " "
	switch {
	case bin.NodeID == nil, bin.LostByHand, bin.NodeName == domain.TransitNodeName && bin.ClaimedBy == nil:
		has = "Core does not know where bin " + bin.Label + " is"
	case bin.NodeName == domain.TransitNodeName:
		has += "on a robot"
	case robot != bin.NodeName:
		has += "on robot " + robot
	default:
		has += "at " + bin.NodeName
	}
	return d.refuseAt(node, http.StatusConflict, has+". If it is here, move it on Core's page first.")
}

// binNotHere is notAt for a bin known by its id alone.
func (d *Doors) binNotHere(node string, binID int64) asks.Result {
	bin, err := d.engine.BinService().GetBin(binID)
	if err != nil {
		return d.noBin(node, err)
	}
	return d.notAt(node, bin)
}

// loadAssertionRefusal is the LOAD's refusal of a carrier that is no longer
// what the sender read: 409 when its generation moved (req.Epoch) or it is not
// the carrier asserted (req.Expect: bare, no part on it; partial, more than
// none and fewer than capacity of the part being loaded; replace, more than
// none of the part being loaded), 400 for an expect the door has no term for,
// and for a replace that names no generation: a replace clears what stands
// there, so it says which carrier it read. "" when every asserted fact holds;
// nothing asserted passes. Where byLoad, the load it names is the whole question:
// strokes after the press can have emptied what the person saw.
// PIN: TestBinLoadDoor_Arms
func loadAssertionRefusal(req protocol.BinLoadRequest, b *domain.Bin, byLoad bool) (int, string) {
	changed := false
	switch req.Expect {
	case "":
	case protocol.LoadExpectBare:
		changed = b.PayloadCode != ""
	case protocol.LoadExpectPartial:
		changed = b.PayloadCode != req.PayloadCode || !b.Stocked() || b.UOPRemaining >= b.UOPCapacity
	case protocol.LoadExpectReplace:
		if req.Epoch == 0 {
			return http.StatusBadRequest, "a replace names the carrier's epoch"
		}
		changed = b.PayloadCode != req.PayloadCode || !b.Stocked()
	default:
		return http.StatusBadRequest, fmt.Sprintf("expect %q is not a carrier the door knows: say %s, %s or %s",
			req.Expect, protocol.LoadExpectBare, protocol.LoadExpectPartial, protocol.LoadExpectReplace)
	}
	if !b.LoadEnded(req.Epoch) && (byLoad || !changed) {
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

// binCount is the count's body, for the press p: a count that names a row of the
// station's log, or is an act, stands at that row (BinService.RecordCountAtLogRow),
// one that names none is made at Core, and one pressed before a person counted
// the bin at Core is refused with that count. Its reply carries the fence of
// that station's own stream (CountResult.FenceFor), the one the count's
// announcement to it carries: none for a count at its log row.
func (d *Doors) binCount(p press, req protocol.BinCountRequest) asks.Result {
	nodeID, bin, refusal := d.binAt(req.NodeName, req.BinID)
	if refusal != nil {
		return *refusal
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

	actor := cmp.Or(req.Actor, "edge-operator")
	var answer protocol.BinCountResponse
	res, err := d.engine.BinService().RecordCountAtLogRow(bin, req.ActualUOP, actor, p.at(service.CountAnchor(p.station, req)),
		func(tx *sql.Tx, res *service.CountResult) error {
			asOfNet, asOfSeq, asOfStation := res.FenceFor(p.station)
			answer = protocol.BinCountResponse{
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
			}
			told, asOf := res.Told()
			return p.taken(tx, answer, &told, asOf)
		})
	if since, ok := errors.AsType[*service.CountedSinceError](err); ok {
		return d.refuseAt(req.NodeName, http.StatusConflict, countedSince(since, strconv.Itoa(req.ActualUOP), "recorded"))
	}
	if no, ok := errors.AsType[*service.CountRefusedError](err); ok {
		return d.refuseAt(req.NodeName, http.StatusBadRequest, no.Error())
	}
	if err != nil {
		return d.couldNotAt(req.NodeName, "record the count of "+bin.Label, err)
	}
	log.Printf("telemetry: bin-count bin=%d at node=%s expected=%d actual=%d actor=%s",
		bin.ID, req.NodeName, res.Expected, res.Actual, actor)
	d.hub.Broadcast("bin-update", sseJSON(map[string]any{
		"node_id": nodeID, "action": "counted", "bin_id": bin.ID,
	}))
	return accepted(answer)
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
func (d *Doors) binClear(p press, req protocol.BinClearRequest, again bool) asks.Result {
	if req.Layers != nil && *req.Layers < 0 {
		return badRequest(fmt.Sprintf("layers %d is not a height", *req.Layers))
	}
	nodeID, bin, refusal := d.binAt(req.NodeName, req.BinID)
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
			return d.couldNotAt(req.NodeName, "read whether "+bin.Label+" is a held partial", herr)
		}
		if held {
			return d.refuseAt(req.NodeName, http.StatusConflict, fmt.Sprintf("bin %s holds %d of %s, unfinished and held here to be called back to its line; "+
				"UNLOAD to clear it anyway", bin.Label, bin.UOPRemaining, bin.PayloadCode))
		}
	}

	stamp, refusal := d.binClearStamp(nodeID, req.NodeName, bin.BinTypeBare)
	if refusal != nil {
		return *refusal
	}

	// Resolve optional dunnage re-type. A re-type within the family is the floor's. Across it
	// is a different physical cart, and a stamp would corrupt two families' counts, so it is
	// refused here with a sentence; the admin re-type stays for a person who means it.
	var binTypeID *int64
	if req.BinTypeCode != "" && stamp == domain.StampNone {
		bt, err := d.engine.BinService().GetBinTypeByCode(req.BinTypeCode)
		if errors.Is(err, sql.ErrNoRows) {
			return d.refuseAt(req.NodeName, http.StatusBadRequest, fmt.Sprintf("unknown bin type code %q", req.BinTypeCode))
		}
		if err != nil {
			return d.couldNotAt(req.NodeName, "read the bin type "+req.BinTypeCode, err)
		}
		if !kanban.SameFamily(bin.BinFamilyID, bt.FamilyID) {
			return d.refuseAt(req.NodeName, http.StatusConflict, fmt.Sprintf(
				"bin %s is a %s and cannot be set as %s, which is another bin: re-type it on the Bins page if that is meant",
				bin.Label, bin.BinTypeCode, req.BinTypeCode))
		}
		id := bt.ID
		binTypeID = &id
	}

	receives, err := d.received(p, dispatch.TapClear, nodeID, bin.ID)
	if err != nil {
		return d.couldNotAt(req.NodeName, "read "+req.NodeName+"'s loader", err)
	}

	// The engine's clear, not the service's, so CMS hears it: at a CMS
	// boundary the bin's contents, at the count they had, are booked as
	// a departure in the clear's transaction (engine.ClearAtWindow). If those
	// rows cannot be written the clear is refused with them and the unloader
	// presses again, rather than destroying an unrecorded count.
	var cleared protocol.BinClearResponse
	_, err = d.orchestration.ClearAtWindow(
		engine.WindowTap{Station: p.station, NodeID: nodeID, Bin: bin, CoreSends: req.CoreSends,
			Pressed: p.at(nil), Receives: receives,
			Then: func(tx *sql.Tx, trip dispatch.Trip, w service.Written) error {
				// The cart's type as an operator knows it — the carrier, never a
				// marker — for the station's log line of it, read as the clear stamped it.
				cartType, err := d.engine.BinService().RealTypeCode(tx, bin.ID)
				if err != nil {
					return err
				}
				// cleared_payload_code is what the carrier held before this clear
				// (`bin` was read before it). The Edge logs it with the CLEAR, and a
				// successful answer is what tells it a carrier was there.
				cleared = protocol.BinClearResponse{
					Status:             "ok",
					BinID:              bin.ID,
					BinLabel:           bin.Label,
					DeltaEpoch:         w.Epoch,
					ClearedPayloadCode: bin.PayloadCode,
					ClearedUOP:         w.Gone,
					ClearedBinTypeCode: cartType,
					NoTrip:             trip.None,
					SentOrder:          trip.Order,
				}
				return p.taken(tx, cleared, &w.Told, w.AsOf)
			}}, binTypeID, stamp, req.Layers)
	if errors.Is(err, dispatch.ErrCartChanged) && !again {
		return d.binClear(p, req, true)
	}
	if err != nil {
		return d.refuseTap(req.NodeName, "clear "+bin.Label, err)
	}
	log.Printf("telemetry: bin-clear bin=%d at node=%s bin_type=%s epoch=%d trip=%s%s", bin.ID, req.NodeName, req.BinTypeCode, cleared.DeltaEpoch, cleared.SentOrder, cleared.NoTrip)
	d.hub.Broadcast("bin-update", sseJSON(map[string]any{
		"node_id": nodeID, "action": "cleared", "bin_id": bin.ID,
	}))
	return accepted(cleared)
}

// binPush is PUSH's body, for the press p: the window's hold off the bin
// and its trip out of the window, made if it has none; again is binLoad's. A
// push that names no window is an older station's, which files the move itself:
// the hold comes off and nothing else.
func (d *Doors) binPush(p press, req protocol.BinPushRequest, again bool) asks.Result {
	if req.BinID == 0 {
		return badRequest("bin_id is required")
	}
	if req.NodeName == "" {
		released, err := d.engine.BinService().PushBin(req.BinID)
		if err != nil {
			return asks.CouldNot("push the bin", err)
		}
		if released != nil {
			d.engine.EventBus().Emit(engine.HoldUnlockedEvent(*released, p.station))
		}
		return accepted(protocol.BinPushResponse{Status: "ok"})
	}
	node, err := d.engine.NodeService().GetByDotName(req.NodeName)
	if err != nil {
		return d.noNode(req.NodeName, err)
	}
	bin, err := d.engine.BinService().GetBin(req.BinID)
	if err != nil {
		return d.noBin(req.NodeName, err)
	}
	if bin.NodeID == nil || *bin.NodeID != node.ID {
		return d.notAt(req.NodeName, bin)
	}
	if bin.LoadEnded(req.Epoch) {
		return d.refuseAt(req.NodeName, http.StatusConflict, bin.ChangedSentence())
	}
	var pushed protocol.BinPushResponse
	_, err = d.orchestration.PushAtWindow(engine.WindowTap{Station: p.station, NodeID: node.ID, Bin: bin, CoreSends: true,
		Then: func(tx *sql.Tx, trip dispatch.Trip, _ service.Written) error {
			pushed = protocol.BinPushResponse{NoTrip: trip.None, SentOrder: trip.Order, Status: "ok"}
			return p.taken(tx, pushed, nil, nil)
		}})
	if errors.Is(err, dispatch.ErrCartChanged) && !again {
		return d.binPush(p, req, true)
	}
	if err != nil {
		return d.refuseTap(req.NodeName, "push "+bin.Label, err)
	}
	log.Printf("telemetry: bin-push bin=%d at node=%s trip=%s%s", bin.ID, req.NodeName, pushed.SentOrder, pushed.NoTrip)
	return accepted(pushed)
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
		refusal = d.couldNotAt(nodeName, "read the loader at "+nodeName, err)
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

// clearHome is a home clear's body, for the press p. The engine's answer is the
// door's: its status and its ClearHomeResponse whatever the status, so a
// refusal past the zero keeps the carrier's id and epoch beside the sentence;
// a refusal's rows are the ones the engine put on it.
func (d *Doors) clearHome(p press, req protocol.ClearHomeRequest) asks.Result {
	if req.HomeNode == "" || p.station == "" {
		return badRequest("home_node and station are required")
	}
	press := engine.ClearPress{At: p.at(nil)}
	if p.act != nil {
		press.Close = func(tx *sql.Tx, recorded protocol.ClearHomeResponse, w service.Written) error {
			return p.taken(tx, recorded, &w.Told, w.AsOf)
		}
	}
	ans := d.orchestration.ClearLoaderHome(p.station, req, press)
	log.Printf("telemetry: clear-home %s for %s: %d %s%s", req.HomeNode, p.station, ans.Status, ans.Body.Arm, ans.Body.Error)
	if ans.Status == http.StatusOK && ans.Body.BinID != 0 {
		d.hub.Broadcast("bin-update", sseJSON(map[string]any{"action": "cleared", "bin_id": ans.Body.BinID}))
	}
	res := asks.Result{Status: ans.Status, Body: ans.Body, Rows: ans.Body.Rows, Err: ans.Err}
	if ans.Status != http.StatusOK {
		res.Sentence = ans.Body.Error
	}
	return res
}
