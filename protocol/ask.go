package protocol

import (
	"encoding/json"
	"strings"
	"time"
)

// ask.go — the ask pair: an Edge-to-Core question that wants an answer, on the
// order topics (Edge outbox to shingo.orders, Core outbox to shingo.dispatch):
// a write a person waits on, or a read computed at the moment of a decision.
// SubjectEdgeAsk carries an EdgeAsk; SubjectEdgeAnswer carries an EdgeAnswer,
// a reply (NewDataReply) whose CorID is the ask's envelope ID. A question
// expires AskTTL after its birth, and Core answers a late one with
// AnswerExpired, doing nothing; a press (AskIsPress) is kept until Core answers.
// An answer never expires. An Edge asks a kind while Core's last heartbeat ack
// names it (EdgeHeartbeatAck.Asks), so Core deploys first.
// docs/wire-protocol.md (EdgeAsk, EdgeAnswer) holds the contract.
// PIN: TestAskSubjects_TTLs

const (
	// SubjectEdgeAsk — Edge → Core: an EdgeAsk.
	SubjectEdgeAsk = "edge.ask"
	// SubjectEdgeAnswer — Core → Edge: an EdgeAnswer, a reply to one ask.
	SubjectEdgeAnswer = "edge.answer"
)

// AskTTL is how long a question stays answerable: long enough to cross a broker
// hiccup, short enough that a tile waiting on it ends while the person who
// tapped is still there. A press takes it only at a Core that would act on a
// late one (EdgeHeartbeatAck.KeepPresses).
const AskTTL = 25 * time.Second

// The ask kinds Core answers, each with its request body and its answer body
// (door_bodies.go). Core answers each through its door body (shingo-core
// www.Doors).
const (
	AskBinLoad       = "bin.load"         // BinLoadRequest → BinLoadResponse
	AskBinPush       = "bin.push"         // the bin hold's release: BinPushRequest → BinPushResponse
	AskBinCount      = "bin.count"        // BinCountRequest → BinCountResponse
	AskBinClear      = "bin.clear"        // BinClearRequest → BinClearResponse
	AskQualityHold   = "bin.quality_hold" // QualityHoldRequest → {"ok": true}
	AskClearHome     = "clear_home"       // ClearHomeRequest → ClearHomeResponse
	AskPreflight     = "preflight"        // PreflightRequest → PreflightResponse
	AskReleasePoints = "release_points"   // ReleasePointsRequest → ReleasePointsResponse
	AskHeldPartials  = "held_partials"    // HeldPartialsRequest → []HeldPartial
	// AskReseat: ReseatRequest → ReseatAnswer. Core re-announces the carrier at
	// the node through the landing verb (a transit.bin_landed to the asking
	// station under a fresh placement stamp, on Core's outbox ahead of the
	// answer) and answers whether one stands there; a cart the landing's rule
	// does not address to the asker is refused. Kept for Edges that do not
	// ask AskSeatRepair.
	AskReseat = "reseat"
	// AskSeatRepair: SeatRepairRequest → SeatRepairAnswer. The seat repair: the
	// asker names its seat's node and what the seat held (SeatSaw), and Core
	// answers with the cart at the node, under a row lock on it. A cart the
	// landing's rule addresses to the asker goes as a landing carrying the
	// stamp of the placement that put it there, never a fresh one, naming what
	// the seat held (BinLanded.Repair), on Core's outbox ahead of the answer;
	// another station's cart is answered NotYours and sent nowhere. An Edge
	// asks it only of a Core whose ack names it, so an older Core is never
	// asked and an older Edge never gets a repair's landing.
	AskSeatRepair = "seat.repair"
	// AskLoaderRetrieve: carriers asked for at a loader or an unloader, empties
	// or fulls (LoaderRetrieveRequest.Direction), by a person or by a release
	// (Origin); Core sizes and places them (dispatch.ReplenishLoader,
	// plan.LoaderWindows) and authors the orders.
	AskLoaderRetrieve = "loader.retrieve" // LoaderRetrieveRequest → LoaderRetrieveResponse
	// AskPartCreate: a part Core does not have, made at a station's changeover
	// picker; Core creates it through the checks every create runs and answers
	// with its catalog row and carrier rows.
	AskPartCreate = "part.create" // PartCreateRequest → PartCreateResponse
	// AskChangeoverLook: a changeover START's question, ChangeoverAsk →
	// ChangeoverOrders: what Core would do with each of the station's orders
	// still bringing a bin to the changeover's nodes. It writes nothing.
	AskChangeoverLook = "changeover.look"
	// AskChangeoverAct: the act at CONFIRM, and at a changeover's CANCEL and
	// forced cutover, ChangeoverAsk → ChangeoverOrders: Core does it, on what
	// is true when the ask arrives, and answers what it did. A repeat is
	// answered with the first answer.
	AskChangeoverAct = "changeover.act"
	// AskSpareKeep: what a kept spot needs now, SpareKeepRequest →
	// SpareKeepResponse. Core decides it on its own rows and makes at most one
	// order: a retrieve to a bare spot, or the take-home of a bin that is not the
	// spare. Asked again it makes nothing twice, so an Edge may ask as often as
	// it likes.
	AskSpareKeep = "spare.keep"
)

