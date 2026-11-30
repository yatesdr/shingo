package uop

import (
	"testing"

	"shingo/protocol"
)

// TestPin_CaptureThenTickInOneWindowKeepsTheCapture: a capture and a consume
// tick in one flush window ship as one delta carrying capture_reduction, the
// reason Core keys its capture-to-zero manifest clear on (shingo-core
// uop/applier.go). The window's ticks are counted as the capture; a split per
// reason would cost an envelope on most capture releases.
//
// Scar: a tick in the capture's window once relabelled the delta
// consume_tick. A PULL PARTS LINESIDE release sends no count, so the
// capture's delta is the only writer of the clear, and the carrier was left
// labelled at 0.
func TestPin_CaptureThenTickInOneWindowKeepsTheCapture(t *testing.T) {
	t.Parallel()
	db := newReporterTestDB(t)
	r := New(db, "ALN_001", nil, nil)
	r.acc.recordBin(42, "PART-A", -10, protocol.ReasonCaptureReduction, 3)
	r.acc.recordBin(42, "PART-A", -1, protocol.ReasonConsumeTick, 3)
	r.Flush()
	ds := pendingOutboxByType[protocol.BinUOPDelta](t, db, protocol.SubjectBinUOPDelta)
	if len(ds) != 1 || ds[0].Delta != -11 || ds[0].Reason != protocol.ReasonCaptureReduction {
		t.Fatalf("got %+v, want one delta -11 carrying capture_reduction", ds)
	}
}

// TestPin_TickThenCaptureInOneWindowKeepsTheCapture: the reverse order ships
// the capture too, and a window of ticks alone stays a consume tick.
func TestPin_TickThenCaptureInOneWindowKeepsTheCapture(t *testing.T) {
	t.Parallel()
	db := newReporterTestDB(t)
	r := New(db, "ALN_001", nil, nil)
	r.acc.recordBin(42, "PART-A", -1, protocol.ReasonConsumeTick, 3)
	r.acc.recordBin(42, "PART-A", -10, protocol.ReasonCaptureReduction, 3)
	r.acc.recordBin(43, "PART-A", -2, protocol.ReasonConsumeTick, 3)
	r.Flush()
	for _, d := range pendingOutboxByType[protocol.BinUOPDelta](t, db, protocol.SubjectBinUOPDelta) {
		want := protocol.ReasonConsumeTick
		if d.BinID == 42 {
			want = protocol.ReasonCaptureReduction
		}
		if d.Reason != want {
			t.Errorf("bin %d reason %q, want %q", d.BinID, d.Reason, want)
		}
	}
}

// TestPin_CaptureSurvivesSeveralTicks: several ticks after the capture in one
// window do not overwrite it either.
func TestPin_CaptureSurvivesSeveralTicks(t *testing.T) {
	t.Parallel()
	db := newReporterTestDB(t)
	r := New(db, "ALN_001", nil, nil)
	r.acc.recordBin(42, "PART-A", -10, protocol.ReasonCaptureReduction, 3)
	r.acc.recordBin(42, "PART-A", -1, protocol.ReasonConsumeTick, 3)
	r.acc.recordBin(42, "PART-A", -1, protocol.ReasonConsumeTick, 3)
	r.Flush()
	ds := pendingOutboxByType[protocol.BinUOPDelta](t, db, protocol.SubjectBinUOPDelta)
	if len(ds) != 1 || ds[0].Reason != protocol.ReasonCaptureReduction {
		t.Fatalf("got %+v, want the capture's reason after two ticks", ds)
	}
}
