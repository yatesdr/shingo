package dispatch

import (
	"log"

	"shingocore/scenerow"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// RobotSpotReader is the spot a robot stands at, or has not yet left for another
// point: nil when Core cannot say. Wired by the engine, which has the poll and
// the one rule that turns a reported point into a spot.
type RobotSpotReader func(vehicleID string) *nodes.Node

// SetRobotSpotReader wires it, before the engine starts. Unwired, no order
// drives out first.
func (d *Dispatcher) SetRobotSpotReader(at RobotSpotReader) { d.robotSpot = at }

// outFirst is the mark an order that only sets a bin down drives to before its
// drop: one the drop is entered from, while its robot still stands at the drop.
// The fleet plans from the robot's last finished task, the lift at that very
// spot, so an order straight back to it should get an empty way and no command.
// "" is the drop alone: the robot is elsewhere, or Core cannot say, or the map
// names no such mark.
// PIN: TestBinHome_ARobotStillAtTheSpotIsSentOutFirst
func (d *Dispatcher) outFirst(order *orders.Order, drop *nodes.Node) string {
	if order.SourceIntent != SourceIntentOnDeck || d.robotSpot == nil {
		return ""
	}
	if at := d.robotSpot(order.RobotID); at == nil || at.ID != drop.ID {
		return ""
	}
	scene, err := scenerow.Load(d.db)
	if err != nil {
		log.Printf("dispatch: order %d: the map did not read, its drop goes alone: %v", order.ID, err)
		return ""
	}
	return scene.EnteredFrom(drop.Name)
}
