package www

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"shingo/protocol/testutil"
)

// sse_sequence_test.go — what makes "no timer on the board" honest: a lost
// frame is never silent. Every frame carries the hub's sequence number, the
// heartbeat says the number of the last frame the client should have seen, a
// client whose queue is full is evicted at once (its reconnect refetches), and
// a hub buffer that overflowed evicts everyone. The stream also honours
// ?topics=, touches its station, and carries one coalesced nudge per burst.

// sseFrame is one parsed frame off /events.
type sseFrame struct {
	event string
	id    string
	data  string
	// wire is the frame's bytes as written, its blank line included (the
	// hub writes LF framing, so each line is its text and one byte).
	wire int
}

// sseFrames opens url and streams parsed frames until ctx ends.
func sseFrames(t *testing.T, ctx context.Context, url string) <-chan sseFrame {
	t.Helper()
	return sseFramesOver(t, ctx, http.DefaultClient, url)
}

func sseFramesOver(t *testing.T, ctx context.Context, client *http.Client, url string) <-chan sseFrame {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	testutil.MustNoErr(t, err, "build request")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	out := make(chan sseFrame, 256)
	go func() {
		defer resp.Body.Close()
		defer close(out)
		sc := bufio.NewScanner(resp.Body)
		var f sseFrame
		for sc.Scan() {
			line := sc.Text()
			f.wire += len(line) + 1
			switch {
			case line == "":
				if f.event != "" {
					select {
					case out <- f:
					case <-ctx.Done():
						return
					}
				}
				f = sseFrame{}
			case strings.HasPrefix(line, "event: "):
				f.event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "id: "):
				f.id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "data: "):
				f.data = strings.TrimPrefix(line, "data: ")
			}
		}
	}()
	return out
}

// frameWait is how long these tests wait for a frame that must come: past what a
// machine running the whole suite takes, as a wait that ends early reads as a
// frame never sent.
const frameWait = 30 * time.Second

// nextFrame reads frames until one named want arrives or the timeout passes.
func nextFrame(t *testing.T, ch <-chan sseFrame, want string, timeout time.Duration) (sseFrame, bool) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case f, ok := <-ch:
			if !ok {
				return sseFrame{}, false
			}
			if f.event == want {
				return f, true
			}
		case <-deadline:
			return sseFrame{}, false
		}
	}
}

// withHub runs fn in a synctest bubble with a started hub, served on the
// bubble's in-memory network: open is a client's frames, given the query of its
// /events, once it has read its connected frame, which is returned too.
func withHub(t *testing.T, fn func(t *testing.T, hub *EventHub, open func(query string) (<-chan sseFrame, sseFrame))) {
	t.Helper()
	hubBubble(t, func(t *testing.T, hub *EventHub) {
		client := httptest.NewTestServer(t, http.HandlerFunc(hub.HandleSSE)).Client()
		fn(t, hub, func(query string) (<-chan sseFrame, sseFrame) {
			t.Helper()
			ch := sseFramesOver(t, t.Context(), client, "http://edge/events"+query)
			conn, ok := nextFrame(t, ch, "connected", frameWait)
			if !ok {
				t.Fatalf("/events%s: no connected frame", query)
			}
			return ch, conn
		})
	})
}

func frameSeq(t *testing.T, f sseFrame) int64 {
	t.Helper()
	var body struct {
		Seq *int64 `json:"seq"`
	}
	if err := json.Unmarshal([]byte(f.data), &body); err != nil || body.Seq == nil {
		t.Fatalf("%s frame carries no seq: %q", f.event, f.data)
	}
	return *body.Seq
}

func registered(h *EventHub, c *sseClient) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	_, ok := h.clients[c]
	return ok
}

// TestSSE_FramesAndHeartbeatCarryTheHubSequence: each frame's id is the hub's
// number for it, rising; the connected frame and every heartbeat carry the
// number of the last frame queued for this client, so a client that saw fewer
// knows it lost one.
func TestSSE_FramesAndHeartbeatCarryTheHubSequence(t *testing.T) {
	t.Parallel()
	withHub(t, func(t *testing.T, hub *EventHub, open func(string) (<-chan sseFrame, sseFrame)) {
		hub.Broadcast(SSEEvent{Type: "order-update", Data: 0})
		synctest.Wait() // fanned out before the client connects
		ch, conn := open("")
		start := frameSeq(t, conn)

		var ids []int64
		for i := 1; i <= 3; i++ {
			hub.Broadcast(SSEEvent{Type: "order-update", Data: i})
			f, ok := nextFrame(t, ch, "order-update", frameWait)
			if !ok {
				t.Fatalf("frame %d never arrived", i)
			}
			id, err := strconv.ParseInt(f.id, 10, 64)
			if err != nil {
				t.Fatalf("order-update frame carries no id: %+v", f)
			}
			ids = append(ids, id)
		}
		if ids[0] <= start || ids[1] <= ids[0] || ids[2] <= ids[1] {
			t.Fatalf("frame ids %v must rise past the connected frame's seq %d", ids, start)
		}
		hb, ok := nextFrame(t, ch, "heartbeat", 2*sseKeepaliveInterval)
		if !ok {
			t.Fatal("no heartbeat")
		}
		if got := frameSeq(t, hb); got != ids[2] {
			t.Fatalf("heartbeat seq = %d, want %d (the last frame queued for this client)", got, ids[2])
		}
	})
}

