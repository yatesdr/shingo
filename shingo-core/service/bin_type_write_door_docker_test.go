//go:build docker

package service_test

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"shingo/protocol"

	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/payloads"
)

// bin_type_write_door_docker_test.go: the carrier rule at the write end. Both
// doors that write a payload onto a bin reach one rule
// (judgeBinTypeCarriesPayload, under writeProductionTx), and both are asserted
// here, since a guard tested against one caller is how the first divergence
// started. They answer a "no" differently on purpose: a person's door (Load
// Payload, the loader's LOAD) refuses, before anything physical happens; the
// produce door lands the write and flags the carrier, since the parts are
// already in it, and the bin stays unsourceable either way. A payload with no
// payload_bin_types rows constrains nothing, so every assertion on the
// undescribed payload asserts silence, not permission.

// bintypeFixture is the plant these cases run against: one payload declared
// carryable by exactly one of two bin types.
type bintypeFixture struct {
	db        *store.DB
	fitsID    int64
	foreignID int64
	payload   string
	payloadID int64
}

func setupBinTypeFixture(t *testing.T) bintypeFixture {
	t.Helper()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)

	fits := &bins.BinType{Code: "BT-FITS", Description: "declared for the payload"}
	if err := db.CreateBinType(fits); err != nil {
		t.Fatalf("create BT-FITS: %v", err)
	}
	foreign := &bins.BinType{Code: "BT-FOREIGN", Description: "not declared for it"}
	if err := db.CreateBinType(foreign); err != nil {
		t.Fatalf("create BT-FOREIGN: %v", err)
	}

	p := &payloads.Payload{Code: "BTW-PART", UOPCapacity: 100}
	if err := payloads.Create(db.DB, p); err != nil {
		t.Fatalf("create payload: %v", err)
	}
	if err := db.SetPayloadBinTypes(p.ID, []int64{fits.ID}); err != nil {
		t.Fatalf("declare payload bin types: %v", err)
	}
	return bintypeFixture{db: db, fitsID: fits.ID, foreignID: foreign.ID,
		payload: p.Code, payloadID: p.ID}
}

func (f bintypeFixture) bin(t *testing.T, label string, binTypeID int64) int64 {
	t.Helper()
	b := &bins.Bin{BinTypeID: binTypeID, Label: label, Status: "available"}
	if err := f.db.CreateBin(b); err != nil {
		t.Fatalf("create bin %s: %v", label, err)
	}
	return b.ID
}

// flaggedAt reads bins.undeclared_carrier_at, the finding the produce door
// records instead of refusing. nil is a measured result: the column is
// recomputed at every payload write on the bin and every edit to the
// payload's rule, so nil does not mean "not checked".
func (f bintypeFixture) flaggedAt(t *testing.T, binID int64) *time.Time {
	t.Helper()
	var at sql.NullTime
	if err := f.db.DB.QueryRow(
		`SELECT undeclared_carrier_at FROM bins WHERE id=$1`, binID).Scan(&at); err != nil {
		t.Fatalf("read undeclared_carrier_at for bin %d: %v", binID, err)
	}
	if !at.Valid {
		return nil
	}
	return &at.Time
}

