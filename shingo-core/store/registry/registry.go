// Package registry holds Core's edge-station registry (edge_registry): enroll,
// introduce, register, heartbeat, claim, rename, rebind, remove and the stale
// sweep. The root store keeps one-line delegate methods on *store.DB.
//
// No statement both creates and mutates a station row. Enroll and Introduce
// INSERT and never update; Register and UpdateHeartbeat UPDATE by station_uid
// and never insert, so a register or heartbeat from an unknown uid writes
// nothing and is refused.
// PIN: TestCoverage_Register_UnknownStationIsRefusedAndWritesNothing
// PIN: TestCoverage_UpdateHeartbeat_UnknownStationIsRefusedAndWritesNothing
package registry

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"strconv"
	"time"

	"shingocore/domain"
)

// Edge is one registered edge station: domain.RegistryEdge under this
// package's name.
type Edge = domain.RegistryEdge

// ErrUnknownStation is Register's refusal when no station carries the
// presented uid. The register wrote nothing: an Edge cannot bring a station
// row into existence by asserting a uid at Register (Introduce makes one,
// unclaimed).
var ErrUnknownStation = errors.New("registry: no enrolled station with that uid")

// ErrAlreadyEnrolled is returned by Enroll and Introduce when the uid is taken.
// Enrolling mints, and minting one identity twice is a caller's bug, not a
// no-op to swallow; Introduce's caller, the register handler, takes it as the
// row existing.
var ErrAlreadyEnrolled = errors.New("registry: station uid already enrolled")

// Conflict reports that a register arrived from a machine other than the one
// this station is bound to. Not an error: Register still writes the row
// (TestCoverage_RegisterEdge_UpdatesAndKeepsTheFirstBinding says why).
type Conflict struct {
	StationUID string
	// Kind is "hostname" (a different box registered) or "instance" (a
	// process that had been displaced came back).
	Kind string
	// Bound is the hostname that first registered this station, which
	// Register keeps and Rebind changes.
	// PIN: TestCoverage_RegisterEdge_UpdatesAndKeepsTheFirstBinding
	Bound string
	// Claimant is the hostname that just registered and does not match.
	Claimant string
	// Count is how many conflicting registers this station has now seen,
	// including this one.
	Count      int64
	ConflictAt time.Time
}

func (c *Conflict) String() string {
	switch c.Kind {
	case "instance":
		return "station " + c.StationUID + " saw a previously-displaced edge process " +
			"register again (hostname " + c.Claimant + "). Two machines are alive on one " +
			"station uid — most likely two Pis flashed from one SD image, which share a " +
			"hostname and so are invisible to the hostname check (" +
			strconv.FormatInt(c.Count, 10) + " conflicting register(s) so far)"
	default:
		return "station " + c.StationUID + " is bound to hostname " + c.Bound +
			" but " + c.Claimant + " just registered as it (" +
			strconv.FormatInt(c.Count, 10) + " conflicting register(s) so far)"
	}
}

// NewStationUID mints an identity: "stn-" and 16 hex characters, 64 random
// bits. Opaque on purpose: a legible id looks like a name and gets edited,
// and the uid is a key, so people relabel a station through display_name
// (SetDisplayName). The prefix makes it recognisable in a log line, a consumer
// group name and a yaml file. Uniqueness is the database's, not the entropy's:
// Enroll inserts against a unique index, so a collision is a refused insert,
// not a silent merge.
func NewStationUID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("mint station uid: %w", err)
	}
	return "stn-" + hex.EncodeToString(b), nil
}

