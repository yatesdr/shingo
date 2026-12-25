// hand_move.go: a bin a person moves with a robot whose controls they took. No
// block reports it and no order's robot carried it, so it is followed from the
// robot's own readings, robot by robot, on the poll:
//
//   - The lift: the deck reads empty on a spot where Core shows one bin, a
//     person at the controls, and then reads loaded. It is remembered and
//     nothing is written: until the bin is down again its old spot is the best
//     Core knows. No robot is sent for it meanwhile (issueSetDownReturn).
//   - The set-down: a person's only when one has the controls in the last loaded
//     reading; else the fleet's order set the bin down, and that is the order's
//     to book. The bin is booked where it came down (service.SetDownByHand), and
//     an order that claims it keeps it and is left alone. A trip that waits to
//     take it off a loader's window ends in the same transaction.
//
// Both ends are read off the last reading before the deck changed: people give
// the controls back within seconds. The memory ends at the set-down, after
// strandedSweepWindow, and with the process. What cannot be followed: a lift
// away from a spot, a fork truck, a bin pushed by hand.
// PIN: TestHandMove_ALiftIsRememberedOnlyWhereOneBinStands
// PIN: TestHandMove_EachPlaceItComesDown
// PIN: TestHandMove_EndsTheWaitingWindowTrip
// PIN: TestHandMove_ReadsTheDatabaseOnlyAtADeckChange

package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"shingo/protocol/clock"
	"shingo/shared/planttime"
	"shingocore/dispatch"
	"shingocore/domain"
	"shingocore/fleet"
	"shingocore/service"
	"shingocore/store/bins"
	"shingocore/store/nodes"
)

// deckReading is a robot's last reading with its deck at rest.
type deckReading struct {
	dropObservation
	// Held: a person had the controls.
	Held bool
	// Loaded: the deck had something on it.
	Loaded bool
}

// handLift is a bin a person lifted off its spot and has not set down.
type handLift struct {
	BinID    int64
	NodeID   int64
	NodeName string
	At       time.Time
}

// watchDecks is the robot poll's read of the decks, on a poll in which some
// robot's status changed: a person's lifts and set-downs, then the bins riding a
// deck.
func (e *Engine) watchDecks() {
	e.followHandMoves()
	e.sweepCarriedBins()
}

// followHandMoves reads every connected robot's deck once a poll, from memory;
// the database is read only when a deck went up with a person at the controls,
// or came down with a bin such a person had lifted. A robot that does not know
// where it stands is not read: a restart lowers the deck, and its first reading
// with a place is the set-down's.
func (e *Engine) followHandMoves() {
	now := clock.Now().UTC()
	jitter := moveJitter(math.Float64frombits(e.rowScale.Load()))
	for _, r := range e.GetAllCachedRobots() {
		if !r.Connected || placeless(r) {
			continue
		}
		was, is, turned := e.readDeck(r, now, jitter)
		if !turned {
			continue
		}
		// Silent for longer, the robot may have done it anywhere.
		heard := now.Sub(was.At) <= e.deckWitnessRecency()
		switch {
		case !is.Loaded:
			if was.Held {
				e.handSetDown(is.dropObservation, heard)
			}
			e.forgetHandLift(r.VehicleID)
		case was.Held && heard:
			e.rememberHandLift(r, was.CurrentStation)
		}
	}
}

// readDeck files r's deck reading and is the one before it, with turned true
// when the deck went up or came down between the two. A deck on its way is no
// reading, but it says whether the robot still stands under the bin: a spot it
// has left is not where it lifts, so an empty reading loses its name.
func (e *Engine) readDeck(r fleet.RobotStatus, now time.Time, jitter float64) (was, is deckReading, turned bool) {
	loaded, certain := service.RobotCarryingBin(r)
	e.dropObsMu.Lock()
	defer e.dropObsMu.Unlock()
	was, seen := e.deckReads[r.VehicleID]
	if !certain {
		if seen && !was.Loaded && r.CurrentStation != was.CurrentStation && !was.standsAt(r, jitter) {
			was.CurrentStation = ""
			e.deckReads[r.VehicleID] = was
		}
		return was, was, false
	}
	if e.deckReads == nil {
		e.deckReads = map[string]deckReading{}
	}
	is = deckReading{observeDrop(r.VehicleID, r, now), r.HeldByPerson(), loaded}
	e.deckReads[r.VehicleID] = is
	return was, is, seen && is.Loaded != was.Loaded
}

