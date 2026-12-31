package www

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	testutil.MustNoErr(t, err, "build request")
	resp, err := http.DefaultClient.Do(req)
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
// serial: real time: the hub must fan the pre-connect frame out within 20 ms
func TestSSE_FramesAndHeartbeatCarryTheHubSequence(t *testing.T) {
	hub := NewEventHub()
	hub.keepalive = 40 * time.Millisecond
	hub.Start()
	t.Cleanup(hub.Stop)
	srv := httptest.NewServer(http.HandlerFunc(hub.HandleSSE))
	t.Cleanup(srv.Close) // not a defer: it waits for the streams, which end with t.Context()
	ctx := t.Context()

	hub.Broadcast(SSEEvent{Type: "order-update", Data: 0})
	time.Sleep(20 * time.Millisecond)
	ch := sseFrames(t, ctx, srv.URL+"/events")
	conn, ok := nextFrame(t, ch, "connected", frameWait)
	if !ok {
		t.Fatal("no connected frame")
	}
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
	hb, ok := nextFrame(t, ch, "heartbeat", frameWait)
	if !ok {
		t.Fatal("no heartbeat")
	}
	if got := frameSeq(t, hb); got != ids[2] {
		t.Fatalf("heartbeat seq = %d, want %d (the last frame queued for this client)", got, ids[2])
	}
}

// TestSSE_HeartbeatSeqCountsOnlyTheClientsTopics: a frame the client did not
// ask for is not one it lost, so it does not move the client's number.
func TestSSE_HeartbeatSeqCountsOnlyTheClientsTopics(t *testing.T) {
	t.Parallel()
	hub := NewEventHub()
	hub.keepalive = 40 * time.Millisecond
	hub.Start()
	t.Cleanup(hub.Stop)
	srv := httptest.NewServer(http.HandlerFunc(hub.HandleSSE))
	t.Cleanup(srv.Close) // not a defer: it waits for the streams, which end with t.Context()
	ctx := t.Context()

	ch := sseFrames(t, ctx, srv.URL+"/events?topics=bins,order-update")
	if _, ok := nextFrame(t, ch, "connected", frameWait); !ok {
		t.Fatal("no connected frame")
	}
	hub.Broadcast(SSEEvent{Type: "bins", Data: 1})
	got, ok := nextFrame(t, ch, "bins", frameWait)
	if !ok {
		t.Fatal("bins never arrived")
	}
	hub.Broadcast(SSEEvent{Type: "plc-status", Data: 2})
	hub.Broadcast(SSEEvent{Type: "counter-update", Data: 3})
	time.Sleep(20 * time.Millisecond)
	hb, ok := nextFrame(t, ch, "heartbeat", frameWait)
	if !ok {
		t.Fatal("no heartbeat")
	}
	if seq := frameSeq(t, hb); strconv.FormatInt(seq, 10) != got.id {
		t.Fatalf("heartbeat seq = %d, want %s: frames outside the client's topics moved it", seq, got.id)
	}
}

// TestSSE_HonoursTopics: a client that names topics receives those and the
// stream's own frames, nothing else. A client that names none receives every
// durable topic.
func TestSSE_HonoursTopics(t *testing.T) {
	t.Parallel()
	hub := NewEventHub()
	hub.Start()
	t.Cleanup(hub.Stop)
	srv := httptest.NewServer(http.HandlerFunc(hub.HandleSSE))
	t.Cleanup(srv.Close) // not a defer: it waits for the streams, which end with t.Context()
	ctx := t.Context()

	scoped := sseFrames(t, ctx, srv.URL+"/events?topics=order-update")
	all := sseFrames(t, ctx, srv.URL+"/events")
	for _, ch := range []<-chan sseFrame{scoped, all} {
		if _, ok := nextFrame(t, ch, "connected", frameWait); !ok {
			t.Fatal("no connected frame")
		}
	}
	hub.Broadcast(SSEEvent{Type: "plc-status", Data: 1})
	hub.Broadcast(SSEEvent{Type: "order-update", Data: 2})
	f, ok := nextFrame(t, scoped, "order-update", frameWait)
	if !ok {
		t.Fatal("the scoped client lost the topic it asked for")
	}
	_ = f
	if _, ok := nextFrame(t, all, "plc-status", frameWait); !ok {
		t.Fatal("a client with no topics lost plc-status")
	}
	// plc-status was broadcast before order-update and frames are ordered, so
	// had it been sent to the scoped client it would have been read above.
	hub.Broadcast(SSEEvent{Type: "plc-status", Data: 3})
	if _, ok := nextFrame(t, scoped, "plc-status", 200*time.Millisecond); ok {
		t.Fatal("the scoped client received plc-status, which it did not ask for")
	}
}

