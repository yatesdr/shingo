package www

import (
	"slices"
	"testing"
	"testing/synctest"
)

// TestSSE_DebugLogReachesEveryClient_FeedsPin pins who takes a debug-log
// frame on /events: only a client that connected with ?debug=1 (HandleSSE
// sets sseClient.debug from the query), while durable topics still reach
// every client. The name is the behaviour before the opt-in, when every page
// holding /events open took every debug line; the test asserts the opt-in.
func TestSSE_DebugLogReachesEveryClient_FeedsPin(t *testing.T) {
	t.Parallel()
	withHub(t, func(t *testing.T, hub *EventHub, open func(string) (<-chan sseFrame, sseFrame)) {
		plain, _ := open("")
		debug, _ := open("?debug=1")
		hub.Broadcast(SSEEvent{Type: "debug-log", Data: map[string]string{"msg": "feeds pin"}})
		synctest.Wait()
		hub.Broadcast(SSEEvent{Type: "order-update", Data: map[string]int{"id": 1}})
		synctest.Wait()
		for _, c := range []struct {
			client string
			ch     <-chan sseFrame
			want   []string
		}{
			{"/events", plain, []string{"order-update"}},
			{"/events?debug=1", debug, []string{"debug-log", "order-update"}},
		} {
			var got []string
			for len(c.ch) > 0 {
				got = append(got, (<-c.ch).event)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("%s received %v, want %v", c.client, got, c.want)
			}
		}
	})
}
