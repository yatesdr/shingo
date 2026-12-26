package engine

import (
	"errors"
	"fmt"
	"log"
	"net/http"

	"shingo/protocol"
	"shingocore/dispatch"
	"shingocore/service"
	"shingocore/store/audit"
	"shingocore/store/bins"
	"shingocore/store/cms"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
)

// clear_home.go: the Edge's one request "clear home H with partial P" (the
// clear_home ask, www.Doors.AskClearHome), and what answers it. It checks the
// node is a pinned home of a dedicated loader, its carrier holds stock, and a
// buffer spot holds an unheld partial of the home's part; then, in one round
// trip and one hold of the scanner's lock (the Door): the fence (a live clear
// of the home refuses a second with a 409, keyed on the parent row); both
// arms' candidates, read once, and with no open spot whether the trade can be
// born (dispatch.ClearTradeRefusal, else a 400 before any write); one
// transaction (dispatch.IssueClearTx); the choice (dispatch.ChooseClearLocked:
// demand, spot, trade); the parent advanced. Answers carry the carrier's epoch.
// PIN: TestClearHome_SecondTapRefused

// ClearHomeAnswer is the door's answer and the HTTP status it goes with.
type ClearHomeAnswer struct {
	Status int
	Body   protocol.ClearHomeResponse
}

func clearRefused(status int, format string, a ...any) ClearHomeAnswer {
	return ClearHomeAnswer{Status: status, Body: protocol.ClearHomeResponse{
		Status: "error", Error: fmt.Sprintf(format, a...)}}
}

// ClearLoaderHome runs a home clear for an Edge station: the clear's orders
// are station's, so it is sent their rows and their status. The station is
// the ask's envelope's (Doors.clearHome).
func (e *Engine) ClearLoaderHome(station string, req protocol.ClearHomeRequest) ClearHomeAnswer {
	var ans ClearHomeAnswer
	e.door(func() { ans = e.clearLoaderHomeLocked(station, req) })
	// A refusal carries Core's current rows for the home and the spot it named,
	// read after the door, so the station redraws them before it shows the
	// sentence.
	if ans.Status != http.StatusOK {
		touched := []string{req.HomeNode}
		if req.PartialNode != "" {
			touched = append(touched, req.PartialNode)
		}
		ans.Body.Rows = e.nodeService.BinsRows(touched...)
	}
	return ans
}

func (e *Engine) clearLoaderHomeLocked(station string, req protocol.ClearHomeRequest) ClearHomeAnswer {
	home, err := e.db.GetNodeByDotName(req.HomeNode)
	if err != nil || home == nil {
		return clearRefused(http.StatusNotFound, "node %q not found", req.HomeNode)
	}
	if live, err := e.db.LiveClearForHome(home.Name); err != nil {
		return clearRefused(http.StatusInternalServerError, "could not read whether %s is being cleared: %v", home.Name, err)
	} else if live {
		return clearRefused(http.StatusConflict, "%s is already being cleared", home.Name)
	}
	job, refusal := e.resolveClearJob(home, station, req)
	if refusal != nil {
		return *refusal
	}
	d := e.dispatcher
	// Both arms' candidates, read once: choose takes them as read
	// (ClearFacts.Prepared) — nothing moves them under this hold of the Door.
	pulls, err := d.ClearPulls(home, job.LoaderID)
	if err != nil {
		return clearRefused(http.StatusInternalServerError, "could not read the waiting pulls: %v", err)
	}
	spot, err := d.ClearSpot(job.LoaderID, job.Empty, job.PartialAt.Name)
	if err != nil {
		return clearRefused(http.StatusInternalServerError, "could not read the buffer: %v", err)
	}
	// NO OPEN SPOT MAY END IN THE TRADE, so whether it can be born is asked
	// before anything is written: a window that cannot take the other carrier
	// is a configuration fact, refused like the checks above. Asked whenever no
	// spot is open, pulls or not: a pull that declines the carrier leaves the
	// trade, and by then the zero is written.
	if spot == nil {
		refusal, err := d.ClearTradeRefusal(home, job.PartialAt, job.Empty, job.Partial)
		if err != nil {
			return clearRefused(http.StatusInternalServerError, "could not read whether two robots can trade at %s: %v", home.Name, err)
		}
		if refusal != "" {
			return clearRefused(http.StatusBadRequest, "no buffer spot is open and %s", refusal)
		}
	}

	issued, epoch, err := e.issueClear(job)
	if errors.Is(err, dispatch.ErrClearPartialPromised) {
		// resolveClearJob skipped every partial another order holds, under this
		// same hold of the Door; nothing should have taken one since.
		return clearRefused(http.StatusInternalServerError, "%s was taken by another order while the clear was being issued", job.Partial.Label)
	}
	if err != nil {
		return clearRefused(http.StatusInternalServerError, "could not start the clear: %v", err)
	}
	d.AfterClearIssue(issued, home.Name, job.Empty.ID)
	e.notifyBinChanged(job.Empty.ID)

	empty, err := e.db.GetBin(job.Empty.ID)
	if err != nil || empty == nil {
		empty = job.Empty
	}
	arm, err := d.ChooseClearLocked(dispatch.ClearFacts{Parent: issued.Parent, Home: home,
		LoaderID: job.LoaderID, EmptyBin: empty, PartialAt: job.PartialAt.Name, Partial: issued.Partial,
		Prepared: true, Pulls: pulls, Spot: spot})
	if err != nil || arm == "" {
		// Choose could not write its arm (the trade was asked before the issue,
		// so "" is a fault here too). The job ends, nothing of it is left live,
		// and the zero stands: the answer carries it for the station to record.
		why := fmt.Sprintf("the clear could not choose where %s goes", job.Empty.Label)
		if err != nil {
			why = fmt.Sprintf("%s: %v", why, err)
		}
		d.EndClear(issued.Parent, why)
		ans := clearRefused(http.StatusInternalServerError, "%s; %s is recorded empty", why, job.Empty.Label)
		ans.Body.BinID, ans.Body.DeltaEpoch = job.Empty.ID, epoch
		return ans
	}
	if err := d.AdvanceCompoundOrder(issued.Parent.ID); err != nil {
		log.Printf("engine: clear %d: advance: %v", issued.Parent.ID, err)
	}
	return ClearHomeAnswer{Status: http.StatusOK, Body: protocol.ClearHomeResponse{
		Status: "ok", Arm: arm, ParentUUID: issued.Parent.EdgeUUID, BinID: job.Empty.ID, DeltaEpoch: epoch}}
}

