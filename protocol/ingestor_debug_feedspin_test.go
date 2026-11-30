package protocol

import (
	"strings"
	"sync"
	"testing"

	"shingo/protocol/testutil"
)

// TestIngestor_HeaderDebugLineVsStationFilter_FeedsPin pins which debug lines
// Ingestor.HandleRaw writes for a message to this station, to every station and
// to another station: the raw preview line for each message, before the
// signature check and the filter, and the header line for a message the filter
// keeps. A message for another station gets the raw line alone and is not
// dispatched.
//
// Scar: the header line sat above the filter, and every Edge on the shared
// topic logged a header line for every other station's traffic.
func TestIngestor_HeaderDebugLineVsStationFilter_FeedsPin(t *testing.T) {
	const self = "edge.test"
	build := func(dst string) []byte {
		t.Helper()
		env, err := NewDataEnvelope(SubjectSupplyRefusalState,
			Address{Role: RoleCore},
			Address{Role: RoleEdge, Station: dst},
			&SupplyRefusalState{Action: SupplyRefusalOpened, LoaderNode: "LN-1", PayloadCode: "P-1"})
		testutil.MustNoErr(t, err, "build envelope")
		raw, err := env.Encode()
		testutil.MustNoErr(t, err, "encode")
		return raw
	}

	cases := []struct {
		name       string
		dst        string
		wantPrefix []string // the debug line prefixes, in order
		dispatched bool
	}{
		{"this station", self, []string{"raw:", "header:"}, true},
		{"broadcast", StationBroadcast, []string{"raw:", "header:"}, true},
		{"another station", "edge.other", []string{"raw:"}, false}, // no header line
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var lines []string
			ing := NewIngestor(func(hdr *RawHeader) bool {
				return hdr.Dst.Station == self || hdr.Dst.Station == StationBroadcast
			})
			ing.DebugLog = func(format string, _ ...any) {
				mu.Lock()
				defer mu.Unlock()
				lines = append(lines, strings.SplitN(format, " ", 2)[0])
			}
			dispatched := false
			ing.Dispatch = func(*Envelope) { dispatched = true }

			ing.HandleRaw(build(tc.dst))

			mu.Lock()
			got := strings.Join(lines, ",")
			mu.Unlock()
			if want := strings.Join(tc.wantPrefix, ","); got != want {
				t.Errorf("debug lines = %q, want %q", got, want)
			}
			if dispatched != tc.dispatched {
				t.Errorf("dispatched = %v, want %v", dispatched, tc.dispatched)
			}
		})
	}
}
