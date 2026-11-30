// Package binsource picks the bin a dedicated loader's pool hands its cell
// for a Want. It is pure (no store, no I/O), so it is table-tested with plain
// values; the store-aware gather is plan.Finder's dedicated-loader tier and
// binresolver's group scan, which build each Cand with binresolver.CandFromBin.
//
// RejectReason is eligibility: a Drain takes a bin holding part X, a Fill a
// partial of X or an empty, each in a carrier X may travel in (Want.BinTypes)
// and, on a Fill, at a height its want admits (Want.Height). less is the
// ranking: bins of X oldest first, and on a Fill a partial of X before any
// empty, the empties ranked on the want's height ladder (rank).
package binsource

import (
	"time"

	"shingo/protocol"
	"shingocore/domain"
)

// Intent is the sourcing direction. The same selector serves both; Intent only
// decides which bins are eligible (you cannot drain an empty, nor fill a full).
type Intent int

const (
	// Drain (consume): the cell needs PARTS — a full or partial of X that holds stock (Cand.Stocked).
	Drain Intent = iota
	// Fill (produce): the cell needs a CONTAINER for X — a partial of X to top
	// up, else a fungible empty.
	Fill
)

// Want is a sourcing request: the part X, the direction, and the carrier types
// X may travel in. The rule rides on the want because it is a fact about the
// payload, fixed for a call: the caller loads it once for the whole pool
// (plan.Finder reads it with LoadBinTypeRule), so every candidate is judged
// against one value and this package stays pure. A zero BinTypes is
// unrestricted, which is what a payload with no payload_bin_types rows, or no
// payload, gets.
type Want struct {
	Payload  string
	Intent   Intent
	BinTypes domain.BinTypeRule
	// Asker is the id of the order asking, 0 when nobody in particular is. A
	// candidate carrying the asker's own pending reservation is still eligible;
	// one carrying anybody else's is not.
	Asker int64
	// Height is the height a Fill's carrier is wanted at, read by
	// domain.Height.Admits (the zero value and a stack refuse tops & bottoms,
	// Layers(0) takes any, TopsAndBottomsOnly takes tops & bottoms alone); a
	// Layers want also ranks the empties (rank).
	Height domain.Height
}

// Cand is one candidate bin, carrying exactly what the selector reads: built
// from a bins row by binresolver.CandFromBin, or directly in a test.
type Cand struct {
	BinID     int64
	BinTypeID int64  // bins.bin_type_id — judged against Want.BinTypes
	Payload   string // "" marks an empty bin
	UOP       int    // uop_remaining
	Cap       int    // uop_capacity
	// Stocked is whether the carrier holds stock (domain.Bin.Stocked), read off
	// the row by the caller as State is, so this package compares UOP only
	// with the capacity.
	Stocked bool

	LoadedAt  *time.Time // nil for an empty; FIFO key is COALESCE(LoadedAt, CreatedAt)
	CreatedAt time.Time

	Claimed bool // claimed_by IS NOT NULL → unavailable
	Locked  bool
	// ReservedBy is the order holding a pending reservation on the bin, 0 when
	// none does. Another order's reservation makes the bin unavailable to this
	// want; the asker's own does not.
	ReservedBy int64
	// Bare is bin_types.bare: a cart with no bin on it, neither a container to
	// fill nor stock to drain, so RejectReason refuses it before any intent.
	Bare              bool
	ManifestConfirmed bool             // required only for a FULL source (see eligible)
	Status            domain.BinStatus // refused when BlocksPickup
	// State is the cart's carrier state (domain.Bin.CarrierState), judged
	// against Want.Height on a Fill. "" (a test that does not set it) reads as
	// a cart that is not tops & bottoms.
	State protocol.CarrierState
	// TotesOnCart and TotesPerLayer are bins.totes_on_cart and its type's
	// bin_types.totes_per_layer (nil: not known, and a type that states none),
	// which place an empty on a Fill's height ladder (rank).
	TotesOnCart, TotesPerLayer *int
}

func effectiveTime(c Cand) time.Time {
	if c.LoadedAt != nil {
		return *c.LoadedAt
	}
	return c.CreatedAt
}

func isEmpty(c Cand) bool { return c.Payload == "" }

func isFullOf(c Cand, x string) bool { return c.Payload == x && c.UOP >= c.Cap }

func isPartialOf(c Cand, x string) bool { return c.Payload == x && c.Stocked && c.UOP < c.Cap }

// eligible reports whether c can satisfy want: RejectReason found nothing.
func eligible(c Cand, w Want) bool { return RejectReason(c, w) == "" }

