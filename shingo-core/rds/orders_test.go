package rds

import (
	"encoding/json"
	"net/http"
	"shingo/protocol/testutil"
	"testing"
)

func TestCreateOrder(t *testing.T) {
	t.Parallel()
	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/setOrder" {
			t.Errorf("path = %q, want /setOrder", r.URL.Path)
		}
		if r.Method != http.MethodPost {
			t.Errorf("method = %q, want POST", r.Method)
		}
		var req SetOrderRequest
		testutil.MustNoErr(t, json.NewDecoder(r.Body).Decode(&req), "decode")
		if req.ID != "ord-1" {
			t.Errorf("ID = %q, want ord-1", req.ID)
		}
		if !req.Complete {
			t.Errorf("Complete = false, want true")
		}
		if len(req.Blocks) != 2 {
			t.Errorf("len(Blocks) = %d, want 2", len(req.Blocks))
		}
		if req.Blocks[0].BlockID != "blk-1" || req.Blocks[0].Location != "Loc-A" {
			t.Errorf("Blocks[0] = %+v, want blk-1@Loc-A", req.Blocks[0])
		}
		if req.Blocks[1].Operation != "load" {
			t.Errorf("Blocks[1].Operation = %q, want load", req.Blocks[1].Operation)
		}
		json.NewEncoder(w).Encode(Response{Code: 0})
	})
	defer srv.Close()

	err := client.CreateOrder(&SetOrderRequest{
		ID:       "ord-1",
		Complete: true,
		Blocks: []Block{
			{BlockID: "blk-1", Location: "Loc-A"},
			{BlockID: "blk-2", Location: "Loc-B", Operation: "load"},
		},
	})
	if err != nil {
		t.Fatalf("CreateOrder: %v", err)
	}
}

func TestCreateOrder_Error(t *testing.T) {
	t.Parallel()
	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(Response{Code: 11, Msg: "duplicate id"})
	})
	defer srv.Close()

	err := client.CreateOrder(&SetOrderRequest{ID: "dup"})
	if err == nil {
		t.Fatal("expected error for non-zero response code")
	}
}

func TestAddBlocks_NoVehicle(t *testing.T) {
	t.Parallel()
	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/addBlocks" {
			t.Errorf("path = %q, want /addBlocks", r.URL.Path)
		}
		var req AddBlocksRequest
		testutil.MustNoErr(t, json.NewDecoder(r.Body).Decode(&req), "decode")
		if req.ID != "ord-7" {
			t.Errorf("ID = %q, want ord-7", req.ID)
		}
		if req.Vehicle != "" {
			t.Errorf("Vehicle = %q, want empty", req.Vehicle)
		}
		if !req.Complete {
			t.Errorf("Complete = false, want true")
		}
		if len(req.Blocks) != 1 || req.Blocks[0].BlockID != "blk-1" {
			t.Errorf("Blocks = %+v, want [blk-1]", req.Blocks)
		}
		json.NewEncoder(w).Encode(Response{Code: 0})
	})
	defer srv.Close()

	testutil.MustNoErr(t, client.AddBlocks("ord-7", []Block{{BlockID: "blk-1", Location: "L1"}}, true), "AddBlocks")
}

func TestAddBlocks_WithVehicle(t *testing.T) {
	t.Parallel()
	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		var req AddBlocksRequest
		testutil.MustNoErr(t, json.NewDecoder(r.Body).Decode(&req), "decode")
		if req.Vehicle != "AMB-05" {
			t.Errorf("Vehicle = %q, want AMB-05", req.Vehicle)
		}
		if req.Complete {
			t.Errorf("Complete = true, want false")
		}
		json.NewEncoder(w).Encode(Response{Code: 0})
	})
	defer srv.Close()

	testutil.MustNoErr(t, client.AddBlocks("ord-7", []Block{{BlockID: "blk-2"}}, false, "AMB-05"), "AddBlocks")
}

func TestAddBlocks_Error(t *testing.T) {
	t.Parallel()
	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(Response{Code: 13, Msg: "order is complete"})
	})
	defer srv.Close()

	err := client.AddBlocks("ord-done", []Block{{BlockID: "x"}}, false)
	if err == nil {
		t.Fatal("expected error for non-zero response code")
	}
}
