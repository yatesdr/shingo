package plantclaims

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// legColumns are the three claim legs the demand loop carries into the mirror:
// where a node's inbound material comes from, where its outbound goes, and the
// paired position of a two-robot cell. Spelled as the column names: this file
// is about SQL.
var legColumns = []string{
	"inbound_source",
	"outbound_destination",
	"paired_core_node",
}

// TestLegColumnsAreNotReadByTheSourceabilityPath pins that no claim leg reaches
// the sourceability verdict or its dirty index. The legs answer the loop
// compiler's question (which nodes feed which); a leg in the recompute would let
// a changeover-position edit, which changes no payload and no stock, move a
// verdict or mark styles dirty: a false alarm on an operator screen. It reads
// the source files' text, comments included: the property is the SELECT list,
// which a behavioural fixture could only sample.
func TestLegColumnsAreNotReadByTheSourceabilityPath(t *testing.T) {
	t.Parallel()

	// Whole files of the sourceability package (it only reads the mirror). The
	// claim load may carry inbound_source, for the forecaster on the same pass;
	// the verdict's file must not name it (checked below).
	for what, c := range map[string]struct {
		path  string
		allow string
	}{
		"the recompute's claim load (sourceability.loadStylesAndClaims)": {filepath.Join("..", "sourceability", "read.go"), "inbound_source"},
		"the sourcing page's per-process read":                           {filepath.Join("..", "sourceability", "read_page.go"), ""},
	} {
		b, err := os.ReadFile(filepath.Clean(c.path))
		if err != nil {
			t.Fatalf("read %s: %v", c.path, err)
		}
		assertNoLegColumnsBut(t, what+" ("+c.path+")", string(b), c.allow)
	}
	verdict, err := os.ReadFile(filepath.Clean(filepath.Join("..", "sourceability", "sourceability.go")))
	testutil.MustNoErr(t, err, "read the verdict")
	if strings.Contains(string(verdict), "InboundSource") {
		t.Error("the sourceability verdict (sourceability.go) names InboundSource: a leg now moves a verdict")
	}
}

func assertNoLegColumnsBut(t *testing.T, what, src, allow string) {
	t.Helper()
	for _, col := range legColumns {
		if col != allow && strings.Contains(src, col) {
			t.Errorf("%s now names style_claims.%s: the legs are the loop compiler's input, not the "+
				"sourceability verdict's. A ruling changes this test.", what, col)
		}
	}
}

// sanctionedLegReaders are the files allowed to read a leg column of
// style_claims, each with the reason it may. A new reader is a decision, not an
// accident: add it here with its reason, or move the read behind one of these.
var sanctionedLegReaders = map[string]string{
	"store/kanbans.go":                            "what joins a node by its name, a claim's legs among them (ReferencesToNodeName): the rename warning at a save, and the group delete's refusal (NodeService.RefuseNamedGroup)",
	"store/plantclaims/plantclaims.go":            "the writer (ReplaceProcess), and the addressing read: a station binds at its cell's paired positions too (Lane H, H.3)",
	"store/internal/helpers/claiming_stations.go": "the addressing read's text (ClaimingStationsSQL, re-exported by plantclaims): moved here so the seat's judgement, helpers.NodeNotASeatSQL, reads the same claimants without an import cycle; a station binds at its cell's paired positions too (Lane H, H.3)",
	"store/internal/helpers/corrections.go":       "how many of a station's seats stand at a node (WriteCorrectionTx lists a correction where there are several): a claim's paired position is a position its process names, as the addressing read counts it",
	"store/plantclaims/node_claimants.go":         "who claims a physical node, for the Edges page flag, the node list's claimed_by and Core's refusal of a second station there, and which nodes a station's removal frees (deleteNodesOf): a claim's paired positions are positions it names, as the addressing read counts them",
	"store/return_sources.go":                     "the cancel-return policy: where a line's bins come from and its empties go",
	"store/partial_route.go":                      "where a carrier lifted off a line goes by what it holds: the outbounds the claims at the lift node name (ClaimOutboundsAt), read by the other-part arm",
	"store/containment.go":                        "the containment divert scopes itself to the claim's own outbound flow",
	"store/kanban_picture.go":                     "the kanban's running processes: a claim belongs to a kanban when its core or paired node is supported",
	"store/nodes/kanban.go":                       "which kanbans a process's claims have a supported position in, by the picture's own match: a claim's move rings their lines",
	"store/migrations.go":                         "the schema",
	"store/migration_v191.go":                     "the schema: v191 drops the third position, second_paired_core_node",
	"store/migration_v199.go":                     "the schema: v199's upgrade placement names the stations claiming each cart's node, the addressing read's text frozen as it stood at v199",
	"store/bins/bins.go":                          "the empty scan leaves a cell's own positions alone, a press-index cell's paired positions included",
	"store/bins/tote_want.go":                     "the height an empty is wanted at: 0 at the press of a cell fed from its paired position (FedClaimSQL's shape test), read with the set-down node",
	"store/bins/fed_claim.go":                     "the fed press's shape (FedClaimSQL) and where it draws from for a vacant pickup at its outside position (FedInboundSource)",
	"store/bins/tote_lift.go":                     "the lift's tote hook: is the node a fed cell's outside position (FedClaimSQL), and which press is its front",
	"store/sourceability/read.go":                 "the two-minute pass's claim load carries inbound_source for the forecaster (D2.1); the verdict does not read it",
	"cmd/soakstat/main.go":                        "the sim reader's vacated-line holds: a pair parked while its fed press's paired position holds no bin, the shape composed through FedClaimSQL; read-only instrumentation",
}

// TestLegColumnsHaveOnlySanctionedReaders walks shingo-core for any file that
// names style_claims beside a leg column. The sourceability boundary above is
// one rule; this is the census it sits in, so a third reader cannot arrive
// without somebody writing down why.
func TestLegColumnsHaveOnlySanctionedReaders(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..")
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if info.Name() == "testdata" || info.Name() == "schema" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		src := string(b)
		if !strings.Contains(src, "style_claims") {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		for _, col := range legColumns {
			if strings.Contains(src, col) {
				if _, ok := sanctionedLegReaders[rel]; !ok {
					t.Errorf("%s names style_claims and the leg %s, and is not a sanctioned leg reader.\n"+
						"Add it to sanctionedLegReaders with the reason it may read the legs, "+
						"or read them through one of the files already there.", rel, col)
				}
				break
			}
		}
		return nil
	})
	testutil.MustNoErr(t, err, "walk")
}
