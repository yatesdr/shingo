package engine

import (
	"database/sql"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// upsertClaimRetiredMode upserts a style node claim, tolerating a swap mode
// that cannot be persisted any more. Two modes are retired, and both survive as
// stored rows the read paths characterize:
//
//	simple       retired by the ingress lockdown. It survives as legacy DB
//	             rows. The changeover planner's refusal of a type with no
//	             trip of its own, the manual_swap guard and REQUEST's refusal
//	             of a type with no swap of its own are characterized on nodes
//	             whose stored claim mode is "simple".
//	manual_swap  retired by the loader ownership move. Core owns loader
//	             configuration and SynthClaim serves it, so a stored loader
//	             claim is a second authority; SetCoreLoaders quarantines any
//	             that appear and the upsert allowlist no longer accepts one.
//	             A stored row is read only at a node no Core loader names
//	             (claimAtNode asks the loader first), the state before the
//	             first non-empty sync; the tests below that seed one pin
//	             that arm.
//
// For a retired mode it upserts with a configurable placeholder and the two
// ends that one requires, then rewrites the three columns to what the seed
// asked for, the legacy row shape the read path tolerates; every other mode passes through to UpsertStyleNodeClaim. A
// seed here is not a claim that a plant has one. It is also where a seed's
// capacity lands (seedClaimCapacity).
func upsertClaimRetiredMode(db *store.DB, in processes.NodeClaimInput) (int64, error) {
	if err := seedClaimCapacity(db, in); err != nil {
		return 0, err
	}
	retired := in.SwapMode == protocol.SwapModeSimple || in.SwapMode == protocol.SwapModeManualSwap
	if !retired {
		return db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in)
	}
	want := in
	in.SwapMode = protocol.SwapModeSequential // placeholders to pass the allowlist
	in.InboundSource, in.OutboundDestination = "SEED-SRC", "SEED-DST"
	id, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in)
	if err != nil {
		return id, err
	}
	if _, err := db.DB.Exec(`UPDATE style_node_claims SET swap_mode=?, inbound_source=?, outbound_destination=? WHERE id=?`,
		string(want.SwapMode), want.InboundSource, want.OutboundDestination, id); err != nil {
		return id, err
	}
	return id, nil
}

// withManualSwap restores the loader mode to a walk over
// protocol.ConfigurableSwapModes(). manual_swap is not storable, but a claim
// still carries it at runtime (domain.Loader.SynthClaim stamps it on every
// Core-owned loader window) and reaches the dispatch and changeover builders,
// so a walker asking which modes reach a builder adds it back or stops covering
// a live path. pressPositionSwapMode is appended by hand where it is needed.
func withManualSwap(modes []protocol.SwapMode) []protocol.SwapMode {
	return append(modes, protocol.SwapModeManualSwap)
}

// seedClaimCapacity puts the capacity a seed asks for where the claim reads
// it: capacity resolves from payload_catalog on every read, keyed on
// payload_code, so the seam every engine seed routes through writes the catalog
// row. UOPCapacity on the input is not persisted, and a seed relying on it
// would read back 0. A seed naming no payload or no capacity needs nothing:
// zero is what an unknown payload resolves to.
func seedClaimCapacity(db *store.DB, in processes.NodeClaimInput) error {
	if in.PayloadCode == "" || in.UOPCapacity == 0 {
		return nil
	}
	var id int64
	err := db.DB.QueryRow(`SELECT id FROM payload_catalog WHERE code=?`, in.PayloadCode).Scan(&id)
	switch {
	case err == sql.ErrNoRows:
		_, err = db.DB.Exec(`INSERT INTO payload_catalog (id, name, code, uop_capacity, updated_at)
			VALUES ((SELECT COALESCE(MAX(id),0)+1 FROM payload_catalog), ?, ?, ?, datetime('now'))`,
			in.PayloadCode, in.PayloadCode, in.UOPCapacity)
		return err
	case err != nil:
		return err
	}
	_, err = db.DB.Exec(`UPDATE payload_catalog SET uop_capacity=? WHERE id=?`, in.UOPCapacity, id)
	return err
}

// changeoverSwapModes is every swap type the changeover planner has a trip
// for (buildChangeoverSwap): the configurable ones and the index press's
// per-position marker, which the fan-out synthesizes and no claim stores. Any
// other type (the retired "simple", a loader's manual_swap) is refused by name
// (TestChangeoverRules_13_ATypeWithNoTripOfItsOwnIsRefusedByName), so a walk of
// the changeover's builders has no legs of theirs to walk.
func changeoverSwapModes() []protocol.SwapMode {
	return append(protocol.ConfigurableSwapModes(), pressPositionSwapMode)
}