// Enroll mints a station: a uid and an operator's display name (the uid when
// blank). INSERT only: a taken uid is ErrAlreadyEnrolled. A new station is an
// enrollment; new hardware for an existing station is not: the operator reads
// the station's uid off Core (GetByUID) and puts it on the new Pi, so its
// history stays with it. That is why Core holds the uid: a first-boot id
// cannot be re-issued once its SD card dies. Enrolling is the acknowledgement,
// so claimed_at is set here, and an enrolled station never lists as
// unclaimed. The routing address (Address.Station) is the uid itself.
// PIN: TestCoverage_Enroll_MintsOnceAndRefusesTheSecond
func Enroll(db *sql.DB, uid, displayName string) (*Edge, error) {
	if uid == "" {
		return nil, errors.New("registry: enroll requires a station uid")
	}
	if displayName == "" {
		displayName = uid
	}
	var e Edge
	err := db.QueryRow(`
		INSERT INTO edge_registry (station_uid, display_name, registered_at, status, claimed_at)
		VALUES ($1, $2, NOW(), 'enrolled', NOW())
		ON CONFLICT DO NOTHING
		RETURNING id, station_uid, display_name, registered_at, status
	`, uid, displayName).Scan(
		&e.ID, &e.StationUID, &e.DisplayName, &e.RegisteredAt, &e.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAlreadyEnrolled
	}
	if err != nil {
		return nil, err
	}
	log.Printf("registry: ENROLLED station uid=%s display=%q — put `station_uid: %s` in that Pi's "+
		"/etc/shingo/shingoedge.yaml and restart shingoedge", e.StationUID, e.DisplayName, e.StationUID)
	return &e, nil
}

// Introduce records an edge that arrived carrying a uid Core has never seen,
// as a row marked unanswered: claimed_at NULL and display_name empty, so every
// surface that lists it shows that nobody has said what it is (an enrolled
// row is claimed and named). Creating it is safe because the Edge mints its
// uid (64 random bits) rather than composing it, so it reaches no other
// station's row, and a taken uid is ErrAlreadyEnrolled. Becoming an existing
// station still takes an operator putting that uid on the box.
// PIN: TestIntroduce_LandsUnclaimedAndDistinguishable
// PIN: TestIntroduce_CannotTakeOverAnotherStation
func Introduce(db *sql.DB, uid, hostname, version string) (*Edge, error) {
	if uid == "" {
		return nil, errors.New("registry: introduce requires a station uid")
	}
	var e Edge
	err := db.QueryRow(`
		INSERT INTO edge_registry (station_uid, display_name, hostname, version,
		                           registered_at, status, bound_hostname, claimed_at)
		VALUES ($1, '', $2, $3, NOW(), 'active', $2, NULL)
		ON CONFLICT DO NOTHING
		RETURNING id, station_uid, display_name, registered_at, status
	`, uid, hostname, version).Scan(
		&e.ID, &e.StationUID, &e.DisplayName, &e.RegisteredAt, &e.Status)
	if errors.Is(err, sql.ErrNoRows) {
		// The uid is taken, by an earlier station or a register that raced
		// this one; the caller takes it as the row existing.
		return nil, ErrAlreadyEnrolled
	}
	if err != nil {
		return nil, err
	}
	log.Printf("registry: UNCLAIMED STATION %s introduced itself from host %q. It is running and "+
		"its work is attributed to this uid. Say what it is on Core's Stations page — name it, or "+
		"if it REPLACES an existing station, put that station's uid on the box instead.",
		e.StationUID, hostname)
	return &e, nil
}

// Claim records a person's answer to "what is this station?": it stamps
// claimed_at once and sets display_name when one is given, reporting whether a
// row matched. It does not un-claim: claimed_at says whether anybody ever
// looked, not what the station is now.
// PIN: TestClaim_IsTheHumanAnswerAndIsOneWay
func Claim(db *sql.DB, uid, displayName string) (bool, error) {
	res, err := db.Exec(`
		UPDATE edge_registry
		SET claimed_at = COALESCE(claimed_at, NOW()),
		    display_name = CASE WHEN $2 <> '' THEN $2 ELSE display_name END
		WHERE station_uid = $1
	`, uid, displayName)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if n > 0 {
		log.Printf("registry: station %s claimed as %q", uid, displayName)
	}
	return n > 0, err
}