// TestSSE_RobotPosReachesOnlyItsOwnStationsClient: a robot-pos frame reaches
// the client that named exactly its topic and no other: not a client that
// named no topics (every durable topic, as the shared bus's stream is), not one
// that named other topics, and not a panel of another operator station.
func TestSSE_RobotPosReachesOnlyItsOwnStationsClient(t *testing.T) {
	t.Parallel()
	hub := NewEventHub()
	hub.Start()
	t.Cleanup(hub.Stop)
	srv := httptest.NewServer(http.HandlerFunc(hub.HandleSSE))
	t.Cleanup(srv.Close) // not a defer: it waits for the streams, which end with t.Context()
	ctx := t.Context()

	clients := map[string]<-chan sseFrame{
		"panel 3":  sseFrames(t, ctx, srv.URL+"/events?topics=robot-pos.3"),
		"panel 4":  sseFrames(t, ctx, srv.URL+"/events?topics=robot-pos.4"),
		"durable":  sseFrames(t, ctx, srv.URL+"/events"),
		"board":    sseFrames(t, ctx, srv.URL+"/events?topics=order-update,bins&station=3"),
		"debugger": sseFrames(t, ctx, srv.URL+"/events?debug=1"),
	}
	for name, ch := range clients {
		if _, ok := nextFrame(t, ch, "connected", frameWait); !ok {
			t.Fatalf("%s: no connected frame", name)
		}
	}
	// A panel's first frame is its station's {available}: false on a hub no
	// robot stream is wired to (openRobotPos).
	for _, panel := range []string{"panel 3", "panel 4"} {
		topic := map[string]string{"panel 3": "robot-pos.3", "panel 4": "robot-pos.4"}[panel]
		if f, ok := nextFrame(t, clients[panel], topic, frameWait); !ok || f.data != availableFrame(false) {
			t.Fatalf("%s: first frame %+v (%v), want %s %s", panel, f, ok, topic, availableFrame(false))
		}
	}
	hub.Broadcast(SSEEvent{Type: "robot-pos.3", Data: map[string]int{"n": 1}})
	// A durable frame every client but the two panels takes, broadcast after:
	// frames are ordered, so a client that reads it has already been sent
	// whatever robot-pos frame it was going to get.
	hub.Broadcast(SSEEvent{Type: "order-update", Data: 2})

	got, ok := nextFrame(t, clients["panel 3"], "robot-pos.3", frameWait)
	if !ok || got.data != `{"n":1}` {
		t.Fatalf("panel 3 lost its own station's frame: %+v, %v", got, ok)
	}
	for _, name := range []string{"durable", "board", "debugger"} {
		for {
			f, ok := <-clients[name]
			if !ok {
				t.Fatalf("%s: the stream ended before order-update", name)
			}
			if strings.HasPrefix(f.event, robotPosTopicPrefix) {
				t.Fatalf("%s received %s, a robot-pos topic it never named", name, f.event)
			}
			if f.event == "order-update" {
				break
			}
		}
	}
	if f, ok := nextFrame(t, clients["panel 4"], "robot-pos.3", 200*time.Millisecond); ok {
		t.Fatalf("panel 4 received station 3's frame: %+v", f)
	}
}

// TestSSE_EvictsAClientOnItsFirstDurableDrop (EventHub.fanOut): a client whose
// queue is full is evicted at once, so its stream ends and it reconnects and
// refetches rather than missing frames silently.
func TestSSE_EvictsAClientOnItsFirstDurableDrop(t *testing.T) {
	t.Parallel()
	h := NewEventHub()
	h.Start()
	defer h.Stop()
	c := &sseClient{events: make(chan SSEEvent, 1), lossy: make(chan SSEEvent, 1)}
	h.register(c)
	defer h.unregister(c)

	h.Broadcast(SSEEvent{Type: "order-update", Data: 1})
	h.Broadcast(SSEEvent{Type: "order-update", Data: 2})
	deadline := time.Now().Add(2 * time.Second)
	for registered(h, c) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if registered(h, c) {
		t.Fatal("a client whose queue dropped a durable frame is still registered: the frame was lost silently")
	}
}

