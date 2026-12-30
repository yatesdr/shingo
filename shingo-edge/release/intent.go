package release

import (
	"encoding/json"
	"fmt"
	"time"

	"shingo/protocol"
)

// Intent is an act's promise to one leg for one station wait, stored on the
// order (orders.release_intent). It is written by the commit for
// every leg the act covers, before any envelope; its SentAt is written in the
// same transaction as the release's outbox row. It is consumed when Core
// reports the leg staged at a later station wait, or the leg ends; a Core
// rejection clears it. A held intent is re-planned by the intent worker on its
// wakes.
type Intent struct {
	StationWait int     `json:"station_wait"`
	Purpose     Purpose `json:"purpose"`
	Origin      Origin  `json:"origin"`
	CalledBy    string  `json:"called_by,omitempty"`
	// PressedAt is when a person pressed for it. Zero for a creation's intent,
	// and for one written before the time was kept.
	PressedAt time.Time `json:"pressed_at,omitzero"`
	Choices   Choices   `json:"choices"`
	SentAt    string    `json:"sent_at,omitempty"`
	// Env is the envelope id of the release that went out, written with
	// SentAt: Core's refusal answers the release it names (its correlation
	// id), and one naming another envelope is not this release's.
	Env string `json:"env,omitempty"`
	// Unsettled: Core took the sent release and holds it while it asks the
	// fleet whether it took the segment (protocol.WaitKindSettle). The release
	// stays out; Core settles it or hands it back.
	Unsettled bool `json:"unsettled,omitempty"`
	// Resent: the one re-send on a same-wait re-stage (Core's faulted no-op)
	// has been spent.
	Resent bool `json:"resent,omitempty"`
	// Standing: a creation's intent (OriginCreation), which follows its leg
	// through each of the station waits put in front of curtained nodes,
	// instead of being consumed at the next one.
	Standing bool `json:"standing,omitempty"`
	// System: nobody pressed for it (an order the Edge created on its own). A
	// live curtain at its wait drops it and asks for a RELEASE press;
	// an operator's remembered press goes by itself when the curtain clears.
	System bool `json:"system,omitempty"`
	// TaskID and TaskWas are the changeover position's task this release marks
	// released and the state it had before the tap. A release Core does not
	// take puts the task back (orders.Manager.clearIntentForRejection).
	TaskID  int64  `json:"task_id,omitempty"`
	TaskWas string `json:"task_was,omitempty"`
	// Took is the count this release wrote over at its seat, nil for one that
	// wrote none. A release Core does not take puts it back (the same call).
	Took *Took `json:"took,omitempty"`
}

// Took is a seat's count from before a release's own (store ReleaseCount): Bin,
// at its generation Gen, held Count at Node when row LogID of era LogEra of the
// station's log declared it Declared.
type Took struct {
	Node     string `json:"node"`
	Bin      int64  `json:"bin"`
	Gen      int64  `json:"gen"`
	Count    int    `json:"count"`
	Declared int    `json:"declared"`
	LogEra   int64  `json:"log_era"`
	LogID    int64  `json:"log_id"`
}

// Choices is the operator's disposition as data: what was chosen, never a
// number derived from the counter (those are computed at the envelope).
type Choices struct {
	Mode         string         `json:"mode,omitempty"`
	Captures     map[string]int `json:"captures,omitempty"`
	PartialCount *int           `json:"partial_count,omitempty"`
}

// Sent reports whether the intent's release has gone out.
func (i Intent) Sent() bool { return i.SentAt != "" }

// Encode renders the intent for the orders.release_intent column.
func (i Intent) Encode() (string, error) {
	raw, err := json.Marshal(i)
	if err != nil {
		return "", fmt.Errorf("encode release intent: %w", err)
	}
	return string(raw), nil
}

// DecodeIntent reads an orders.release_intent value; "" is no intent.
func DecodeIntent(raw string) (*Intent, error) {
	if raw == "" {
		return nil, nil
	}
	var i Intent
	if err := json.Unmarshal([]byte(raw), &i); err != nil {
		return nil, fmt.Errorf("decode release intent: %w", err)
	}
	return &i, nil
}

// Unsettled reports whether raw (orders.release_intent) is a sent release Core
// holds while it settles (Intent.Unsettled).
func Unsettled(raw string) bool {
	in, err := DecodeIntent(raw)
	return err == nil && in != nil && in.Sent() && in.Unsettled
}