// AskKinds is every kind Core answers, in a fixed order. Each side's census
// fences it.
// PIN: TestCensus_AskKinds
// PIN: TestAskKinds_EveryKindIsSentAndDeclared
// PIN: TestAskKinds_NamesEveryAskConst
func AskKinds() []string {
	return []string{AskBinLoad, AskBinPush, AskBinCount, AskBinClear, AskQualityHold, AskClearHome,
		AskPreflight, AskReleasePoints, AskHeldPartials, AskReseat, AskSeatRepair, AskLoaderRetrieve, AskPartCreate,
		AskChangeoverLook, AskChangeoverAct, AskSpareKeep}
}

// askIsPress says of every ask kind whether it is a press or a question. A
// press is what a person's button does to a bin: the station keeps it until
// Core takes it or refuses it, so it never expires and never dead-letters
// (OutboxPress). A question is what a screen, a decision or a person asks now.
// A kind belongs among the presses only when its door is safe against a copy
// that lands an hour late, which must_arrive.go asks of every row.
// PIN: TestAskKinds_EveryKindIsAPressOrAQuestion
// PIN: TestWindowPressDoors_ACopyThatLandsAnHourLate, TestQualityHoldDoor_ACopyThatLandsAnHourLate
// PIN: TestLoaderRetrieveDoor_ACopyThatLandsAnHourLate, TestClearHomeDoor_ACopyThatLandsAnHourLate
var askIsPress = map[string]bool{
	AskBinLoad:        true,
	AskBinPush:        true,
	AskBinCount:       true,
	AskBinClear:       true,
	AskQualityHold:    true,
	AskClearHome:      true,
	AskPreflight:      false,
	AskReleasePoints:  false,
	AskHeldPartials:   false,
	AskReseat:         false,
	AskSeatRepair:     false,
	AskLoaderRetrieve: true, // a person's; the push's and the release's go as questions
	AskPartCreate:     false,
	AskChangeoverLook: false,
	AskChangeoverAct:  false,
	AskSpareKeep:      false,
}

// AskIsPress reports whether kind is a press (askIsPress).
func AskIsPress(kind string) bool { return askIsPress[kind] }

// OutboxPress is the Edge's outbox key of a press it keeps: a row of its own in
// the must-arrive table, so its lack of an expiry (DataTTLFor) and of a dead
// letter (NeverDeadLetterKeys) are read there. On the wire a press is an ask
// like any other, on SubjectEdgeAsk.
const OutboxPress = "edge.ask.press"

// EdgeAsk is one question or one press. Body is the kind's request, encoded.
type EdgeAsk struct {
	Kind string          `json:"kind"`
	Body json.RawMessage `json:"body"`
}

// The answer's status, as the HTTP status code a door body (shingo-core
// www.Doors) answers with.
const (
	AnswerOK       = 200
	AnswerRefused  = 409
	AnswerBad      = 400
	AnswerNotFound = 404
	AnswerFailed   = 500
	// AnswerExpired: the ask reached Core after its ExpiresAt, and Core did
	// nothing.
	AnswerExpired = 408
	// AnswerUnknownKind: this Core does not answer the kind (an older Core
	// than the Edge's census); nothing was done.
	AnswerUnknownKind = 501
)

