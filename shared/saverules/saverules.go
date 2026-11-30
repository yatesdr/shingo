// Package saverules is the one case table that pins the two answers to what a
// line's claim must carry for its swap type: Core's plant-spec checker
// (shingo-core plantspec Validate, its per-type arm and the claim rules beside
// it) and the Edge's claim save (shingo-edge domain ValidateNodeClaim at the
// API, then the store's guard, store/processes UpsertClaim). Brief M, M7. Both
// read a type's field rules from one table (shared/claimrules) and add checks
// of their own, so this is the agreement test over the whole of each answer.
//
// golden.json holds the cases' plant (nodes), the cases (claims, each with why
// it is there) and one row per swap type and case: every protocol.AllSwapModes
// value and a name no type has (Modes), against every case, with each side's
// answer beside the other's:
//
//   - core: Core's checker (shingo-core/plantspec TestSaveRules_CoresColumn);
//   - edge_api, edge_store: the Edge's save at its two doors
//     (shingo-edge/store TestSaveRules_TheEdgesColumns).
//
// An answer is "ok" or "refused: " and the claim fields the refusal names, in
// their wire spelling, sorted (Answer). The two sides word a refusal
// differently by design, so the golden holds the verdict and the fields, never
// the sentence. Where they disagree the file records it as it is: it pins
// today's answers, it does not resolve them.
//
// Each side's test renders its own columns for every row and fails when the
// file does not hold them, so either side changing a rule fails its own test,
// and the file shows the other side's answer beside the new one. Neither side
// writes the other's column (Golden.Rendered carries it over).
//
// ADDING A CASE: add it to golden.json's cases, then regenerate both sides'
// columns. A NEW SWAP TYPE joins protocol.AllSwapModes and so Modes, and both
// tests fail until both columns carry its rows: a type cannot join with no
// answer from either checker. TestGolden_IsWhole fails on a row either side
// has left blank.
//
//	cd shingo-core && go test ./plantspec/ -run TestSaveRules_CoresColumn -update-save-rules
//	cd shingo-edge && go test ./store/ -run TestSaveRules_TheEdgesColumns -update-save-rules
//
// It lives in shared/ for the reason fedshape does: the one module both
// shingo-core and shingo-edge import, embedded so a missing file is a compile
// error. It is a test fixture: only the two tests import it, so no binary
// carries it.
package saverules

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"shingo/protocol"
)

//go:embed golden.json
var raw []byte

// Raw is the checked-in file as bytes, for the staleness checks.
func Raw() []byte { return raw }

// UnknownMode is the swap type no type has: what each checker makes of a claim
// whose type it has no rule for.
const UnknownMode = "no_such_swap_type"

// Modes is every swap type a row is rendered for, in file order: every
// protocol.AllSwapModes value, then UnknownMode.
func Modes() []string {
	var out []string
	for _, m := range protocol.AllSwapModes() {
		out = append(out, string(m))
	}
	return append(out, UnknownMode)
}

// The kinds of node a case's plant holds.
const (
	// KindSpot is one node in no group: a staging spot, a line position, a
	// loader home a line may name as its source.
	KindSpot = "spot"
	// KindGroup is a node group: a source or destination Core picks a member of.
	KindGroup = "group"
	// KindMember is one node of a group (Group names it).
	KindMember = "member"
)

// Node is one node of the cases' plant. Each side builds its own node list
// from these: Core as stations and zones of a plant spec, the Edge as Core's
// node list as its engine holds it.
type Node struct {
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Group string `json:"group,omitempty"`
	// LoaderHome marks a node that is one of a loader's positions (a window,
	// home or buffer): Core's side puts a loader claim on it. The Edge's side
	// needs nothing for it: where Core picks, no member is an exception
	// (claimrules.CorePicks). Never a group.
	LoaderHome bool `json:"loader_home,omitempty"`
}