// TestSSE_HubOverflowEvictsEveryClient (EventHub.Broadcast): a durable frame
// the hub's own buffer cannot take is lost to every client, and nobody can
// tell it was theirs, so every client is evicted and refetches.
func TestSSE_HubOverflowEvictsEveryClient(t *testing.T) {
	t.Parallel()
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
	deadline := time.Now().Add(2 * time.Second)
	for (registered(h, a) || registered(h, b)) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if registered(h, a) || registered(h, b) {
		t.Fatal("the hub dropped a durable frame and a client stayed connected, unaware")
	}
}

// TestSSE_HubOverflowOfDiagnosticsEvictsNobody: a lossy topic's overflow is
// dropped and evicts nobody.
func TestSSE_HubOverflowOfDiagnosticsEvictsNobody(t *testing.T) {
	t.Parallel()
	h := NewEventHub()
	c := &sseClient{events: make(chan SSEEvent, 1), lossy: make(chan SSEEvent, 1), debug: true}
	h.register(c)
	defer h.unregister(c)
	for i := range cap(h.broadcast) + 50 {
		h.Broadcast(SSEEvent{Type: "debug-log", Data: i})
	}
	h.Start()
	defer h.Stop()
	time.Sleep(100 * time.Millisecond)
	if !registered(h, c) {
		t.Fatal("a diagnostic overflow evicted a client")
	}
}

// TestSSE_StreamTouchesItsStation: the Processes page's "screen online" is the
// stream's, on connect and on every heartbeat: no view poll runs.
func TestSSE_StreamTouchesItsStation(t *testing.T) {
	t.Parallel()
	hub := NewEventHub()
	hub.keepalive = 30 * time.Millisecond
	var mu sync.Mutex
	var touched []int64
	hub.SetStationToucher(func(id int64) {
		mu.Lock()
		touched = append(touched, id)
		mu.Unlock()
	})
	hub.Start()
	t.Cleanup(hub.Stop)
	srv := httptest.NewServer(http.HandlerFunc(hub.HandleSSE))
	t.Cleanup(srv.Close) // not a defer: it waits for the streams, which end with t.Context()
	ctx := t.Context()

	ch := sseFrames(t, ctx, srv.URL+"/events?station=7&topics=bins")
	if _, ok := nextFrame(t, ch, "connected", frameWait); !ok {
		t.Fatal("no connected frame")
	}
	for range 2 {
		if _, ok := nextFrame(t, ch, "heartbeat", frameWait); !ok {
			t.Fatal("no heartbeat")
		}
	}
	plain := sseFrames(t, ctx, srv.URL+"/events")
	if _, ok := nextFrame(t, plain, "connected", frameWait); !ok {
		t.Fatal("no connected frame")
	}
	// The handler touches after it flushes a heartbeat, so the second one can
	// arrive here before its touch lands: wait for the touch, not the frame.
	var got []int64
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		mu.Lock()
		got = append([]int64(nil), touched...)
		mu.Unlock()
		if len(got) >= 3 || time.Now().After(deadline) {
			break
		}
	}
	if len(got) < 3 {
		t.Fatalf("touched %v: want station 7 on connect and on each of two heartbeats", got)
	}
	for _, id := range got {
		if id != 7 {
			t.Fatalf("touched %v: a stream that named no station touched one", got)
		}
	}
}

// TestSSE_NudgeIsCoalesced: a burst of writes is one nudge on the stream, the
// type every station takes.
// serial: real time: counts nudges 200 ms after a burst into a 50 ms window
func TestSSE_NudgeIsCoalesced(t *testing.T) {
	hub := NewEventHub()
	hub.nudgeWindow = 50 * time.Millisecond
	hub.Start()
	defer hub.Stop()
	c := &sseClient{events: make(chan SSEEvent, 64), lossy: make(chan SSEEvent, 1)}
	hub.register(c)
	defer hub.unregister(c)

	for range 20 {
		hub.Nudge()
	}
	time.Sleep(200 * time.Millisecond)
	n := 0
	for len(c.events) > 0 {
		if evt := <-c.events; evt.Type == sseNudgeTopic {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("20 nudges in one burst gave %d %s frames, want 1", n, sseNudgeTopic)
	}
	hub.Nudge()
	if !waitForType(c, sseNudgeTopic, time.Second) {
		t.Fatal("a nudge after the burst was not sent")
	}
}