// TestProduceFinalize_LandsAndFlagsACarrierThePartMayNotTravelIn pins that the
// produce door lands a write onto a carrier the part may not ride and flags
// it, while every sourcing reader still refuses the bin.
//
// Scar: produce finalize once wrote the row unchecked (only Load Payload
// checked), and the sourcing readers refuse exactly that bin, so a cell
// finalizing the wrong carrier made stock that counted and could never be
// fetched, indistinguishable at the HMI from a part not yet produced.
func TestProduceFinalize_LandsAndFlagsACarrierThePartMayNotTravelIn(t *testing.T) {
	t.Parallel()
	f := setupBinTypeFixture(t)
	svc := service.NewBinManifestService(f.db, service.EpochAnnounce{})
	binID := f.bin(t, "BTW-WRONG", f.foreignID)

	if err := svc.RecordProducedBinFromTemplate(binID, f.payload, nil, "", nil); err != nil {
		t.Fatalf("produce finalize refused a carrier the payload does not declare: %v\n"+
			"The parts are already in the bin by the time a cell reports a finalize. "+
			"Refusing records that something which happened did not, and leaves the "+
			"count low with nothing saying so. Accept and flag.", err)
	}

	b, gErr := f.db.GetBin(binID)
	if gErr != nil {
		t.Fatalf("re-read bin: %v", gErr)
	}
	if b.PayloadCode != f.payload || !b.ManifestConfirmed {
		t.Errorf("finalize did not land: payload=%q confirmed=%v", b.PayloadCode, b.ManifestConfirmed)
	}
	if f.flaggedAt(t, binID) == nil {
		t.Error("the bin landed UNFLAGGED. It counts as stock and no sourcing reader " +
			"will ever fetch it, so an unflagged landing is strictly worse than the " +
			"refusal it replaced — a silent hole where there used to be a loud one.")
	}
}

// TestProduceFinalize_TheFlagKeepsItsFirstStamp. A carrier relabelled from one
// undeclared payload to another has been wrong continuously, and the timestamp
// answers "how long", not "when did anyone last notice". Same shape as
// bins.MarkAnomalyWithNote's COALESCE, and it is the number /material-flags
// sorts its rows by.
func TestProduceFinalize_TheFlagKeepsItsFirstStamp(t *testing.T) {
	t.Parallel()
	f := setupBinTypeFixture(t)
	svc := service.NewBinManifestService(f.db, service.EpochAnnounce{})
	binID := f.bin(t, "BTW-RESTAMP", f.foreignID)

	if err := svc.RecordProducedBinFromTemplate(binID, f.payload, nil, "", nil); err != nil {
		t.Fatalf("first finalize: %v", err)
	}
	first := f.flaggedAt(t, binID)
	if first == nil {
		t.Fatal("first finalize did not flag")
	}

	other := &payloads.Payload{Code: "BTW-PART-2", UOPCapacity: 100}
	if err := payloads.Create(f.db.DB, other); err != nil {
		t.Fatalf("create second payload: %v", err)
	}
	if err := f.db.SetPayloadBinTypes(other.ID, []int64{f.fitsID}); err != nil {
		t.Fatalf("declare second payload bin types: %v", err)
	}
	if err := svc.RecordProducedBinFromTemplate(binID, other.Code, nil, "", nil); err != nil {
		t.Fatalf("second finalize: %v", err)
	}
	second := f.flaggedAt(t, binID)
	if second == nil {
		t.Fatal("the second finalize cleared the flag — the carrier is still wrong")
	}
	if !second.Equal(*first) {
		t.Errorf("the flag was re-dated: %v -> %v. The carrier has been in the wrong "+
			"bin type continuously; re-stamping resets the age of a finding nobody "+
			"has acted on.", *first, *second)
	}
}

// TestProduceFinalize_AcceptsADeclaredCarrier is the other half: the rule must
// not refuse the carrier the payload actually declares — and must not flag it.
func TestProduceFinalize_AcceptsADeclaredCarrier(t *testing.T) {
	t.Parallel()
	f := setupBinTypeFixture(t)
	svc := service.NewBinManifestService(f.db, service.EpochAnnounce{})
	binID := f.bin(t, "BTW-RIGHT", f.fitsID)

	if err := svc.RecordProducedBinFromTemplate(binID, f.payload, nil, "", nil); err != nil {
		t.Fatalf("produce finalize refused the carrier the payload declares: %v", err)
	}
	b, err := f.db.GetBin(binID)
	if err != nil {
		t.Fatalf("re-read bin: %v", err)
	}
	if b.PayloadCode != f.payload || !b.ManifestConfirmed {
		t.Errorf("finalize did not land: payload=%q confirmed=%v", b.PayloadCode, b.ManifestConfirmed)
	}
	if at := f.flaggedAt(t, binID); at != nil {
		t.Errorf("a DECLARED carrier was flagged at %v. Every correct load would "+
			"appear on /material-flags and the list would mean nothing.", *at)
	}
}

