//go:build docker

package scenarios

import (
	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// upsertClaimLegacySimple upserts a style node claim, tolerating the retired
// "simple" swap mode: the store's allowlist refuses it as a configurable mode,
// and it survives only as legacy rows. Several release scenarios seed "simple"
// as a cheap base mode, so for it this upserts a configurable placeholder, then
// writes the three columns the seed asked for: the row shape the read path still
// tolerates. Every other mode goes straight to UpsertStyleNodeClaim, a blank mode
// failing loud; scenario claim seeds route through here so one seam owns the
// accommodation.
func upsertClaimLegacySimple(db *store.DB, in processes.NodeClaimInput) (int64, error) {
	if in.SwapMode != protocol.SwapModeSimple {
		return db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in)
	}
	want := in
	in.SwapMode = protocol.SwapModeSequential // placeholders to pass the allowlist
	in.InboundSource, in.OutboundDestination = "SEED-SRC", "SEED-DST"
	id, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in)
	if err != nil {
		return id, err
	}
	if _, err := db.DB.Exec(`UPDATE style_node_claims SET swap_mode='simple', inbound_source=?, outbound_destination=? WHERE id=?`,
		want.InboundSource, want.OutboundDestination, id); err != nil {
		return id, err
	}
	return id, nil
}
