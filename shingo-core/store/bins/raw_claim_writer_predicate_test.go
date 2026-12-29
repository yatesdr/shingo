package bins_test

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// raw_claim_writer_predicate_test.go: the WHERE-clause pins on the raw
// `claimed_by` writers. The coupled release helpers (ReleaseClaimForBin,
// TerminalizeOrder, demoteHoldsTx) clear bins/nodes.claimed_by with the coupled
// reservation release, and forbidigo's Unclaim tombstone keeps a bare
// bins.Unclaim from coming back; but forbidigo matches identifier selectors,
// not SQL text, so it cannot see the statements below, which write
// `claimed_by=NULL` in string literals. A WHERE widened from "this order's
// claims" to "all claims" would brick bins through orphaned reservations with
// no test naming the site. The pins read source text: no database.

// rawClaimWriters are the statements that hand-write `claimed_by=NULL`
// (or `claimed_by = NULL`) rather than going through a guarded primitive.
// Each must carry the scoping in `mustContain` — the WHERE key that keeps the
// release scoped to one order (or one bin+owner pair).
var rawClaimWriters = []struct {
	file, fn     string
	mustContain  string
	why          string
	noClaimClear bool
}{
	// ── Core: the terminal/park chokepoint and its two callers ──────────
	{
		file: "../orders.go", fn: "func (db *DB) TerminalizeOrderWithReason(",
		mustContain:  "",
		why:          "TerminalizeOrderWithReason itself does not hand-write a claim clear — releaseOrderHoldingsTx does, and the pin sits on that function's row below. This row exists to fail loudly if a claimed_by=NULL statement ever appears here instead (a second spelling beside the chokepoint).",
		noClaimClear: true,
	},
	{
		file: "../orders.go", fn: "func releaseOrderHoldingsTx(",
		mustContain: "WHERE claimed_by=$1",
		why:         "The terminal chokepoint's claim release. Order-scoped both halves (bins and nodes): a dropped WHERE clears EVERY order's claims in one terminalize.",
	},
	{
		file: "../orders.go", fn: "func (db *DB) ReleaseClaimForBin(",
		mustContain: "WHERE id=$1 AND claimed_by=$2",
		why:         "The one-bin coupled release. Bin-AND-owner scoped: a dropped owner arm would clear another order's claim off a bin this order never held.",
	},
	{
		file: "../orders.go", fn: "func demoteHoldsTx(",
		mustContain: "WHERE claimed_by=$1",
		why:         "The fleet-refusal demote. Order-scoped: this releases only the refusing order's armor, not the corridor's.",
	},
	{
		file: "../claim_exchange.go", fn: "func exchangeHeldPickupTx(",
		mustContain: "WHERE id=$1 AND claimed_by=$2",
		why:         "The claim exchange's give-up of the mouth bin: bin-AND-owner scoped like ReleaseClaimForBin, with the coupled reservation release beside it in the exchange's one transaction.",
	},
	{
		file: "../claim_exchange.go", fn: "func reaimHeldPickupTx(",
		mustContain: "WHERE id=$1 AND claimed_by=$2",
		why:         "The re-aim's give-up of the cart the waiting pull held: bin-AND-owner scoped like ReleaseClaimForBin, with the coupled reservation release (ReleaseByBinForOrder) beside it in the re-aim's one transaction.",
	},
	{
		file: "../orders.go", fn: "func (db *DB) ConfirmReleaseDrop(",
		mustContain: "WHERE id=$1 AND claimed_by=$2",
		why:         "The release's leave of the slot the order was bound for: node-AND-owner scoped like ReleaseSlotClaim, with the coupled slot reservation release beside it in the release's one transaction.",
	},
	{
		file: "../orders.go", fn: "func (db *DB) GiveBackReleaseDrop(",
		mustContain: "WHERE id=$1 AND claimed_by=$2",
		why:         "The give-back of a release whose tail never reached the fleet: node-AND-owner scoped, the slot's row demoted to paper beside it in one transaction.",
	},
	// ── Core: recovery ──────────────────────────────────────────────────
	{
		file: "../recovery/recovery.go", fn: "func ReleaseTerminalBinClaim(",
		mustContain: "WHERE id=$1",
		why:         "Recovery's guarded release. Bin-scoped by id, and only after the guard above confirmed the claiming order is terminal — the terminal-check guard is the load-bearing part and lives just above the statement; this pin keeps the WHERE from ever widening past the one bin.",
	},
	// ── Core: the placement primitive ───────────────────────────────────
	{
		file: "../internal/helpers/place_bin.go", fn: "func PlaceBinTx(",
		mustContain: "WHERE id=$1",
		why:         "The arrival placement clears the bin's claim (handoff) and the destination slot's claim, both node/bin-scoped by id; the bin arm additionally carries the compound-sibling exemption spelled beside it.",
	},
	{
		file: "../nodes.go", fn: "func (db *DB) ReleaseSlotClaim(",
		mustContain: "WHERE id=$1 AND claimed_by=$2",
		why:         "The slot twin of ReleaseClaimForBin. Node-AND-owner scoped, with the coupled reservation release in the same tx.",
	},
	// ── Core: slot primitives ───────────────────────────────────────────
	{
		file: "../nodes/nodes.go", fn: "func UnclaimSlot(",
		mustContain: "WHERE id=$1",
		why:         "Single-slot unclaim, node-scoped by id.",
	},
	{
		file: "../nodes/nodes.go", fn: "func UnclaimOrderSlots(",
		mustContain: "WHERE claimed_by=$1",
		why:         "Order-scoped slot unclaim: a dropped WHERE clears every slot claim in the plant.",
	},
}