// TestSSE_HeartbeatSeqCountsOnlyTheClientsTopics: a frame the client did not
// ask for is not one it lost, so it does not move the client's number.
func TestSSE_HeartbeatSeqCountsOnlyTheClientsTopics(t *testing.T) {
	t.Parallel()
	withHub(t, func(t *testing.T, hub *EventHub, open func(string) (<-chan sseFrame, sseFrame)) {
		ch, _ := open("?topics=bins,order-update")
		hub.Broadcast(SSEEvent{Type: "bins", Data: 1})
		got, ok := nextFrame(t, ch, "bins", frameWait)
		if !ok {
			t.Fatal("bins never arrived")
		}
		hub.Broadcast(SSEEvent{Type: "plc-status", Data: 2})
		hub.Broadcast(SSEEvent{Type: "counter-update", Data: 3})
		hb, ok := nextFrame(t, ch, "heartbeat", 2*sseKeepaliveInterval)
		if !ok {
			t.Fatal("no heartbeat")
		}
		if seq := frameSeq(t, hb); strconv.FormatInt(seq, 10) != got.id {
			t.Fatalf("heartbeat seq = %d, want %s: frames outside the client's topics moved it", seq, got.id)
		}
	})
}

// TestSSE_HonoursTopics: a client that names topics receives those and the
// stream's own frames, nothing else. A client that names none receives every
// durable topic.
func TestSSE_HonoursTopics(t *testing.T) {
	t.Parallel()
	withHub(t, func(t *testing.T, hub *EventHub, open func(string) (<-chan sseFrame, sseFrame)) {
		scoped, _ := open("?topics=order-update")
		all, _ := open("")
		hub.Broadcast(SSEEvent{Type: "plc-status", Data: 1})
		hub.Broadcast(SSEEvent{Type: "order-update", Data: 2})
		synctest.Wait()
		for _, want := range []struct {
			who    string
			ch     <-chan sseFrame
			frames []string
		}{
			{"the client that named order-update", scoped, []string{"order-update"}},
			{"the client that named no topics", all, []string{"plc-status", "order-update"}},
		} {
			var got []string
			for len(want.ch) > 0 {
				got = append(got, (<-want.ch).event)
			}
			if !slices.Equal(got, want.frames) {
				t.Errorf("%s received %v, want %v", want.who, got, want.frames)
			}
		}
	})
}

// TestSSE_RobotPosReachesOnlyItsOwnStationsClient: a robot-pos frame reaches
// the client that named exactly its topic and no other: not a client that
// named no topics (every durable topic, as the shared bus's stream is), not one
// that named other topics, and not a panel of another operator station.
func TestSSE_RobotPosReachesOnlyItsOwnStationsClient(t *testing.T) {
	t.Parallel()
	withHub(t, func(t *testing.T, hub *EventHub, open func(string) (<-chan sseFrame, sseFrame)) {
		// A panel's first frame is its station's {available}: false on a hub no
		// robot stream is wired to (openRobotPos).
		available := func(topic string) string { return topic + " " + availableFrame(false) }
		clients := []struct {
			name, query string
			ch          <-chan sseFrame
			want        []string
		}{
			{name: "panel 3", query: "?topics=robot-pos.3", want: []string{available("robot-pos.3"), `robot-pos.3 {"n":1}`}},
			{name: "panel 4", query: "?topics=robot-pos.4", want: []string{available("robot-pos.4")}},
			{name: "durable", query: "", want: []string{"order-update 2"}},
			{name: "board", query: "?topics=order-update,bins&station=3", want: []string{"order-update 2"}},
			{name: "debugger", query: "?debug=1", want: []string{"order-update 2"}},
		}
		for i := range clients {
			clients[i].ch, _ = open(clients[i].query)
		}
		hub.Broadcast(SSEEvent{Type: "robot-pos.3", Data: map[string]int{"n": 1}})
		hub.Broadcast(SSEEvent{Type: "order-update", Data: 2})
		synctest.Wait()
		for _, c := range clients {
			var got []string
			for len(c.ch) > 0 {
				f := <-c.ch
				got = append(got, f.event+" "+f.data)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("%s received %q, want %q", c.name, got, c.want)
			}
		}
	})
}

