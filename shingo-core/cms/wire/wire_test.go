package wire

import (
	"encoding/json"
	"reflect"
	"testing"

	"shingo/protocol/testutil"

	"shingocore/store/cms"
)

func testConfig() Config {
	return Config{
		ReasonCode:    "TEST-AMR",
		IncreaseType:  "I",
		DecreaseType:  "D",
		UnitOfMeasure: "EA",
		UserID:        "SHINGO",
	}
}

// txn builds a row the way the ledger does, for a bin of ONE part — the case
// where the payload code and the line's part number are the same string,
// because a bin of one part is a bin of that part. The two fields are set to
// different values in the kit test below, which is where they diverge and where
// binding the wrong one has arithmetic consequences.
func txn(id int64, partNumber, storeroom, binLabel, robot string, delta int64) *cms.Transaction {
	return &cms.Transaction{
		ID: id, PayloadCode: partNumber, CatID: partNumber,
		Storeroom: storeroom, BinLabel: binLabel,
		RobotID: robot, Delta: delta, SourceType: "movement",
	}
}

func TestBuild_MapsEveryFieldOfOneRow(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	cfg.Bin = "FLOOR"
	row := txn(7, "SYN-PART33R.06", "SM01", "SHG:0042", "AMR-03", 16)
	// The carrier label and the shingo node name both stay on the row — they
	// are still recorded — but Bin is CMS's own code, so all three are set here
	// and only one of them may appear.
	row.LocationNodeID, row.LocationNodeName = 11, "SMN_01"
	got := Build([]*cms.Transaction{row}, cfg)

	want := []MiddlewareTx{{
		TicketNumber: 1,
		// The ROW ID, not the position: this row's id is 7, where the position
		// would give the repeating pair (1, 1) beside TicketNumber.
		EntryNumber:     7,
		PartNumber:      "SYN-PART33R.06",
		StockLocation:   "SM01",
		Bin:             "FLOOR",
		Quantity:        16,
		TransactionType: "I",
		// The hyphen is dropped: the middleware caps Resource at 5 characters.
		Resource:      "AMR03",
		ReasonCode:    "TEST-AMR",
		UnitOfMeasure: "EA",
		UserID:        "SHINGO",
		Department:    "",
		Operation:     "",
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Build() = %+v\nwant %+v", got, want)
	}
}

// TestBuild_DirectionIsTypeAndQuantityIsUnsigned: the vendor's model puts
// direction in TransactionType, so a decrease is a POSITIVE quantity of a
// decrease. Passing the signed delta through would double the sign and take a
// hundred parts off a storeroom that only lost a hundred once.
func TestBuild_DirectionIsTypeAndQuantityIsUnsigned(t *testing.T) {
	t.Parallel()
	got := Build([]*cms.Transaction{
		txn(1, "A", "SM01", "B1", "AMR-1", -16),
		txn(2, "A", "MAN", "B1", "AMR-1", 16),
	}, testConfig())

	if len(got) != 2 {
		t.Fatalf("rows = %d, want 2", len(got))
	}
	if got[0].TransactionType != "D" || got[0].Quantity != 16 {
		t.Errorf("departure = %s %d, want D 16 (unsigned)", got[0].TransactionType, got[0].Quantity)
	}
	if got[1].TransactionType != "I" || got[1].Quantity != 16 {
		t.Errorf("arrival = %s %d, want I 16", got[1].TransactionType, got[1].Quantity)
	}
}

// TestBuild_EntryNumberIsTheRowIDNotTheSlicePosition pins two properties. The
// ORDER is by row id, so the same rows serialise identically however they
// arrive (body_sha stays a usable dedup hint, and a retry does not send a
// permutation of a body the middleware may hold). The IDENTITY is the row id
// itself, so no two rows built anywhere share an EntryNumber. The ids are 10,
// 20 and 30 so that neither property can pass as the position.
//
// Scar: the test this one replaced asserted 1, 2, 3 against ids 10, 20, 30,
// which is the position, while its name claimed the row id.
func TestBuild_EntryNumberIsTheRowIDNotTheSlicePosition(t *testing.T) {
	t.Parallel()
	rows := []*cms.Transaction{
		txn(30, "C", "SM01", "B", "R", 3),
		txn(10, "A", "SM01", "B", "R", 1),
		txn(20, "B", "SM01", "B", "R", 2),
	}
	got := Build(rows, testConfig())

	wantParts := []string{"A", "B", "C"}
	wantEntries := []int{10, 20, 30}
	for i, w := range wantParts {
		if got[i].PartNumber != w {
			t.Errorf("row %d part = %q, want %q — output must be ordered by row id", i, got[i].PartNumber, w)
		}
		if got[i].EntryNumber != wantEntries[i] {
			t.Errorf("row %d EntryNumber = %d, want %d — the row id, not the position",
				i, got[i].EntryNumber, wantEntries[i])
		}
	}

	// The caller's slice must come back untouched: Build sorts a copy. A
	// caller that goes on to attach these rows to a posting by index would
	// otherwise attach the wrong ones.
	if rows[0].ID != 30 || rows[1].ID != 10 || rows[2].ID != 20 {
		t.Errorf("Build reordered the caller's slice: %d %d %d", rows[0].ID, rows[1].ID, rows[2].ID)
	}
}

// TestBuild_IsDeterministicUnderPermutation states the property directly rather
// than at one convenient ordering: any permutation of the same rows produces
// byte-identical JSON. Serialising differently on a retry defeats body_sha.
func TestBuild_IsDeterministicUnderPermutation(t *testing.T) {
	t.Parallel()
	base := []*cms.Transaction{
		txn(11, "A", "SM01", "B1", "R1", -5),
		txn(22, "B", "MAN", "B2", "R2", 7),
		txn(33, "C", "DOCK", "B3", "", 9),
	}
	permutations := [][]*cms.Transaction{
		{base[0], base[1], base[2]},
		{base[2], base[1], base[0]},
		{base[1], base[2], base[0]},
		{base[1], base[0], base[2]},
	}

	var first []byte
	for i, perm := range permutations {
		body, err := json.Marshal(Build(perm, testConfig()))
		if err != nil {
			t.Fatalf("marshal permutation %d: %v", i, err)
		}
		if i == 0 {
			first = body
			continue
		}
		if string(body) != string(first) {
			t.Errorf("permutation %d serialised differently:\n got %s\nwant %s", i, body, first)
		}
	}

	// And twice over the same input, which catches map iteration and anything
	// reading a clock.
	again, err := json.Marshal(Build(permutations[0], testConfig()))
	testutil.MustNoErr(t, err, "marshal the second call")
	if string(again) != string(first) {
		t.Errorf("the same input serialised differently on a second call:\n got %s\nwant %s", again, first)
	}
}

// TestBuild_DropsZeroDeltaRows: a transfer of nothing is noise in a ledger, and
// it has no direction — sign(0) would have to pick one and be wrong half the
// time by construction.
func TestBuild_DropsZeroDeltaRows(t *testing.T) {
	t.Parallel()
	got := Build([]*cms.Transaction{
		txn(1, "A", "SM01", "B", "R", 0),
		txn(2, "B", "SM01", "B", "R", 4),
		nil,
	}, testConfig())

	if len(got) != 1 {
		t.Fatalf("rows = %d, want 1 (the zero-delta row and the nil are dropped): %+v", len(got), got)
	}
	if got[0].PartNumber != "B" {
		t.Errorf("surviving row = %q, want B", got[0].PartNumber)
	}
	// The survivor keeps its OWN id. Dropping a row no longer renumbers what
	// follows it, which is the point of keying on the id: the same row carries
	// the same EntryNumber whatever it was batched beside.
	if got[0].EntryNumber != 2 {
		t.Errorf("EntryNumber = %d, want 2 — the surviving row's own id", got[0].EntryNumber)
	}
}

// TestBuild_TwoSeparateBodiesNeverShareAnEntryNumber: two separately built
// single-row bodies carry different EntryNumbers, their row ids, which are
// unique.
//
// Scar: with EntryNumber assigned by position, every single-row post sent
// (TicketNumber 1, EntryNumber 1): two different movements reached the
// middleware under one pair of identifiers whose meaning to CMS nobody had
// confirmed.
func TestBuild_TwoSeparateBodiesNeverShareAnEntryNumber(t *testing.T) {
	t.Parallel()
	first := Build([]*cms.Transaction{txn(4471, "A", "SM01", "B1", "AMR-07", 240)}, testConfig())
	second := Build([]*cms.Transaction{txn(4472, "A", "SM01", "B2", "AMR-07", 240)}, testConfig())

	if len(first) != 1 || len(second) != 1 {
		t.Fatalf("rows = %d and %d, want 1 each", len(first), len(second))
	}
	if first[0].EntryNumber == second[0].EntryNumber {
		t.Errorf("two separate posts both sent EntryNumber %d — the pair (TicketNumber, "+
			"EntryNumber) has to distinguish two movements", first[0].EntryNumber)
	}
	if first[0].EntryNumber != 4471 || second[0].EntryNumber != 4472 {
		t.Errorf("EntryNumbers = %d and %d, want 4471 and 4472 (the row ids)",
			first[0].EntryNumber, second[0].EntryNumber)
	}
}

// TestBuild_RebuildingTheSameRowsIsByteIdentical: body_sha is offered as a dedup
// hint, so the bytes have to be a function of the rows alone. Keying EntryNumber
// on the row id rather than on the batch's shape is what keeps that true when a
// retry batches the same row differently.
func TestBuild_RebuildingTheSameRowsIsByteIdentical(t *testing.T) {
	t.Parallel()
	rows := []*cms.Transaction{
		txn(11, "A", "SM01", "B", "R", 5),
		txn(12, "B", "SM01", "B", "R", 7),
	}
	one, err := json.Marshal(Build(rows, testConfig()))
	testutil.MustNoErr(t, err, "marshal the first build")
	two, err := json.Marshal(Build(rows, testConfig()))
	testutil.MustNoErr(t, err, "marshal the rebuild")
	if string(one) != string(two) {
		t.Errorf("rebuilding the same rows produced different bytes: %s then %s", one, two)
	}
}

func TestBuild_EmptyInputIsAnEmptyArrayNotNull(t *testing.T) {
	t.Parallel()
	body, err := json.Marshal(Build(nil, testConfig()))
	testutil.MustNoErr(t, err, "marshal")
	// A nil slice marshals to `null`, which is not a JSON array and which a
	// strict endpoint is entitled to refuse. The poster should never send an
	// empty batch, but the shape has to be right if it ever does.
	if string(body) != "[]" {
		t.Errorf("empty build marshalled to %s, want []", body)
	}
}

// TestBuild_ConfigSuppliesTheVocabulary: the codes are config, not constants,
// so changing one is a config edit rather than a release.
func TestBuild_ConfigSuppliesTheVocabulary(t *testing.T) {
	t.Parallel()
	cfg := Config{
		ReasonCode: " 03", IncreaseType: "RECEIPT", DecreaseType: "ISSUE",
		UnitOfMeasure: "PC", UserID: "OPERATOR",
	}
	got := Build([]*cms.Transaction{txn(1, "A", "SM01", "B", "R", -2)}, cfg)
	if len(got) != 1 {
		t.Fatalf("rows = %d, want 1", len(got))
	}
	// The leading space in ReasonCode is deliberate — the vendor's sample has
	// one, and whether it is fixed-width padding or an artefact is an open
	// question for IT. Either way this package must not trim it.
	if got[0].ReasonCode != " 03" {
		t.Errorf("ReasonCode = %q, want %q untrimmed", got[0].ReasonCode, " 03")
	}
	if got[0].TransactionType != "ISSUE" || got[0].UnitOfMeasure != "PC" || got[0].UserID != "OPERATOR" {
		t.Errorf("row = %+v, want the supplied vocabulary throughout", got[0])
	}
}

// TestBuild_OperatorDragHasNoResource: blank is the accurate answer for a bin a
// person dragged, not a gap to fill.
func TestBuild_OperatorDragHasNoResource(t *testing.T) {
	t.Parallel()
	got := Build([]*cms.Transaction{txn(1, "A", "SM01", "B", "", 3)}, testConfig())
	if len(got) != 1 || got[0].Resource != "" {
		t.Errorf("Resource = %q, want empty for a move with no robot", got[0].Resource)
	}
}

// TestBuild_JSONKeysAreTheVendorsNotOurs pins the wire names. They are the only
// part of this file a person can check against the vendor document, and a
// well-meant rename to shingo's vocabulary would be invisible until a real POST
// came back rejected.
func TestBuild_JSONKeysAreTheVendorsNotOurs(t *testing.T) {
	t.Parallel()
	body, err := json.Marshal(Build([]*cms.Transaction{
		txn(1, "P", "SM01", "SHG:1", "AMR-1", -1),
	}, testConfig())[0])
	testutil.MustNoErr(t, err, "marshal")
	var decoded map[string]any
	testutil.MustNoErr(t, json.Unmarshal(body, &decoded), "unmarshal")
	want := []string{
		"TicketNumber", "EntryNumber", "PartNumber", "StockLocation", "Bin",
		"Quantity", "TransactionType", "Resource", "ReasonCode", "UnitOfMeasure",
		"UserId", "Department", "Operation",
	}
	for _, k := range want {
		if _, ok := decoded[k]; !ok {
			t.Errorf("wire body is missing key %q: %s", k, body)
		}
	}
	if len(decoded) != len(want) {
		t.Errorf("wire body has %d keys, want %d — an extra key is a field the vendor did not ask for: %s",
			len(decoded), len(want), body)
	}
}

// TestBuild_MultiLinePayloadIsNotPostedPerLine separates the two candidate
// bindings of PartNumber, so its fixture is a kit, the only place they differ:
// two lines of one payload of capacity 1000. A transaction is ONE MANIFEST
// LINE's movement; bound to the payload code, both rows name the payload and
// CMS is told 2,000 moved, where bound to the line each row names its part.
// The other half of the guard is upstream: material.BuildMovementTransactions
// builds no row whose line does not resolve to a part.
//
// Scar: PartNumber carried the payload code for one commit, a workaround for
// uncorrected data: right for a one-part payload, it double-booked every kit.
func TestBuild_MultiLinePayloadIsNotPostedPerLine(t *testing.T) {
	t.Parallel()

	const payload = "SYN-PART05A.06"
	got := Build([]*cms.Transaction{
		{ID: 1, PayloadCode: payload, CatID: "51015-LH",
			Storeroom: "SM01", BinLabel: "SHG:0015", Delta: -1000, SourceType: "movement"},
		{ID: 2, PayloadCode: payload, CatID: "51015-RH",
			Storeroom: "SM01", BinLabel: "SHG:0015", Delta: -1000, SourceType: "movement"},
	}, testConfig())

	if len(got) != 2 {
		t.Fatalf("built %d rows, want 2 (one per manifest line)", len(got))
	}
	if got[0].PartNumber == got[1].PartNumber {
		t.Fatalf("both rows name %q. A kit's two lines are two different parts; naming the "+
			"payload on each books the same 1000 units twice — 2,000 where 1,000 moved.",
			got[0].PartNumber)
	}
	for i, want := range []string{"51015-LH", "51015-RH"} {
		if got[i].PartNumber != want {
			t.Errorf("row %d PartNumber = %q, want %q — the line's own part, not the kit's name",
				i, got[i].PartNumber, want)
		}
	}
	for i, r := range got {
		if r.PartNumber == payload {
			t.Errorf("row %d names the PAYLOAD CODE %q, which for a kit is the name of the "+
				"container and matches no line", i, payload)
		}
	}
}

// ── Bin is CMS's bin code ───────────────────────────────────────────────

// TestBuild_BinIsTheCMSCodeNotTheNodeOrTheCarrier: Bin is the configured CMS
// code, and neither the carrier label nor the node name, each of which the
// row also carries. It asserts both wrong answers are absent, not merely that
// the right one is there, since each would satisfy a weaker check.
//
// Scar: Bin carried the CARRIER label first, refused as longer than 10
// characters (labels are 12), then shingo's NODE NAME, which fits the cap and
// is still wrong: CMS reads Bin as a key into its own bin master, which names
// no shingo node. Two rounds of 400s.
func TestBuild_BinIsTheCMSCodeNotTheNodeOrTheCarrier(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	cfg.Bin = "FLOOR"
	row := txn(1, "PART-A", "W3U", "CARRIER-0010", "AMR-01", 24)
	row.LocationNodeID, row.LocationNodeName = 11, "SMN_01"

	got := Build([]*cms.Transaction{row}, cfg)
	if len(got) != 1 {
		t.Fatalf("built %d rows, want 1", len(got))
	}
	if got[0].Bin != "FLOOR" {
		t.Errorf("Bin = %q, want FLOOR — CMS's own bin code", got[0].Bin)
	}
	if got[0].Bin == row.BinLabel {
		t.Errorf("Bin is the carrier label again (%q) — refused for length", got[0].Bin)
	}
	if got[0].Bin == row.LocationNodeName {
		t.Errorf("Bin is the shingo node name again (%q) — not in CMS's bin master", got[0].Bin)
	}
}

// TestBuild_StockLocationAndBinAreTheTwoHalves: the storeroom is the coarse
// half and the bin the fine one, and they come from different properties. A row
// must carry both, and the boundary node name belongs to neither.
func TestBuild_StockLocationAndBinAreTheTwoHalves(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	cfg.Bin = "FLOOR"
	row := txn(1, "PART-A", "W3U", "CARRIER-0010", "AMR-01", 24)
	row.NodeID, row.NodeName = 14, "Supermarket Area"
	row.LocationNodeID, row.LocationNodeName = 11, "SMN_01"

	got := Build([]*cms.Transaction{row}, cfg)
	if got[0].StockLocation != "W3U" {
		t.Errorf("StockLocation = %q, want W3U", got[0].StockLocation)
	}
	if got[0].Bin != "FLOOR" {
		t.Errorf("Bin = %q, want FLOOR", got[0].Bin)
	}
}

// TestBuild_NoConfiguredBinSendsAnEmptyBin: a site that has not configured a
// bin code has none, and none can be invented. An empty field the middleware
// refuses is the honest answer; falling back to the node name or the carrier
// puts a value CMS cannot resolve behind a field that looks populated.
func TestBuild_NoConfiguredBinSendsAnEmptyBin(t *testing.T) {
	t.Parallel()
	row := txn(1, "PART-A", "W3U", "CARRIER-0010", "AMR-01", 24)
	row.LocationNodeID, row.LocationNodeName = 11, "SMN_01" // known, but not a CMS code
	got := Build([]*cms.Transaction{row}, testConfig())
	if got[0].Bin != "" {
		t.Errorf("Bin = %q, want empty when the site configures no bin", got[0].Bin)
	}
}

// TestBuild_ResourceDropsTheHyphenFromTheRobotID pins the 5-character contract:
// the hyphen is a separator, not identity, so dropping it is lossless. A revert
// is silent locally (every posting would be refused with a 400, and nothing
// here would fail), so this test is what catches one. An empty robot id stays
// empty: an operator drag has no robot, and inventing one is a false claim.
//
// Scar: the middleware refused AMR-07 with "Resource must be shorter than or
// equal to 5 characters".
func TestBuild_ResourceDropsTheHyphenFromTheRobotID(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ robotID, want string }{
		{"AMR-07", "AMR07"},
		{"AMR-01", "AMR01"},
		{"AMR-12", "AMR12"},
		{"", ""}, // operator drag: no robot, and none invented
	} {
		row := txn(1, "PART-A", "ASTEST", "CARRIER-0010", tc.robotID, 24)
		row.LocationNodeID, row.LocationNodeName = 11, "SMN_01"
		got := Build([]*cms.Transaction{row}, testConfig())
		if got[0].Resource != tc.want {
			t.Errorf("robot %q -> Resource %q, want %q", tc.robotID, got[0].Resource, tc.want)
		}
		if len(got[0].Resource) > 5 {
			t.Errorf("Resource %q is %d characters; the middleware caps it at 5",
				got[0].Resource, len(got[0].Resource))
		}
	}
}