// TestRawClaimWritersKeepTheirScope pins each writer's WHERE shape as it
// stands, read through readBody (the file cut at the function, to the next
// top-level `func `): the scoping key must appear in the body, so a widening or
// a narrowing fails; a noClaimClear row may hold no claimed_by=NULL at all.
//
// MUTATION: drop `AND claimed_by=$2` from ReleaseClaimForBin's bins statement
// and its row fails.
func TestRawClaimWritersKeepTheirScope(t *testing.T) {
	t.Parallel()
	for _, w := range rawClaimWriters {
		body := readBody(t, resolveRowFile(t, w.file), w.fn)
		clears := rawClaimClearRE.MatchString(stripGoComments(body))
		if w.noClaimClear {
			if clears {
				t.Errorf("%s (%s) hand-writes a claimed_by clear.\n\n%s",
					w.fn, w.file, w.why)
			}
			continue
		}
		if !clears {
			t.Errorf("%s (%s) no longer writes a raw claimed_by clear — if the writer moved to a "+
				"guarded primitive, repoint this guard rather than deleting it", w.fn, w.file)
		}
		if !strings.Contains(body, w.mustContain) {
			t.Errorf("%s (%s) lost its scoping: WHERE must contain %q.\n\n%s",
				w.fn, w.file, w.mustContain, w.why)
		}
	}
}

// rawClaimClearRE matches `claimed_by\s*=\s*NULL`. Case-insensitive because
// SQL is: `claimed_by = null` clears exactly as well.
var rawClaimClearRE = regexp.MustCompile(`(?i)\bclaimed_by\s*=\s*NULL\b`)

// rawClaimCensusKnown are files that write claimed_by=NULL outside the rows
// above on purpose, each with its reason. Paths are repo-relative. Legacy
// migrations are exempt by file rule (isLegacyMigration), not listed here.
var rawClaimCensusKnown = map[string]string{
	"shingo-core/store/reconciliation/reconciliation.go": "repair sweeps re-derive scoping from orphan-state joins; docker-pinned there",
}