// resolveClearJob makes the checks the Edge used to make, against Core's own
// records: a pinned home of a dedicated loader whose Clear partials is on
// (loaders.Loader.NoClearPartials), one carrier on it holding stock that nobody
// has claimed, the one under the load the person saw when the request says which
// (TestClearHomeDoor_ACopyThatLandsAnHourLate), and the partial — the named
// spot's, else the first buffer spot's in the loader's order — of the home's
// part, held by no order (clearPartialOn).
func (e *Engine) resolveClearJob(home *nodes.Node, station string, req protocol.ClearHomeRequest) (dispatch.ClearJob, *ClearHomeAnswer) {
	refuse := func(status int, format string, a ...any) (dispatch.ClearJob, *ClearHomeAnswer) {
		r := clearRefused(status, format, a...)
		return dispatch.ClearJob{}, &r
	}
	h, layout, err := e.db.GetLoaderHomeAndLayout(home.ID)
	if err != nil {
		return refuse(http.StatusInternalServerError, "could not read %s's loader: %v", home.Name, err)
	}
	if h == nil {
		return refuse(http.StatusBadRequest, "%s is not a loader position", home.Name)
	}
	if layout != protocol.LoaderLayoutDedicatedPositions {
		return refuse(http.StatusBadRequest, "%s is not a dedicated-position loader", home.Name)
	}
	if h.Kind == loaders.HomeKindBuffer || h.PayloadCode == "" {
		return refuse(http.StatusBadRequest, "%s is a buffer position, not a home", home.Name)
	}
	// The loader's own setting: with Clear partials off its board offers no
	// clear, and a tap that reaches here anyway (a board drawn before the
	// switch, a header picker, an API client) is refused before anything is
	// read or written.
	if l, err := e.db.GetLoader(h.LoaderID); err != nil {
		return refuse(http.StatusInternalServerError, "could not read %s's loader: %v", home.Name, err)
	} else if l != nil && l.NoClearPartials {
		return refuse(http.StatusBadRequest, "Clear partials is turned off for %s", l.Name)
	}
	onHome, err := e.db.ListBinsByNode(home.ID)
	if err != nil {
		return refuse(http.StatusInternalServerError, "could not read %s: %v", home.Name, err)
	}
	if len(onHome) != 1 || !onHome[0].Stocked() || onHome[0].PayloadCode == "" {
		return refuse(http.StatusBadRequest, "%s has no bin with parts to clear", home.Name)
	}
	empty := onHome[0]
	if empty.LoadEnded(req.Epoch) || (req.BinID != 0 && empty.ID != req.BinID) {
		return refuse(http.StatusConflict, "%s", empty.ChangedSentence())
	}
	if empty.ClaimedBy != nil {
		return refuse(http.StatusBadRequest, "%s is already being moved", empty.Label)
	}
	// A HELD PARTIAL IS NOT CLEARED HERE, as the bin clear's door refuses it
	// without the person's UNLOAD (apiTelemetryBinClear): an unfinished carrier
	// standing in a partial home of its own part waits to be called back to its
	// line, and the clear would zero the count that makes it worth calling. The
	// home's clear has no second tap; the station's UNLOAD is the bin clear's.
	if held, err := e.db.IsHeldPartial(empty.ID); err != nil {
		return refuse(http.StatusInternalServerError, "could not read whether %s is a held partial: %v", empty.Label, err)
	} else if held {
		return refuse(http.StatusConflict, "%s holds %d of %s, unfinished and held here to be called back to its line",
			empty.Label, empty.UOPRemaining, empty.PayloadCode)
	}
	members, err := e.db.ListLoaderHomes(h.LoaderID)
	if err != nil {
		return refuse(http.StatusInternalServerError, "could not read the loader's positions: %v", err)
	}
	named := false
	for _, m := range members {
		if m.Kind != loaders.HomeKindBuffer || m.PositionNodeID == home.ID {
			continue
		}
		spot, err := e.db.GetNode(m.PositionNodeID)
		if err != nil || spot == nil {
			continue
		}
		if req.PartialNode != "" && spot.Name != req.PartialNode {
			continue
		}
		named = true
		if p := clearPartialOn(e, spot, h.PayloadCode); p != nil {
			return dispatch.ClearJob{Station: station, Home: home, LoaderID: h.LoaderID,
				Payload: h.PayloadCode, Empty: empty, Partial: p, PartialAt: spot,
				Pressed: service.PressAnchor(station, req.PressRow)}, nil
		}
	}
	if req.PartialNode != "" && !named {
		return refuse(http.StatusBadRequest, "%s is not a buffer position of the loader at %s", req.PartialNode, home.Name)
	}
	if req.PartialNode != "" {
		return refuse(http.StatusBadRequest, "%s holds no partial of %s", req.PartialNode, h.PayloadCode)
	}
	return refuse(http.StatusBadRequest, "no buffer spot holds a partial of %s", h.PayloadCode)
}

