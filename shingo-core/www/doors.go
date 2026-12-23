package www

// doors.go holds the bodies of the doors an Edge asks, wire-free. Each takes
// the asking station and its decoded request and returns an asks.Result in the
// door's own terms (status, refusal sentence, response body, refusal rows). The
// ask (protocol/ask.go) decodes the request, calls the body, and the ask server
// sends the Result; AskDoors lists every kind, and the composition root
// registers them (cmd/shingocore/routers.go, buildAskServer). The bodies live in
// www because they reach the engine's services and Core's pages' event hub,
// which a body broadcasts to after a write so a Core screen redraws; asks
// imports only protocol, so www importing asks makes no cycle.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"shingo/protocol"

	"shingocore/asks"
	"shingocore/dispatch"
	"shingocore/engine"
	"shingocore/service"
)

// Doors holds the door bodies' dependencies. The router's Handlers build one
// per call (Handlers.doors); the composition root builds the one the ask
// server answers through (NewDoors) and hands it to NewRouter, whose event
// hub it is.
type Doors struct {
	engine        ServiceAccess
	orchestration EngineOrchestration
	hub           *EventHub
}

// NewDoors returns the door bodies over eng, with the event hub NewRouter
// starts and serves. Until the router starts it, a broadcast waits in the
// hub's buffer.
func NewDoors(eng *engine.Engine) *Doors {
	return &Doors{engine: eng, orchestration: eng, hub: NewEventHub()}
}

// doors is the bodies over this router's engine and hub.
func (h *Handlers) doors() *Doors {
	return &Doors{engine: h.engine, orchestration: h.orchestration, hub: h.eventHub}
}

// decodeDoor is the one decode both adapters use, so a body that does not
// decode is refused with the same sentence whichever way it came.
func decodeDoor(r io.Reader, v any) error { return json.NewDecoder(r).Decode(v) }

// badRequest is a refusal of a request the door cannot read or that lacks a
// field it needs: the sentence only, no rows.
func badRequest(msg string) asks.Result {
	return asks.Result{Status: http.StatusBadRequest, Sentence: msg}
}

// refused is a refusal carrying only its sentence, at status.
func refused(status int, msg string) asks.Result {
	return asks.Result{Status: status, Sentence: msg}
}

// accepted is an accept answering body.
func accepted(body any) asks.Result { return asks.Result{Status: http.StatusOK, Body: body} }

// refuseAt is a write door's refusal of a request that named node: the
// sentence with Core's current rows for the node (NodeService.BinsRows; one
// read snapshot). An unknown name answers its unknown row.
func (d *Doors) refuseAt(node string, status int, msg string) asks.Result {
	return asks.Result{Status: status, Sentence: msg, Rows: d.engine.NodeService().BinsRows(node)}
}

// askDoor is a door's ask adapter: the same decode over the ask's body (a
// body that does not decode is AnswerBad with the same sentence), the same
// body.
func askDoor[T any](raw json.RawMessage, bad func(error) string, body func(T) asks.Result) asks.Result {
	var req T
	if err := decodeDoor(bytes.NewReader(raw), &req); err != nil {
		return badRequest(bad(err))
	}
	return body(req)
}

// AskDoor is one kind Core answers on the ask pair: the body it answers
// through, and whether a repeat of the same ask is answered by re-sending the
// first answer instead of acting again.
type AskDoor struct {
	Kind   string
	Door   asks.Door
	Replay bool
}

