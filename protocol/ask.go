package protocol

import (
	"encoding/json"
	"time"
)

// ask.go — the ask pair: an Edge-to-Core question that wants an answer, on the
// order topics (Edge outbox to shingo.orders, Core outbox to shingo.dispatch):
// a write a person waits on, or a read computed at the moment of a decision.
// SubjectEdgeAsk carries an EdgeAsk; SubjectEdgeAnswer carries an EdgeAnswer,
// a reply (NewDataReply) whose CorID is the ask's envelope ID. An ask expires
// AskTTL after its birth, and Core answers a late one with AnswerExpired,
// doing nothing; an answer never expires, and the Edge applies it by its kind
// whether or not a tap still waits. An Edge asks a kind while Core's last
// heartbeat ack names it (EdgeHeartbeatAck.Asks), so Core deploys first.
// docs/wire-protocol.md (EdgeAsk, EdgeAnswer) holds the contract.
// PIN: TestAskSubjects_TTLs

const (
	// SubjectEdgeAsk — Edge → Core: an EdgeAsk.
	SubjectEdgeAsk = "edge.ask"
	// SubjectEdgeAnswer — Core → Edge: an EdgeAnswer, a reply to one ask.
	SubjectEdgeAnswer = "edge.answer"
)

// AskTTL is how long an ask stays answerable: long enough to cross a broker
// hiccup, short enough that a tile waiting on it ends while the person who
// tapped is still there.
const AskTTL = 25 * time.Second

// The ask kinds Core answers, each with its request body and its answer body
// (door_bodies.go). Core answers each through its door body (shingo-core
// www.Doors).
const (
	AskBinLoad       = "bin.load"         // BinLoadRequest → BinLoadResponse
	AskBinPush       = "bin.push"         // the stage-2 hold's release: BinPushRequest → BinPushResponse
	AskBinCount      = "bin.count"        // BinCountRequest → BinCountResponse
	AskBinClear      = "bin.clear"        // BinClearRequest → BinClearResponse
	AskQualityHold   = "bin.quality_hold" // a {bin_id, hold, by} body → {"ok": true}
	AskClearHome     = "clear_home"       // ClearHomeRequest → ClearHomeResponse
	AskPreflight     = "preflight"        // PreflightRequest → PreflightResponse
	AskReleasePoints = "release_points"   // ReleasePointsRequest → ReleasePointsResponse
	AskHeldPartials  = "held_partials"    // HeldPartialsRequest → []HeldPartial
	// AskReseat: ReseatRequest → ReseatAnswer. Core re-announces the carrier at
	// the node through the landing verb (a transit.bin_landed to the asking
	// station, on Core's outbox ahead of the answer) and answers whether one
	// stands there.
	AskReseat = "reseat"
	// AskLoaderRetrieve: carriers asked for at a loader or an unloader, empties
	// or fulls (LoaderRetrieveRequest.Direction), by a person or by a release
	// (Origin); Core sizes and places them (dispatch.ReplenishLoader,
	// plan.LoaderWindows) and authors the orders.
	AskLoaderRetrieve = "loader.retrieve" // LoaderRetrieveRequest → LoaderRetrieveResponse
	// AskPartCreate: a part Core does not have, made at a station's changeover
	// picker; Core creates it through the checks every create runs and answers
	// with its catalog row and carrier rows.
	AskPartCreate = "part.create" // PartCreateRequest → PartCreateResponse
)

// AskKinds is every kind Core answers, in a fixed order. Each side's census
// fences it.
// PIN: TestCensus_AskKinds
// PIN: TestAskKinds_EveryKindIsSentAndDeclared
// PIN: TestAskKinds_NamesEveryAskConst
func AskKinds() []string {
	return []string{AskBinLoad, AskBinPush, AskBinCount, AskBinClear, AskQualityHold, AskClearHome,
		AskPreflight, AskReleasePoints, AskHeldPartials, AskReseat, AskLoaderRetrieve, AskPartCreate}
}

// EdgeAsk is one question. Body is the kind's request, encoded.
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
// answer. Landed false: none stands there, and the station's seat at Node is
// left by the carrier it held. Node rides the answer so an Edge applies it with
// no memory of the ask (an answer after a restart).
type ReseatAnswer struct {
	Node   string `json:"node"`
	Landed bool   `json:"landed"`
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
