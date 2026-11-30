package dispatch

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

// bannedFolderSymbolsDigest pins the ban list below. Two banned symbols
// contain "ServiceDig", so a tree-wide substring rename of serviceDig would
// rewrite the list to ban names that never existed, and the fence would pass
// while the machinery it guards came back. The digest covers the symbols
// only (reformatting and comment edits are free); change it in the same
// commit that changes what is banned.
const bannedFolderSymbolsDigest = "88ccd92518fd3467e9a4ed3472880d8c541c3a76aad1765340fb8b2379ee1575"

// The fence: zero folders, with no exceptions clause. A folder is an order
// minted to own an excavation on somebody else's behalf (no bin, no payload,
// no demand, no destination once its plan is gone). A staged order owns its
// own dig without moving, its resume being the splice-append, so nothing needs
// one, and the minting path is deleted. The ban list makes the shape's return
// a test failure rather than a quiet reintroduction; a carve-out would be a
// rule whose carve-out grows.
func TestFence_NoFolderCanEverBeMinted(t *testing.T) {
	t.Parallel()

	sources := scanCoreSources(t)

	// The minting machinery, by name. Each entry is a symbol that existed solely
	// to create or describe a folder; a tree containing any of them again is a
	// tree where the shape has returned.
	banned := []struct {
		symbol string
		why    string
	}{
		{"createServiceDigParent",
			"minted the synthetic parent. A dig's parent is the demand that caused it — an order " +
				"that already existed before the excavation was thought of."},
		{"abandonServiceDigParent",
			"cancelled a half-written folder. Nothing can be half-written when nothing is written."},
		{"digOwnedByFolder",
			"named the carve-out. Dig ownership has one answer — the demand that caused the dig — " +
				"so there is no ownership parameter to carry a second one."},
		{"healLaneMouth",
			"fired the folder's dig on a dweller's behalf. The dweller fires its own — see " +
				"summonOwnDigs, which took its call site."},
		{"mouthHealNeeded",
			"was the folder path's own physics read. The physics survive as acceptanceDigNeeded, " +
				"asked by the order that will do the digging."},
	}

	// Checked before the scan: a scan against a rewritten ban list reports
	// success, which is worse than not scanning. See bannedFolderSymbolsDigest.
	h := sha256.New()
	for _, b := range banned {
		h.Write([]byte(b.symbol))
		h.Write([]byte{0}) // separator, so {"ab","c"} and {"a","bc"} differ
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != bannedFolderSymbolsDigest {
		var names []string
		for _, b := range banned {
			names = append(names, b.symbol)
		}
		// Spelled in pieces so a substring sweep cannot rewrite the advice that
		// explains the sweep, and send the reader looking for the wrong name.
		stem := "service" + "Dig"
		t.Fatalf("the ban list changed, so the fence below is not the one that was ruled.\n"+
			"  symbols:  %s\n  digest:   %s\n  expected: %s\n\n"+
			"Renaming? Two of these contain the substring %q, so a substring replace rewrites "+
			"the list to ban names that never existed and the fence passes forever after. "+
			"Anchor the rename (\\b%s(?=[A-Z])) and leave the list alone.\n"+
			"Changing what is banned? Update bannedFolderSymbolsDigest in the same commit.",
			strings.Join(names, ", "), got, bannedFolderSymbolsDigest,
			strings.ToUpper(stem[:1])+stem[1:], stem)
	}

	// Code, not prose: the names survive in tombstone comments, which are the
	// record, not the shape returning, so comment lines are skipped and only
	// live source is read.
	for _, b := range banned {
		for path, src := range sources {
			for i, line := range strings.Split(src, "\n") {
				if strings.HasPrefix(strings.TrimSpace(line), "//") {
					continue
				}
				if !strings.Contains(line, b.symbol) {
					continue
				}
				t.Errorf("%s is back, at %s:%d\n\t%s\nIt %s\nIf a folder is genuinely needed again "+
					"that is an owner ruling and a law-14 argument against R.104, not a symbol "+
					"reappearing in a diff.",
					b.symbol, path, i+1, strings.TrimSpace(line), b.why)
			}
		}
	}
}

// The BAN LIST above is this fence: those names can come back as new code, which
// is the only way the folder returns.