// AskDoors is every kind Core answers (protocol.AskKinds, in its order), each
// over its body. Six kinds replay: a repeat gets their first answer. The LOAD
// and the CLEAR order the bin's move, which that answer names. The home clear
// refuses a second clear of a live one (engine/clear_home.go). The loader
// retrieve authors orders, and an unattributed ask subtracts nothing
// (episodeOutstanding), so a repeat would order again. The part create writes a
// part, and the changeover act cancels and redirects orders. Every other kind's
// repeat should be harmless (a read, the reseat's re-announce, a kept spot
// decided again, a push, a mark) or refused by the epoch its request carries
// (the count).
// PIN: TestCensus_AskKinds
func (d *Doors) AskDoors() []AskDoor {
	return []AskDoor{
		{protocol.AskBinLoad, d.AskBinLoad, true},
		{protocol.AskBinPush, d.AskBinPush, false},
		{protocol.AskBinCount, d.AskBinCount, false},
		{protocol.AskBinClear, d.AskBinClear, true},
		{protocol.AskQualityHold, d.AskQualityHold, false},
		{protocol.AskClearHome, d.AskClearHome, true},
		{protocol.AskPreflight, d.AskPreflight, false},
		{protocol.AskReleasePoints, d.AskReleasePoints, false},
		{protocol.AskHeldPartials, d.AskHeldPartials, false},
		{protocol.AskReseat, d.AskReseat, false},
		{protocol.AskSeatRepair, d.AskSeatRepair, false},
		{protocol.AskLoaderRetrieve, d.AskLoaderRetrieve, true},
		{protocol.AskPartCreate, d.AskPartCreate, true},
		{protocol.AskChangeoverLook, d.AskChangeoverLook, false},
		{protocol.AskChangeoverAct, d.AskChangeoverAct, true},
		{protocol.AskSpareKeep, d.AskSpareKeep, false},
	}
}

// errText is a decode refusal's sentence: the decoder's own.
func errText(err error) string { return err.Error() }

// The ask adapters, one per kind (protocol.AskKinds); station is the asking
// Edge's, from the ask's envelope.

// AskBinLoad answers protocol.AskBinLoad: the LOAD's body (binLoad), for the
// asking station.
func (d *Doors) AskBinLoad(station string, raw json.RawMessage) asks.Result {
	return askDoor(raw, errText, func(req protocol.BinLoadRequest) asks.Result {
		return d.binLoad(station, req)
	})
}

// AskBinPush answers protocol.AskBinPush: the bin hold's release. The
// operator pushed the cart; the hold goes, and its bin-update event
// (engine.HoldUnlockedEvent) wakes the fulfillment scanner and the bins feed.
func (d *Doors) AskBinPush(station string, raw json.RawMessage) asks.Result {
	return askDoor(raw, errText, func(req protocol.BinPushRequest) asks.Result {
		if req.BinID == 0 {
			return badRequest("bin_id is required")
		}
		released, err := d.engine.BinService().PushBin(req.BinID)
		if err != nil {
			return refused(http.StatusInternalServerError, fmt.Sprintf("push bin %d: %v", req.BinID, err))
		}
		if released != nil {
			d.engine.EventBus().Emit(engine.HoldUnlockedEvent(*released, station))
		}
		return accepted(protocol.BinPushResponse{Status: "ok"})
	})
}

// AskBinCount answers protocol.AskBinCount: the count's body (binCount), for
// the asking station.
func (d *Doors) AskBinCount(station string, raw json.RawMessage) asks.Result {
	return askDoor(raw, errText, func(req protocol.BinCountRequest) asks.Result {
		return d.binCount(station, req)
	})
}

// AskBinClear answers protocol.AskBinClear: the CLEAR's body (binClear), for
// the asking station.
func (d *Doors) AskBinClear(station string, raw json.RawMessage) asks.Result {
	return askDoor(raw, errText, func(req protocol.BinClearRequest) asks.Result {
		return d.binClear(station, req)
	})
}

// AskQualityHold answers protocol.AskQualityHold: the hold marker's body
// (binQualityHold).
func (d *Doors) AskQualityHold(_ string, raw json.RawMessage) asks.Result {
	return askDoor(raw, errText, d.binQualityHold)
}