// rememberHandLift remembers the bin a person has just lifted with r at the
// point the last empty reading named: the one bin Core shows on that spot. The
// first loaded reading may name no spot, the robot being off already, but not
// another one. A bin its order's robot has on its deck, or one another robot has
// lifted by hand, is not it.
func (e *Engine) rememberHandLift(r fleet.RobotStatus, point string) {
	node := service.ResolveReportedPoint(e.NodeService(), point)
	if node == nil {
		return
	}
	if r.CurrentStation != point {
		if now := service.ResolveReportedPoint(e.NodeService(), r.CurrentStation); now != nil && now.ID != node.ID {
			return
		}
	}
	standing, err := e.db.ListBinsByNode(node.ID)
	if err != nil {
		e.logFn("engine: hand move: %s lifted at %s, and what stands there could not be read: %v", r.VehicleID, node.Name, err)
		return
	}
	if len(standing) != 1 || e.onItsOrdersRobot(standing[0], r.VehicleID) {
		return
	}
	if _, lifted := e.liftedByHand(standing[0].ID); lifted {
		return
	}
	e.dropObsMu.Lock()
	if e.handLifts == nil {
		e.handLifts = map[string]handLift{}
	}
	e.handLifts[r.VehicleID] = handLift{BinID: standing[0].ID, NodeID: node.ID, NodeName: node.Name, At: clock.Now().UTC()}
	e.dropObsMu.Unlock()
	e.logFn("engine: hand move: a person lifted bin %d at %s with %s; its record waits for the set-down",
		standing[0].ID, node.Name, r.VehicleID)
}

// onItsOrdersRobot: the bin is claimed by an order whose robot is another one,
// with something on its deck. Its lift is only not booked yet.
func (e *Engine) onItsOrdersRobot(bin *bins.Bin, robotID string) bool {
	if bin.ClaimedBy == nil {
		return false
	}
	ord, err := e.db.GetOrder(*bin.ClaimedBy)
	if err != nil || ord == nil || ord.RobotID == "" || ord.RobotID == robotID {
		return false
	}
	robot, ok := e.GetCachedRobotStatus(ord.RobotID)
	carrying, certain := service.RobotCarryingBin(robot)
	return ok && certain && carrying
}

// liftedByHand is the lift a bin is in the air from, while one is remembered. A
// reader that will act on where the bin stands asks this first and reads the
// bin after: the set-down is booked before its lift is forgotten.
func (e *Engine) liftedByHand(binID int64) (handLift, bool) {
	e.dropObsMu.Lock()
	defer e.dropObsMu.Unlock()
	for _, l := range e.handLifts {
		if l.BinID == binID && clock.Now().UTC().Sub(l.At) <= e.strandedSweepWindow() {
			return l, true
		}
	}
	return handLift{}, false
}

func (e *Engine) forgetHandLift(robotID string) {
	e.dropObsMu.Lock()
	delete(e.handLifts, robotID)
	e.dropObsMu.Unlock()
}

// handSetDown books the bin a person had lifted with down's robot where its
// deck came down: nothing on the spot it was lifted from, on another spot Core
// shows free there, and lost anywhere else. heard is false when the robot was
// silent too long before it for its place to be the bin's.
//
// A trip out of the bin's window that was written, or given a robot, while this
// looked undoes the first try, and the second reads the bin again: the robot's
// order claims it by then.
func (e *Engine) handSetDown(down dropObservation, heard bool) {
	e.dropObsMu.Lock()
	lift, ok := e.handLifts[down.RobotID]
	e.dropObsMu.Unlock()
	if !ok || down.At.Sub(lift.At) > e.strandedSweepWindow() {
		return
	}
	err := e.bookSetDown(lift, down, heard)
	var taken *dispatch.TripTakenError
	if errors.As(err, &taken) || errors.Is(err, dispatch.ErrCartChanged) {
		err = e.bookSetDown(lift, down, heard)
	}
	if err != nil {
		e.logFn("engine: hand move: %v; Core still shows it at %s", err, lift.NodeName)
	}
}