// Claim is a case's claim, by the claim fields' wire names; its swap type is
// the row's. A blank field is unset. Each side adds what every claim needs and
// no case varies: a style, and a part.
type Claim struct {
	Role                string `json:"role"`
	CoreNode            string `json:"core_node"`
	InboundStaging      string `json:"inbound_staging,omitempty"`
	OutboundStaging     string `json:"outbound_staging,omitempty"`
	InboundSource       string `json:"inbound_source,omitempty"`
	OutboundDestination string `json:"outbound_destination,omitempty"`
	PairedCoreNode      string `json:"paired_core_node,omitempty"`
	KeepStagedNode      string `json:"keep_staged_node,omitempty"`
	RefillBy            string `json:"refill_by,omitempty"`
	// ChangeoverEvacNodes are the positions a tool change clears: a claim's
	// marks.
	ChangeoverEvacNodes []string `json:"changeover_evac_nodes,omitempty"`
	// ChangeoverCarryoverDisposition is what a marked position's bin does when
	// its part stays: blank (the type's default, Fresh bin), keep_lineside, or
	// outbound_staging (Out and back, to the claim's outbound staging).
	ChangeoverCarryoverDisposition string `json:"changeover_carryover_disposition,omitempty"`
	// PartialDestination is where a produce claim's carrier goes when it
	// leaves the line unfinished: a destination where Core picks the node
	// (claimrules.CorePicks).
	PartialDestination string `json:"partial_destination,omitempty"`
}

// Case is one claim every swap type is asked about.
type Case struct {
	Name string `json:"name"`
	// Why the case is here. Read it before changing an answer.
	Why   string `json:"why"`
	Claim Claim  `json:"claim"`
}

// Row is one swap type against one case, with each side's answer.
type Row struct {
	Mode      string `json:"mode"`
	Case      string `json:"case"`
	Core      string `json:"core"`
	EdgeAPI   string `json:"edge_api"`
	EdgeStore string `json:"edge_store"`
}

// Golden is the file.
type Golden struct {
	About string `json:"about"`
	Nodes []Node `json:"nodes"`
	Cases []Case `json:"cases"`
	Rows  []Row  `json:"rows"`
}

// Load decodes the checked-in file.
func Load() (Golden, error) {
	var g Golden
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&g); err != nil {
		return Golden{}, fmt.Errorf("saverules: golden.json: %w", err)
	}
	return g, nil
}

// Rendered is g with its rows rebuilt as Modes × g.Cases, in that order, each
// row's answers carried over from g's row of the same type and case (blank for
// a row g lacks), then fill sets the caller's own columns.
func (g Golden) Rendered(fill func(r *Row, c Case)) Golden {
	old := make(map[[2]string]Row, len(g.Rows))
	for _, r := range g.Rows {
		old[[2]string{r.Mode, r.Case}] = r
	}
	out := g
	out.Rows = nil
	for _, mode := range Modes() {
		for _, c := range g.Cases {
			r, ok := old[[2]string{mode, c.Name}]
			if !ok {
				r = Row{Mode: mode, Case: c.Name}
			}
			fill(&r, c)
			out.Rows = append(out.Rows, r)
		}
	}
	return out
}

// The columns, by their names in the file.
const (
	ColumnCore      = "core"
	ColumnEdgeAPI   = "edge_api"
	ColumnEdgeStore = "edge_store"
)

// Columns is every column, in file order.
func Columns() []string { return []string{ColumnCore, ColumnEdgeAPI, ColumnEdgeStore} }

// Column is the row's answer in the named column, "" for a name Columns lacks.
func (r Row) Column(name string) string {
	switch name {
	case ColumnCore:
		return r.Core
	case ColumnEdgeAPI:
		return r.EdgeAPI
	case ColumnEdgeStore:
		return r.EdgeStore
	}
	return ""
}