// EdgeAnswer is Core's answer to one ask. Sentence is what a person reads
// when Status is not AnswerOK. Body is the kind's response, encoded, when the
// door gives one. Rows are Core's current bins rows for the nodes the act
// touched, written into the Edge's table before the sentence is shown.
type EdgeAnswer struct {
	Kind     string          `json:"kind"`
	Status   int             `json:"status"`
	Sentence string          `json:"sentence,omitempty"`
	Body     json.RawMessage `json:"body,omitempty"`
	Rows     []NodeBinsRow   `json:"rows,omitempty"`
}

// OK reports whether the act was done.
func (a *EdgeAnswer) OK() bool { return a != nil && a.Status == AnswerOK }

// HeldPartialsRequest is the held-partials read's one parameter, as a body.
type HeldPartialsRequest struct {
	PayloadCode string `json:"payload_code"`
}

// ReseatRequest is the reseat ask's body: the node, as the asking station
// names it, whose carrier Core re-announces.
type ReseatRequest struct {
	Node string `json:"node"`
}

// ReseatAnswer is the reseat ask's answer body: the node asked about, and
// whether a carrier stands there. Landed true: its landing (BinLanded, with its
// count, epoch and a fresh placement stamp) left Core's outbox before this
// answer. Landed false: none stands there. An Edge that holds the ask leaves
// its seat's cart only while the seat still holds the cart the ask saw; an
// answer for an ask it does not hold (one sent before a restart) is dropped.
type ReseatAnswer struct {
	Node   string `json:"node"`
	Landed bool   `json:"landed"`
}

// SeatSaw is a seat as its Edge read it when it asked the seat repair
// (AskSeatRepair): its open cart (BinID), its closed cart (ClosedBinID, a
// produce cart a RELEASE shipped that has not left), each 0 for none, and the
// placement stamp of the landing it last bound (PlacedSeq, nil for none). Core
// echoes it on the repair's landing (BinLanded.Repair) and on its answer; the
// Edge applies either only while the seat still is what it saw, so a cart
// landed since keeps its seat.
type SeatSaw struct {
	BinID       int64  `json:"bin_id,omitempty"`
	ClosedBinID int64  `json:"closed_bin_id,omitempty"`
	PlacedSeq   *int64 `json:"placed_seq,omitempty"`
}

// Same reports whether s and o name the same seat state: the same carts and
// the same stamp, or both no stamp.
func (s SeatSaw) Same(o SeatSaw) bool {
	if s.BinID != o.BinID || s.ClosedBinID != o.ClosedBinID || (s.PlacedSeq == nil) != (o.PlacedSeq == nil) {
		return false
	}
	return s.PlacedSeq == nil || *s.PlacedSeq == *o.PlacedSeq
}

// SeatRepairRequest is the seat repair's body: the node, as the asking
// station names it, and what its seat there held.
type SeatRepairRequest struct {
	Node string  `json:"node"`
	Saw  SeatSaw `json:"saw"`
}

// SeatRepairAnswer is the seat repair's answer body: the node and what the
// ask saw, echoed, and what Core holds there. BinID is the cart standing at
// the node (0: none), sent to the asker as a landing ahead of this answer
// (BinLanded.Repair) unless the seat held it closed. NotYours: another
// station's cart, or no one's, so nothing was sent and the seat stays as it is.
// PlacedSeq is the stamp of the placement that made the state answered, the
// cart or none (its landing carries the same; 0: no such placement, or
// NotYours), what a leave on an answer of no cart is stamped with: the Edge
// tells it to the seats at the node (their told stamp); an older Edge ignores
// the key.
// PIN: TestSeatRepair_TheLandingCarriesThePlacementsStampAndNamesWhatTheSeatSaw, TestToldStamp_ARepairMovesItByItsStamp
type SeatRepairAnswer struct {
	Node      string  `json:"node"`
	Saw       SeatSaw `json:"saw"`
	BinID     int64   `json:"bin_id,omitempty"`
	NotYours  bool    `json:"not_yours,omitempty"`
	PlacedSeq int64   `json:"placed_seq,omitempty"`
}

