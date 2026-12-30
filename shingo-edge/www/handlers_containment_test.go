package www

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/corecopy"
	"shingoedge/domain"
	"shingoedge/engine"
)

// The containment feed as the stub engine serves it: the held copy. Whether
// Core speaks feeds is the station catalog stamp's question
// (catalogFeedClock), not the page's.
func (s *stubEngine) LocalContainment() (*engine.ContainmentState, bool) {
	return s.containment, s.containment != nil
}
func (s *stubEngine) CoreSpeaksFeeds() bool { return s.speaksFeeds }

// The page under each state of the feed: nothing held, a held copy Core has
// confirmed recently, one it has not confirmed for longer than FeedAsOfAfter,
// and one never confirmed since it arrived; and a held bin's row under each
// state of its last UNHOLD. Nothing blanks for age: the old copy renders whole,
// with the time beside it.
func TestContainmentPage_FeedStates(t *testing.T) {
	t.Parallel()
	old := time.Now().Add(-corecopy.FeedAsOfAfter - time.Minute)
	oldText := old.In(plantLocation()).Format("15:04")
	pressed := func(p domain.TilePress) *engine.ContainmentState {
		st := containmentPinHeld(t)
		st.Presses = map[int64]*domain.TilePress{9: &p}
		return st
	}
	cases := []struct {
		name     string
		held     func() *engine.ContainmentState
		contains []string
		absent   []string
	}{
		{"nothing held", nil,
			[]string{containmentNoData, "FP-GRP"}, []string{"as of ", "FP-BIN-9"}},
		{"held, confirmed now", func() *engine.ContainmentState { return containmentPinHeld(t) },
			[]string{"FP-BIN-9", "FP-BIN-11"}, []string{"as of ", containmentNoData}},
		{"held, last confirmed long ago", func() *engine.ContainmentState {
			st := containmentPinHeld(t)
			st.ReceivedAt, st.ConfirmedAt = old.Add(-time.Hour), old
			return st
		},
			[]string{"as of " + oldText, "FP-BIN-9", "FP-BIN-11", `data-payload="FP-PART"`}, []string{containmentNoData}},
		{"held, never confirmed since it arrived (the copy still renders)", func() *engine.ContainmentState {
			st := containmentPinHeld(t)
			st.ReceivedAt, st.ConfirmedAt = old, time.Time{}
			return st
		},
			[]string{"as of " + oldText, "FP-BIN-9"}, []string{containmentNoData}},
		{"an UNHOLD that waits for Core", func() *engine.ContainmentState { return pressed(domain.TilePress{Text: "UNHOLD sent, waiting"}) },
			[]string{`<span class="text-muted-sm" data-waits>UNHOLD sent, waiting</span>`}, nil},
		{"an UNHOLD Core refused", func() *engine.ContainmentState {
			return pressed(domain.TilePress{Text: "UNHOLD refused: no", Refused: true})
		},
			[]string{`<span class="chip-warn">UNHOLD refused: no</span>`}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, core := newContainmentPinHandlers(t)
			stub := h.engine.(*containmentPinEngine).stubEngine
			stub.containment = nil
			if tc.held != nil {
				stub.containment = tc.held()
			}

			rec := httptest.NewRecorder()
			h.handleContainmentPage(rec, httptest.NewRequest(http.MethodGet, "/containment", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /containment = %d (%s)", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			for _, s := range tc.contains {
				if !strings.Contains(body, s) {
					t.Errorf("page lacks %q", s)
				}
			}
			for _, s := range tc.absent {
				if strings.Contains(body, s) {
					t.Errorf("page shows %q", s)
				}
			}
			if n := len(core.snapshot()); n != 0 {
				t.Errorf("page called Core %d kinds of read, want none", n)
			}
		})
	}
}

// The JSON twin carries the same notice and "as of", and only when set.
func TestContainmentState_NoticeAndAsOfKeys(t *testing.T) {
	t.Parallel()
	h, _ := newContainmentPinHandlers(t)
	stub := h.engine.(*containmentPinEngine).stubEngine

	_, _, raw := getContainmentPinState(t, h)
	if strings.Contains(raw, `"as_of"`) || strings.Contains(raw, `"notice"`) {
		t.Errorf("current copy: body carries as_of or notice: %s", raw)
	}

	stub.containment.ReceivedAt = time.Now().Add(-time.Hour)
	stub.containment.ConfirmedAt = stub.containment.ReceivedAt
	_, _, raw = getContainmentPinState(t, h)
	if !strings.Contains(raw, `"as_of"`) {
		t.Errorf("old copy: body has no as_of: %s", raw)
	}

	stub.containment = nil
	_, st, _ := getContainmentPinState(t, h)
	if st.Notice != containmentNoData {
		t.Errorf("nothing held: notice = %q, want %q", st.Notice, containmentNoData)
	}
}

// A copy loaded with neither time still says it is old rather than showing a
// clock time it does not have.
func TestContainmentAsOf_ZeroTimes(t *testing.T) {
	t.Parallel()
	if got := containmentAsOf(&engine.ContainmentState{}, time.Now()); got != containmentAsOfZero {
		t.Errorf("as of with no times = %q, want %q", got, containmentAsOfZero)
	}
	now := time.Now()
	if got := containmentAsOf(&engine.ContainmentState{ReceivedAt: now}, now); got != "" {
		t.Errorf("as of for a copy received just now = %q, want none", got)
	}
}

