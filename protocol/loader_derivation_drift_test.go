package protocol_test

import (
	"go/ast"
	"go/token"
	"testing"
)

// modeReader is one file's exemption: n is the exact number of reads of
// SwapModeManualSwap it covers, because an exemption by file cannot see a new
// read inside a file it already forgives; kind is the kind of read; why is the
// argument for keeping it. n = -1 marks a count that cannot be bounded, with
// why naming what governs it instead.
type modeReader struct {
	n    int    // reads of SwapModeManualSwap in this file; -1 = unbounded
	kind string // declaration | derivation | write | shape | label
	why  string
}

// loaderModeReaders lists the production files allowed to read
// SwapModeManualSwap, keyed by repo-relative path, each with the reason it
// stays. A read none of the kinds describes belongs behind IsLoaderNode, not
// on this list.
var loaderModeReaders = map[string]modeReader{
	"protocol/swap_mode.go": {2, "declaration", "the constant, plus its membership in AllSwapModes. " +
		"It was three until the loader ownership move took it OUT of ConfigurableSwapModes: a loader " +
		"is Core-owned topology served by SynthClaim, so the value may no longer be PERSISTED on a " +
		"style node claim. It is still on the wire and still in AllSwapModes, which is why the count " +
		"went to two rather than to one. The law that governs it lives here too"},

	"shingo-edge/domain/process.go": {2, "derivation", "THE Edge derivation — NodeClaim.IsLoaderNode " +
		"and its NodeClaimInput twin, one read each. Everything on the Edge asks the question here"},
	"shingo-core/plantspec/plantspec.go": {1, "derivation", "THE Core derivation — Claim.IsLoader"},

	"shingo-edge/domain/loader.go": {1, "write", "Loader.SynthClaim WRITES the mode, it does not read " +
		"it. A Core-owned loader window has no per-style claim, so the synthesised one carries the " +
		"node-kind fact in the field that stores it. Deleting this stamp does not remove a " +
		"branch; it makes every Core-owned loader board stop working"},
	"shingo-edge/store/claim_quarantine.go": {2, "write", "the quarantine's predicate, " +
		"WRITTEN into SQL twice — the count the empty-set guard asks for and the move itself. Same " +
		"case as styles.go below: the subject is the PERSISTED COLUMN, not a resolved node. " +
		"IsLoaderNode answers 'is this claim a loader' about a claim already in hand; this asks the " +
		"database which rows carry the value at all, which is the one question that cannot be asked " +
		"of an object because the rows are what it is looking for"},
	"shingo-edge/store/processes/styles.go": {1, "write", "notLoaderClaim, the filter cloneStyleTx " +
		"selects by, WRITTEN into SQL: a clone does not carry a stored loader claim onto another style " +
		"(Core's loader owns that node). Same case as claim_quarantine.go above — the subject is the " +
		"PERSISTED COLUMN, and the rows are what the query is looking for"},

	"shingo-core/cmd/simcalc/main.go": {1, "shape", "fleetMovesPerSwap costs each step-list shape in " +
		"floor crossings and robots. It switches over every mode because the shape is the question"},
	"shingo-edge/domain/claim_validation.go": {2, "shape", "TWO reads, of two kinds, in one file. " +
		"(1) the per-mode required-field registry — now a map keyed by mode rather than a switch. The " +
		"OTHER entries are shape-of-swap questions; THIS one is not — a loader has no shape of swap, and " +
		"the entry only says a loader claim needs an outbound_destination. It is a node-kind entry sitting " +
		"in a table over the mode, which is the honest description and the reason it is a `shape` " +
		"entry only by adjacency. Rewriting it to ask IsLoaderNode for this one entry is a " +
		"change to a validated input path, not a comment fix, so it is left alone deliberately. " +
		"(2) swapModeLabel, a `label` read: the mode's STRING as the editor's messages say it " +
		"(\"Loader/unloader claims\"), one arm of a table that names all five. Same case as " +
		"completion_table.go below — the string IS the subject, and there is no node to ask"},

	"shared/claimrules/claimrules.go": {2, "shape", "THE per-mode registry itself: the table " +
		"that says, for every (role, mode), which claim fields a reader Requires, Uses, leaves Unused " +
		"or Forbids, shared since brief M (Core's plant-spec checker and the Edge's save read it; " +
		"shingo-edge domain/flowspec aliases it). Naming every mode is what the file IS — it is " +
		"swap_mode.go's downstream half, and asking IsLoaderNode here would be asking a derived " +
		"question to build the table the derivation is answered from. The two reads are the " +
		"manual_swap steady row's key and the produce override that forbids auto-push on one"},

	"shingo-edge/engine/completion_table.go": {1, "label", "the mode's STRING as a completion-case row " +
		"name, for the log. The predicate behind the row is matchManualSwap, which asks IsLoaderNode"},
	"shingo-edge/engine/wiring_counter_delta.go": {1, "label", "the mode's STRING as a skip-reason " +
		"label in a log line"},
}

