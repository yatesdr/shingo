package www

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"shingo/protocol"

	"shingocore/acts"
	"shingocore/asks"
	"shingocore/dispatch"
	"shingocore/service"
)

// acts.go: the doors run for a person's act, a press that came as a row of its
// station's log (shingocore/acts). Each is the body the ask of its kind has
// (doors.go), over what the act names: an act is judged on what stood at its own
// row, booked there, and closed in the door's transaction.

// press is who calls a door's body: an ask of station, or an act.
type press struct {
	station string
	act     *acts.Act // nil for an ask
	close   acts.Close
}

// at is where the count the press declares at Core stands: an act's at its own
// row, an ask's at ask (service.CountAnchor), nil for one that names no row. A
// pressed time that does not read says nothing of when.
func (p press) at(ask *service.LogAnchor) *service.LogAnchor {
	if p.act == nil {
		return ask
	}
	pressed, err := time.Parse(protocol.LogTimeLayout, p.act.At)
	if err != nil {
		pressed = time.Time{}
	}
	return &service.LogAnchor{Station: p.station, Era: p.act.Era, ID: p.act.Row, Pressed: pressed}
}

// judgedByLoad reports whether the load a press names, by epoch, is all that says
// whether its bin is still the one the person saw: an act's that names one. Core
// may have counted strokes made after it, so what the bin holds now says nothing.
func (p press) judgedByLoad(epoch int64) bool { return p.act != nil && epoch != 0 }

// taken closes an act as taken on tx, the door's own transaction, with the ask's
// body for its answer and the number its seat is told as of row asOf (nil: the
// act's own), told nil for none. Nothing for an ask.
func (p press) taken(tx *sql.Tx, body any, told *int, asOf *service.LogAnchor) error {
	if p.act == nil {
		return nil
	}
	o := acts.Outcome{Body: body, Count: told, AsOfEra: p.act.Era, AsOf: p.act.Row}
	if asOf != nil {
		o.AsOfEra, o.AsOf = asOf.Era, asOf.ID
	}
	return p.close(tx, o)
}

// ActDoors is every kind of act Core runs, by its ask's kind.
// PIN: TestWindowActs_ALoad
func (d *Doors) ActDoors() map[string]acts.Door {
	return map[string]acts.Door{
		protocol.AskBinLoad: d.receiving(dispatch.TapLoad, actDoor(d,
			func(req *protocol.BinLoadRequest) (bin, epoch *int64) { return &req.BinID, &req.Epoch },
			func(p press, req protocol.BinLoadRequest) asks.Result { return d.binLoad(p, req, false) })),
		protocol.AskBinClear: d.receiving(dispatch.TapClear, actDoor(d,
			func(req *protocol.BinClearRequest) (bin, epoch *int64) { return &req.BinID, &req.Epoch },
			func(p press, req protocol.BinClearRequest) asks.Result { return d.binClear(p, req, false) })),
		protocol.AskBinCount: actDoor(d,
			func(req *protocol.BinCountRequest) (bin, epoch *int64) { return &req.BinID, &req.Epoch }, d.binCount),
		protocol.AskClearHome: actDoor(d,
			func(req *protocol.ClearHomeRequest) (bin, epoch *int64) { return &req.BinID, &req.Epoch }, d.clearHome),
		protocol.AskQualityHold: actDoor(d,
			func(req *protocol.QualityHoldRequest) (bin, epoch *int64) { return &req.BinID, &req.Epoch }, d.binQualityHold),
		// What came to the loader since is the request's own to judge.
		protocol.AskLoaderRetrieve: actDoor(d,
			func(*protocol.LoaderRetrieveRequest) (bin, epoch *int64) { return nil, nil }, d.loaderRetrieve),
		protocol.AskBinPush: actDoor(d,
			func(req *protocol.BinPushRequest) (bin, epoch *int64) { return &req.BinID, &req.Epoch },
			func(p press, req protocol.BinPushRequest) asks.Result { return d.binPush(p, req, false) }),
	}
}

