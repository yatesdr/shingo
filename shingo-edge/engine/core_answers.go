package engine

import (
	"time"

	"shingo/protocol"
	"shingoedge/domain"
)

// core_answers.go — the shapes of Core's answers as the Edge reads them: the
// asks' request and response types (protocol's, aliased so call sites read
// short), a refusal, and the containment state.
// There is no HTTP client to Core: the Edge reaches Core by the ask pair
// (ask.go) and Core's feeds.

// BinLoadItem is one line of a bin-load request: part number + physical count.
type BinLoadItem = protocol.BinLoadItem

// BinLoadRequest is a LOAD's body.
type BinLoadRequest = protocol.BinLoadRequest

// CoreRefusal is an act Core answered and refused: its status, its sentence,
// and what the refusal carries back for the Edge to apply before the sentence
// is shown. An ask not sent or not answered is not one: nobody answered.
type CoreRefusal struct {
	Status   int
	Sentence string
	// EpochRefresh is a count's refusal for an ended generation: the carrier's
	// current stamp (protocol.BinCountResponse.EpochRefresh).
	EpochRefresh *protocol.BinEpochRefresh
	// Rows is Core's current bins rows for the nodes the write touched, for
	// the bins copy (Engine.ApplyNodeBinsRows) before the sentence is shown.
	Rows []protocol.NodeBinsRow
}

func (r *CoreRefusal) Error() string { return r.Sentence }

// BinLoadResponse is the answer to a LOAD.
type BinLoadResponse = protocol.BinLoadResponse

// BinClearResponse is the answer to a CLEAR.
type BinClearResponse = protocol.BinClearResponse

// BinCountResponse is the answer to a count declared from the line.
type BinCountResponse = protocol.BinCountResponse

// ContainmentState is Core's containment state as the Edge reads it: the
// Edge's held copy of the containment feed (LocalContainment), the flags and
// held bins with the destinations and the two times the screens say "as of"
// with. The rows are the protocol's. The slices of a held copy are shared with
// it: readers must not modify them.
type ContainmentState struct {
	Containment  []ContainmentRow                  `json:"containment"`
	HeldBins     []HeldBinRow                      `json:"held_bins"`
	Destinations []protocol.ContainmentDestination `json:"destinations,omitempty"`
	// Presses is what a held bin's row says of the last UNHOLD of it, by bin.
	Presses map[int64]*domain.TilePress `json:"-"`
	// Refused is the buttons that sent an order for a bin and Core refused.
	Refused []domain.RefusedButton `json:"-"`
	// ReceivedAt is when the held copy arrived from Core; ConfirmedAt when a
	// heartbeat ack last quoted its digest back; Restored whether it is a
	// restart's that Core has said nothing of (FeedTimes).
	ReceivedAt  time.Time `json:"-"`
	ConfirmedAt time.Time `json:"-"`
	Restored    bool      `json:"-"`
}

// ContainmentRow is one payload's containment flag state.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
type ContainmentRow = protocol.PayloadContainmentRow

// HeldBinRow is one bin carrying the hold marker.
type HeldBinRow = protocol.HeldBinRow
