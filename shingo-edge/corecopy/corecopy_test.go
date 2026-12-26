package corecopy

import (
	"testing"
	"time"

	"shingo/protocol"
)

// TestFeedAging_CrossingsTakeTheLaterTime pins the copies' own as-of rule
// (crossingsLocked), the fifth copy beside the four the www package pins in
// TestAsOfCopies_Characterised: a copy is stale when the later of its arrival
// and Core's last confirmation is older than FeedAsOfAfter.
func TestFeedAging_CrossingsTakeTheLaterTime(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	old := now.Add(-FeedAsOfAfter - time.Second)
	fresh := now.Add(-FeedAsOfAfter + time.Second)
	cases := []struct {
		name                string
		received, confirmed time.Time
		stale               bool
	}{
		{"confirmed recently over an old arrival", old, fresh, false},
		{"arrived recently, never confirmed", fresh, time.Time{}, false},
		{"arrived long ago, never confirmed", old, time.Time{}, true},
		{"old arrival, old confirmation", old, old, true},
		{"arrived recently over an old confirmation", fresh, old, false},
	}
	for _, c := range cases {
		b := New(Wiring{})
		b.held[protocol.FeedBins] = &hold{digest: "d", receivedAt: c.received, confirmedAt: c.confirmed}
		b.crossingsLocked(now)
		if got := b.stale[protocol.FeedBins]; got != c.stale {
			t.Errorf("%s: stale %v, want %v", c.name, got, c.stale)
		}
	}
}

// feedCarriers is the Edge-inbound subject Core sends each feed on (Core's
// coreFeeds rows; the Edge's handlers in cmd/shingoedge/main.go). The scene has no
// subject of its own: its revision and geometry ride the node list.
var feedCarriers = map[string]string{
	protocol.FeedContainment: protocol.SubjectContainmentSnapshot,
	protocol.FeedRefusals:    protocol.SubjectSupplyRefusalSnapshot,
	protocol.FeedNodes:       protocol.SubjectNodeListResponse,
	protocol.FeedScene:       protocol.SubjectNodeListResponse,
	protocol.FeedCatalog:     protocol.SubjectCatalogPayloadsResponse,
	protocol.FeedBins:        protocol.SubjectBinsSnapshot,
	protocol.FeedSourcing:    protocol.SubjectSourcingState,
}

// TestFeedRows_CoverAllFeeds: every feed key has exactly one descriptor row and
// no row names a key protocol does not list, so a new feed cannot take the zero
// row's silent answers; and the subject that carries each feed to this Edge is
// one the boot coverage assertion registers (protocol.EdgeInboundSubjects).
func TestFeedRows_CoverAllFeeds(t *testing.T) {
	t.Parallel()
	rows := map[string]int{}
	for _, f := range feedRows {
		rows[f.key]++
	}
	inbound := map[string]bool{}
	for _, s := range protocol.EdgeInboundSubjects() {
		inbound[s] = true
	}
	for _, key := range protocol.AllFeeds() {
		if rows[key] != 1 {
			t.Errorf("%s: %d descriptor rows, want 1", key, rows[key])
		}
		delete(rows, key)
		carrier, ok := feedCarriers[key]
		if !ok || !inbound[carrier] {
			t.Errorf("%s: carrier %q is not in EdgeInboundSubjects", key, carrier)
		}
	}
	for key := range rows {
		t.Errorf("descriptor row %s is not in protocol.AllFeeds", key)
	}
}

// TestActable_TheDecisionRule: every way a held copy fails the decision rule,
// one at a time, against the one way it passes.
func TestActable_TheDecisionRule(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	ack := now.Add(-30 * time.Second)
	cases := []struct {
		name                    string
		held                    bool
		copyList                string
		received, confirmed, at time.Time
		ok                      bool
		why                     string
	}{
		{"confirmed by the last ack", true, "L", ack.Add(-time.Minute), ack, ack, true, ""},
		{"arrived after the last ack", true, "L", ack.Add(time.Second), time.Time{}, ack, true, ""},
		{"nothing held", false, "", time.Time{}, time.Time{}, ack, false, NotActableNothingHeld},
		{"built for another list", true, "OLD", ack.Add(-time.Minute), ack, ack, false, NotActableOtherList},
		{"no ack yet", true, "L", now.Add(-time.Second), time.Time{}, time.Time{}, false, NotActableNoAck},
		{"the ack is old", true, "L", ack.Add(-time.Minute), now.Add(-ActableAckWithin - time.Second), now.Add(-ActableAckWithin - time.Second), false, NotActableAckOld},
		{"at the ack limit", true, "L", ack.Add(-time.Minute), now.Add(-ActableAckWithin), now.Add(-ActableAckWithin), true, ""},
		{"the last ack quoted another digest", true, "L", ack.Add(-time.Minute), ack.Add(-time.Minute), ack, false, NotActableNotConfirmed},
	}
	for _, c := range cases {
		ok, why := Actable(c.held, c.copyList, "L", c.received, c.confirmed, c.at, now)
		if ok != c.ok || why != c.why {
			t.Errorf("%s: Actable = %v %q, want %v %q", c.name, ok, why, c.ok, c.why)
		}
	}
}