// actDoor is a door's body as an act's door: names is where its request names
// the bin and the load, which judged sets, nil for a request that is on none.
func actDoor[T any](d *Doors, names func(*T) (bin, epoch *int64), body func(press, T) asks.Result) acts.Door {
	return func(a acts.Act, close acts.Close) asks.Result {
		return askDoor(a.Ask, errText, func(req T) asks.Result {
			bin, epoch := names(&req)
			if no := d.judged(a, bin, epoch); no != nil {
				return *no
			}
			return body(press{station: a.Station, act: &a, close: close}, req)
		})
	}
}

// judged is why a is not run, nil where it is. One behind an act that was not
// taken is refused with it, for the person pressed it on what that one was to
// leave (acts.Runner looks past one it rests nothing on); behind one that was, it
// is judged on the load that one left the bin on, and behind none on the load it
// names.
// One whose node a robot has brought another bin to since the person looked is
// refused: what stands there may bear the same names.
// PIN: TestWindowActs_ALoad
func (d *Doors) judged(a acts.Act, bin, epoch *int64) *asks.Result {
	no := func(res asks.Result) *asks.Result { return &res }
	if bin != nil && *bin == 0 {
		*bin = a.Bin
	}
	switch b := a.Before; {
	case b == nil:
	case !b.Taken && b.Why != "":
		return no(d.refuseAt(a.Node, http.StatusConflict, "the press before this one was not taken: "+b.Why))
	case !b.Taken:
		return no(d.refuseAt(a.Node, http.StatusConflict, "the press before this one was not taken — nothing was done"))
	case bin != nil && b.Bin == *bin && b.Epoch != 0:
		*epoch = b.Epoch
	}
	if bin == nil || a.Placed == 0 || *bin == 0 {
		return nil
	}
	came := false
	node, err := d.engine.NodeService().GetByDotName(a.Node)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // the body says so
	}
	if err == nil {
		came, err = d.engine.BinService().AnotherBroughtSince(node.ID, *bin, a.Placed)
	}
	if err != nil {
		return no(d.couldNotAt(a.Node, "read what came to "+a.Node, err))
	}
	if came {
		return no(d.refuseAt(a.Node, http.StatusConflict, fmt.Sprintf("a robot brought another bin to %s since you looked — nothing was done", a.Node)))
	}
	return nil
}

// received is the delivery p is the receipt of: none for an ask, whose station
// sends its own (protocol.OrderReceipt).
func (d *Doors) received(p press, tap dispatch.Tap, nodeID, binID int64) (dispatch.Delivery, error) {
	if p.act == nil {
		return dispatch.Delivery{}, nil
	}
	return d.engine.Dispatcher().DeliveryAt(tap, p.station, nodeID, binID)
}

// receiving is door for a press that is the receipt of the delivery that brought
// its bin (received): one that is refused has received it all the same, by
// itself, and one whose receipt could not be written is tried again.
// PIN: TestWindowActs_ThePressIsTheReceipt
func (d *Doors) receiving(tap dispatch.Tap, door acts.Door) acts.Door {
	return func(a acts.Act, close acts.Close) asks.Result {
		res := door(a, close)
		if res.Status < http.StatusBadRequest || res.Status >= http.StatusInternalServerError {
			return res
		}
		node, err := d.engine.NodeService().GetByDotName(a.Node)
		if errors.Is(err, sql.ErrNoRows) {
			return res
		}
		if err == nil {
			err = d.receive(a, tap, node.ID)
		}
		if err != nil {
			return d.couldNotAt(a.Node, "receive the delivery at "+a.Node, err)
		}
		return res
	}
}

func (d *Doors) receive(a acts.Act, tap dispatch.Tap, nodeID int64) error {
	del, err := d.engine.Dispatcher().DeliveryAt(tap, a.Station, nodeID, a.Bin)
	if err != nil {
		return err
	}
	return d.engine.Dispatcher().Receive(del)
}