// The feed's rows render their times as Core's JSON wrote them and a missing
// time as "".
func TestContainmentRows_TimeText(t *testing.T) {
	t.Parallel()
	st := containmentPinHeld(t)
	flags := containmentFlagRows(st.Containment)
	if flags[0].ActivatedAt != "2026-10-01T08:00:00Z" || flags[0].DeactivatedAt != "" {
		t.Errorf("flag times = %q / %q, want 2026-10-01T08:00:00Z / \"\"", flags[0].ActivatedAt, flags[0].DeactivatedAt)
	}
	held := containmentHeldRows(st.HeldBins, nil)
	if held[0].HoldAt != "2026-10-01T08:05:00Z" {
		t.Errorf("hold time = %q, want 2026-10-01T08:05:00Z", held[0].HoldAt)
	}
}

// The engine's containment event reaches the page as the SSE `containment`
// event, on the durable queue: a dropped frame would leave the page showing the
// old state with nothing to correct it.
func TestSSE_ContainmentEventIsDurable(t *testing.T) {
	t.Parallel()
	if lossySSETopics["containment"] {
		t.Error("containment is classified lossy")
	}
	hub := NewEventHub()
	eng := &engine.Engine{Events: engine.NewEventBus()}
	hub.SetupEngineListeners(eng)
	eng.Events.Emit(engine.Event{Type: engine.EventContainmentUpdated,
		Payload: engine.ContainmentUpdatedEvent{Digest: "d1"}})
	select {
	case evt := <-hub.broadcast:
		p, ok := evt.Data.(engine.ContainmentUpdatedEvent)
		if evt.Type != "containment" || !ok || p.Digest != "d1" {
			t.Errorf("broadcast %q %+v, want containment with digest d1", evt.Type, evt.Data)
		}
	default:
		t.Error("no SSE event for EventContainmentUpdated")
	}
}

// TestContainmentPage_AMoveThatWaitsOrWasRefused: a VERIFY GOOD or a recall from
// the page that Core has not taken says so on the row it was pressed on, and
// Core's refusal stands there in its place: a VERIFY GOOD's bin's row, and a
// recall's part's, a line for each bin. One whose row is gone is said on its own.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func TestContainmentPage_AMoveThatWaitsOrWasRefused(t *testing.T) {
	t.Parallel()
	h, _ := newContainmentPinHandlers(t)
	stub := h.engine.(*containmentPinEngine).stubEngine
	order := func(from, to string, bin int64, taken bool) time.Time {
		t.Helper()
		id, err := stub.db.CreateOrder(from+">"+to, protocol.OrderTypeMove, nil, false, 1, to, "", from, protocol.Height{}, false, "FP-PART", "", "")
		testutil.MustNoErr(t, err, "order")
		testutil.MustNoErr(t, stub.db.UpdateOrderBinID(id, &bin), "its bin")
		if taken {
			_, err = stub.db.DB.Exec(`UPDATE orders SET core_version = 1 WHERE id = ?`, id)
			testutil.MustNoErr(t, err, "Core has it")
		}
		o, err := stub.db.GetOrder(id)
		testutil.MustNoErr(t, err, "read back")
		return o.CreatedAt
	}
	verified := order("FP-GRP.A", "FP-OUT-1", 11, false)
	recalled := order("FP-OUT-1", "FP-GRP", 21, false)
	order("FP-PLAIN", "FP-OUT-2", 12, true)
	order("FP-PLN-1", "FP-GRP", 22, false) // the station's quality hold, which its tile says
	stub.containment.Refused = []domain.RefusedButton{
		{Button: domain.ButtonVerifyGood, Node: "FP-GRP.B", PayloadCode: "FP-PART", BinID: 24, Says: domain.TilePress{Text: "VERIFY GOOD refused: moved", Refused: true}},
		{Button: domain.ButtonRecall, Node: "FP-OUT-2", PayloadCode: "FP-PART", BinID: 23, Says: domain.TilePress{Text: "RECALL refused: gone", Refused: true}},
	}

	v, err := h.containmentPicture()
	testutil.MustNoErr(t, err, "the page")
	said := func(moves []containmentMove) (out []string) {
		for _, m := range moves {
			out = append(out, fmt.Sprintf("%d at %s: %s", m.BinID, m.Node, m.Press.Text))
		}
		return out
	}
	want := []string{"21 at FP-OUT-1: " + domain.PressWaits("RECALL", recalled), "23 at FP-OUT-2: RECALL refused: gone"}
	if got := said(v.Flags[0].Moves); !slices.Equal(got, want) {
		t.Errorf("the contained part's row says %q, want %q", got, want)
	}
	if b := v.Sections[0].Bins[0]; b.Press == nil || b.Press.Text != domain.PressWaits("VERIFY GOOD", verified) || b.Press.Refused {
		t.Errorf("bin 11's row says %+v, want that its VERIFY GOOD waits", b.Press)
	}
	if b := v.Sections[1].Bins[0]; b.Press != nil {
		t.Errorf("bin 12's row says %+v of a move Core has", b.Press)
	}
	if got, want := said(v.Moves), []string{"24 at FP-GRP.B: VERIFY GOOD refused: moved"}; !slices.Equal(got, want) {
		t.Errorf("of bins no longer on the page it says %q, want %q", got, want)
	}

	rec := httptest.NewRecorder()
	h.handleContainmentPage(rec, httptest.NewRequest(http.MethodGet, "/containment", nil))
	for _, s := range []string{
		`<span class="text-muted-sm" data-waits>` + domain.PressWaits("VERIFY GOOD", verified) + `</span>`,
		`<span class="mono">#23</span> at <span class="mono">FP-OUT-2</span>: <span class="chip-warn">RECALL refused: gone</span>`,
		`<strong>Sent from this page</strong>`,
	} {
		if !strings.Contains(rec.Body.String(), s) {
			t.Errorf("page lacks %q", s)
		}
	}
}