// Moved names, one line each, every row whose answer in one of cols differs
// between the file and a side's rendering of it (got), and every row one has
// and the other lacks: what a side's failure says, so it names the rows to read
// rather than the bytes.
func Moved(file, got Golden, cols ...string) []string {
	key := func(r Row) string { return r.Mode + " / " + r.Case }
	have := make(map[string]Row, len(file.Rows))
	for _, r := range file.Rows {
		have[key(r)] = r
	}
	var out []string
	seen := map[string]bool{}
	for _, r := range got.Rows {
		seen[key(r)] = true
		o, ok := have[key(r)]
		if !ok {
			out = append(out, key(r)+": no row in the file")
			continue
		}
		for _, c := range cols {
			if o.Column(c) != r.Column(c) {
				out = append(out, fmt.Sprintf("%s: %s is %q in the file, %q now", key(r), c, o.Column(c), r.Column(c)))
			}
		}
	}
	for _, r := range file.Rows {
		if !seen[key(r)] {
			out = append(out, key(r)+": in the file, and no longer a type and case")
		}
	}
	return out
}

// Marshal is the file's one form: one node, case or row per line, so a moved
// answer is a one-line diff.
func (g Golden) Marshal() ([]byte, error) {
	var b bytes.Buffer
	line := func(v any) error {
		var e bytes.Buffer
		enc := json.NewEncoder(&e)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(v); err != nil {
			return err
		}
		b.Write(bytes.TrimRight(e.Bytes(), "\n"))
		return nil
	}
	b.WriteString("{\n  \"about\": ")
	if err := line(g.About); err != nil {
		return nil, err
	}
	section := func(name string, n int, item func(i int) any) error {
		fmt.Fprintf(&b, ",\n  %q: [", name)
		for i := 0; i < n; i++ {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString("\n    ")
			if err := line(item(i)); err != nil {
				return err
			}
		}
		b.WriteString("\n  ]")
		return nil
	}
	if err := section("nodes", len(g.Nodes), func(i int) any { return g.Nodes[i] }); err != nil {
		return nil, err
	}
	if err := section("cases", len(g.Cases), func(i int) any { return g.Cases[i] }); err != nil {
		return nil, err
	}
	if err := section("rows", len(g.Rows), func(i int) any { return g.Rows[i] }); err != nil {
		return nil, err
	}
	b.WriteString("\n}\n")
	return b.Bytes(), nil
}

// The answer every side renders.
const (
	OK        = "ok"
	refusedAs = "refused: "
	// noField is a refusal whose sentence names no claim field: still a
	// refusal, and said so rather than shown as one with no reason.
	noField = "(names no claim field)"
)

// Answer is a side's answer for one row: OK, or "refused: " and the fields
// named, sorted and each once.
func Answer(refused bool, fields []string) string {
	if !refused {
		return OK
	}
	fs := slices.Clone(fields)
	slices.Sort(fs)
	fs = slices.Compact(fs)
	if len(fs) == 0 {
		return refusedAs + noField
	}
	return refusedAs + strings.Join(fs, ", ")
}

// claimFields are the claim fields a refusal sentence may name, by wire name.
var claimFields = []string{
	"swap_mode", "role", "core_node", "payload", "payload_code",
	"inbound_staging", "outbound_staging", "inbound_source", "outbound_destination",
	"paired_core_node", "keep_staged_node", "refill_by", "changeover_evac_nodes",
	"changeover_carryover_disposition", "partial_destination",
}

var fieldWord = regexp.MustCompile(`\b(` + strings.Join(claimFields, "|") + `)\b`)

// FieldsNamed is every claim field a refusal sentence names, by its wire name,
// in order of first mention: the field of a side whose refusals are sentences
// (Core's checker, the Edge's store). A sentence that names a field in words
// ("inbound staging") names none here.
func FieldsNamed(sentence string) []string {
	var out []string
	for _, m := range fieldWord.FindAllString(sentence, -1) {
		if !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	return out
}
