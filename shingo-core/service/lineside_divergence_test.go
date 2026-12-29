package service

import (
	"testing"

	"shingo/protocol"
	"shingocore/store"
)

// A count gap with a delta still in flight (or Core ahead of the report) is neither a divergence nor an
// agreement: its key comes back undecided, so an episode already open for it is
// neither closed nor re-opened. Without this, a running seat whose report
// happens to catch a delta in flight would close its open episode and re-open
// it a minute later.
func TestClassifyLinesideReport_InFlightGapIsUndecided(t *testing.T) {
	t.Parallel()
	bin := int64(7)
	e := protocol.LinesideLevelEntry{CoreNodeName: "ALN_1", PayloadCode: "PART-A", BinCount: 1, BinUOP: 90,
		BinID: &bin, BinEpoch: 2, FlushedSeq: 11}
	core := store.LinesideCoreSide{
		Carriers: []store.LinesideCoreCarrier{{BinID: 7, NodeName: "ALN_1", Payload: "PART-A", Epoch: 2, UOP: 100, AtSeat: true, LastSeq: 10}},
		Buckets:  map[store.LinesideReportSeat]int{},
	}
	divs, undecided := ClassifyLinesideReport([]protocol.LinesideLevelEntry{e}, core)
	if len(divs) != 0 {
		t.Errorf("divergences = %+v, want none while seq 11 has not reached Core (last_seq 10)", divs)
	}
	if !undecided["count|ALN_1|PART-A|7"] {
		t.Errorf("undecided = %v, want the carrier's count key", undecided)
	}

	core.Carriers[0].LastSeq = 11
	divs, undecided = ClassifyLinesideReport([]protocol.LinesideLevelEntry{e}, core)
	if len(divs) != 1 || divs[0].Class != ReportDivergenceCount || len(undecided) != 0 {
		t.Errorf("settled: divs %+v undecided %v, want one count divergence", divs, undecided)
	}

	// Core AHEAD of the report (a later window arrived first): Core's count
	// includes a delta the report's count does not, so it is undecided too.
	core.Carriers[0].LastSeq = 12
	divs, undecided = ClassifyLinesideReport([]protocol.LinesideLevelEntry{e}, core)
	if len(divs) != 0 || !undecided["count|ALN_1|PART-A|7"] {
		t.Errorf("Core ahead: divs %+v undecided %v, want undecided", divs, undecided)
	}
}

// An Edge carrier at epoch 0 is the unknown-generation sentinel Core always
// applies; it is not an epoch divergence.
func TestClassifyLinesideReport_EpochZeroIsNotADivergence(t *testing.T) {
	t.Parallel()
	bin := int64(8)
	e := protocol.LinesideLevelEntry{CoreNodeName: "ALN_1", PayloadCode: "PART-A", BinCount: 1, BinUOP: 100, BinID: &bin}
	core := store.LinesideCoreSide{
		Carriers: []store.LinesideCoreCarrier{{BinID: 8, NodeName: "ALN_1", Payload: "PART-A", Epoch: 5, UOP: 100, AtSeat: true}},
		Buckets:  map[store.LinesideReportSeat]int{},
	}
	if divs, _ := ClassifyLinesideReport([]protocol.LinesideLevelEntry{e}, core); len(divs) != 0 {
		t.Errorf("divergences = %+v, want none for an epoch-0 row that agrees on the count", divs)
	}
}