// Register records that an enrolled station is up. UPDATE only: an unknown uid
// writes nothing and is ErrUnknownStation. It returns, and logs, a Conflict
// when the hostname differs from the bound one, or when an instance (a random
// id the Edge draws once per process) returns after a newer one displaced it.
// A restart draws a new instance and moves the binding silently; two clones of
// one SD image, sharing hostname and uid, alternate, and only that recurs. An
// empty hostname or instance (a failed os.Hostname on the Edge, an older Edge)
// judges nothing and binds nothing. A detector, not a gate: the row is written
// either way (TestCoverage_RegisterEdge_UpdatesAndKeepsTheFirstBinding says why).
// PIN: TestCoverage_Register_InstanceRecurrenceCatchesTheSDCardClone
// PIN: TestCoverage_Register_RestartsNeverRecur
// PIN: TestCoverage_Register_EmptyHostnameNeitherClaimsNorConflicts
// PIN: TestCoverage_Register_EmptyInstanceIsNeverJudged
func Register(db *sql.DB, uid, hostname, instance, version, timezone string, schemaVersion sql.NullInt64) (*Conflict, error) {
	var boundHost string
	var count int64
	var at sql.NullTime
	var hostConflict, instConflict bool
	// One statement: the prev CTE takes the pre-update row FOR UPDATE, and the
	// CASEs and RETURNING judge it, since RETURNING alone sees the row this
	// UPDATE wrote. A read-then-write would let two racing registers each read
	// the other's row and record nothing.
	err := db.QueryRow(`
		WITH prev AS (
			SELECT station_uid, bound_hostname, bound_instance, prev_instance, conflict_count
			  FROM edge_registry WHERE station_uid = $1 FOR UPDATE
		)
		UPDATE edge_registry e SET
			hostname = $2,
			version = $4,
			timezone = $5,
			schema_version = $6,
			registered_at = NOW(),
			status = 'active',
			bound_hostname = CASE
				WHEN prev.bound_hostname = '' THEN $2 ELSE prev.bound_hostname END,
			prev_instance = CASE
				WHEN $3 <> '' AND prev.bound_instance NOT IN ('', $3)
				THEN prev.bound_instance ELSE prev.prev_instance END,
			bound_instance = CASE WHEN $3 <> '' THEN $3 ELSE prev.bound_instance END,
			bound_at = CASE
				WHEN $3 <> '' AND prev.bound_instance <> $3 THEN NOW() ELSE e.bound_at END,
			conflict_hostname = CASE
				WHEN prev.bound_hostname NOT IN ('', $2) AND $2 <> '' THEN $2
				ELSE e.conflict_hostname END,
			conflict_count = prev.conflict_count + CASE
				WHEN (prev.bound_hostname NOT IN ('', $2) AND $2 <> '')
				  OR ($3 <> '' AND prev.prev_instance = $3) THEN 1 ELSE 0 END,
			conflict_at = CASE
				WHEN (prev.bound_hostname NOT IN ('', $2) AND $2 <> '')
				  OR ($3 <> '' AND prev.prev_instance = $3) THEN NOW()
				ELSE e.conflict_at END
		FROM prev
		WHERE e.station_uid = prev.station_uid
		RETURNING prev.bound_hostname, e.conflict_count, e.conflict_at,
		          (prev.bound_hostname NOT IN ('', $2) AND $2 <> ''),
		          ($3 <> '' AND prev.prev_instance = $3)
	`, uid, hostname, instance, version, timezone, schemaVersion).Scan(
		&boundHost, &count, &at, &hostConflict, &instConflict)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUnknownStation
	}
	if err != nil {
		return nil, err
	}
	if !hostConflict && !instConflict {
		return nil, nil
	}
	c := &Conflict{StationUID: uid, Kind: "hostname", Bound: boundHost, Claimant: hostname, Count: count}
	if instConflict {
		c.Kind = "instance"
	}
	if at.Valid {
		c.ConflictAt = at.Time
	}
	// Logged here, so no caller has to remember the alarm. The returned
	// Conflict is for callers that do more: the register handler puts it in the
	// registration ack, so it reaches the Edge's journal too.
	log.Printf("registry: DUPLICATE EDGE IDENTITY — %s. "+
		"Two machines sharing one station uid share one registry row, one of them receives no "+
		"dispatch traffic (single-partition consumer group), and each register wipes the other's "+
		"demand routing and cell catalog. Enroll the second edge as its own station and put ITS "+
		"uid in that Pi's shingoedge.yaml; or if this station moved to a new box, rebind it "+
		"deliberately.", c)
	return c, nil
}