// TestSSE_EvictsAClientOnItsFirstDurableDrop (EventHub.fanOut): a client whose
// queue is full is evicted at once, so its stream ends and it reconnects and
// refetches rather than missing frames silently.
func TestSSE_EvictsAClientOnItsFirstDurableDrop(t *testing.T) {
	t.Parallel()
	hubBubble(t, func(t *testing.T, h *EventHub) {
		c := &sseClient{events: make(chan SSEEvent, 1), lossy: make(chan SSEEvent, 1)}
		h.register(c)
		defer h.unregister(c)
		h.Broadcast(SSEEvent{Type: "order-update", Data: 1})
		synctest.Wait()
		if !registered(h, c) {
			t.Fatal("a client was evicted by a frame its queue took")
		}
		h.Broadcast(SSEEvent{Type: "order-update", Data: 2})
		synctest.Wait()
		if registered(h, c) {
			t.Fatal("a client whose queue dropped a durable frame is still registered: the frame was lost silently")
		}
	})
}

// TestSSE_HubOverflowEvictsEveryClient (EventHub.Broadcast): a durable frame
// the hub's own buffer cannot take is lost to every client, and nobody can
// tell it was theirs, so every client is evicted and refetches.
func TestSSE_HubOverflowEvictsEveryClient(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := NewEventHub()
		a := &sseClient{events: make(chan SSEEvent, 512), lossy: make(chan SSEEvent, 1)}
		b := &sseClient{events: make(chan SSEEvent, 512), lossy: make(chan SSEEvent, 1)}
		h.register(a)
		h.register(b)
		defer h.unregister(a)
		defer h.unregister(b)
		// Not started: nothing drains the buffer, so the 257th durable frame overflows.
		for i := range cap(h.broadcast) + 1 {
			h.Broadcast(SSEEvent{Type: "order-update", Data: i})
		}
		h.Start()
		defer h.Stop()
		synctest.Wait()
		if registered(h, a) || registered(h, b) {
			t.Fatal("the hub dropped a durable frame and a client stayed connected, unaware")
		}
	})
}

// TestSSE_HubOverflowOfDiagnosticsEvictsNobody: a lossy topic's overflow is
// dropped and evicts nobody.
func TestSSE_HubOverflowOfDiagnosticsEvictsNobody(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := NewEventHub()
		c := &sseClient{events: make(chan SSEEvent, 1), lossy: make(chan SSEEvent, 1), debug: true}
		h.register(c)
		defer h.unregister(c)
		for i := range cap(h.broadcast) + 50 {
			h.Broadcast(SSEEvent{Type: "debug-log", Data: i})
		}
		h.Start()
		defer h.Stop()
		synctest.Wait()
		if !registered(h, c) {
			t.Fatal("a diagnostic overflow evicted a client")
		}
	})
}

// TestSSE_StreamTouchesItsStation: the Processes page's "screen online" is the
// stream's, on connect and on every heartbeat: no view poll runs.
func TestSSE_StreamTouchesItsStation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		hub := NewEventHub()
		var mu sync.Mutex
		var touched []int64
		hub.SetStationToucher(func(id int64) {
			mu.Lock()
			touched = append(touched, id)
			mu.Unlock()
		})
		hub.Start()
		defer hub.Stop()
		client := httptest.NewTestServer(t, http.HandlerFunc(hub.HandleSSE)).Client()
		sseFramesOver(t, t.Context(), client, "http://edge/events?station=7&topics=bins")
		sseFramesOver(t, t.Context(), client, "http://edge/events") // names no station, so touches none

		time.Sleep(2 * sseKeepaliveInterval)
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(touched, []int64{7, 7, 7}) {
			t.Fatalf("touched %v: want station 7 on connect and on each of two heartbeats", touched)
		}
	})
}

// TestSSE_NudgeIsCoalesced: a burst of writes is one nudge on the stream, the
// type every station takes.
func TestSSE_NudgeIsCoalesced(t *testing.T) {
	t.Parallel()
	hubBubble(t, func(t *testing.T, hub *EventHub) {
		c := &sseClient{events: make(chan SSEEvent, 64), lossy: make(chan SSEEvent, 1)}
		hub.register(c)
		defer hub.unregister(c)
		nudges := func(when string, want int) {
			t.Helper()
			synctest.Wait()
			n := 0
			for len(c.events) > 0 {
				if evt := <-c.events; evt.Type == sseNudgeTopic {
					n++
				}
			}
			if n != want {
				t.Errorf("%s: %d %s frames, want %d", when, n, sseNudgeTopic, want)
			}
		}
		for range 20 {
			hub.Nudge()
			time.Sleep(hub.nudgeWindow / 40)
		}
		nudges("20 nudges in half a window", 0)
		time.Sleep(hub.nudgeWindow)
		nudges("the window's end", 1)
		time.Sleep(time.Hour)
		nudges("an hour with no nudge", 0)
		hub.Nudge()
		time.Sleep(hub.nudgeWindow)
		nudges("a nudge after the burst", 1)
	})
}
