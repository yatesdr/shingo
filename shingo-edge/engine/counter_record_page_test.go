package engine_test

import (
	"bufio"
	"bytes"
	"context"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingoedge/engine"
	"shingoedge/www"
)

var updateCounterRecord = flag.Bool("update-counter-record-golden", false,
	"rewrite testdata/counter-record.golden from what the counters write now")

// TestCounterRecord holds what a line's counters write and what a page hears of
// them, pass by pass, through every kind of read (engine.CounterRecord).
// Regenerate with -update-counter-record-golden and read the diff: a line of
// it that moves is a count, a row Core reads or a page that moved.
func TestCounterRecord(t *testing.T) {
	t.Parallel()
	got := []byte(engine.CounterRecord(t, pageOf(t)))
	if again := []byte(engine.CounterRecord(t, pageOf(t))); !bytes.Equal(got, again) {
		t.Fatalf("two runs of one series differ, so the golden cannot hold it:\n%s", firstLineDiff(got, again))
	}
	const path = "testdata/counter-record.golden"
	if *updateCounterRecord {
		testutil.MustNoErr(t, os.WriteFile(path, got, 0o644), "write the golden")
		return
	}
	want, err := os.ReadFile(path)
	testutil.MustNoErr(t, err, "read the golden (write it with -update-counter-record-golden)")
	if want = bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n")); !bytes.Equal(got, want) {
		t.Errorf("the counters write other than testdata/counter-record.golden. If that is meant, regenerate with "+
			"-update-counter-record-golden and read the diff.\n%s", firstLineDiff(want, got))
	}
}

// firstLineDiff is the first line where want and got part, under its step.
func firstLineDiff(want, got []byte) string {
	w, g := strings.Split(string(want), "\n"), strings.Split(string(got), "\n")
	step := ""
	for i := range max(len(w), len(g)) {
		var a, b string
		if i < len(w) {
			a = w[i]
		}
		if i < len(g) {
			b = g[i]
		}
		if a != b {
			return step + "\n  one:   " + a + "\n  other: " + b
		}
		if strings.HasPrefix(a, "== ") {
			step = a
		}
	}
	return "the same"
}

// pageOf opens a page's event stream on an engine: page is the events it got
// since it was last asked, in order, each its name and data.
func pageOf(t *testing.T) func(*engine.Engine) (page func() []string) {
	return func(eng *engine.Engine) func() []string {
		t.Helper()
		hub := www.NewEventHub()
		hub.SetupEngineListeners(eng)
		hub.Start()
		srv := httptest.NewServer(http.HandlerFunc(hub.HandleSSE))
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(func() { cancel(); hub.Stop(); srv.Close() })
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		testutil.MustNoErr(t, err, "the page's request")
		resp, err := http.DefaultClient.Do(req)
		testutil.MustNoErr(t, err, "the page's stream")
		t.Cleanup(func() { resp.Body.Close() })
		lines := make(chan string, 256)
		go func() {
			defer close(lines)
			for sc := bufio.NewScanner(resp.Body); sc.Scan(); {
				lines <- sc.Text()
			}
		}()
		const mark = "record-mark"
		return func() []string {
			t.Helper()
			// The mark goes last on the stream the events went on.
			hub.Broadcast(www.SSEEvent{Type: mark, Data: 0})
			var got []string
			name := ""
			for timeout := time.After(30 * time.Second); ; {
				select {
				case l, ok := <-lines:
					if !ok {
						t.Fatal("the page's stream ended")
					}
					if e, found := strings.CutPrefix(l, "event: "); found {
						name = e
					}
					data, found := strings.CutPrefix(l, "data: ")
					switch {
					case found && name == mark:
						return got
					case found && name != "connected" && name != "heartbeat":
						got = append(got, name+" "+data)
					}
				case <-timeout:
					t.Fatal("the page's stream did not reach the mark in 30 s")
				}
			}
		}
	}
}
