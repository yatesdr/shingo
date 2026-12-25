package release

import (
	"slices"

	"shingo/protocol"
)

// OfferFacts are the facts of one release that decide what it offers the
// person pressing it. A press that releases several legs (the pair, a tile's
// changeover RELEASE) gives the facts of all of them (Merge).
type OfferFacts struct {
	// Lifts: the release lifts the cart standing on the line (Facts.LiftsAt
	// at the ordinal released). SetsDown: it sets a bin down there and leaves
	// it (Facts.SetsDownAt).
	Lifts, SetsDown bool
	// Count is the seat's count (remaining_uop_cached), nil when the seat
	// has no row: unknown, not zero.
	Count *int
	// Role is the node's claim's role, "" with no claim.
	Role protocol.ClaimRole
	// Short is release_short: a produce RELEASE now would ship the bin
	// short of its pack (NodeClaim.ReleaseShort).
	Short bool
	// Changeover: an active changeover's task names a leg of the release,
	// under either pointer, in any situation but unchanged.
	Changeover bool
	// Parts are the parts PULL PARTS can name: the part on the cart, or what
	// the claim allows where the cart's part is not known.
	Parts []string
	// Capacity is a full cart of the part at the seat, 0 where it is not known
	// or the cart may hold one of several parts.
	Capacity int
}

// Merge is the facts of a press that releases both: it lifts or sets down
// where either does, and a changeover names it where one names either.
func (f OfferFacts) Merge(g OfferFacts) OfferFacts {
	f.Lifts = f.Lifts || g.Lifts
	f.SetsDown = f.SetsDown || g.SetsDown
	f.Changeover = f.Changeover || g.Changeover
	return f
}

// Header names the words over a release's screen. The words are the page's.
type Header string

const (
	HeaderNone     Header = ""          // no screen: the release posts at the press
	HeaderSteady   Header = "steady"    // anything pulled to lineside during the swap?
	HeaderReturns  Header = "returns"   // a changeover: the line's cart goes back with its parts
	HeaderSetsDown Header = "sets_down" // a changeover: a bin is set down, nothing leaves the line
	HeaderPasses   Header = "passes"    // a changeover: nothing leaves or reaches the line
	HeaderShort    Header = "short"     // RELEASE SHORT's screen: partial or full
)

// Button names one answer a release offers. The labels are the page's.
type Button string

const (
	ButtonRelease        Button = "release"         // RELEASE: no count
	ButtonReleasePartial Button = "release_partial" // RELEASE PARTIAL: the cart goes back with the count asked
	ButtonReleaseEmpty   Button = "release_empty"   // RELEASE EMPTY: the cart's count is 0
	ButtonBinEmpty       Button = "bin_empty"       // BIN EMPTY (UNDER COUNT): the cart is empty, its count was not
	ButtonReleaseFull    Button = "release_full"    // RELEASE SHORT's screen: RELEASE PARTIAL or RELEASE FULL
)

// Offer is what one release offers: keys the page renders words for, and the
// door checks a press against. The release package decides it (OfferFor);
// nothing downstream decides any part of it again.
type Offer struct {
	Header Header `json:"header"`
	// Pull: PULL PARTS is offered, its chips Parts (none: the page says the
	// node allows no payloads).
	Pull  bool     `json:"pull"`
	Parts []string `json:"parts,omitempty"`
	// PullAsks: PULL PARTS asks first: the cart holds more than a tenth of a
	// full one, and pulling all of it books the cart empty.
	PullAsks bool `json:"pull_asks,omitempty"`
	// Count: the count is asked, on RELEASE PARTIAL's keypad.
	Count   bool     `json:"count"`
	Buttons []Button `json:"buttons"`
	// Asks: the screen opens. Otherwise the release has one outcome, its one
	// button, and posts at the press.
	Asks bool `json:"asks"`
}

// TakesCount reports whether the release ships the operator's count: one of
// its buttons states it (RELEASE PARTIAL, RELEASE EMPTY, BIN EMPTY). A
// release whose one button is RELEASE ships none, and a count sent on it is
// not applied.
func (o Offer) TakesCount() bool {
	return slices.ContainsFunc(o.Buttons, func(b Button) bool {
		return b == ButtonReleasePartial || b == ButtonReleaseEmpty || b == ButtonBinEmpty
	})
}

// OfferFor decides a release's offer from its facts.
//
//   - Produce ships the PLC's count, so it asks for none: RELEASE posts at
//     the press with no screen, a changeover's too; only a steady RELEASE
//     SHORT opens one. A changeover's release ships its real count and never
//     offers RELEASE FULL.
//   - A consume changeover offers no PULL PARTS: the cutover strands every
//     bench pile (release gate G9). It ships the line's count only on the release
//     that lifts the line's cart; a release that lifts nothing offers one
//     RELEASE, and its screen always opens: it ships no count, and its
//     header is the one place that says what the release does to the line.
//   - Otherwise the count is RELEASE PARTIAL's above 0, or RELEASE EMPTY's
//     at 0, and the steady state offers PULL PARTS too. The release posts at
//     the press only with one outcome: a claim, a count known to be 0 and no
//     PULL PARTS chips to choose (RELEASE EMPTY, the cart going back at 0):
//     a steady release whose claim allows no payloads, or a changeover's
//     that lifts the cart, which offers no PULL PARTS whatever its claim
//     allows.
//   - PULL PARTS asks first over a tenth of the capacity by the seat's count,
//     whatever is left on the chips; with no capacity it never asks.
//
// PIN: TestOfferGolden
func OfferFor(f OfferFacts) Offer {
	if f.Role == protocol.ClaimRoleProduce {
		if f.Short && !f.Changeover {
			return Offer{Header: HeaderShort, Buttons: []Button{ButtonReleaseFull}, Asks: true}
		}
		return Offer{Buttons: []Button{ButtonRelease}}
	}
	n := 0
	if f.Count != nil {
		n = *f.Count
	}
	o := Offer{Header: HeaderSteady, Pull: !f.Changeover}
	if o.Pull {
		o.Parts = slices.Clone(f.Parts)
		o.PullAsks = f.Capacity > 0 && n*10 > f.Capacity
	}
	switch {
	case f.Changeover && !f.Lifts && f.SetsDown:
		o.Header, o.Buttons = HeaderSetsDown, []Button{ButtonRelease}
	case f.Changeover && !f.Lifts:
		o.Header, o.Buttons = HeaderPasses, []Button{ButtonRelease}
	case n > 0:
		o.Count, o.Buttons = true, []Button{ButtonReleasePartial, ButtonBinEmpty}
	default:
		o.Buttons = []Button{ButtonReleaseEmpty}
	}
	if f.Changeover && f.Lifts {
		o.Header = HeaderReturns
	}
	o.Asks = (f.Changeover && !f.Lifts) || f.Role == "" || f.Count == nil || n > 0 || len(o.Parts) > 0
	return o
}
