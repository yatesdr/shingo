package uop

import (
	"shingo/protocol"
	"shingoedge/store/processes"
)

// ReleaseDispositionMode controls how a release action interacts with the
// bin's manifest at Core.
type ReleaseDispositionMode string

const (
	// DispositionCaptureLineside is the default operator-confirmed-empty
	// disposition: any pulled parts are captured as lineside buckets and
	// Core clears the bin's manifest (remaining_uop=0).
	DispositionCaptureLineside ReleaseDispositionMode = "capture_lineside"
	// DispositionSendPartialBack releases the partially-consumed bin with its
	// current UOP count. No bucket capture; Core syncs uop_remaining and
	// preserves the manifest. Where the bin goes is the leg's, as built: this
	// names a count, not a destination.
	DispositionSendPartialBack ReleaseDispositionMode = "send_partial_back"
	// DispositionReleaseUnderpack: the operator declares the bin physically
	// empty before the tracked count reaches zero (labelled 1200, held 1190).
	// The wire shape is RELEASE EMPTY's (RemainingUOP &0, manifest cleared);
	// the tag makes Core's audit row released_underpack, not released_empty,
	// and bin_uop_ledger's suggested_uop - after_uop is the missing count.
	DispositionReleaseUnderpack ReleaseDispositionMode = "release_underpack"
)

// ReleaseDisposition carries the operator's release-time intent from the HTTP
// handler through Engine.ReleaseOrderWithLineside to the order manager. The
// zero value asks no manifest change at Core. The Suggested fields are what
// the screen pre-filled when it opened, so Core can audit the operator's
// override against them; a client that sends none gets no override row.
type ReleaseDisposition struct {
	Mode                     ReleaseDispositionMode
	LinesideCapture          map[string]int // qty per part; read only when Mode == DispositionCaptureLineside
	LinesideCaptureSuggested map[string]int // the screen's pre-filled qty per part
	PartialCount             *int           // the SEND PARTIAL BACK count sent; see TypedCount
	PartialCountSuggested    *int           // the screen's pre-filled SEND PARTIAL BACK count
	CalledBy                 string         // operator identity for audit
	// DeclareFull is a produce station's RELEASE FULL: the person says the
	// departing bin is full whatever its count, and the finalize declares its
	// claim's pack (NodeClaim.ReleaseFullAt). A station's door reads it; an
	// order the changeover changes the position with ships its count
	// (Engine.declaredFull).
	DeclareFull bool
}

// typedEmpty reports a SEND PARTIAL BACK whose operator-typed count is 0. Zero
// means empty: the operator said nothing is left, which is RELEASE EMPTY (the
// manifest cleared, audited released_empty), never a fall-through to the
// seat's count. A nil count means the client sent none.
func (d ReleaseDisposition) typedEmpty() bool {
	return d.Mode == DispositionSendPartialBack && d.PartialCount != nil && *d.PartialCount == 0
}

// TypedCount is the SEND PARTIAL BACK count a person entered, or nil when
// there is none: no count sent, or the screen's pre-fill sent back as it was
// (PartialCount equal to PartialCountSuggested). An untouched pre-fill is
// Shingo's own number, read when the screen opened; the line may have drawn
// since. A typed 0 is always the person's (typedEmpty).
func (d ReleaseDisposition) TypedCount() *int {
	if d.PartialCount == nil {
		return nil
	}
	if *d.PartialCount != 0 && d.PartialCountSuggested != nil && *d.PartialCount == *d.PartialCountSuggested {
		return nil
	}
	return d.PartialCount
}

// CountFromSeat reports a SEND PARTIAL BACK that declares the seat's own
// count: no typed count (TypedCount). The count is then read at the commit,
// in the fence's instant (engine writeReleaseCount), so a stroke between the
// leg's plan and its commit is in the declared count, not lost under it.
func (d ReleaseDisposition) CountFromSeat() bool {
	return d.Mode == DispositionSendPartialBack && d.TypedCount() == nil
}

