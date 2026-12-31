package service

import (
	"log"
	"maps"
	"shingo/protocol/lockcheck"
	"shingocore/internal/lockorder"
	"sort"
	"strings"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
)

// The folder shadow: a window on "does this order move a bin of its own?".
// The `BinID == nil` sites ask it by whether the order carries a cart, which is
// true of a compound parent (a folder: it owns legs and never a bin) and of a
// single-bin order whose cart was never recorded (a fault); the child rows
// (helpers.OwnsNoCargoSQL) tell the two apart. Each site keeps its branch, and
// this records what the child-rows spelling would have said, changing no
// behaviour, so a cutover can quote the count. Two sites (fulfillment's
// held-bin dispatch, the engine's recovery reapply) have unverified
// reachability for a coordinator, which is why the window comes first.
// PIN: TestFolderShadow_CountsTheFalsePositivesNotTheTruePositives

// FolderShadowMarker is the per-event line's search string, named once so the
// emitter and any guard test share one definition.
const FolderShadowMarker = "folder-recognition disagreement at"

// folderShadowTally counts, per site, how each firing of `BinID == nil` would
// have been answered by the child-rows spelling. In-process and reset on
// restart: a window reading, not a fact anything recovers from.
var folderShadowTally = struct {
	mu          lockcheck.Mutex[lockorder.FolderShadow]
	coordinator map[string]int
	ordinary    map[string]int
	seen        map[string]int
}{coordinator: map[string]int{}, ordinary: map[string]int{}, seen: map[string]int{}}

// FolderShadowTally returns, by site, the firings that landed on a
// coordinator: the false positives, the population a cutover removes. A
// non-zero count is the finding, that the site is reachable by a coordinator
// and treats its correct NULL bin_id as a fault.
func FolderShadowTally() map[string]int {
	folderShadowTally.mu.Lock()
	defer folderShadowTally.mu.Unlock()
	out := make(map[string]int, len(folderShadowTally.coordinator))
	maps.Copy(out, folderShadowTally.coordinator)
	return out
}

// FolderShadowOrdinary returns, by site, the firings that landed on an
// ordinary order, where the site was right and a NULL bin_id is a real fault.
// A cutover has to keep these, so the two counts sit side by side: removing
// both would trade a noisy guard for no guard.
func FolderShadowOrdinary() map[string]int {
	folderShadowTally.mu.Lock()
	defer folderShadowTally.mu.Unlock()
	out := make(map[string]int, len(folderShadowTally.ordinary))
	maps.Copy(out, folderShadowTally.ordinary)
	return out
}

// FolderShadowSampled returns how many times each site was asked, agreement
// or not: a site never reached gives the same zero as one that always agreed,
// and those are opposite conclusions.
func FolderShadowSampled() map[string]int {
	folderShadowTally.mu.Lock()
	defer folderShadowTally.mu.Unlock()
	out := make(map[string]int, len(folderShadowTally.seen))
	maps.Copy(out, folderShadowTally.seen)
	return out
}

// ResetFolderShadow exists for tests, which must not inherit a count.
func ResetFolderShadow() {
	folderShadowTally.mu.Lock()
	defer folderShadowTally.mu.Unlock()
	folderShadowTally.coordinator = map[string]int{}
	folderShadowTally.ordinary = map[string]int{}
	folderShadowTally.seen = map[string]int{}
}

// The folder shadow's sites, named once so the emitter, the tally and any
// reader share one list.
const (
	FolderSiteDeliverySettle  = "wiring_completion delivery settle"
	FolderSiteCompletionNet   = "wiring_completion completion safety net"
	FolderSiteHeldBinDispatch = "fulfillment held-bin dispatch"
	FolderSiteRecoveryReapply = "recovery reapply-completion"
	FolderSiteBlockCompleted  = "block-completed single-bin fallback"
)

// NoteFolderShadow records one firing of a site's `BinID == nil` branch under
// the child-rows spelling. isCoordinator is OrderOwnsNoCargo's answer: true
// means the order owns legs, so its NULL bin_id is correct and the firing is a
// false positive; false means an ordinary order and a true firing. A read
// failure counts as a sample that could not be taken, in neither column. It
// returns nothing, so nothing branches on it.
// PIN: TestFolderShadow_AnUnreadableRowIsNotAnAnswer
func NoteFolderShadow(site string, orderID int64, isCoordinator bool, readErr error) {
	folderShadowTally.mu.Lock()
	folderShadowTally.seen[site]++
	folderShadowTally.mu.Unlock()

	if readErr != nil {
		log.Printf("WARN: folder-recognition shadow could not read child rows for order %d at %s: %v "+
			"— NOT counted either way; the window is one sample short at this site",
			orderID, site, readErr)
		return
	}
	if !isCoordinator {
		folderShadowTally.mu.Lock()
		folderShadowTally.ordinary[site]++
		folderShadowTally.mu.Unlock()
		return // the site fired on an ordinary order and was right; nothing to report
	}

	folderShadowTally.mu.Lock()
	folderShadowTally.coordinator[site]++
	n := folderShadowTally.coordinator[site]
	folderShadowTally.mu.Unlock()

	log.Printf("WARN: "+FolderShadowMarker+" %s — order %d owns legs, so its NULL bin_id is permanent "+
		"and correct, and this site treated it as a fault (%d at this site). bin_id IS NULL is true of "+
		"a coordinator and true of a broken single-bin order and cannot tell them apart; the child rows "+
		"can. This firing is a FALSE POSITIVE and is what the cutover removes.",
		site, orderID, n)
}

// FolderShadowReport renders the window for a human, sites sorted, sampled
// counts beside the disagreements, so a cutover quotes a number rather than a
// claim.
func FolderShadowReport() string {
	coord := FolderShadowTally()
	ord := FolderShadowOrdinary()
	seen := FolderShadowSampled()
	sites := sampledSites(seen)

	out := "folder-recognition shadow window:\n"
	if len(sites) == 0 {
		return out + "  NO SITE WAS SAMPLED. This window says nothing — it is not evidence that the " +
			"sites are clean, it is evidence that the run did not exercise these paths.\n"
	}
	for _, s := range sites {
		out += "  " + s + ": " + itoa(coord[s]) + " coordinator (false positive), " +
			itoa(ord[s]) + " ordinary (true positive), " + itoa(seen[s]) + " sampled\n"
	}
	return out
}

// FolderShadowLine is FolderShadowReport on one line, for the reconciliation
// sweep's journal while the window runs. Per site:
// coordinator/ordinary/sampled.
func FolderShadowLine() string {
	coord := FolderShadowTally()
	ord := FolderShadowOrdinary()
	seen := FolderShadowSampled()
	sites := sampledSites(seen)
	if len(sites) == 0 {
		return "NO SITE SAMPLED YET"
	}
	var out strings.Builder
	for i, s := range sites {
		if i > 0 {
			out.WriteString("; ")
		}
		out.WriteString(s + " " + itoa(coord[s]) + "/" + itoa(ord[s]) + "/" + itoa(seen[s]))
	}
	return out.String()
}

// sampledSites returns the sites that have been asked, sorted. Keyed on the
// SAMPLED map rather than either count, so a site that was reached and never
// fired still appears — "never reached" and "always fine" are opposite
// conclusions and must not render the same.
func sampledSites(seen map[string]int) []string {
	sites := make([]string, 0, len(seen))
	for s := range seen {
		sites = append(sites, s)
	}
	sort.Strings(sites)
	return sites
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
