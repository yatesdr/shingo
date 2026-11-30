package robotconfidence

import (
	"database/sql"
	"strconv"
	"strings"
	"time"
)

// Geometry version on the aggregation key. Maps are edited close to daily,
// and a day row that averaged across an edit would be a blend presented as a
// measurement; the version in the key splits the day into one row per
// geometry.
// PIN: TestRollUp_MidDayEditSplitsTheDay

// VersionResolver supplies, per sample, the id of the lane-geometry version
// in force when the reading was taken.
//
// An interface rather than a direct dependency, so the two packages do not
// have to import each other. It is REQUIRED: version_id is NOT NULL, so a
// roll-up without a resolver would quarantine every sample and silently write
// nothing, and RollUp rejects that rather than degrading into it.
type VersionResolver interface {
	Load(db *sql.DB, from, to time.Time) (VersionLookup, error)
}

// VersionLookup answers the per-sample question.
type VersionLookup interface {
	At(area, lane string, at time.Time) *int64
}

// versionSep separates the lane key from its version. \x01 rather than \x00
// because Segment.Key already uses \x00 between area and lane, and reusing it
// would make the key ambiguous to split.
const versionSep = '\x01'

// versionedKey extends a lane key with the geometry version. RollUp counts an
// unversioned reading (UnversionedSamples) and returns before building a key,
// so no row it writes has a nil version; the nil branch is a guard for the
// NOT NULL column, not a state the writer produces.
func versionedKey(laneKey string, versionID *int64) string {
	if versionID == nil {
		return laneKey + string(versionSep)
	}
	return laneKey + string(versionSep) + strconv.FormatInt(*versionID, 10)
}

// splitVersionedKey reverses versionedKey.
func splitVersionedKey(key string) (laneKey string, versionID *int64) {
	i := strings.LastIndexByte(key, versionSep)
	if i < 0 {
		return key, nil
	}
	laneKey = key[:i]
	rest := key[i+1:]
	if rest == "" {
		return laneKey, nil
	}
	v, err := strconv.ParseInt(rest, 10, 64)
	if err != nil {
		// An unparseable version is treated as absent rather than guessed
		// at. It cannot happen from versionedKey's own output; if it ever
		// does, "we do not know which geometry" is the true answer.
		return laneKey, nil
	}
	return laneKey, &v
}

// AreaClassResolver supplies each declared zone's class as of an instant. An
// interface, as VersionResolver is, because robotconfidence and sceneversion
// do not import each other; the adapter lives in the store delegate that
// knows both. Optional (RollUpConfig.AreaClasses).
type AreaClassResolver interface {
	// ClassesAt returns area id -> class name for the zones in force at an
	// instant. Ids are NORMALISED to the map's zero-padded spelling.
	ClassesAt(db *sql.DB, at time.Time) (map[string]string, error)
}

// parsePGTextArray decodes Postgres's TEXT[] output form into a Go slice. The
// pgx database/sql shim binds a []string into a TEXT[] and cannot scan one
// back: the value arrives as the literal "{8,12}". So the literal is parsed,
// including the quoting Postgres applies to an element holding a comma, a
// quote, a backslash, a brace or whitespace, which area ids do not need yet.
// Not array_to_string() in the query (an id holding the separator would
// split), and not unnest() in SQL (the mismatch and reloc filters would then
// live twice).
// PIN: TestParsePGTextArray
func parsePGTextArray(s string) []string {
	if len(s) < 2 || s[0] != '{' || s[len(s)-1] != '}' {
		return nil
	}
	body := s[1 : len(s)-1]
	if body == "" {
		return []string{}
	}
	out := []string{}
	var cur []byte
	inQuotes := false
	for i := 0; i < len(body); i++ {
		c := body[i]
		switch {
		case inQuotes && c == '\\' && i+1 < len(body):
			i++
			cur = append(cur, body[i])
		case c == '"':
			inQuotes = !inQuotes
		case c == ',' && !inQuotes:
			out = append(out, string(cur))
			cur = cur[:0]
		default:
			cur = append(cur, c)
		}
	}
	return append(out, string(cur))
}
