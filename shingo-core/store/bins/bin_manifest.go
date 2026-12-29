package bins

import (
	"database/sql"
	"fmt"
	"log"
	"time"

	"shingo/protocol/clock"
	"shingocore/domain"
)

// ManifestEntry is one line of a bin's manifest: a part number, with an
// optional lot code and notes (domain.ManifestEntry).
type ManifestEntry = domain.ManifestEntry

// Manifest is the parsed form of a bin's manifest JSON field (domain.Manifest,
// which Bin.ParseManifest returns).
type Manifest = domain.Manifest

// SetManifest writes a bin's payload code, manifest and count, and unconfirms
// the manifest. Its callers are the dev seeder and test fixtures; a load goes
// through service.BinManifestService.
func SetManifest(db *sql.DB, binID int64, manifestJSON string, payloadCode string, uopRemaining int) error {
	_, err := db.Exec(`UPDATE bins SET payload_code=$1, manifest=$2, uop_remaining=$3, manifest_confirmed=false, updated_at=$5 WHERE id=$4`,
		payloadCode, manifestJSON, uopRemaining, binID, clock.Now().UTC())
	return err
}

// Produced is what a produce record writes onto a carrier besides the payload
// code. The zero value is the produce tick's first-delta bind.
type Produced struct {
	// Manifest is the parts list as JSON. nil writes the payload's template
	// manifest (templateManifestSQL), built in the statement.
	Manifest *string
	// Count is the carrier's new count. A record that carries a count starts
	// the carrier's contents over, so it also unconfirms the manifest and
	// stamps updated_at. nil leaves all three alone: the produce tick's bind
	// writes no count (the delta applied after it owns uop_remaining), and
	// un-confirming a carrier on a rebind would change what may source it.
	Count *int
	// Undeclared is the carrier verdict when the caller has already judged
	// it. nil has the statement judge it from the same rule
	// (UndeclaredCarrierRuleSQL), which costs no extra statement on the
	// delta path the produce tick runs under.
	Undeclared *bool
	// FlagAnomaly stamps anomaly_at, keeping a standing stamp: the tick's
	// rebind over units of another payload marks the carrier for a cycle
	// count. It gates nothing.
	FlagAnomaly bool
}

// templateManifestSQL is the manifest the payload named by $1 gives a bin: its
// template lines' part numbers in template order, `{"items":[]}` when it has
// none. It is the shape BinManifestService.resolveTemplateManifest marshals for
// every load and produce write, built in-statement so the produce tick's bind
// stays one UPDATE. The COALESCE matters: jsonb_agg over zero rows is NULL, and
// an empty template must still write an empty list rather than keep the old
// label's parts under the new code.
const templateManifestSQL = `jsonb_build_object('items', COALESCE((
		SELECT jsonb_agg(jsonb_build_object('part_number', pm.part_number) ORDER BY pm.id)
		  FROM payload_manifest pm
		  JOIN payloads p ON p.id = pm.payload_id
		 WHERE p.code = $1), '[]'::jsonb))`

// RecordProducedTx is the produce writer: the statement that records what a
// station made onto the carrier in hand, for produce finalize
// (service.RecordProducedBin) and a produce stroke's bind (uop's bindProduced).
// It is the one exemption from the held-carrier check every load door runs
// (refuseHeldCarrierTx): the carrier in hand is routinely one the station's own
// order has claimed, and the record lands after, often after the lift.
// payload_code and the manifest are written together; undeclared_carrier_at
// follows the carrier rule for the new payload, keeping a standing stamp and
// clearing a stale one. delta_epoch is untouched: a bind must not start a new
// generation (the station's next count would be discarded); finalize bumps it.
// PIN: TestBinContentsWriters_TheLoadWriteRunsTheCheck
func RecordProducedTx(tx *sql.Tx, binID int64, payloadCode string, p Produced) error {
	_, err := tx.Exec(`UPDATE bins b SET payload_code=$1,
		manifest=COALESCE($2::jsonb, `+templateManifestSQL+`),
		uop_remaining=COALESCE($3::integer, b.uop_remaining),
		manifest_confirmed=CASE WHEN $3::integer IS NULL THEN b.manifest_confirmed ELSE false END,
		updated_at=CASE WHEN $3::integer IS NULL THEN b.updated_at ELSE NOW() END,
		anomaly_at=CASE WHEN $4 THEN COALESCE(b.anomaly_at, NOW()) ELSE b.anomaly_at END,
		undeclared_carrier_at=CASE WHEN COALESCE($5::boolean, `+UndeclaredCarrierRuleSQL("$1", "b.bin_type_id")+`)
			THEN COALESCE(b.undeclared_carrier_at, NOW()) ELSE NULL END
		WHERE b.id=$6`, payloadCode, p.Manifest, p.Count, p.FlagAnomaly, p.Undeclared, binID)
	return err
}

