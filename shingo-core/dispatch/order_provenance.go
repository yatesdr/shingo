package dispatch

import (
	"log"
	"slices"

	"github.com/google/uuid"

	"shingo/protocol"
	"shingocore/store/orders"
)

// SourceIntent is the Stage-4 data home for the sourcing reads that used to
// branch on OrderType — an empty carrier's intent (retrieve_empty's), move's
// node-local sourcing, and the empty-payload guard's exemptions. A height the
// empty is wanted at is no intent: it is the order's want (orders.want,
// ground rule 4). It is set ONCE at intake (the label→data carve-out, via
// SourceIntentForType) and read downstream as data by the source finder and the
// scanner. Stored as a plain string column.
const (
	SourceIntentFull  = ""      // retrieve: a payload-matched FULL bin (the default)
	SourceIntentEmpty = "empty" // retrieve_empty: an empty compatible carrier
	SourceIntentLocal = "local" // move: the bin AT a concrete source node (node-local)
	// SourceIntentOnDeck is the carried-bin recovery: the bin is already on the
	// pinned robot's deck, so there is nothing to source and nothing to pick
	// up. It is the one intent that changes the PLAN rather than the search —
	// the order is a single unload — and the one that names a vehicle.
	SourceIntentOnDeck = "on_deck"
)

// plainFamily is the plain order types: one transport each, planned by
// planTransport. The one list the planner registers (NewPlanningService), the
// decide-ahead set is built from, and the coordinated tripwire checks
// (AssertSimpleNotCoordinated); SourceIntentForType names an intent for each.
var plainFamily = []protocol.OrderType{
	OrderTypeRetrieve, OrderTypeRetrieveEmpty, OrderTypeMove,
}

// SourceIntentForType maps an order's type to its sourcing intent. It is called
// only at intake, where reading the type to stamp the data field is the legitimate
// label→data conversion (a forbidigo carve-out in .golangci.yml); downstream
// readers key on order.SourceIntent, not the type.
//
// One arm per plain type (plainFamily), and no default: a type added to the
// family without an arm here should fail the pin, not go quietly to the full
// finder. Every other type (complex, sourced per leg; an unknown one, which
// intake refuses) is full, the direction that keeps the scanner's payload guard.
// PIN: TestPlainFamily_EveryTypeHasItsIntentAndItsPlanner
func SourceIntentForType(t protocol.OrderType) string {
	switch t {
	case OrderTypeRetrieve:
		return SourceIntentFull
	case OrderTypeRetrieveEmpty:
		return SourceIntentEmpty
	case OrderTypeMove:
		return SourceIntentLocal
	}
	return SourceIntentFull
}

// SourcesEmpty is the one test of whether an intent sources an empty carrier:
// retrieve_empty's, whatever height its want states. Every sourcing reader asks
// this, so a pull of tops & bottoms plans, gates, dispatches, picks its robot
// group and replays from the queue as the empty it is.
func SourcesEmpty(intent string) bool {
	return intent == SourceIntentEmpty
}

// carrierPullIntent is the sourcing intent of a Core-authored carrier pull
// (CoreAskSpec, ReplenishRequest), the one place such a pull's stated type is
// read: an empty's or a full's intent, and ok false for any other type, which no
// Core ask may be. Every branch after it keys on the intent.
func carrierPullIntent(t protocol.OrderType) (string, bool) {
	switch t {
	case OrderTypeRetrieveEmpty, OrderTypeRetrieve:
		return SourceIntentForType(t), true
	}
	return "", false
}

// classifyInboundOrigin is the intake half of the demand grain: it turns what an
// Edge said about an order's origin into the (origin_id, origin_class) pair Core
// stores. Called at the two intake sites, CreateInboundOrder and
// HandleComplexOrderRequest; derivative orders inherit the parent's pair. An id
// that parses: attached. No id and class no_demand: no_demand (the Edge stamped
// it where the answer was known). Anything else: orphan, including an older
// Edge that sends no origin, since guessing no_demand would hide real losses.
// A malformed id does not fail the order (origin_id is a UUID column): it lands
// orphan with a loud log, since the order is worth more than its attribution.
func classifyInboundOrigin(originID, originClass, station, orderUUID string) (string, string) {
	if originID != "" {
		if _, err := uuid.Parse(originID); err != nil {
			log.Printf("dispatch: MALFORMED origin_id %q on order %s from station=%s: %v — "+
				"order created as an ORPHAN rather than rejected; some mint site is not using uuid",
				originID, orderUUID, station, err)
			return "", protocol.OriginClassOrphan
		}
		return originID, protocol.OriginClassAttached
	}
	switch originClass {
	case protocol.OriginClassNoDemand:
		return "", protocol.OriginClassNoDemand
	case "", protocol.OriginClassOrphan, protocol.OriginClassAttached:
		// "" is the old-Edge / unstated case. `attached` with no id is a
		// contradiction the sender got wrong; it has nothing to attach TO, so
		// it is exactly what orphan describes.
		return "", protocol.OriginClassOrphan
	default:
		log.Printf("dispatch: UNKNOWN origin_class %q on order %s from station=%s — "+
			"order created as an ORPHAN; origin_class is a closed enum (see protocol.OriginClass*)",
			originClass, orderUUID, station)
		return "", protocol.OriginClassOrphan
	}
}

// IsCoordinated reports whether an order carries an Edge-authored coordinated
// (multi-leg) plan: a complex, changeover or swap order rather than a plain
// single transport. Dispatch branches on it, not on the type label. The signal
// is the order.Coordinated column, stamped at intake: a plain order and a
// coordinated leg can be byte-identical plans, so only provenance separates
// them. A plain order owns one bin and waits at both ends; an order is
// coordinated when resolving a conflict needs a second leg to move another bin.
func IsCoordinated(order *orders.Order) bool {
	return order.Coordinated
}

// AssertSimpleNotCoordinated is the tripwire on the dispatch discriminator: a
// plain-class order must never be classified coordinated, or it would be routed
// to the coordinated tail. It keys on order.Coordinated, not StepsJSON (a plain
// order may carry a plan), and fails loudly. Its OrderType read is an
// assertion, not control flow (a forbidigo carve-out).
func AssertSimpleNotCoordinated(order *orders.Order) {
	if order.Coordinated && slices.Contains(plainFamily, order.OrderType) {
		log.Printf("CONSTRUCTION BUG: plain-family order %d (%s) is stamped coordinated — "+
			"the dispatch discriminator (IsCoordinated) will route it to the coordinated tail "+
			"(role gate + complex reserve/confirm). Fix the intake stamp.", order.ID, order.OrderType)
	}
}