// TestLoaderQuestionHasOneDerivationPoint fails on a read of SwapModeManualSwap
// in any module's production code that loaderModeReaders does not allow, on a
// count that differs from its entry, and on an entry whose file no longer reads
// it. Node kind is not a swap mode (protocol.SwapMode): the loader question has
// two derivations, domain.NodeClaim.IsLoaderNode and plantspec.Claim.IsLoader,
// and this test stops a third from growing back one comparison at a time.
//
// Scar: the allowlist was once file-granular: it printed each file's read
// count and never asserted it, so a third read anywhere in an exempted
// shingo-edge/domain/process.go passed in silence.
//
// MUTATION: add `claim.SwapMode == protocol.SwapModeManualSwap` to an unlisted
// file, or a third read to shingo-edge/domain/process.go.
func TestLoaderQuestionHasOneDerivationPoint(t *testing.T) {
	t.Parallel()

	found := map[string]int{}
	walkRepoProduction(t, func(rel string, file *ast.File, _ *token.FileSet) {
		ast.Inspect(file, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if ok && id.Name == "SwapModeManualSwap" {
				found[rel]++
			}
			return true
		})
	})

	// A walk that matches nothing would pass every assertion below in silence,
	// and this one has a known floor: the declaration and both derivations.
	if len(found) < 3 {
		t.Fatalf("found SwapModeManualSwap in only %d files — the walk or the identifier match is "+
			"broken, so this guard is passing vacuously rather than the repo being clean", len(found))
	}

	for rel, n := range found {
		e, ok := loaderModeReaders[rel]
		if !ok {
			t.Errorf("%s reads SwapModeManualSwap %d time(s) and is not an allowed reader.\n"+
				"Ask the loader question by name instead — claim.IsLoaderNode() on the Edge, "+
				"c.IsLoader() on Core. If this really is a step-list-shape question and not a "+
				"node-kind one, add the file to loaderModeReaders with the reason, which is the "+
				"argument you would have had to make anyway.", rel, n)
			continue
		}
		if e.n >= 0 && n != e.n {
			t.Errorf("%s reads SwapModeManualSwap %d time(s), but its exemption covers %d.\n"+
				"kind=%s why=%q\n"+
				"A file on this list is forgiven for the reads it was ADDED for, not for any "+
				"number of them. If the new read is the same kind, raise the count and say so; "+
				"if it is not, it belongs behind IsLoaderNode.", rel, n, e.n, e.kind, e.why)
		}
	}

	// The list must not rot either. An entry for a file that no longer mentions
	// the constant is a stale exemption, and a stale exemption silently pre-
	// approves the next reference someone adds to that file.
	for rel, e := range loaderModeReaders {
		if found[rel] == 0 {
			t.Errorf("loaderModeReaders lists %s (%q) but that file no longer references "+
				"SwapModeManualSwap — drop the entry rather than leaving it to pre-approve the "+
				"next one", rel, e.why)
		}
	}
}