// TestProduceFinalize_UndescribedPayloadConstrainsNothing pins that a payload
// with no payload_bin_types rows constrains nothing and is not flagged.
//
// Scar: a hard INNER JOIN once starved orders for exactly the payloads nobody
// had got round to describing.
func TestProduceFinalize_UndescribedPayloadConstrainsNothing(t *testing.T) {
	t.Parallel()
	f := setupBinTypeFixture(t)

	undescribed := &payloads.Payload{Code: "BTW-UNDESCRIBED", UOPCapacity: 100}
	if err := payloads.Create(f.db.DB, undescribed); err != nil {
		t.Fatalf("create undescribed payload: %v", err)
	}

	svc := service.NewBinManifestService(f.db, service.EpochAnnounce{})
	binID := f.bin(t, "BTW-ANY", f.foreignID)
	if err := svc.RecordProducedBinFromTemplate(binID, undescribed.Code, nil, "", nil); err != nil {
		t.Fatalf("a payload with no payload_bin_types rows refused a carrier: %v\n"+
			"Coverage is a gap in the data, not a licence to refuse.", err)
	}
	// The sparse arm, quiet at the produce door: flagging every undescribed
	// payload would bury the one case worth walking to.
	if at := f.flaggedAt(t, binID); at != nil {
		t.Errorf("a payload with NO payload_bin_types rows flagged its carrier at %v.\n"+
			"No declaration means no rule, not a rule nobody satisfies.", *at)
	}
}

// TestOperatorLoadPayload_StillRefuses pins that the operator's Load Payload,
// whose own copy of the check is gone, is still held to the rule and refuses:
// nothing physical has happened at this door.
func TestOperatorLoadPayload_StillRefuses(t *testing.T) {
	t.Parallel()
	f := setupBinTypeFixture(t)
	svc := service.NewBinService(f.db, service.NewBinManifestService(f.db, service.EpochAnnounce{}))
	binID := f.bin(t, "BTW-OP-WRONG", f.foreignID)

	err := svc.LoadPayload(binID, f.payload, nil, protocol.DeclaredByPerson)
	if err == nil {
		t.Fatal("operator Load Payload accepted a carrier the payload excludes; " +
			"the produce door's accept-and-flag is scoped to the produce door, because " +
			"at this one nothing has been put in the carrier yet")
	}
	if !strings.Contains(err.Error(), "BT-FOREIGN") || !strings.Contains(err.Error(), "BT-FITS") {
		t.Errorf("refusal lost its detail — it named neither the carrier nor what is "+
			"allowed: %v", err)
	}

	// A REFUSED DOOR LEARNED NOTHING ABOUT THE PLANT, so it records nothing. No
	// parts moved; a finding is a claim about the floor, not about a keystroke.
	b, gErr := f.db.GetBin(binID)
	if gErr != nil {
		t.Fatalf("re-read bin: %v", gErr)
	}
	if b.PayloadCode != "" {
		t.Errorf("bin carries payload %q after a refused operator load — the judgement "+
			"runs inside setForProductionTx, so the whole transaction must roll back",
			b.PayloadCode)
	}
	if at := f.flaggedAt(t, binID); at != nil {
		t.Errorf("a REFUSED operator load flagged the carrier at %v", *at)
	}
}