// RejectReason is eligible's answer with the why attached: "" when c can
// satisfy want, otherwise a short stable tag naming the first rule it failed,
// in the order the rules are asked. eligible is defined from it, so a
// diagnostic's tag and the selector's decision are one implementation
// (TestRejectReasonCannotDriftFromEligible). Its status and bin-type arms are
// domain.BinStatus.BlocksPickup and domain.BinTypeRule, the predicates
// binresolver.BinUnavailableReasonFor asks on the concrete-node path.
func RejectReason(c Cand, w Want) string {
	switch {
	case c.Claimed:
		return "claimed"
	case c.Locked:
		return "locked"
	case c.ReservedBy != 0 && (w.Asker == 0 || c.ReservedBy != w.Asker):
		// Another order's reservation: handing its bin out makes the reserve
		// conflict, and the cell waits beside a free bin.
		return "reserved"
	case c.Bare:
		// A bare cart has no payload, which Fill would read as an empty. The
		// pool is not SQL, so bins.EmptyCarrierWhere's bare arm is spelled
		// here. PIN: TestDedicatedPool_NeverDrawsABareCart
		return "bare"
	case c.Status.BlocksPickup():
		return "status:" + string(c.Status)
	}
	switch w.Intent {
	case Drain:
		switch {
		case c.Payload == "":
			return "empty-bin"
		case c.Payload != w.Payload:
			return "payload:" + c.Payload
		case !c.Stocked:
			return "uop<=0"
		case isFullOf(c, w.Payload) && !c.ManifestConfirmed:
			return "unconfirmed-full"
		}
		return binTypeReject(c, w)
	case Fill:
		if !w.Height.Admits(c.State) {
			return "height"
		}
		if isPartialOf(c, w.Payload) || isEmpty(c) {
			return binTypeReject(c, w)
		}
		if c.Payload == w.Payload {
			return "full-not-a-container"
		}
		return "payload:" + c.Payload
	default:
		return "unknown-intent"
	}
}

// binTypeReject is the carrier half of eligibility: a bin that holds, or will
// hold, part X must be of a type X may travel in. It is asked last, once an
// intent has otherwise accepted the bin, so a bin of the wrong part reports
// "payload:..." and not "bin-type". It binds both intents, empties included:
// an empty picked to be filled with X becomes a carrier of X when the produce
// leg lands, the same rule the produce-finalize door (store/bins binManifest)
// enforces at the other end of that trip.
func binTypeReject(c Cand, w Want) string {
	if w.BinTypes.Permits(c.BinTypeID) {
		return ""
	}
	return "bin-type"
}

// less reports whether a ranks ahead of b. Bins of X rank oldest first by
// COALESCE(LoadedAt, CreatedAt), then by BinID. A Fill puts a partial of X
// ahead of any empty, since an empty's key is its created_at and an old tote
// would bury a fresh partial; empties are not aged but ranked on the want's
// height ladder (rank), then by BinID.
//
// Drain has no partial-first tier on purpose: its candidates are all bins of
// X with a real loaded_at, which a kept partial keeps across its return, so
// FIFO already serves it, and a tier would take a newer partial before an
// older full. PIN: TestSource/Drain_oldest_wins_older_full_over_newer_partial
func less(a, b Cand, w Want) bool {
	if w.Intent == Fill {
		ae, be := isEmpty(a), isEmpty(b)
		if ae != be {
			return be // a (partial of X) before b (empty)
		}
		if ae {
			if ra, rb := rank(w.Height, a.TotesOnCart, a.TotesPerLayer), rank(w.Height, b.TotesOnCart, b.TotesPerLayer); ra != rb {
				return ra.before(rb)
			}
			return a.BinID < b.BinID // empties on one rung: grab any, stable
		}
	}
	at, bt := effectiveTime(a), effectiveTime(b)
	if !at.Equal(bt) {
		return at.Before(bt)
	}
	return a.BinID < b.BinID
}

// rung is an empty's place on a want's height ladder: the three terms the
// finders' SQL ladder sorts by (store/bins preferredEmptyOrder), in its order,
// false and nearer first in each. The SQL's later terms (a reachable slot, the
// shallower depth) are not here: the pool's members are a loader's positions,
// and the pool ranks no accessibility.
type rung struct {
	unknown bool // no count, or a type that states no totes per layer
	short   bool // fewer totes than the want
	off     int  // how far from the want, in totes
}

// rank is where an empty with totesOnCart on it, of a type of totesPerLayer to
// a layer, stands on want's ladder: the Go twin of preferredEmptyOrder's ORDER
// BY, comparing in totes against the empty's own type. A want that states no
// layers (none, TopsAndBottomsOnly) puts every empty on one rung, as the SQL
// appends no ladder for it. At Layers(0) no count is short, so tops & bottoms
// is nearest, then the shortest stack. Held equal to the SQL by
// store/bins TestHeightLadder_ThePoolAgreesWithTheFinders.
func rank(want domain.Height, totesOnCart, totesPerLayer *int) rung {
	layers, ok := want.Stated()
	switch {
	case !ok:
		return rung{}
	case totesOnCart == nil || !protocol.IsToteType(totesPerLayer):
		return rung{unknown: true}
	}
	off := *totesOnCart - layers*(*totesPerLayer)
	if off < 0 {
		return rung{short: true, off: -off}
	}
	return rung{off: off}
}

// before reports whether r ranks ahead of o.
func (r rung) before(o rung) bool {
	switch {
	case r.unknown != o.unknown:
		return o.unknown
	case r.short != o.short:
		return o.short
	}
	return r.off < o.off
}

// Source returns the single best eligible candidate, or (zero, false) when none
// is eligible. Pure: no DB, no mutex, no I/O.
func Source(cands []Cand, want Want) (Cand, bool) {
	best, found := Cand{}, false
	for _, c := range cands {
		if !eligible(c, want) {
			continue
		}
		if !found || less(c, best, want) {
			best, found = c, true
		}
	}
	return best, found
}