// HandedBack is the sentence the Edge writes on orders.release_held when Core
// hands back a release it held while it settled, with Core's reason: the tile
// says it beside the RELEASE offered again.
func HandedBack(coreDetail string) string {
	return "RELEASE handed back: " + coreDetail
}

// StageEffect is what an OrderStaged report does to a leg's intent: a leg
// staged at a later station wait has consumed it; a leg staged again at the
// same wait after its release went out was refused by Core's fleet (the
// faulted no-op), and the release is re-sent once.
type StageEffect int

const (
	StageKeep    StageEffect = iota // nothing to do
	StageConsume                    // clear the intent
	StageResend                     // re-send the release once
	StageAdvance                    // a standing intent moves to the new wait
)

// OnStaged decides what Core's OrderStaged at station wait ordinal does to
// the intent; purpose is that wait's (Facts.PurposeAt). A lane wait (ordinal
// nil) changes nothing.
//
// A STANDING INTENT FOLLOWS ONLY WAITS OF ITS OWN PURPOSE. It stands through
// the waits a creation put in front of curtained nodes, all of them the
// creation's purpose; a wait for another decision (a tool change's Tooling
// done) is the operator's to release, so reaching it consumes the intent. An
// unknown purpose consumes too: nobody's press is assumed.
func (i *Intent) OnStaged(ordinal *int, purpose Purpose) StageEffect {
	if i == nil || ordinal == nil {
		return StageKeep
	}
	switch {
	case *ordinal > i.StationWait && i.Standing && purpose == i.Purpose:
		return StageAdvance
	case *ordinal > i.StationWait:
		return StageConsume
	case *ordinal == i.StationWait && i.Sent() && !i.Resent:
		return StageResend
	}
	return StageKeep
}

// standsAt reports whether the intent is for the wait the leg is at or heading
// to: its number, still carrying the decision the intent was written for. An
// intent or a wait with no purpose (written before purposes) is not compared.
func (i *Intent) standsAt(p StaticPoint) bool {
	return i != nil && p.Ordinal == i.StationWait &&
		(i.Purpose == "" || p.Purpose == "" || p.Purpose == i.Purpose)
}

// Kept reports whether a person's release is remembered and has not gone. A
// release nobody pressed (System, Standing) is not kept.
// PIN: TestRelease_OneNobodyPressedStillInvitesTheTap
func (i *Intent) Kept() bool { return i != nil && !i.Sent() && !i.System && !i.Standing }

// KeptAt is Kept for the wait the leg is at or heading to: the intent worker
// sends it when nothing holds it.
// PIN: TestRelease_ASecondPressKeepsTheFirst
func (i *Intent) KeptAt(p StaticPoint) bool { return i.Kept() && i.standsAt(p) }

// KeptWhereItStands is KeptAt for an order row: the leg is staged at a wait of
// the station's, and its release is kept there. intent and facts are the row's
// release_intent and release_facts; one that will not decode is none.
func KeptWhereItStands(status protocol.Status, stationWait *int, waitKind, intent, facts string) bool {
	if status != protocol.StatusStaged {
		return false
	}
	in, err := DecodeIntent(intent)
	if err != nil || in == nil {
		return false
	}
	f, _ := DecodeFacts(facts)
	p := PointOfLeg(status, stationWait, waitKind, in, f)
	return p.AtWait && in.KeptAt(p)
}

// SentFor reports whether the intent's release has gone out for the station
// wait stationWait: the leg standing there has been released by this station.
func (i *Intent) SentFor(stationWait *int) bool {
	return i != nil && i.Sent() && stationWait != nil && i.StationWait == *stationWait
}

// ReleasedFromWait reports whether a leg was released at a station wait: Core
// holds it in transit, or it stands staged at a station wait and this
// station's release for that wait has gone out. A Core that versions its
// orders keeps a released leg `staged` until its robot moves (the RELEASE tap
// writes no status), so the sent intent is the station's word in between; an
// older Core's leg reads in_transit from the tap. The store reads it into
// Order.ReleaseSent (the board's swap-ready, the admin Orders row); PointOf
// reads the same fact through Intent.SentFor. raw is orders.release_intent;
// one that will not decode is no intent.
func ReleasedFromWait(status protocol.Status, stationWait *int, raw string) bool {
	if status == protocol.StatusInTransit {
		return true
	}
	if status != protocol.StatusStaged {
		return false
	}
	in, err := DecodeIntent(raw)
	return err == nil && in.SentFor(stationWait)
}
