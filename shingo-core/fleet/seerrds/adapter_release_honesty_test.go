package seerrds

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingocore/fleet"
)

// These pin ReleaseOrder's vehicle read as a refusal point: it is what stops
// RDS re-dispatching an appended tail to a different robot.

func tailBlocks() []fleet.OrderBlock {
	return []fleet.OrderBlock{
		{BlockID: "sg-9-tail", Location: "OUTBOUND-STG", BinTask: "JackUnload"},
	}
}

// TestReleaseOrder_RefusesWhenVehicleReadFails pins that a read that does not
// answer refuses, and nothing is appended.
//
// Scar: a vehicle read that errored was taken as "RDS picks freely" and the
// tail appended with an empty pin, so a failed read, RDS's "no such order" and
// a read naming a robot all produced the same append.
func TestReleaseOrder_RefusesWhenVehicleReadFails(t *testing.T) {
	t.Parallel()
	var addBlocksCalls int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/orderDetails/sg-9-abc":
			w.WriteHeader(http.StatusInternalServerError)
		case "/addBlocks":
			atomic.AddInt32(&addBlocksCalls, 1)
			w.Write([]byte(`{"code":0,"msg":"ok"}`))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	adapter := New(Config{BaseURL: srv.URL, Timeout: 5 * time.Second, DebugLog: func(string, ...any) {}})

	err := adapter.ReleaseOrder("sg-9-abc", tailBlocks(), true)
	if err == nil {
		t.Fatal("a vehicle read that did not answer must refuse, not append blind")
	}
	if !strings.Contains(err.Error(), "did not answer") {
		t.Fatalf("the refusal must name which fact was missing; got %q", err)
	}
	if n := atomic.LoadInt32(&addBlocksCalls); n != 0 {
		t.Fatalf("nothing may be appended after a refusal; addBlocks called %d times", n)
	}
}

// TestReleaseOrder_RefusesWhenRDSDoesNotHoldTheOrder pins that RDS answering
// "no such order", which arrives as a read error, takes the same refusal.
func TestReleaseOrder_RefusesWhenRDSDoesNotHoldTheOrder(t *testing.T) {
	t.Parallel()
	var addBlocksCalls int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/orderDetails/sg-9-gone":
			// code=0 with no order id: RDS's shape for "nothing here".
			w.Write([]byte(`{"code":0,"msg":"ok"}`))
		case "/addBlocks":
			atomic.AddInt32(&addBlocksCalls, 1)
			w.Write([]byte(`{"code":0,"msg":"ok"}`))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	adapter := New(Config{BaseURL: srv.URL, Timeout: 5 * time.Second, DebugLog: func(string, ...any) {}})

	if err := adapter.ReleaseOrder("sg-9-gone", tailBlocks(), true); err == nil {
		t.Fatal("an order RDS does not hold must refuse the append")
	}
	if n := atomic.LoadInt32(&addBlocksCalls); n != 0 {
		t.Fatalf("nothing may be appended after a refusal; addBlocks called %d times", n)
	}
}

// TestReleaseOrder_RefusesWhenNoVehicleIsAssigned pins that a read that answers
// and names no robot refuses in its own words: the blocks are work, and there
// is nobody to hand them to.
func TestReleaseOrder_RefusesWhenNoVehicleIsAssigned(t *testing.T) {
	t.Parallel()
	var addBlocksCalls int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/orderDetails/sg-9-idle":
			w.Write([]byte(`{"code":0,"msg":"ok","id":"sg-9-idle","state":"WAITING","vehicle":""}`))
		case "/addBlocks":
			atomic.AddInt32(&addBlocksCalls, 1)
			w.Write([]byte(`{"code":0,"msg":"ok"}`))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	adapter := New(Config{BaseURL: srv.URL, Timeout: 5 * time.Second, DebugLog: func(string, ...any) {}})

	err := adapter.ReleaseOrder("sg-9-idle", tailBlocks(), true)
	if err == nil {
		t.Fatal("an unassigned mission must refuse the append, not take an empty pin")
	}
	if !strings.Contains(err.Error(), "no assigned vehicle") {
		t.Fatalf("the refusal must name the missing robot; got %q", err)
	}
	if n := atomic.LoadInt32(&addBlocksCalls); n != 0 {
		t.Fatalf("nothing may be appended after a refusal; addBlocks called %d times", n)
	}
}

// TestReleaseOrder_MarkCompleteNeitherReadsNorRefuses pins that the blockless
// mark-complete hands nobody work and does not read: it fires microseconds
// after /setOrder on the no-wait complex path, before RDS can plausibly have
// assigned a robot, so refusing it would shut that path down.
func TestReleaseOrder_MarkCompleteNeitherReadsNorRefuses(t *testing.T) {
	t.Parallel()
	var markCalls, detailCalls int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/orderDetails/"):
			atomic.AddInt32(&detailCalls, 1)
			w.WriteHeader(http.StatusInternalServerError)
		case r.URL.Path == "/markComplete":
			atomic.AddInt32(&markCalls, 1)
			w.Write([]byte(`{"code":0,"msg":"ok"}`))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	adapter := New(Config{BaseURL: srv.URL, Timeout: 5 * time.Second, DebugLog: func(string, ...any) {}})

	testutil.MustNoErr(t, adapter.ReleaseOrder("sg-9-nowait", nil, true), "mark-complete must not be gated on a vehicle")
	if n := atomic.LoadInt32(&detailCalls); n != 0 {
		t.Fatalf("mark-complete has no pin to read; orderDetails called %d times", n)
	}
	if n := atomic.LoadInt32(&markCalls); n != 1 {
		t.Fatalf("mark-complete must reach the fleet on /markComplete; called %d times", n)
	}
}

