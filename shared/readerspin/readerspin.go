// Package readerspin holds the counting build's readers pin as data: a script
// on a synthetic plant (script.json, in the plant's UTC); each Edge reader's
// value at its checkpoints (edge.golden) and the messages the Edge sent Core
// (edge-out.json), from shingo-edge/engine; each Core reader's value
// (core.golden) and the corrections Core sent back (core-out.json), from
// integration/scenarios; the release before's run of the script (before/),
// which both halves start from where the log begins; and
// named-differences.json, which classes each value as kept, changed by a
// named decision, or awaiting the owner's.
//
// PIN: TestReadersPin_TheEdgesReaders, TestReadersPin_TheCoresReaders, TestNamedDifferences_ClassEveryValue
// PIN: TestReadersPin_BeforeAndAfter, TestReleaseBefore_IsOfThisScriptAndHoldsNoSecret
package readerspin

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"
)

//go:embed script.json
var rawScript []byte

//go:embed edge-out.json
var rawEdgeOut []byte

//go:embed core-out.json
var rawCoreOut []byte

//go:embed named-differences.json
var rawDifferences []byte

// The files' names, for the tests that write them (each from its own module).
const (
	ScriptFile      = "script.json"
	EdgeGoldenFile  = "edge.golden"
	EdgeOutFile     = "edge-out.json"
	CoreGoldenFile  = "core.golden"
	CoreOutFile     = "core-out.json"
	DifferencesFile = "named-differences.json"
)

// The release before's run of the script, in BeforeDir: the tree before the
// flip, which counted from the old stream, played the whole script and wrote
// its goldens (EdgeGoldenFile, CoreGoldenFile) and each half's database where
// the log begins, at the upgrade (EdgeAtUpgradeFile, CoreAtUpgradeFile). Each
// half of this tree starts from its database there, so before and after are
// one script on the two streams. BeforeRegen makes them all; each file's
// first lines name the tree and the script (BeforeHeader).
const (
	BeforeDir         = "before"
	EdgeAtUpgradeFile = "edge-at-upgrade.sql"
	CoreAtUpgradeFile = "core-at-upgrade.sql"
	BeforeRegen       = "bash scripts/readers-pin-before.sh"
)

// ScriptSum is the checked-in script's sha256, which the release before's
// files carry (BeforeHeader): a script they were not made from is stale.
func ScriptSum() string {
	sum := sha256.Sum256(rawScript)
	return hex.EncodeToString(sum[:])
}

// BeforeHeader is the script sum a release-before file names on a line
// "<comment> script sha256 <hex>", "" when none does.
func BeforeHeader(text string) string {
	for _, line := range strings.SplitN(text, "\n", 8) {
		if _, sum, ok := strings.Cut(line, " script sha256 "); ok {
			return strings.TrimSpace(sum)
		}
	}
	return ""
}

// A release-before database file writes each stamp the wall clock made (one
// past the script: the database's or Go's now, not the script's) as
// WallStamp, or WallStampT where the stamp has a T. AtWallClock writes now
// there, as a database upgraded at now holds the stamps of the moments before
// it (a migration that keeps the last days by the wall clock keeps them).
const (
	WallStamp  = "{{wall}}"
	WallStampT = "{{wallT}}"
)

// AtWallClock is dump with each wall-clock stamp written at now, in UTC.
func AtWallClock(dump string, now time.Time) string {
	now = now.UTC()
	dump = strings.ReplaceAll(dump, WallStampT, now.Format("2006-01-02T15:04:05"))
	return strings.ReplaceAll(dump, WallStamp, now.Format("2006-01-02 15:04:05"))
}

// SchemaVersion is the schema version a release-before database file is at,
// from its line "-- <half> schema v<N>".
func SchemaVersion(text string) (int, error) {
	for _, line := range strings.SplitN(text, "\n", 8) {
		if _, v, ok := strings.Cut(line, " schema v"); ok && strings.HasPrefix(line, "--") {
			var n int
			if _, err := fmt.Sscan(v, &n); err == nil {
				return n, nil
			}
		}
	}
	return 0, fmt.Errorf("readerspin: no schema version line in the first lines")
}

