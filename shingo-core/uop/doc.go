// Package uop is Core's chokepoint for Unit-of-Production state. Its
// InventoryDeltaService (applier.go) applies the Edge's BinUOPDelta envelopes to
// bins.uop_remaining (what each message's running net says has not landed,
// ordered in inventory_delta_dedup), writes the audit rows, and clears the
// manifest when a capture_reduction leaves a bin at or below zero. It sets
// lineside_buckets, Core's mirror of the Edge's piles, to each
// LinesideBucketLevel; the Edge writes the piles and Core does not. Its twin,
// shingo-edge/uop, is authoritative for at-node counts (docs/uop-architecture.md).
// The bin_uop_ledger writers live in store/audit, shared with
// service.BinManifestService.
package uop