// An epoch-0 carrier that has flushed nothing gives the in-flight test no
// scope: its FlushedSeq and Core's last_seq both read the empty epoch-0 row, so
// "0 == 0" says nothing is in flight without having looked. A count gap there is
// undecided, not a divergence (row L item 1). The scope guard: the same gap at
// a real generation, where 0/0 is a fresh generation with no deltas on either
// side, is still compared.
func TestClassifyLinesideReport_EpochZeroNeverFlushedIsUndecided(t *testing.T) {
	t.Parallel()
	bin := int64(9)
	e := protocol.LinesideLevelEntry{CoreNodeName: "ALN_1", PayloadCode: "PART-A",
		BinCount: 1, BinUOP: 90, BinID: &bin}
	core := store.LinesideCoreSide{
		Carriers: []store.LinesideCoreCarrier{{BinID: 9, NodeName: "ALN_1", Payload: "PART-A",
			Epoch: 5, UOP: 100, AtSeat: true, LastSeq: 0}},
		Buckets: map[store.LinesideReportSeat]int{},
	}
	divs, undecided := ClassifyLinesideReport([]protocol.LinesideLevelEntry{e}, core)
	if len(divs) != 0 || !undecided["count|ALN_1|PART-A|9"] {
		t.Errorf("epoch 0, nothing flushed: divs %+v undecided %v, want undecided", divs, undecided)
	}

	e.BinEpoch = 5
	divs, _ = ClassifyLinesideReport([]protocol.LinesideLevelEntry{e}, core)
	if len(divs) != 1 || divs[0].Class != ReportDivergenceCount {
		t.Errorf("epoch 5 at 0/0: divs %+v, want one count divergence (a fresh generation is compared)", divs)
	}
}

// A row that states its count at the Edge's log head (LogEra, LogID) is judged
// on the count only when Core's applied row for the station is that row.
// Behind it, ahead of it or in another era, the count key is undecided whether
// or not the counts agree, so an open episode is neither closed nor re-opened
// on a comparison nobody made; Core catching up makes it judged. FlushedSeq is
// not read at the head. A row with no head keeps the FlushedSeq rule however
// far Core has applied the log.
func TestClassifyLinesideReport_ACountAtTheLogHeadIsJudgedAtCoresAppliedRow(t *testing.T) {
	t.Parallel()
	bin := int64(7)
	const key = "count|ALN_1|PART-A|7"
	e := protocol.LinesideLevelEntry{CoreNodeName: "ALN_1", PayloadCode: "PART-A", BinCount: 1, BinUOP: 90,
		BinID: &bin, BinEpoch: 2, FlushedSeq: 11, LogEra: 3, LogID: 40}
	core := store.LinesideCoreSide{
		Carriers: []store.LinesideCoreCarrier{{BinID: 7, NodeName: "ALN_1", Payload: "PART-A", Epoch: 2, UOP: 100, AtSeat: true, LastSeq: 11}},
		Buckets:  map[store.LinesideReportSeat]int{},
	}
	judge := func(name string, wantCount, wantUndecided bool) {
		t.Helper()
		divs, undecided := ClassifyLinesideReport([]protocol.LinesideLevelEntry{e}, core)
		gotCount := len(divs) == 1 && divs[0].Class == ReportDivergenceCount
		if gotCount != wantCount || (!wantCount && len(divs) != 0) || undecided[key] != wantUndecided {
			t.Errorf("%s: divs %+v undecided %v, want count divergence %v, undecided %v",
				name, divs, undecided, wantCount, wantUndecided)
		}
	}
	for _, c := range []struct {
		name                     string
		era, id                  int64
		coreUOP                  int
		wantCount, wantUndecided bool
	}{
		{"Core has applied nothing", 0, 0, 100, false, true},
		{"Core behind the head, the counts differ", 3, 39, 100, false, true},
		{"Core behind the head, the counts agree", 3, 39, 90, false, true},
		{"Core in an earlier era", 2, 40, 100, false, true},
		{"Core ahead of the head", 3, 41, 100, false, true},
		{"Core caught up to the head, the counts differ", 3, 40, 100, true, false},
		{"Core at the head, the counts agree", 3, 40, 90, false, false},
	} {
		core.AppliedEra, core.AppliedID, core.Carriers[0].UOP = c.era, c.id, c.coreUOP
		judge(c.name, c.wantCount, c.wantUndecided)
	}

	core.AppliedEra, core.AppliedID, core.Carriers[0].UOP, core.Carriers[0].LastSeq = 3, 40, 100, 10
	judge("at the head with last_seq short of FlushedSeq", true, false)

	e.LogEra, e.LogID = 0, 0
	judge("no head, last_seq short of FlushedSeq", false, true)
	core.Carriers[0].LastSeq = 11
	core.AppliedEra, core.AppliedID = 0, 0
	judge("no head, last_seq at FlushedSeq", true, false)
}