// Script is the plant and its events.
type Script struct {
	Note      string    `json:"note"`
	Station   string    `json:"station"`
	PLC       string    `json:"plc"`
	Start     time.Time `json:"start"`
	LogBegins time.Time `json:"log_begins"`
	Parts     []Part    `json:"parts"`
	Processes []Process `json:"processes"`
	Carts     []Cart    `json:"carts"`
	Events    []Event   `json:"events"`
}

// Part is a payload: its code, its pack and the CATID its program reports.
type Part struct {
	Code     string `json:"code"`
	Capacity int    `json:"capacity"`
	CATID    int64  `json:"catid"`
}

// Process is a line: its counter's MES struct (slot 1 counted), its styles,
// the A/B pair's active-pull side, its pile and its station counter.
type Process struct {
	Name           string  `json:"name"`
	Struct         string  `json:"struct"`
	Styles         []Style `json:"styles"`
	ActivePull     string  `json:"active_pull,omitempty"`
	Pile           *Pile   `json:"pile,omitempty"`
	StationCounter string  `json:"station_counter,omitempty"`
	StartCount     int64   `json:"start_count"`
}

// Style is a style with its pinned CATID and its claims.
type Style struct {
	Name   string  `json:"name"`
	CATID  int64   `json:"catid"`
	Active bool    `json:"active,omitempty"`
	Claims []Claim `json:"claims"`
}

// Claim is a style's claim at a node.
type Claim struct {
	Node         string `json:"node"`
	Role         string `json:"role"`
	Swap         string `json:"swap"`
	Part         string `json:"part"`
	Paired       string `json:"paired,omitempty"`
	Strict       bool   `json:"strict,omitempty"`
	TolerancePct int    `json:"tolerance_pct,omitempty"`
	HoldLimit    int    `json:"hold_limit,omitempty"`
}

// Pile is parts left at a node's lineside before the script starts.
type Pile struct {
	Node string `json:"node"`
	Part string `json:"part"`
	Qty  int    `json:"qty"`
}

// Cart is a carrier Core holds: its id, label, part, count and generation as
// the script starts, and the storage node it waits at.
type Cart struct {
	ID    int64  `json:"id"`
	Label string `json:"label"`
	Part  string `json:"part"`
	Count int    `json:"count"`
	Epoch int64  `json:"epoch"`
	Home  string `json:"home"`
}

// Event is one thing that happens. At is when; for a cart word (land, lift,
// retire) it is Core's move, Heard when the Edge hears the word (empty: at
// At) and Never a word the Edge never hears. Run expands to Polls polls,
// Every apart, the first at At. The other fields are each kind's arguments;
// Order names what moved the cart: a leg of Node's swap (evac or supply), or
// the Material page's move (material).
// Epoch, Count and Seq on a cart word are the values Core's move gives the
// word: the Core half holds the generation, count and stamp to its own move.
type Event struct {
	At      time.Time  `json:"at"`
	Heard   *time.Time `json:"heard,omitempty"`
	Never   bool       `json:"never,omitempty"`
	Kind    string     `json:"kind"`
	Process string     `json:"process,omitempty"`
	Node    string     `json:"node,omitempty"`
	Cart    int64      `json:"cart,omitempty"`
	Count   *int       `json:"count,omitempty"`
	Epoch   int64      `json:"epoch,omitempty"`
	Seq     int64      `json:"seq,omitempty"`
	Strokes int        `json:"strokes,omitempty"`
	Polls   int        `json:"polls,omitempty"`
	Every   string     `json:"every,omitempty"`
	Value   string     `json:"value,omitempty"`
	Slot    int        `json:"slot,omitempty"`
	Until   *time.Time `json:"until,omitempty"`
	Name    string     `json:"name,omitempty"`
	Order   string     `json:"order,omitempty"`
	Note    string     `json:"note,omitempty"`
	// Was is the generation the release before's run gives a cart word whose
	// generation a later tree changed (a lift that ends none), so that run is
	// fed as it was (before/port.diff, EpochBefore). This tree reads Epoch.
	Was int64 `json:"was,omitempty"`
}