// TestOperatorLoadPayload_ADeclaredCarrierClearsAStandingFlag. The finding is
// derived from the payload on the bin, so the write that makes a carrier
// correct must clear it in the same statement — otherwise a fixed carrier stays
// on the list, and a list with nothing to act on is a list people stop reading.
func TestOperatorLoadPayload_ADeclaredCarrierClearsAStandingFlag(t *testing.T) {
	t.Parallel()
	f := setupBinTypeFixture(t)
	manifest := service.NewBinManifestService(f.db, service.EpochAnnounce{})
	binID := f.bin(t, "BTW-HEALED", f.foreignID)

	if err := manifest.RecordProducedBinFromTemplate(binID, f.payload, nil, "", nil); err != nil {
		t.Fatalf("seed finalize: %v", err)
	}
	if f.flaggedAt(t, binID) == nil {
		t.Fatal("seed finalize did not flag")
	}

	// The carrier is re-dunnaged to a declared type, then loaded at the HMI.
	if _, err := f.db.DB.Exec(`UPDATE bins SET bin_type_id=$1 WHERE id=$2`, f.fitsID, binID); err != nil {
		t.Fatalf("re-dunnage bin: %v", err)
	}
	binSvc := service.NewBinService(f.db, manifest)
	if err := binSvc.LoadPayload(binID, f.payload, nil, protocol.DeclaredByPerson); err != nil {
		t.Fatalf("operator load of a declared carrier was refused: %v", err)
	}
	if at := f.flaggedAt(t, binID); at != nil {
		t.Errorf("the finding survived the write that fixed it (flagged at %v). It is "+
			"derived from the payload on the bin, so it has to clear in the same "+
			"transaction that makes the bin pass.", *at)
	}
}

// TestClearForReuse_ClearsTheFinding. An empty carrier holds nothing, so the
// finding — "the payload this carrier holds may not travel in it" — has no
// subject left. Without this the flag outlives its own statement and the count
// on /inventory drifts upward for ever.
func TestClearForReuse_ClearsTheFinding(t *testing.T) {
	t.Parallel()
	f := setupBinTypeFixture(t)
	svc := service.NewBinManifestService(f.db, service.EpochAnnounce{})
	binID := f.bin(t, "BTW-CLEARED", f.foreignID)

	if err := svc.RecordProducedBinFromTemplate(binID, f.payload, nil, "", nil); err != nil {
		t.Fatalf("seed finalize: %v", err)
	}
	if f.flaggedAt(t, binID) == nil {
		t.Fatal("seed finalize did not flag")
	}
	if _, err := svc.ClearForReuse(binID, nil, protocol.DeclaredByLifecycle); err != nil {
		t.Fatalf("clear for reuse: %v", err)
	}
	if at := f.flaggedAt(t, binID); at != nil {
		t.Errorf("an EMPTY carrier is still flagged (at %v). There is no payload left "+
			"for the finding to be about.", *at)
	}
}