// loadedAtLayouts are the timestamp layouts resolveLoadedAt accepts, tried in
// order. The Edge sends RFC3339 UTC (protocol.OrderIngestRequest.ProducedAt),
// so that is first; the rest are the zoneless forms admin paths, older data
// and tests produce, each with optional fractional seconds. time.Parse reads a
// zoneless layout as UTC, which is the intent: a zoneless value re-localized to
// the session TimeZone skews FIFO order, and the session is pinned to UTC as
// well (store's pgxConnConfig). Parsing beats stamping server time instead.
// PIN: TestResolveLoadedAt
var loadedAtLayouts = []string{
	time.RFC3339Nano,                      // 2006-01-02T15:04:05[.frac]Z07:00 (subsumes RFC3339)
	"2006-01-02T15:04:05.999999999",       // T-separated, zoneless -> UTC
	"2006-01-02 15:04:05.999999999-07:00", // space-separated, with offset
	"2006-01-02 15:04:05.999999999",       // space-separated, zoneless -> UTC
}

// resolveLoadedAt converts the Edge's producedAt into loaded_at, a definite UTC
// instant. Empty falls back to now with no error; a value matching no
// loadedAtLayouts entry falls back to now with an error, so the caller can
// report the broken input. A time.Time, not a string, so the driver binds an
// instant into TIMESTAMPTZ rather than a zoneless literal the session would
// re-localize (FindSourceFIFO orders on it).
func resolveLoadedAt(producedAt string, now time.Time) (time.Time, error) {
	if producedAt == "" {
		return now, nil
	}
	for _, layout := range loadedAtLayouts {
		if t, err := time.Parse(layout, producedAt); err == nil {
			return t.UTC(), nil
		}
	}
	return now, fmt.Errorf("unparseable producedAt %q (want RFC3339 or 2006-01-02 15:04:05)", producedAt)
}

// ConfirmManifest marks a bin's manifest as confirmed by an operator.
// producedAt is the Edge-side timestamp (RFC3339) of when the operator
// finalized the bin; empty falls back to server time.
func ConfirmManifest(db *sql.DB, binID int64, producedAt string) error {
	loadedAt, err := resolveLoadedAt(producedAt, clock.Now().UTC())
	if err != nil {
		log.Printf("bins: ConfirmManifest bin %d: %v; using server time", binID, err)
	}
	_, err = db.Exec(`UPDATE bins SET manifest_confirmed=true, loaded_at=$1, updated_at=$3 WHERE id=$2`,
		loadedAt, binID, clock.Now().UTC())
	return err
}

// ConfirmManifestTx is ConfirmManifest inside a caller's transaction. Returns
// the resolved loaded_at plus the bin's current uop_remaining and payload_code
// so the caller can write a same-tx bin_uop_ledger row for the confirm. It
// parses producedAt as ConfirmManifest does (resolveLoadedAt).
func ConfirmManifestTx(tx *sql.Tx, binID int64, producedAt string) (loadedAt time.Time, uop int, payloadCode string, err error) {
	var perr error
	loadedAt, perr = resolveLoadedAt(producedAt, clock.Now().UTC())
	if perr != nil {
		log.Printf("bins: ConfirmManifestTx bin %d: %v; using server time", binID, perr)
	}
	if err = tx.QueryRow(`UPDATE bins SET manifest_confirmed=true, loaded_at=$1, updated_at=$3
		WHERE id=$2 RETURNING uop_remaining, payload_code`, loadedAt, binID, clock.Now().UTC()).Scan(&uop, &payloadCode); err != nil {
		err = fmt.Errorf("confirm manifest bin %d: %w", binID, err)
	}
	return loadedAt, uop, payloadCode, err
}

// GetManifest fetches a bin and parses its manifest. The Bin type
// owns the JSON-decoding logic (domain.Bin.ParseManifest); this
// helper just stitches a DB read to that pure-data step.
func GetManifest(db *sql.DB, binID int64) (*Manifest, error) {
	bin, err := Get(db, binID)
	if err != nil {
		return nil, err
	}
	return bin.ParseManifest()
}

// FindSourceFIFO returns the FIFO-oldest sourceable bin of payloadCode (by
// loaded_at, else created_at, then id), skipping bins at excludeNodeID when it
// is non-zero: the caller passes the order's destination, so it asks no
// same-node retrieve. sql.ErrNoRows when none matches or payloadCode is
// empty. The eligibility is bins.BinSourceableSQL whole; this reader adds only
// the order and the exclusion, and should spell no part of it.
// PIN: TestSourcingReadersSpellNothingThemselves, TestB1_FIFOTieBreaksByID
//
// BinSourceableSQL fails closed on a status it does not name, so a bin in an
// off-spec status is neither sourced nor pooled: it reads as a shortage.
func FindSourceFIFO(db *sql.DB, payloadCode string, excludeNodeID int64) (*Bin, error) {
	// An empty payloadCode is a caller's bug: an unattached bin stores
	// payload_code '' (not NULL), so it would match every one of them. It is
	// refused before the query, with the finders' none-found sentinel.
	if payloadCode == "" {
		return nil, sql.ErrNoRows
	}
	row := db.QueryRow(fmt.Sprintf(`%s
		WHERE b.payload_code = $1
		  AND %s
		  AND ($2 = 0 OR b.node_id != $2)
		-- b.id breaks a load-time tie: the seeder and a burst of arrivals stamp
		-- loaded_at to the same instant, and LIMIT 1 over a tie was whatever the
		-- plan returned (B1, TestB1_FIFOTieBreaksByID).
		ORDER BY COALESCE(b.loaded_at, b.created_at) ASC, b.id ASC
		LIMIT 1`, BinJoinQuery, BinSourceableSQL("$1")), payloadCode, excludeNodeID)
	return ScanBin(row)
}