// The event kinds.
const (
	KindLand       = "land"       // Core lands Cart at Node: Count, Epoch, Seq as its move left them
	KindLift       = "lift"       // Core lifts Cart from Node: Epoch (the cart's; a lift starts none), Seq
	KindRetire     = "retire"     // Core retires Cart at Node: Seq of the retire
	KindPoll       = "poll"       // one counted poll of Process: Strokes since the last
	KindRun        = "run"        // Polls polls of Process, Every apart, Strokes each
	KindCATID      = "catid"      // the PLC's program at Process reports part Value on its counting slot
	KindMoveCount  = "move_count" // the PLC moves Process's count to Slot
	KindSlotWatch  = "slot_watch" // the MES slot watch's pass
	KindRepoint    = "repoint"    // a person re-points Process's counter to Slot
	KindCount      = "count"      // a person counts the cart at Node: Count
	KindRequest    = "request"    // the operator's REQUEST at a produce Node
	KindStaged     = "staged"     // Core says the swap's legs at Node are staged
	KindRelease    = "release"    // the operator's RELEASE at Node
	KindMaterial   = "material"   // a person's RELEASE at Node's Material page: Count typed, or none
	KindDone       = "done"       // Core delivers and confirms the legs of Node's swap
	KindSwitch     = "switch"     // a person switches Process to style Value
	KindOutage     = "outage"     // Core unreachable from At until Until
	KindCheckpoint = "checkpoint" // every reader's value, recorded as Name
	KindLogBegins  = "log_begins" // where the log begins: today nothing happens here; a checkpoint
)