// TestRawClaimWritersAreAllAccountedFor walks every non-test Go file in the
// five modules — not only Core's store/: a claim clear written from a service,
// an engine or the Edge is the same unwatched second spelling — and fails on a
// claimed_by=NULL in a function with no row, in a file with no reasoned entry.
// A file with rows is watched function by function (unrowedClaimWriters). A
// known entry that no longer matches fails too: a dead allowlist row reads as
// coverage.
//
// MUTATION: delete reaimHeldPickupTx's row; the test names the function.
func TestRawClaimWritersAreAllAccountedFor(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	rowFns := map[string][]string{}
	for _, w := range rawClaimWriters {
		f := resolveRowFile(t, w.file)
		rowFns[f] = append(rowFns[f], w.fn)
	}
	used := map[string]bool{}
	for _, f := range repoGoFiles(t, root) {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		// COMMENT-ONLY MENTIONS DO NOT COUNT. A file whose only occurrence
		// is inside a comment is narrating a writer, not being one, so strip
		// comments before matching.
		src := stripGoComments(string(b))
		if !rawClaimClearRE.MatchString(src) {
			continue
		}
		rel := repoRel(t, root, f)
		if isLegacyMigration(rel) {
			continue
		}
		if fns, ok := rowFns[f]; ok {
			for _, fn := range unrowedClaimWriters(src, fns) {
				t.Errorf("%s: %s writes claimed_by=NULL and has no row in rawClaimWriters — a "+
					"file with rows is watched per function, and a writer added beside a pinned "+
					"one is a second spelling nobody pins. Route it through the coupled release, "+
					"or add a row", rel, fn)
			}
			continue
		}
		if _, ok := rawClaimCensusKnown[rel]; ok {
			used[rel] = true
			continue
		}
		t.Errorf("%s writes claimed_by=NULL and has no row in rawClaimWriters — a raw "+
			"claim writer appearing unwatched is how the guarded primitives get a second "+
			"spelling. Route it through the coupled release, or add a row", rel)
	}
	for rel, why := range rawClaimCensusKnown {
		if !used[rel] {
			t.Errorf("rawClaimCensusKnown names %s (%s), but it no longer writes claimed_by=NULL — "+
				"delete the entry", rel, why)
		}
	}
}

// unrowedClaimWriters is every top-level function of src (comments stripped)
// that writes claimed_by=NULL and that no row's fn names, by its declaration's
// first line; a clear outside any function is named as such.
func unrowedClaimWriters(src string, rowFns []string) []string {
	var out []string
	for i, chunk := range strings.Split(src, "\nfunc ") {
		if !rawClaimClearRE.MatchString(chunk) {
			continue
		}
		if i == 0 {
			out = append(out, "a statement outside any function")
			continue
		}
		decl := "func " + chunk
		if !slices.ContainsFunc(rowFns, func(fn string) bool { return strings.HasPrefix(decl, fn) }) {
			first, _, _ := strings.Cut(decl, "\n")
			out = append(out, strings.TrimSuffix(first, " {"))
		}
	}
	return out
}

// stripGoComments removes // line comments and /* */ block comments from Go
// source. It skips over string, raw-string and rune literals so a "/*" inside
// one (a route glob such as "/static/*", a template glob) cannot swallow the
// code after it — the census walks the whole repo, where such literals exist,
// and an over-eager strip there would hide a writer rather than invent one.
func stripGoComments(src string) string {
	var out []byte
	for i := 0; i < len(src); {
		switch c := src[i]; {
		case strings.HasPrefix(src[i:], "//"):
			j := strings.IndexByte(src[i:], '\n')
			if j < 0 {
				i = len(src)
			} else {
				i += j
			}
		case strings.HasPrefix(src[i:], "/*"):
			j := strings.Index(src[i+2:], "*/")
			if j < 0 {
				i = len(src)
			} else {
				i += j + 4
			}
		case c == '`':
			j := strings.IndexByte(src[i+1:], '`')
			end := len(src)
			if j >= 0 {
				end = i + 1 + j + 1
			}
			out = append(out, src[i:end]...)
			i = end
		case c == '"' || c == '\'':
			j := i + 1
			for j < len(src) && src[j] != c && src[j] != '\n' {
				if src[j] == '\\' {
					j++
				}
				j++
			}
			if j < len(src) && src[j] == c {
				j++
			}
			if j > len(src) {
				j = len(src)
			}
			out = append(out, src[i:j]...)
			i = j
		default:
			out = append(out, c)
			i++
		}
	}
	return string(out)
}