// The values of LoaderRetrieveRequest.Direction: what each carrier is.
const (
	LoaderRetrieveEmpty = "empty" // an empty carrier, to a loader's window
	LoaderRetrieveFull  = "full"  // a full of the part, to an unloader's window
)

// The values of LoaderRetrieveRequest.Origin: who asks. A threshold is Core's
// own and never comes over the wire.
const (
	LoaderAskOperator  = "operator"   // a person: REQUEST at the loader, the manual retrieve page
	LoaderAskSideCycle = "side_cycle" // a release offered an unloader its parts (the U1; Payloads)
)

// LoaderRetrieveRequest is the AskLoaderRetrieve body: the loader
// (LoaderInfo.LoaderKey), what each carrier is (Direction), who asks (Origin),
// a person's part (PayloadCode), the member node the asker stands at ("" takes
// a dedicated loader's first position), how many, and the demand episode served
// (OriginID, "" for none) with its class (OriginClass*; "" lets Core classify:
// attached with an episode, orphan without). SourceNode "" takes the loader's
// inbound source, and a loader fed directly is given nothing; AnySource with
// SourceNode "" has Core search the plant. SkipAutoConfirm keeps Core's
// stuck-delivered sweep off the orders made (OrderRequest.SkipAutoConfirm). A
// manual request's staging node, load type and auto-confirm stay on the Edge.
type LoaderRetrieveRequest struct {
	LoaderKey   string `json:"loader_key"`
	Direction   string `json:"direction"`
	Origin      string `json:"origin"`
	PayloadCode string `json:"payload_code,omitempty"`
	// Payloads are the parts a release's full-in offers (the side-cycle origin,
	// one full of each wanted), in the order the asker walks them. Core decides
	// them in that order in one decision, each seeing what the ones before it
	// ordered, and answers per part (LoaderRetrieveResponse.Parts). A person's
	// ask names its one part in PayloadCode and leaves this empty.
	Payloads        []string `json:"payloads,omitempty"`
	MemberNode      string   `json:"member_node,omitempty"`
	Count           int      `json:"count"`
	OriginID        string   `json:"origin_id,omitempty"`
	OriginClass     string   `json:"origin_class,omitempty"`
	SourceNode      string   `json:"source_node,omitempty"`
	AnySource       bool     `json:"any_source,omitempty"`
	SkipAutoConfirm bool     `json:"skip_auto_confirm,omitempty"`
	// Seen is what the station saw as a person pressed, and makes the ask safe an
	// hour late: the carriers ordered to the loader for the station since are
	// subtracted from Count. Nil from an older Edge, and on an ask no person
	// pressed: judged on what is coming when it arrives. Additive.
	Seen *LoaderSeen `json:"seen,omitempty"`
}

// LoaderSeen is a loader as its station saw it when a person asked for a
// carrier there: the orders it knew were coming to the windows, by UUID
// (Orders); the bin at each window it had a row for, 0 for none (Bins); and how
// many carriers its earlier requests of the same kind still ask of Core (Ahead),
// whose orders are not the answer to this one.
type LoaderSeen struct {
	Orders []string         `json:"orders,omitempty"`
	Bins   map[string]int64 `json:"bins,omitempty"`
	Ahead  int              `json:"ahead,omitempty"`
}

// LoaderRetrieveResponse is what Core did with the ask: how many it was asked
// for (Want, before what is already coming is subtracted), the orders it
// made (their Edge UUIDs; each reaches the station as a projection), the
// windows it did not order to and why (HeldBy, by node), and why it made none
// at all when it made none (Skipped). A release's full-in answers each part it
// named in Parts, in its order; Created is all of them together.
type LoaderRetrieveResponse struct {
	Want    int                  `json:"want"`
	Created []string             `json:"created"`
	HeldBy  map[string]string    `json:"held_by,omitempty"`
	Skipped string               `json:"skipped,omitempty"`
	Parts   []LoaderRetrievePart `json:"parts,omitempty"`
}