// heldOrderServer is an RDS whose order detail lists blocks, counting addBlocks.
func heldOrderServer(t *testing.T, id, blocksJSON string, addBlocksCalls *int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/orderDetails/" + id:
			w.Write([]byte(`{"code":0,"msg":"ok","id":"` + id + `","state":"WAITING","vehicle":"AMB-01","blocks":` + blocksJSON + `}`))
		case "/addBlocks":
			atomic.AddInt32(addBlocksCalls, 1)
			w.Write([]byte(`{"code":0,"msg":"ok"}`))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

// TestReleaseOrder_ASegmentRDSAlreadyHoldsIsNotSentAgain: the vehicle read
// lists the order's blocks, and a segment whose every block it already holds
// as sent (id, location, bin task) is not sent again: the append landed before.
func TestReleaseOrder_ASegmentRDSAlreadyHoldsIsNotSentAgain(t *testing.T) {
	t.Parallel()
	var addBlocksCalls int32
	srv := heldOrderServer(t, "sg-9-held",
		`[{"blockId":"sg-9-head","location":"A","state":"FINISHED","binTask":"JackLoad"},`+
			`{"blockId":"sg-9-tail","location":"OUTBOUND-STG","state":"RUNNING","binTask":"JackUnload"}]`, &addBlocksCalls)
	defer srv.Close()
	adapter := New(Config{BaseURL: srv.URL, Timeout: 5 * time.Second, DebugLog: func(string, ...any) {}})

	err := adapter.ReleaseOrder("sg-9-held", tailBlocks(), true)
	if err == nil {
		t.Fatal("a segment RDS already holds must not be reported as a fresh append")
	}
	if ans, ok := fleet.AsHeld(err); !ok || ans.Held != fleet.HeldAll {
		t.Fatalf("the answer must say the segment is held as sent, so Core settles it as landed; got %v", err)
	}
	if n := atomic.LoadInt32(&addBlocksCalls); n != 0 {
		t.Fatalf("a segment RDS already holds is not sent again; addBlocks called %d times", n)
	}
}

// TestReleaseOrder_ASegmentHeldAtAnotherLocationIsRefused: block ids are
// positional, so a re-pointed plan re-uses them. RDS holding this id at another
// location is a disagreement, not a landing: refused, nothing sent, naming it.
func TestReleaseOrder_ASegmentHeldAtAnotherLocationIsRefused(t *testing.T) {
	t.Parallel()
	var addBlocksCalls int32
	srv := heldOrderServer(t, "sg-9-moved",
		`[{"blockId":"sg-9-tail","location":"OLD-STG","state":"RUNNING","binTask":"JackUnload"}]`, &addBlocksCalls)
	defer srv.Close()
	adapter := New(Config{BaseURL: srv.URL, Timeout: 5 * time.Second, DebugLog: func(string, ...any) {}})

	err := adapter.ReleaseOrder("sg-9-moved", tailBlocks(), true)
	if err == nil {
		t.Fatal("a segment whose id RDS holds at another location must be refused")
	}
	if !strings.Contains(err.Error(), "sg-9-tail") {
		t.Fatalf("the refusal must name the block that differs; got %q", err)
	}
	if ans, ok := fleet.AsHeld(err); !ok || ans.Held != fleet.HeldMismatch {
		t.Fatalf("an id held at another location is a mismatch, never a landing; got %v", err)
	}
	if n := atomic.LoadInt32(&addBlocksCalls); n != 0 {
		t.Fatalf("nothing may be appended after a refusal; addBlocks called %d times", n)
	}
}

// TestGetVendorOrderDetail_NoSuchOrderIsItsOwnAnswer pins that RDS answering
// an order read with no order in the data (code 0, no id: its shape for an
// order it does not hold) is fleet.ErrNoSuchOrder, which a maintenance release
// takes as the order being over, while a read that fails is not, and a live
// order reads as live. The text stays the read's own.
func TestGetVendorOrderDetail_NoSuchOrderIsItsOwnAnswer(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/orderDetails/sg-9-gone":
			w.Write([]byte(`{"code":0,"msg":"ok"}`))
		case "/orderDetails/sg-9-down":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/orderDetails/sg-9-live":
			w.Write([]byte(`{"code":0,"msg":"ok","id":"sg-9-live","state":"WAITING","vehicle":"AMB-01"}`))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	adapter := New(Config{BaseURL: srv.URL, Timeout: 5 * time.Second, DebugLog: func(string, ...any) {}})

	_, err := adapter.GetVendorOrderDetail("sg-9-gone")
	if !errors.Is(err, fleet.ErrNoSuchOrder) {
		t.Fatalf("RDS holding no such order is fleet.ErrNoSuchOrder; got %v", err)
	}
	if err.Error() != "order sg-9-gone: empty response data" {
		t.Errorf("the read's text changed: %q", err)
	}
	if _, err := adapter.GetVendorOrderDetail("sg-9-down"); err == nil || errors.Is(err, fleet.ErrNoSuchOrder) {
		t.Fatalf("a read that failed must be an error and not an answer; got %v", err)
	}
	d, err := adapter.GetVendorOrderDetail("sg-9-live")
	testutil.MustNoErr(t, err, "read a live order")
	if d.State != "WAITING" || d.IsTerminal {
		t.Fatalf("a live order reads %+v, want WAITING and not terminal", d)
	}
}