// AskClearHome answers protocol.AskClearHome: the home clear's body
// (clearHome), for the asking station.
func (d *Doors) AskClearHome(station string, raw json.RawMessage) asks.Result {
	return askDoor(raw, errText, func(req protocol.ClearHomeRequest) asks.Result {
		return d.clearHome(station, req)
	})
}

// AskPreflight answers protocol.AskPreflight: the preflight read's body
// (preflight).
func (d *Doors) AskPreflight(_ string, raw json.RawMessage) asks.Result {
	return askDoor(raw, preflightDecodeErr, func(req protocol.PreflightRequest) asks.Result {
		return d.preflight(context.Background(), req)
	})
}

// AskReleasePoints answers protocol.AskReleasePoints: the release points
// read's body (releasePoints), for the asking station.
func (d *Doors) AskReleasePoints(station string, raw json.RawMessage) asks.Result {
	return askDoor(raw, releasePointsDecodeErr, func(req protocol.ReleasePointsRequest) asks.Result {
		return d.releasePoints(station, req)
	})
}

// AskHeldPartials answers protocol.AskHeldPartials: the held partials read's
// body (heldPartials), for the request's payload_code.
func (d *Doors) AskHeldPartials(_ string, raw json.RawMessage) asks.Result {
	return askDoor(raw, errText, func(req protocol.HeldPartialsRequest) asks.Result {
		return d.heldPartials(req.PayloadCode)
	})
}

// AskReseat answers protocol.AskReseat, which has no HTTP door: Core
// re-announces the carrier at the node to the asking station under a fresh
// stamp (service.BinService.Reseat) and answers whether one stands there. A
// node Core does not know is refused (AnswerNotFound), never answered as
// empty; a cart the landing's rule addresses to another station, or to none,
// is refused (AnswerRefused), so the asker, an Edge older than the seat
// repair, leaves its seat as it is: it reads an OK with no carrier as the
// cart gone.
// PIN: TestDoorAsk_Reseat
func (d *Doors) AskReseat(station string, raw json.RawMessage) asks.Result {
	return askDoor(raw, errText, func(req protocol.ReseatRequest) asks.Result {
		return d.reseat(station, req)
	})
}

// reseat is AskReseat's body.
func (d *Doors) reseat(station string, req protocol.ReseatRequest) asks.Result {
	if req.Node == "" {
		return badRequest("node is required")
	}
	r, err := d.engine.BinService().Reseat(station, req.Node, nil)
	switch {
	case errors.Is(err, service.ErrReseatUnknownNode):
		return refused(http.StatusNotFound, fmt.Sprintf("Core has no node %s", req.Node))
	case err != nil:
		return refused(http.StatusInternalServerError, err.Error())
	case r.NotYours:
		return refused(http.StatusConflict, fmt.Sprintf("the bin at %s is not this station's to bind", req.Node))
	}
	return accepted(protocol.ReseatAnswer{Node: req.Node, Landed: r.Landed})
}

// AskSeatRepair answers protocol.AskSeatRepair, born on the ask: Core answers
// with the cart at the node, sending it to the asking station as a landing
// that names what the seat saw, stamped with the placement that put it there,
// when the landing's rule addresses it there (service.BinService.Reseat), and
// NotYours when it addresses another station or none; the answer carries that
// stamp too (SeatRepairAnswer.PlacedSeq). A node Core does not know is refused
// (AnswerNotFound).
// PIN: TestDoorAsk_SeatRepair
func (d *Doors) AskSeatRepair(station string, raw json.RawMessage) asks.Result {
	return askDoor(raw, errText, func(req protocol.SeatRepairRequest) asks.Result {
		if req.Node == "" {
			return badRequest("node is required")
		}
		r, err := d.engine.BinService().Reseat(station, req.Node, &req.Saw)
		switch {
		case errors.Is(err, service.ErrReseatUnknownNode):
			return refused(http.StatusNotFound, fmt.Sprintf("Core has no node %s", req.Node))
		case err != nil:
			return refused(http.StatusInternalServerError, err.Error())
		}
		return accepted(protocol.SeatRepairAnswer{Node: req.Node, Saw: req.Saw, BinID: r.BinID, NotYours: r.NotYours,
			PlacedSeq: r.PlacedSeq})
	})
}

