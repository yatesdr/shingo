package service

import (
	"database/sql"

	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/payloads"
)

// BinManifestStore is the narrow DB surface BinManifestService depends on,
// declared consumer-side: *store.DB satisfies it structurally, and a test may
// drop a fake into BinManifestService.db. Most of the service is transactional
// SQL with same-tx ledger rows, so most of its tests need a real database.
type BinManifestStore interface {
	// Begin serves every transactional method. It returns a concrete *sql.Tx
	// because the bodies run raw SQL on it, so a test that drives them needs a
	// real Postgres.
	Begin() (*sql.Tx, error)

	// Exec and QueryRow let BinManifestStore satisfy audit.BinUOPExecer when
	// AuditReleaseOverride passes the store to audit.AppendBinUOPOverride;
	// QueryRow numbers epoch_seq (audit.NextBinUOPEpochSeq).
	Exec(query string, args ...any) (sql.Result, error)
	QueryRow(query string, args ...any) *sql.Row

	// Bin manifest mutations.
	ConfirmBinManifest(binID int64, producedAt string) error
	ClaimBin(binID, orderID int64) error

	// High-level audit-row append (legacy audit table, not bin_uop_ledger
	// — that one is reached via Exec / the BinUOPExecer interface).
	AppendAudit(entityType string, entityID int64, action, oldValue, newValue, actor string) error

	// Payload-template lookups for SetFromTemplate. *store.DB has typed
	// wrappers for the payloads-package free functions; using them here
	// keeps the interface method-only (no embedded-field access).
	GetPayloadByCode(code string) (*payloads.Payload, error)
	ListPayloadManifest(payloadID int64) ([]*payloads.ManifestItem, error)

	// Partial homes, for LoadAtLine: a load at a window inside a partial home
	// of its part must declare its count, and the declaration is when the
	// carrier is held from.
	GetBin(id int64) (*bins.Bin, error)
	InPartialHomeOf(nodeID int64, payloadCode string) (bool, error)
	StampHeldSince(binID int64) error
	// A LOAD onto a bare cart judges and writes the carrier it now carries.
	StampCarrierForLoad(binID int64) (*int64, error)
	RestoreBinType(binID, typeID int64) error
}

// Compile-time check that *store.DB satisfies BinManifestStore. If the
// store package drops or renames any of the methods above, this
// assertion catches it before the build fails somewhere further
// downstream.
var _ BinManifestStore = (*store.DB)(nil)
