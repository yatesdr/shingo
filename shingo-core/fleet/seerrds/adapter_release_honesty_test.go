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
	var addBlocksCalls, detailCalls int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/orderDetails/"):
			atomic.AddInt32(&detailCalls, 1)
			w.WriteHeader(http.StatusInternalServerError)
		case r.URL.Path == "/addBlocks":
			atomic.AddInt32(&addBlocksCalls, 1)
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
	if n := atomic.LoadInt32(&addBlocksCalls); n != 1 {
		t.Fatalf("mark-complete must reach the fleet; addBlocks called %d times", n)
	}
}

// TestReleaseOrder_MarkCompleteRefusedByRDSIsAnEndedOrder pins the completion's
// classification: RDS answering AND refusing the blockless mark (an envelope
// refusal, fleet.VendorError) is fleet.ErrOrderEnded - the order is unknown or
// already terminal, no mission holds anyone, and a caller finding it with
// errors.Is carries on (a maintenance release still closes the call). A
// transport failure takes the plain error: nothing answered, and the order may
// still hold its robot.
func TestReleaseOrder_MarkCompleteRefusedByRDSIsAnEndedOrder(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/addBlocks" {
			w.Write([]byte(`{"code":7,"msg":"no such order"}`))
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	adapter := New(Config{BaseURL: srv.URL, Timeout: 5 * time.Second, DebugLog: func(string, ...any) {}})

	err := adapter.ReleaseOrder("sg-9-gone", nil, true)
	if err == nil {
		t.Fatal("a refused mark must not report success")
	}
	if !errors.Is(err, fleet.ErrOrderEnded) {
		t.Fatalf("RDS's own refusal of the mark is an ended order: got %q", err)
	}
}

// TestReleaseOrder_MarkCompleteTransportFailureIsNotEnded pins the other half:
// nothing answering is not ErrOrderEnded, because the order may still hold its
// robot and the caller must refuse. (An HTTP refusal IS an answer - a
// VendorError by the client's own vocabulary - so it classifies as ended.)
func TestReleaseOrder_MarkCompleteTransportFailureIsNotEnded(t *testing.T) {
	t.Parallel()

	adapter := New(Config{BaseURL: "http://127.0.0.1:1", Timeout: 2 * time.Second, DebugLog: func(string, ...any) {}})

	err := adapter.ReleaseOrder("sg-9-silent", nil, true)
	if err == nil {
		t.Fatal("a transport failure must not report success")
	}
	if errors.Is(err, fleet.ErrOrderEnded) {
		t.Fatalf("nothing answered - the order may still hold its robot: got %q", err)
	}
}