// TestPayloadBinTypes_EditingTheRuleRecomputesEveryCarrier is the other half of
// "clears itself": the finding is a statement about payload_bin_types, so
// editing that table is the moment it can stop being true — in both directions.
//
// BOTH DIRECTIONS IN ONE TEST ON PURPOSE. A recompute that only ever CLEARS is
// the easy half to write and the useless one: widening a rule with no
// narrowing means a carrier that quietly became unsourceable says nothing until
// its next finalize, which may be weeks away.
func TestPayloadBinTypes_EditingTheRuleRecomputesEveryCarrier(t *testing.T) {
	t.Parallel()
	f := setupBinTypeFixture(t)
	svc := service.NewBinManifestService(f.db, service.EpochAnnounce{})

	wrong := f.bin(t, "BTW-RULE-WRONG", f.foreignID)
	right := f.bin(t, "BTW-RULE-RIGHT", f.fitsID)
	for _, id := range []int64{wrong, right} {
		if err := svc.RecordProducedBinFromTemplate(id, f.payload, nil, "", nil); err != nil {
			t.Fatalf("seed finalize bin %d: %v", id, err)
		}
	}
	if f.flaggedAt(t, wrong) == nil || f.flaggedAt(t, right) != nil {
		t.Fatalf("seed state wrong: wrong=%v right=%v",
			f.flaggedAt(t, wrong), f.flaggedAt(t, right))
	}

	// WIDEN: declare BT-FOREIGN too. The flagged carrier passes now.
	if err := f.db.SetPayloadBinTypes(f.payloadID, []int64{f.fitsID, f.foreignID}); err != nil {
		t.Fatalf("widen rule: %v", err)
	}
	if at := f.flaggedAt(t, wrong); at != nil {
		t.Errorf("widening the rule left the carrier flagged (at %v). The bin passes "+
			"now; an operator sent to fix it would find nothing to fix, which is how "+
			"a list stops being read.", *at)
	}

	// NARROW: declare only BT-FOREIGN. The other carrier is wrong now.
	if err := f.db.SetPayloadBinTypes(f.payloadID, []int64{f.foreignID}); err != nil {
		t.Fatalf("narrow rule: %v", err)
	}
	if f.flaggedAt(t, right) == nil {
		t.Error("narrowing the rule did not flag the carrier it excluded. That bin is " +
			"unsourceable from this moment and nothing on any surface says so.")
	}

	// EMPTY: no rows at all. THE SPARSE ARM arriving from the clearing side —
	// removing the last declaration must un-flag, never flag.
	if err := f.db.SetPayloadBinTypes(f.payloadID, nil); err != nil {
		t.Fatalf("empty rule: %v", err)
	}
	for _, id := range []int64{wrong, right} {
		if at := f.flaggedAt(t, id); at != nil {
			t.Errorf("bin %d is flagged at %v against a payload with NO declared "+
				"carriers. No declaration means no rule.", id, *at)
		}
	}
}

// TestLoadAtLine_RefusesACarrierThePartMayNotRide pins that the loader
// window's LOAD, a person's declaration, answers the rule as Load Payload does:
// refused, the allowed carriers named, nothing written. The press finishing a
// carrier keeps accept-and-flag
// (TestProduceFinalize_LandsAndFlagsACarrierThePartMayNotTravelIn).
//
// Scar: the LOAD went through as lifecycle, so it landed and flagged the
// carrier; every sourcing reader then refused it as a source for good while its
// parts still counted toward the loader's reorder level.
func TestLoadAtLine_RefusesACarrierThePartMayNotRide(t *testing.T) {
	t.Parallel()
	f := setupBinTypeFixture(t)
	svc := service.NewBinManifestService(f.db, service.EpochAnnounce{})
	binID := f.bin(t, "BTW-LOADER-WRONG", f.foreignID)

	uop := int64(40)
	_, _, err := svc.LoadAtLine(binID, `{"items":[{"part_number":"P1"}]}`, f.payload, &uop)
	if err == nil {
		t.Fatal("the loader's LOAD accepted a carrier the part may not ride; it is a person's " +
			"declaration, refused like the operator's Load Payload")
	}
	if !strings.Contains(err.Error(), "BT-FOREIGN") || !strings.Contains(err.Error(), "BT-FITS") {
		t.Errorf("the refusal does not name the carrier and the allowed types: %v", err)
	}
	b, gErr := f.db.GetBin(binID)
	if gErr != nil {
		t.Fatalf("re-read bin: %v", gErr)
	}
	if b.PayloadCode != "" || b.UOPRemaining != 0 || b.ManifestConfirmed {
		t.Errorf("a refused LOAD wrote the bin: payload=%q uop=%d confirmed=%v",
			b.PayloadCode, b.UOPRemaining, b.ManifestConfirmed)
	}
	if at := f.flaggedAt(t, binID); at != nil {
		t.Errorf("a refused LOAD flagged the carrier at %v", *at)
	}

	// The carrier the part rides loads as before.
	okID := f.bin(t, "BTW-LOADER-RIGHT", f.fitsID)
	if _, _, err := svc.LoadAtLine(okID, `{"items":[{"part_number":"P1"}]}`, f.payload, &uop); err != nil {
		t.Fatalf("the loader's LOAD refused the carrier the part rides: %v", err)
	}
}
