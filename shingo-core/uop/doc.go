// Package uop is Core's chokepoint for Unit-of-Production state. Its
// InventoryDeltaService (applier.go) runs the effects of each stroke counted
// from a station's log (CountedTx: a produce stroke's bind, a negative
// crossing, a capture's clear at or below zero), writing the audit rows. It
// sets lineside_buckets, Core's mirror of the Edge's piles, to each
// LinesideBucketLevel, ordered in inventory_delta_dedup; the Edge writes the
// piles and Core does not. Its twin,
// shingo-edge/uop, is authoritative for at-node counts (docs/uop-architecture.md).
// The bin_uop_ledger writers live in store/audit, shared with
// service.BinManifestService.
package uop
