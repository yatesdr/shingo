package protocol

import (
	"fmt"
	"testing"
	"time"
)

// TestOrderRequest_LateMixedVersion: a REQUEST read late, by the bytes each
// Edge puts on the wire. This Edge's carries the zero exp, which every Core
// since the first release reads as no deadline, so an older Core runs a late
// one as it was sent; it reads no request's ts, so it cannot tell a late one
// from a new one. An older Edge's carries ten minutes, which this Core honours.
//
// Not parallel: a drop bumps the process-wide ExpiredDrops counter that
// TestIngestor_ExpiredDropIsCounted measures by difference.
func TestOrderRequest_LateMixedVersion(t *testing.T) {
	const none = "0001-01-01T00:00:00Z"
	for _, typ := range []string{"order.request", "order.complex_request"} {
		for _, late := range []time.Duration{9 * time.Minute, 11 * time.Minute, 24 * time.Hour} {
			sent := time.Now().UTC().Add(-late)
			for _, edge := range []struct {
				name, exp string
				read      bool
			}{
				{"this Edge", none, true},
				{"an older Edge", sent.Add(10 * time.Minute).Format(time.RFC3339Nano), late < 10*time.Minute},
			} {
				raw := fmt.Sprintf(`{"v":1,"type":%q,"id":"syn-1","src":{"role":"edge","station":"stn-test"},`+
					`"dst":{"role":"core"},"ts":%q,"exp":%q,"p":{"order_uuid":"syn-order-1"}}`,
					typ, sent.Format(time.RFC3339Nano), edge.exp)
				ing := NewIngestor(nil)
				read := false
				ing.Dispatch = func(env *Envelope) { read = env.Timestamp.Equal(sent) }
				ing.HandleRaw([]byte(raw))
				if read != edge.read {
					t.Errorf("%s from %s, %v late: read with its own ts = %v, want %v", typ, edge.name, late, read, edge.read)
				}
			}
		}
	}
}