// bookSetDown is one try of handSetDown. A bin booked elsewhere since its lift is
// not touched.
func (e *Engine) bookSetDown(lift handLift, down dropObservation, heard bool) error {
	bin, err := e.BinService().GetBin(lift.BinID)
	if err != nil || bin == nil || bin.NodeID == nil || *bin.NodeID != lift.NodeID {
		return err
	}
	var to *nodes.Node
	if heard {
		to = service.ResolveReportedPoint(e.NodeService(), down.CurrentStation)
	}
	if to != nil && to.ID == lift.NodeID {
		return nil
	}
	d := service.HandSetDown{BinID: bin.ID, From: lift.NodeID}
	where := "at no known spot"
	if !heard {
		where = "while Core heard nothing from its robot"
	}
	if to != nil {
		d.To, d.Staged = to.ID, e.resolveNodeStaging(to)
		where = "at " + to.Name + ", where Core shows another bin"
		d.Moved = fmt.Sprintf("bin %s was moved by hand to %s (from %s, %s)", bin.Label, to.Name, lift.NodeName, down.RobotID)
	}
	d.Lost = fmt.Sprintf("bin %s was moved by hand and set down %s (from %s, %s)", bin.Label, where, lift.NodeName, down.RobotID)
	d.Note = strandedNote(down.RobotID, down.status(), true, fmt.Sprintf("set down by hand %s; %s; lifted at %s",
		where, planttime.InSentence(down.At, e.plantZone), lift.NodeName))
	tell := func() {}
	if bin.ClaimedBy != nil {
		d.Holder = *bin.ClaimedBy
		d.OwnDrop = to != nil && e.isLastDrop(d.Holder, bin.ID, to)
	} else {
		window, err := e.db.LoaderWindowRules(lift.NodeID)
		if err != nil {
			return err
		}
		if window != nil {
			d.EndTrips = func(tx *sql.Tx) (err error) {
				_, tell, err = e.dispatcher.EndWaitingTripsTx(tx, lift.NodeID, bin.ID,
					fmt.Sprintf("bin %s was moved by hand off %s (%s)", bin.Label, lift.NodeName, down.RobotID))
				return err
			}
		}
	}
	result, err := e.binService.SetDownByHand(d)
	if err != nil || result == service.SetDownStale {
		return err
	}
	tell()
	action, said := BinActionMoved, d.Moved
	if result == service.SetDownLost {
		// Off its spot and nowhere, as an evicted record is: CMS books no
		// transfer for it.
		action, said = BinActionEvicted, d.Note
		if to, err = e.db.GetNodeByName(domain.TransitNodeName); err != nil {
			e.logFn("engine: hand move: resolve %s for bin %d's history: %v", domain.TransitNodeName, bin.ID, err)
			return nil
		}
	}
	e.logFn("engine: hand move: bin %d: %s", bin.ID, said)
	e.Events.Emit(Event{Type: EventBinUpdated, Payload: BinUpdatedEvent{
		Action:      action,
		BinID:       bin.ID,
		PayloadCode: bin.PayloadCode,
		FromNodeID:  lift.NodeID,
		ToNodeID:    to.ID,
		NodeID:      to.ID,
		RobotID:     down.RobotID,
	}})
	return nil
}

// isLastDrop: node is where the order's plan sets this bin down last.
func (e *Engine) isLastDrop(orderID, binID int64, node *nodes.Node) bool {
	ord, err := e.db.GetOrder(orderID)
	if err != nil || ord == nil {
		return false
	}
	for _, c := range ord.FinalDrops() {
		if c.BinID == binID {
			drop, err := e.db.GetNodeByDotName(domain.StepNode(ord, *c.DropStep))
			return err == nil && drop != nil && drop.ID == node.ID
		}
	}
	return false
}

// foundByItsLift is the bin a person's set-down left lost and the order's robot
// has now lifted at location, where its plan lifts it: it stood at its spot all
// along, too far off for the robot to name it. It is lost no longer: it is on
// the robot, as a lifted bin is. ok is false when there is none.
// PIN: TestHandMove_ItsOrdersLiftFindsALostBin
func (e *Engine) foundByItsLift(order *domain.Order, location string) (bin *bins.Bin, step int, ok bool) {
	for _, c := range order.Carts {
		if c.PickStep == nil || strings.TrimSpace(domain.StepNode(order, *c.PickStep)) != strings.TrimSpace(location) {
			continue
		}
		bin, err := e.db.GetBin(c.BinID)
		if err == nil && bin.LostByHand && bin.ClaimedBy != nil && *bin.ClaimedBy == order.ID {
			if err := e.binService.ClearAnomaly(bin.ID); err != nil {
				e.logFn("engine: hand move: order %d lifted lost bin %d at %s: %v", order.ID, bin.ID, location, err)
				return nil, 0, false
			}
			return bin, *c.PickStep, true
		}
	}
	return nil, 0, false
}