// clearPartialOn is the partial of the payload on spot (Bin.Partial: below its
// capacity) that no order holds: no claim, and no soft hold either
// (bins.StandsUnheld). A bin at or over its capacity is a full, not a partial
// to bring home: it stays on the buffer and goes out oldest first. A
// partial another order has been promised is not the clear's to bring home;
// skipping it here makes that case the pick's own 400 before anything is
// written, where the partial's leg, issued as the station's act, would take
// that promise out loud after the zero.
func clearPartialOn(e *Engine, spot *nodes.Node, payload string) *bins.Bin {
	on, err := e.db.ListBinsByNode(spot.ID)
	if err != nil {
		return nil
	}
	for _, b := range on {
		if b.PayloadCode != payload || !b.Partial() || b.ClaimedBy != nil {
			continue
		}
		if free, err := e.db.BinStandsUnheld(b.ID, spot.Name); err == nil && free {
			return b
		}
	}
	return nil
}

// issueClear is step 3's one transaction: the CMS departure the zero owes
// (if the home is a CMS boundary), the parent and the partial's move, and the
// carrier's zero — all or nothing. Returns the carrier's new delta epoch. The
// zero declares a count, so the stations it anchors at are locked first, the
// house order (audit.LockAnchorsTx).
// PIN: TestDeclaration_EveryClearWaitsForTheStationBeforeItHoldsTheCart
func (e *Engine) issueClear(job dispatch.ClearJob) (*dispatch.ClearIssue, int64, error) {
	txns := e.buildClearDeparture(job.Empty.ID, job.Home.ID, nil)
	tx, err := e.db.Begin()
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
	if err := audit.LockAnchorsTx(tx, job.Empty.ID); err != nil {
		return nil, 0, err
	}
	if len(txns) > 0 {
		if err := cms.CreateInTx(tx, txns); err != nil {
			return nil, 0, fmt.Errorf("book the cms departure of %s: %w", job.Empty.Label, err)
		}
	}
	issued, err := e.dispatcher.IssueClearTx(tx, job)
	if err != nil {
		return nil, 0, err
	}
	epoch, err := e.binManifest.ClearForReuseAtTx(tx, job.Empty.ID, nil, audit.OpClearForReuse,
		"engine/clear_home.go:ClearLoaderHome", protocol.DeclaredByLifecycle, job.Pressed, nil)
	if err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	if len(txns) > 0 {
		e.Events.Emit(Event{Type: EventCMSTransaction, Payload: CMSTransactionEvent{Transactions: txns}})
	}
	return issued, epoch, nil
}