// Load decodes the checked-in script and expands its runs, in time order (a
// stable sort: two events at one time keep the file's order).
func Load() (*Script, error) {
	var s Script
	if err := json.Unmarshal(rawScript, &s); err != nil {
		return nil, fmt.Errorf("readerspin: script: %w", err)
	}
	var out []Event
	for _, ev := range s.Events {
		if ev.Kind != KindRun {
			out = append(out, ev)
			continue
		}
		every, err := time.ParseDuration(ev.Every)
		if err != nil || every <= 0 || ev.Polls <= 0 {
			return nil, fmt.Errorf("readerspin: run at %s: every %q polls %d", ev.At, ev.Every, ev.Polls)
		}
		for i := 0; i < ev.Polls; i++ {
			out = append(out, Event{At: ev.At.Add(time.Duration(i) * every), Kind: KindPoll, Process: ev.Process, Strokes: ev.Strokes})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	s.Events = out
	return &s, nil
}

// HeardAt is when the Edge hears a cart word: Heard, else At.
func (e Event) HeardAt() time.Time {
	if e.Heard != nil {
		return *e.Heard
	}
	return e.At
}

// IsCartWord reports whether the event is a move Core makes and tells the Edge.
func (e Event) IsCartWord() bool {
	return e.Kind == KindLand || e.Kind == KindLift || e.Kind == KindRetire
}

// WallClock stands in a captured body for a value the Edge stamps from the
// wall clock, not the process clock the script sets: the RELEASE's ingest
// produced_at. The Core half stamps it with the step's At.
const WallClock = "WALL-CLOCK"

// Out is one step of the Edge's side of the script as Core receives it: a
// script event the Edge has applied (Event, the index in the expanded list),
// or a message the Edge sent (Subject and Body), delivered at At.
type Out struct {
	At      time.Time       `json:"at"`
	Event   *int            `json:"event,omitempty"`
	Subject string          `json:"subject,omitempty"`
	Body    json.RawMessage `json:"body,omitempty"`
}

// EdgeOut decodes the checked-in edge-out.json.
func EdgeOut() ([]Out, error) {
	var out []Out
	if err := json.Unmarshal(rawEdgeOut, &out); err != nil {
		return nil, fmt.Errorf("readerspin: edge-out: %w", err)
	}
	return out, nil
}

// RawEdgeOut is edge-out.json as checked in, for the Edge's staleness check.
func RawEdgeOut() []byte { return rawEdgeOut }

// CoreOut decodes the checked-in core-out.json: each correction Core sent
// the station (protocol.SubjectLogCorrection, its body), at the Core time it
// sent it. The Edge's half takes each at its At, as the Edge would hear it
// (once Core is reachable); the Core's half writes the file. The two halves
// feed each other (edge-out.json, core-out.json), so a change regenerates
// both, Edge then Core, until neither file moves.
func CoreOut() ([]Out, error) {
	var out []Out
	if err := json.Unmarshal(rawCoreOut, &out); err != nil {
		return nil, fmt.Errorf("readerspin: core-out: %w", err)
	}
	return out, nil
}

// RawCoreOut is core-out.json as checked in, for the Core's staleness check.
func RawCoreOut() []byte { return rawCoreOut }

// Class is how a later step treats a recorded value.
const (
	ClassSame  = "same"  // the counting build keeps this value
	ClassNamed = "named" // a named decision of the counting build changes it
	// ClassPending is a value that moves where no decision names the move yet:
	// a STOP for the owner, which the row states. It is not a change written
	// in: the owner's decision makes it named, or the code puts it back.
	ClassPending = "pending"
)

// Difference is one row of the named-difference table: the golden keys it
// covers (path.Match patterns), at the checkpoints it names (a key's second
// segment; none named, every checkpoint), its class, and for a named
// difference the decision that causes it and what changes (for a pending one,
// the STOP and what moved). Awaits names the lane whose change the row's
// decision waits on: until it lands the row's values read the same before
// and after, and once they move the row must drop it.
type Difference struct {
	Keys        []string `json:"keys"`
	Checkpoints []string `json:"checkpoints,omitempty"`
	Class       string   `json:"class"`
	Ruling      string   `json:"ruling,omitempty"`
	Awaits      string   `json:"awaits,omitempty"`
	Change      string   `json:"change"`
}

// covers says whether the row classes key, and which of its patterns does.
func (d *Difference) covers(key string) (string, bool, error) {
	if len(d.Checkpoints) > 0 {
		parts := strings.SplitN(key, "/", 3)
		if len(parts) < 3 || !contains(d.Checkpoints, parts[1]) {
			return "", false, nil
		}
	}
	for _, p := range d.Keys {
		ok, err := path.Match(p, key)
		if err != nil {
			return "", false, fmt.Errorf("readerspin: pattern %q: %w", p, err)
		}
		if ok {
			return p, true, nil
		}
	}
	return "", false, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// Differences decodes the checked-in table.
func Differences() ([]Difference, error) {
	var out []Difference
	if err := json.Unmarshal(rawDifferences, &out); err != nil {
		return nil, fmt.Errorf("readerspin: named differences: %w", err)
	}
	for i, d := range out {
		if d.Class != ClassSame && d.Class != ClassNamed && d.Class != ClassPending {
			return nil, fmt.Errorf("readerspin: row %d: class %q", i, d.Class)
		}
		if d.Class != ClassSame && d.Ruling == "" {
			return nil, fmt.Errorf("readerspin: row %d: a %s difference names no ruling (a pending one, its STOP)", i, d.Class)
		}
		if d.Awaits != "" && d.Class != ClassNamed {
			return nil, fmt.Errorf("readerspin: row %d: only a named difference awaits a lane", i)
		}
	}
	return out, nil
}

// Classify is the one row covering key and the pattern in it that does, an
// error when no row or several do.
func Classify(rows []Difference, key string) (*Difference, string, error) {
	var hit *Difference
	var hitPattern string
	for i := range rows {
		p, ok, err := rows[i].covers(key)
		if err != nil {
			return nil, "", err
		}
		if !ok {
			continue
		}
		if hit != nil {
			return nil, "", fmt.Errorf("readerspin: %s is classed twice (%q and %q)", key, hitPattern, p)
		}
		hit, hitPattern = &rows[i], p
	}
	if hit == nil {
		return nil, "", fmt.Errorf("readerspin: %s is in no row of %s", key, DifferencesFile)
	}
	return hit, hitPattern, nil
}

// GoldenKeys is each "key = value" line's key in a golden file's text; lines
// starting with # and blank lines are not values.
func GoldenKeys(text string) []string {
	var keys []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, _, ok := strings.Cut(line, " = "); ok {
			keys = append(keys, k)
		}
	}
	return keys
}