// AskLoaderRetrieve answers protocol.AskLoaderRetrieve: carriers asked for at a
// loader, empties or fulls, by a person (the operator origin) or by a release
// (the side-cycle origin), and Core sizes and places them through the loader
// replenishment's one body (dispatch.ReplenishLoader: Want as asked, what is
// already coming subtracted by the origin's rule, the windows chosen by
// plan.LoaderWindows, each order born through AdmitCoreAsk and projected to
// the station). The answer is what was made and, per window not ordered to,
// why. Born on the ask: there is no HTTP door.
func (d *Doors) AskLoaderRetrieve(station string, raw json.RawMessage) asks.Result {
	return askDoor(raw, errText, func(req protocol.LoaderRetrieveRequest) asks.Result {
		return d.loaderRetrieve(station, req)
	})
}

// AskPartCreate answers protocol.AskPartCreate: a part made new at the asking
// station's changeover picker (partCreate). Born on the ask: there is no HTTP
// door.
func (d *Doors) AskPartCreate(station string, raw json.RawMessage) asks.Result {
	return askDoor(raw, errText, func(req protocol.PartCreateRequest) asks.Result {
		return d.partCreate(station, req)
	})
}

// AskChangeoverLook answers protocol.AskChangeoverLook: what Core would do
// with each of the asking station's orders still bringing a bin to the
// changeover's nodes (dispatch.Dispatcher.ChangeoverOrders). Writes nothing.
func (d *Doors) AskChangeoverLook(station string, raw json.RawMessage) asks.Result {
	return askDoor(raw, errText, func(req protocol.ChangeoverAsk) asks.Result {
		return d.changeoverOrders(station, req, false)
	})
}

// AskChangeoverAct answers protocol.AskChangeoverAct: Core does it, on what is
// true when the ask arrives, and answers what it did with each order.
func (d *Doors) AskChangeoverAct(station string, raw json.RawMessage) asks.Result {
	return askDoor(raw, errText, func(req protocol.ChangeoverAsk) asks.Result {
		return d.changeoverOrders(station, req, true)
	})
}

// AskSpareKeep answers protocol.AskSpareKeep: what a kept spot needs now, and at
// most one order made for it (dispatch.Dispatcher.KeepSpare).
func (d *Doors) AskSpareKeep(station string, raw json.RawMessage) asks.Result {
	return askDoor(raw, errText, func(req protocol.SpareKeepRequest) asks.Result {
		if req.Spot == "" {
			return badRequest("spot is required")
		}
		kept, err := d.engine.Dispatcher().KeepSpare(station, req)
		if err != nil {
			return refused(http.StatusInternalServerError, "Core could not read what stands at "+req.Spot+": "+err.Error())
		}
		return accepted(kept)
	})
}

// changeoverOrders is both changeover doors' body: the answer names the ask's
// process, changeover and OnlyOrigin, so the Edge finds its changeover by them
// and applies a CANCEL's answer as a CANCEL.
func (d *Doors) changeoverOrders(station string, req protocol.ChangeoverAsk, act bool) asks.Result {
	picked, err := d.engine.Dispatcher().ChangeoverOrders(station, req, act)
	if err != nil {
		return refused(http.StatusInternalServerError, "Core could not read the process's orders: "+err.Error())
	}
	return accepted(protocol.ChangeoverOrders{Process: req.Process, Changeover: req.Changeover,
		OnlyOrigin: req.OnlyOrigin, Orders: picked})
}

