package protocol

// Typed step, node and actor constants. Every value here is stored or sent,
// so a string value should not change; the dispatch decision paths compare
// these rather than raw "pickup" or "retrieve" literals.

// StepType names a leg in a reshuffle plan (dispatch.ReshuffleStep.StepType),
// a named type so callers can switch over it exhaustively. Values are stable
// identifiers, not display text.
type StepType string

const (
	StepUnbury   StepType = "unbury"   // lift a blocking bin out of a lane
	StepRetrieve StepType = "retrieve" // fetch the target bin
)

// Step action constants name the coarse leg kind on a ComplexOrderStep /
// dispatch.resolvedStep (the "action" field): pickup, dropoff, or wait.
//
// They are untyped string constants: ComplexOrderStep.Action is a plain
// string on the wire and at many sites, and a named type would retype that
// field across Edge and Core.
const (
	ActionPickup  = "pickup"
	ActionDropoff = "dropoff"
	ActionWait    = "wait"
)

// Node class codes: the NodeTypeCode field on a node, compared as a plain
// string across the node model (Core's store, dispatch and www; the Edge's
// style sync), hence untyped. Stored; the values should not change.
const (
	NodeClassNGRP = "NGRP" // synthetic parent grouping lanes / direct nodes
	NodeClassLANE = "LANE" // depth-ordered slot lane
	NodeClassSTOR = "STOR" // standalone storage node (store-order destination type)
)

// The refusals a line's legs meet when they name the wrong kind of node,
// spelled once for Core's loader save and plan and the Edge's claim save. A
// need that names a lane searches that lane only and misses a bin in a
// sibling lane; a lane cannot answer for the one spot a robot waits at; a
// kanban holds empties, so a full can be taken from it but not put back.
// Where Core picks (a claim's legs other than staging, a routing row, a
// recipe's routing, an order the API asks for, a containment destination),
// a line names a group or a node in no group: not a member, which the lane
// gate and the group resolver move off, nor a name Core's node list lacks.
// A staging spot, a keep-staged spot and a cell's own positions name the node.
const (
	MsgLaneIsNotASource      = "a lane is not a source; name its group"
	MsgLaneIsNotADestination = "a lane is not a destination; name its group"
	MsgLaneIsNotAStagingNode = "a lane is not a staging node; name the spot a robot waits at"
	MsgFullsFromAKanban      = "an unloader's fulls cannot come from a kanban"
	MsgMemberIsCoresToPick   = "a member of a node group is Core's to pick; name its group"
	MsgNotInCoresNodeList    = "Core's node list has no node of that name (a slot inside a lane is never in it); name a node group, or a node in no group"
)

// AuditActorUI is the audit-trail actor recorded for web-UI-initiated actions
// (the "ui" source in AuditService.Append / audit rows).
const AuditActorUI = "ui"

// ActorCoreLifecycle is UOPAdjustment.Actor on an adjustment Core generated
// from a carrier's lifecycle rather than from a person declaring a number:
// the generation announcement in BinManifestService.bumpEpoch on the resets
// nobody stands at (a press finishing a carrier, a release, a dispatch
// claim), a late draw's count (AnnounceLateDrawTx), and every copy of a
// correction at a seat several stations claim, so it binds nobody (service
// announceLifecycle). bumpEpoch's caller picks it through the Declarer it
// passes.
const ActorCoreLifecycle = "core"

// IsLifecycleActor reports whether a UOPAdjustment came from Core's own
// bookkeeping rather than from a person. It decides whether the Edge binds
// an unbound slot from the adjustment, a repair for a carrier delivered but
// never bound, meant for a person acting deliberately: a produce finalize's
// announcement often arrives after a robot has taken the carrier away, and
// binding then charges ticks to a carrier that has left. Unattributed counts
// as lifecycle, the safe answer (the slot is left alone and the carrier binds
// on delivery); every human door resolves an actor (www resolveActor). Any
// other non-empty actor is a person: the cycle-count door carries a username.
// PIN: TestIsLifecycleActor_ClassifiesEveryActorThatTravels
func IsLifecycleActor(actor string) bool {
	return actor == "" || actor == ActorCoreLifecycle
}

// Declarer is the sending half of the distinction IsLifecycleActor reads: who
// a carrier-reset announcement is from, chosen where the reset happens. It
// is not the audit actor: a release is audited to the person who pressed the
// button and still announces lifecycle, because binding an empty slot to a
// departing carrier is what the Edge's guard stops. A type, so the mapping to
// the wire is in one place (Actor) and a caller cannot invent a third value;
// its zero value is DeclaredByLifecycle, the answer that leaves a slot alone.
// Core also reads it to judge a payload a carrier's bin types exclude
// (service.judgeBinTypeCarriesPayload): a person's declaration is refused,
// Core's own bookkeeping is accepted and flagged.
// PIN: TestDeclarer_ZeroValueIsTheSafeAnswer
type Declarer uint8

const (
	// DeclaredByLifecycle: Core's own bookkeeping ended a carrier's generation
	// — a produce finalize, a release, a dispatch claim. The Edge does not bind
	// an empty slot from one of these.
	DeclaredByLifecycle Declarer = iota
	// DeclaredByPerson: somebody at an admin door declared what this carrier
	// now holds. The Edge binds an empty slot from one of these, through the
	// repair path and its mid-swap guards.
	DeclaredByPerson
)

// Actor is the wire value for this declarer — the string that goes in
// UOPAdjustment.Actor and that IsLifecycleActor reads on the far side.
func (d Declarer) Actor() string {
	if d == DeclaredByPerson {
		return AuditActorUI
	}
	return ActorCoreLifecycle
}