// LoaderRetrievePart is one part's outcome in a release's full-in: the order
// made for it (Created), or why none: Skipped (a full of it standing on a
// target window, one already coming) or HeldBy (each target window and its
// cause, none free).
type LoaderRetrievePart struct {
	PayloadCode string            `json:"payload_code"`
	Created     []string          `json:"created"`
	HeldBy      map[string]string `json:"held_by,omitempty"`
	Skipped     string            `json:"skipped,omitempty"`
}

// SpareKeepRequest is the AskSpareKeep body: Spot, the position kept, Line, the
// line position that keeps it, and what a right bin there is: an empty
// PayloadCode may ride (Empty), else a full of it. PayloadCode blank says no
// line keeps the spot any more, and whatever stands there goes home. Fill says
// a bin may be brought, fetched from Source; without it a wrong bin still goes
// home and nothing is brought. OriginID is the line's open demand episode, ""
// for none, with its class (OriginClass*).
type SpareKeepRequest struct {
	Spot        string `json:"spot"`
	Line        string `json:"line"`
	PayloadCode string `json:"payload_code,omitempty"`
	Empty       bool   `json:"empty,omitempty"`
	Fill        bool   `json:"fill,omitempty"`
	Source      string `json:"source,omitempty"`
	OriginID    string `json:"origin_id,omitempty"`
	OriginClass string `json:"origin_class,omitempty"`
}

// SpareKeepResponse is what Core did: Made, the orders it made (their Edge
// UUIDs; each reaches the station as a projection, and Core confirms it as it
// lands), and Say, the operator's sentence for a spot that is not right and that
// Core made nothing for. An answer with neither, for a spot no line keeps, says
// no bin stands there and none is on its way.
type SpareKeepResponse struct {
	Made []string `json:"made"`
	Say  string   `json:"say,omitempty"`
}

// StuckBin is a bin that stays on a position until a person moves it by hand:
// which bin, where, and why. Core says it in one sentence (Say), in a
// SpareKeepResponse's Say and in the queue reason of an order that waits for the
// bin to go (QueueWaitingForOutside); the station reads the sentence back
// (ReadStuckBin) and turns the line's tile red. The answer carries no other mark
// of it, so Core should write such a sentence nowhere but here.
// PIN: TestStuckBin_ReadsBackWhatCoreSays
type StuckBin struct {
	Label, Spot string
	Why         StuckWhy
}

// StuckWhy is why Core has no move for a StuckBin, in its sentence's own words.
type StuckWhy string

const (
	StuckLocked   StuckWhy = "is locked"
	StuckOnHold   StuckWhy = "is on quality hold"
	StuckNoHome   StuckWhy = "has nowhere to go"
	StuckNotTaken StuckWhy = "was not taken off"
)

// moveByHand ends every StuckBin's sentence, and no other sentence of Core's.
const moveByHand = ". Move it by hand."

// Say is Core's sentence: "Bin B-7 on SPOT-1 is locked. Move it by hand."
func (b StuckBin) Say() string {
	if b.Why == StuckNotTaken {
		return "Bin " + b.Label + " " + string(b.Why) + " " + b.Spot + moveByHand
	}
	return "Bin " + b.Label + " on " + b.Spot + " " + string(b.Why) + moveByHand
}

// ReadStuckBin reads Core's sentence back, false for one that is about anything
// else. A sentence with the ending and none of the reasons above (a newer Core's)
// is a stuck bin all the same: Why is then the sentence without its ending, and
// Label and Spot are empty.
func ReadStuckBin(say string) (StuckBin, bool) {
	said, ok := strings.CutSuffix(say, moveByHand)
	if !ok {
		return StuckBin{}, false
	}
	about := strings.TrimPrefix(said, "Bin ")
	if label, spot, ok := strings.Cut(about, " "+string(StuckNotTaken)+" "); ok {
		return StuckBin{Label: label, Spot: spot, Why: StuckNotTaken}, true
	}
	for _, why := range []StuckWhy{StuckLocked, StuckOnHold, StuckNoHome} {
		if at, ok := strings.CutSuffix(about, " "+string(why)); ok {
			if i := strings.LastIndex(at, " on "); i > 0 {
				return StuckBin{Label: at[:i], Spot: at[i+len(" on "):], Why: why}, true
			}
		}
	}
	return StuckBin{Why: StuckWhy(said)}, true
}