// loaderRetrieveKinds maps the ask's stated direction and origin onto
// ReplenishLoader's. A threshold is Core's own and is not asked for.
var (
	loaderRetrieveDirections = map[string]protocol.OrderType{
		protocol.LoaderRetrieveEmpty: dispatch.OrderTypeRetrieveEmpty,
		protocol.LoaderRetrieveFull:  dispatch.OrderTypeRetrieve,
	}
	loaderRetrieveOrigins = map[string]dispatch.ReplenishOrigin{
		protocol.LoaderAskOperator:  dispatch.ReplenishByOperator,
		protocol.LoaderAskSideCycle: dispatch.ReplenishBySideCycle,
	}
)

func (d *Doors) loaderRetrieve(station string, req protocol.LoaderRetrieveRequest) asks.Result {
	idText, isKey := strings.CutPrefix(req.LoaderKey, "loader:")
	id, err := strconv.ParseInt(idText, 10, 64)
	if !isKey || err != nil || id <= 0 {
		return badRequest(fmt.Sprintf("%q is not a loader", req.LoaderKey))
	}
	pull, ok := loaderRetrieveDirections[req.Direction]
	if !ok {
		return badRequest(fmt.Sprintf("direction %q is neither %q nor %q", req.Direction, protocol.LoaderRetrieveEmpty, protocol.LoaderRetrieveFull))
	}
	asker, ok := loaderRetrieveOrigins[req.Origin]
	if !ok {
		return badRequest(fmt.Sprintf("origin %q is neither %q nor %q", req.Origin, protocol.LoaderAskOperator, protocol.LoaderAskSideCycle))
	}
	if req.Count <= 0 {
		return badRequest("ask for at least one carrier")
	}
	// One shape per origin: a release's full-in names its parts in payloads, a
	// person names one in payload_code.
	if (asker == dispatch.ReplenishBySideCycle) != (len(req.Payloads) > 0) {
		return badRequest("a release's full-in names its parts in payloads; a person's ask names one in payload_code")
	}
	disp := d.engine.Dispatcher()
	cfg, ok, err := disp.LoadReplenishConfig(id)
	if err != nil {
		return refused(http.StatusInternalServerError, err.Error())
	}
	if !ok {
		return refused(http.StatusNotFound, fmt.Sprintf("loader %s is not configured on Core", req.LoaderKey))
	}
	// The asker states the class (a window-free push serves no demand, and
	// says so); an asker that does not is classified by its episode.
	origin := req.OriginClass
	if origin == "" && req.OriginID != "" {
		origin = string(protocol.OriginClassAttached)
	}
	res, err := disp.ReplenishLoader(dispatch.ReplenishRequest{
		Origin: asker, OrderType: pull, SourceNode: req.SourceNode, AnySource: req.AnySource,
		SkipAutoConfirm: req.SkipAutoConfirm,
		StationID:       station, LoaderID: id, PayloadCode: req.PayloadCode, Payloads: req.Payloads, MemberNode: req.MemberNode,
		Want: req.Count, OriginID: req.OriginID, OriginClass: origin,
	}, cfg)
	out := protocol.LoaderRetrieveResponse{Want: res.Want, Created: []string{}, Skipped: res.Skipped}
	for _, o := range res.Created {
		out.Created = append(out.Created, o.EdgeUUID)
	}
	if len(res.HeldBy) > 0 {
		out.HeldBy = res.HeldBy
	}
	for _, p := range res.Parts {
		part := protocol.LoaderRetrievePart{PayloadCode: p.PayloadCode, Created: []string{}, Skipped: p.Skipped}
		for _, o := range p.Created {
			part.Created = append(part.Created, o.EdgeUUID)
		}
		if len(p.HeldBy) > 0 {
			part.HeldBy = p.HeldBy
		}
		out.Parts = append(out.Parts, part)
	}
	if err != nil {
		// What was made before the failure stands, and is said.
		return asks.Result{Status: http.StatusInternalServerError, Sentence: err.Error(), Body: out}
	}
	return accepted(out)
}
