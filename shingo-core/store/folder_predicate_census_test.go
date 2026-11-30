//go:build docker

package store_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// folder_predicate_census_test.go holds "does this order own legs?" to one SQL
// spelling, helpers.OwnsNoCargoSQL: the predicate is small enough to be re-typed
// inline, and two copies of one predicate (as lane reachability once had) drift
// silently. Its rival is a Go `BinID == nil` test, true of a coordinator and of
// a defect alike (TestCompletionAnomalies_ACompoundParentIsNotAMissingBin tells
// what it cost); those sites are shadowed in service/folder_shadow.go, and this
// census keeps the SQL half from growing a second copy meanwhile.

// folderPredicateNeedle is the giveaway substring of a hand-rolled copy. It is
// deliberately the JOIN CONDITION rather than the whole clause: a re-speller
// will change the alias, the whitespace and the EXISTS/NOT EXISTS polarity long
// before they change which column they join on.
const folderPredicateNeedle = "FROM orders leg WHERE leg.parent_order_id"

// folderPredicateOwner is the one file allowed to contain it.
const folderPredicateOwner = "internal/helpers/lane_reachability.go"

// TestFolderPredicate_HasExactlyOneSpelling is the fence.
//
// MUTATION (verified): paste the clause into any other store file and this
// names the file and line. Rename the helper's own copy and the owner assertion
// fires, so the census cannot pass by finding nothing anywhere.
func TestFolderPredicate_HasExactlyOneSpelling(t *testing.T) {
	t.Parallel()
	root := "."

	var offenders []string
	ownerHits := 0
	filesScanned := 0

	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		filesScanned++
		rel := filepath.ToSlash(path)
		for i, line := range strings.Split(string(b), "\n") {
			if !strings.Contains(line, folderPredicateNeedle) {
				continue
			}
			if strings.HasSuffix(rel, folderPredicateOwner) {
				ownerHits++
				continue
			}
			offenders = append(offenders, rel+":"+itoa(i+1))
		}
		return nil
	})
	testutil.MustNoErr(t, err, "walk store tree")

	// A census that scanned nothing must not read as a census that found
	// nothing. Same rule the instruments in this batch are built on.
	if filesScanned == 0 {
		t.Fatal("the census scanned ZERO files, so its silence means nothing")
	}

	// And it must find the spelling where it is supposed to live, or it is
	// asserting the absence of a string that simply moved.
	if ownerHits == 0 {
		t.Fatalf("the predicate was not found in its owner (%s) at all. Either it moved — in which "+
			"case update folderPredicateOwner in the same commit — or the needle no longer matches "+
			"it, which would make every other assertion in this test vacuous.", folderPredicateOwner)
	}

	if len(offenders) > 0 {
		t.Errorf("the coordinator predicate is spelled at %d site(s) outside %s: %s\n\n"+
			"Whether an order owns legs is the fact that decides whose bin it is, and it must have "+
			"ONE spelling: helpers.OwnsNoCargoSQL for SQL callers, db.OrderOwnsNoCargo for Go ones. "+
			"Two copies of a predicate is how the SQL and the Go loop came to disagree about lane "+
			"reachability, and that disagreement was silent for months.",
			len(offenders), folderPredicateOwner, strings.Join(offenders, ", "))
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