// ComputeReleaseRemainingUOP returns the count the release sends as
// RemainingUOP (the order manager's ReleaseOrderWithDisposition), by mode:
//
//   - capture_lineside: &0 with no captures (RELEASE EMPTY: Core's
//     SyncOrClearForReleased(0) clears the manifest); nil with captures and a
//     resolved bin, whose capture_reduction delta is then the only writer of
//     the count; &0 with captures and resolvedBinID 0 (no bin to send the
//     delta against), so the manifest is still cleared.
//   - send_partial_back: &0 for a typed 0 (typedEmpty); the typed count
//     (TypedCount) when > 0; else the seat's count when > 0, which the commit
//     replaces with the seat's count in the fence's instant (CountFromSeat);
//     else &0.
//   - release_underpack: &0.
//   - anything else: nil, no manifest action.
//
// PIN: TestComputeReleaseRemainingUOP_CaptureLineside_UnresolvableBin
func ComputeReleaseRemainingUOP(disp ReleaseDisposition, runtime *processes.RuntimeState, resolvedBinID int64) *int {
	switch disp.Mode {
	case DispositionCaptureLineside:
		// TODO(bin-as-truth): the resolvedBinID==0 arm goes when every
		// release resolves its bin.
		if len(disp.LinesideCapture) == 0 {
			zero := 0
			return &zero
		}
		if resolvedBinID == 0 {
			zero := 0
			return &zero
		}
		return nil
	case DispositionSendPartialBack:
		if disp.typedEmpty() {
			zero := 0
			return &zero
		}
		if typed := disp.TypedCount(); typed != nil && *typed > 0 {
			v := *typed
			return &v
		}
		if runtime != nil && runtime.RemainingUOPCached > 0 {
			v := runtime.RemainingUOPCached
			return &v
		}
		// Non-positive runtime UOP: nothing to preserve, fall through to empty.
		zero := 0
		return &zero
	case DispositionReleaseUnderpack:
		// RELEASE EMPTY's shape; the wire disposition's Kind carries the
		// underpack to Core's audit.
		zero := 0
		return &zero
	default:
		return nil
	}
}

// BuildProtocolDisposition translates the Edge's ReleaseDisposition into the
// wire's protocol.UOPDisposition, which rides beside RemainingUOP on
// OrderRelease with the suggested values for Core's override audit:
//
//   - capture_lineside with captures: DispositionPullParts.
//   - capture_lineside with none: DispositionReleaseEmpty (the RELEASE EMPTY
//     screen sends capture_lineside with an empty map).
//   - send_partial_back: DispositionReleaseEmpty for a typed 0, else
//     DispositionReleasePartial with ComputeReleaseRemainingUOP's count; a count
//     from the seat is replaced by the one the commit declared
//     (engine declareReleaseCount).
//   - release_underpack: DispositionReleaseUnderpack, the seat's count suggested.
//   - anything else: nil, no manifest action.
func BuildProtocolDisposition(disp ReleaseDisposition, runtime *processes.RuntimeState) *protocol.UOPDisposition {
	switch disp.Mode {
	case DispositionCaptureLineside:
		if len(disp.LinesideCapture) == 0 {
			return &protocol.UOPDisposition{Kind: protocol.DispositionReleaseEmpty}
		}
		return &protocol.UOPDisposition{
			Kind:              protocol.DispositionPullParts,
			Captures:          disp.LinesideCapture,
			CapturesSuggested: disp.LinesideCaptureSuggested,
		}
	case DispositionSendPartialBack:
		if disp.typedEmpty() {
			return &protocol.UOPDisposition{Kind: protocol.DispositionReleaseEmpty}
		}
		d := &protocol.UOPDisposition{Kind: protocol.DispositionReleasePartial}
		switch typed := disp.TypedCount(); {
		case typed != nil && *typed > 0:
			d.Count = *typed
		case runtime != nil && runtime.RemainingUOPCached > 0:
			d.Count = runtime.RemainingUOPCached
		}
		d.CountSuggested = disp.PartialCountSuggested
		return d
	case DispositionReleaseUnderpack:
		// CountSuggested is the seat's count at the click: Core's ledger
		// row's suggested_uop, against an after_uop of 0.
		d := &protocol.UOPDisposition{Kind: protocol.DispositionReleaseUnderpack}
		if runtime != nil {
			v := runtime.RemainingUOPCached
			d.CountSuggested = &v
		}
		return d
	default:
		return nil
	}
}
