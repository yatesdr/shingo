// Package capacity resolves a claim's UOP capacity, and its part's pieces per
// cycle, from the payload catalog Core syncs, in the claim read's own SELECT.
// It lives under store/internal because store/processes and the root store
// both need it, and a store sub-package may not import a sibling aggregate
// (the store-sub-pkg-isolation rule in .golangci.yml).
//
// A claim's capacity is Core's number, read, not copied: the claim row holds no
// copy (Edge v60 dropped the column), and SQL resolves it on every claim read,
// so each reader of NodeClaim.UOPCapacity gets Core's number with no round
// trip and no database handle of its own.
// PIN: TestClaimCapacity_ResolvesFromCatalogNotTheStoredCopy
package capacity

import (
	"log"
	"strconv"
	"sync"
)

// Unknown is what the resolution answers when the catalog has no row
// for the claim's payload code. It is distinct from a catalog capacity of 0 so
// that "we do not know" can be logged and a genuine zero cannot be.
const Unknown = -1

// SQL is the SELECT-list expression that resolves a claim's UOP
// capacity. table is the claim table's name or alias as the surrounding query
// spells it, because the correlated subquery has to name the outer row.
//
// Pair it with Resolved, which turns the raw column into the number
// readers use.
func SQL(table string) string {
	return `COALESCE((SELECT pc.uop_capacity FROM payload_catalog pc WHERE pc.code = ` +
		table + `.payload_code), ` + strconv.Itoa(Unknown) + `)`
}

// unknownPayloadLogged keeps the "catalog does not know this payload" warning
// to once per code. The claim reads below it run on every publish and every
// operator action, so logging each one would be a line per read.
var unknownPayloadLogged sync.Map

// Resolved normalises what SQL scanned. An unknown payload
// answers 0 — the same "no capacity known" every reader already handles, and
// never a guess — and says so once.
//
// An empty payload code is not a complaint: manual_swap claims carry their
// switchable set in allowed_payload_codes and bind no single payload, so there
// is nothing to look up and nothing wrong.
func Resolved(raw int, payloadCode string) int {
	if raw != Unknown {
		return raw
	}
	if payloadCode == "" {
		return 0
	}
	if _, seen := unknownPayloadLogged.LoadOrStore(payloadCode, struct{}{}); !seen {
		log.Printf("catalog: no payload_catalog row for %q — capacity reads 0 until Core syncs it", payloadCode)
	}
	return 0
}

// PiecesPerCycleSQL is the SELECT-list expression that resolves a claim's
// pieces per cycle, 0 when it does not give one; pair it with PiecesPerCycle.
// It is the part's manifest line's ratio in Core (payload_manifest's
// parts_per_cycle, carried in payload_catalog.manifest), by which an assembly
// that uses more than one piece a cycle draws its counter's step (engine
// handleConsumeTick, handleABFallthrough). Exactly one manifest line gives
// that line's ratio; anything else gives 1 (a kit keeps one per stroke; no
// lines or no row is a part nobody set a ratio on). It is protocol.UOPRatio
// in SQL.
// PIN: TestClaimPiecesPerCycle_AgreesWithTheCountExamples
func PiecesPerCycleSQL(table string) string {
	return `COALESCE((SELECT CASE WHEN json_valid(pc.manifest) AND json_array_length(pc.manifest) = 1
		THEN CAST(json_extract(pc.manifest, '$[0].parts_per_cycle') AS INTEGER) END
		FROM payload_catalog pc WHERE pc.code = ` + table + `.payload_code), 0)`
}

// PiecesPerCycle normalises what PiecesPerCycleSQL scanned: a ratio below 1
// (none given, or a value Core would refuse) is 1.
func PiecesPerCycle(raw int) int {
	return max(raw, 1)
}