// Rebind moves a station's binding to a new machine and clears the conflict
// record, reporting whether a row matched. A register keeps the first bound
// hostname, so after a legitimate box replacement every register would
// mismatch and the alarm would stay lit; Rebind is the deliberate "this
// station lives here now", which a register cannot do to itself. It clears
// prev_instance too, so the recurrence detector is not armed against the one
// machine left.
// PIN: TestCoverage_Rebind_ClearsTheAlarmAndMovesTheBinding
func Rebind(db *sql.DB, uid, hostname string) (bool, error) {
	res, err := db.Exec(`
		UPDATE edge_registry
		SET bound_hostname = $2, bound_instance = '', prev_instance = '', bound_at = NOW(),
		    conflict_hostname = '', conflict_count = 0, conflict_at = NULL
		WHERE station_uid = $1
	`, uid, hostname)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n > 0 {
		log.Printf("registry: station %s rebound to hostname %s (conflict record cleared)", uid, hostname)
	}
	return n > 0, nil
}

// SetDisplayName renames a station for people, reporting whether a row matched.
// Safe because nothing is keyed on display_name: the uid is the identity, and
// the name crosses the wire as a label to show (protocol.EdgeHeartbeatAck's
// DisplayName, LoaderInfo.EdgeDisplayName), never as an identifier.
// PIN: TestCoverage_SetDisplayName_RenamesNothingThatIsKeyed
func SetDisplayName(db *sql.DB, uid, displayName string) (bool, error) {
	res, err := db.Exec(`UPDATE edge_registry SET display_name = $2 WHERE station_uid = $1`,
		uid, displayName)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// UpdateHeartbeat marks an enrolled station alive and returns its display_name,
// read back by the same statement so the ack names the station with no second
// read ("" when it has none). UPDATE only: found is false, and nothing is
// written, when no station carries the uid; the caller answers with
// edge.register_request. lag (the production tick shipper's backlog) and
// clockOffsetMS (the Edge's clock minus Core's) ride the same statement; a nil
// Pending or offset leaves the stored reading alone.
// PIN: TestCoverage_UpdateHeartbeat_UnknownStationIsRefusedAndWritesNothing
func UpdateHeartbeat(db *sql.DB, uid, timezone string, lag TickLag, clockOffsetMS *int64) (displayName string, found bool, err error) {
	err = db.QueryRow(`
		UPDATE edge_registry SET last_heartbeat = NOW(), status = 'active', timezone = $2,
			tick_pending              = COALESCE($3, tick_pending),
			tick_oldest_unsent_age_ms = COALESCE($4, tick_oldest_unsent_age_ms),
			tick_reported_at          = CASE WHEN $3::BIGINT IS NULL THEN tick_reported_at ELSE NOW() END,
			clock_offset_ms           = COALESCE($5, clock_offset_ms)
		WHERE station_uid = $1
		RETURNING display_name
	`, uid, timezone, lag.Pending, lag.OldestUnsentAgeMS, clockOffsetMS).Scan(&displayName)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return displayName, true, nil
}

// AddTickRejected adds n to a station's count of production ticks Core could
// not store (edge_registry.tick_rejected); the caller runs it for a page of
// ticks with a refusal in it. A station with no registry row counts nowhere,
// and the caller's per-tick log line is the record then.
func AddTickRejected(db *sql.DB, uid string, n int) error {
	_, err := db.Exec(`UPDATE edge_registry SET tick_rejected = tick_rejected + $2 WHERE station_uid = $1`, uid, n)
	return err
}

// TickLag is the production tick shipper's lag an edge reports on its
// heartbeat. Both nil means the heartbeat carried no report.
type TickLag struct {
	Pending           *int64
	OldestUnsentAgeMS *int64
}

const edgeColumns = `id, station_uid, display_name, hostname, version,
	       registered_at, last_heartbeat, status,
	       bound_hostname, bound_instance, prev_instance, bound_at, claimed_at,
	       conflict_hostname, conflict_count, conflict_at,
	       timezone,
	       tick_pending, tick_oldest_unsent_age_ms, tick_reported_at, tick_rejected,
	       schema_version, clock_offset_ms`

func scanEdge(sc interface{ Scan(...any) error }) (Edge, error) {
	var e Edge
	err := sc.Scan(&e.ID, &e.StationUID, &e.DisplayName, &e.Hostname, &e.Version,
		&e.RegisteredAt, &e.LastHeartbeat, &e.Status,
		&e.BoundHostname, &e.BoundInstance, &e.PrevInstance, &e.BoundAt, &e.ClaimedAt,
		&e.ConflictHostname, &e.ConflictCount, &e.ConflictAt,
		&e.Timezone,
		&e.TickPending, &e.TickOldestUnsentAgeMS, &e.TickReportedAt, &e.TickRejected,
		&e.SchemaVersion, &e.ClockOffsetMS)
	return e, err
}

// List returns every registered edge, ordered by display name then uid, with
// the binding and conflict columns, so a conflict is on the row wherever a
// station is shown.
func List(db *sql.DB) ([]Edge, error) {
	rows, err := db.Query(`SELECT ` + edgeColumns + ` FROM edge_registry ORDER BY display_name, station_uid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var edges []Edge
	for rows.Next() {
		e, err := scanEdge(rows)
		if err != nil {
			return nil, err
		}
		edges = append(edges, e)
	}
	return edges, rows.Err()
}

// GetByUID returns one station, or sql.ErrNoRows: the read an operator
// replacing a Pi takes the station's uid from (service NodeService.GetEdge),
// and the one the loader save checks a picked Edge against.
func GetByUID(db *sql.DB, uid string) (*Edge, error) {
	e, err := scanEdge(db.QueryRow(`SELECT `+edgeColumns+` FROM edge_registry WHERE station_uid = $1`, uid))
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// MarkStale sets status 'stale' on active edges whose last_heartbeat is older
// than threshold, and returns their uids. Postgres computes the cutoff
// (NOW() - $1::interval): UpdateHeartbeat stamps last_heartbeat on the
// database's clock, and a cutoff from the caller's clock would add the skew
// between the two hosts to the threshold, either way. A station still
// 'enrolled' (no heartbeat yet) has never claimed to be up and is not swept.
// PIN: TestCoverage_MarkStaleEdges
// PIN: TestCoverage_MarkStaleEdges_EnrolledButNeverStartedIsNotStale
func MarkStale(db *sql.DB, threshold time.Duration) ([]string, error) {
	rows, err := db.Query(`
		UPDATE edge_registry
		SET status = 'stale'
		WHERE status = 'active'
		  AND last_heartbeat IS NOT NULL
		  AND last_heartbeat < NOW() - $1::interval
		RETURNING station_uid
	`, pgInterval(threshold))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var staleIDs []string
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			return nil, err
		}
		staleIDs = append(staleIDs, sid)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(staleIDs) == 0 {
		return nil, nil
	}
	return staleIDs, nil
}

// pgInterval renders a Go duration as a Postgres interval literal in
// microseconds, Postgres' interval resolution. A sub-microsecond threshold
// renders as "0 microseconds", which still marks every heartbeat an earlier
// transaction wrote: NOW() is a transaction's start time. A negative
// duration renders as written, not clamped, so a caller's mistake shows.
// PIN: TestCoverage_MarkStaleEdges_ThresholdIsHonoured
func pgInterval(d time.Duration) string {
	return strconv.FormatInt(d.Microseconds(), 10) + " microseconds"
}
