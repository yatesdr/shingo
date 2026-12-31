package rds

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"
)

// TestMarkComplete_PostsTheID: the blockless completion is its own verb
// (POST /markComplete, {"id": …}) — an empty /addBlocks does not close an
// incremental order, and a maintenance hold released that way left the robot
// standing on its sg-maint mission. The body's shape is the API reference's;
// reference's; the envelope's code=0 answers ok.
func TestMarkComplete_PostsTheID(t *testing.T) {
	t.Parallel()
	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/markComplete" {
			t.Errorf("path = %q, want /markComplete", r.URL.Path)
		}
		if r.Method != http.MethodPost {
			t.Errorf("method = %q, want POST", r.Method)
		}
		var req struct {
			ID string `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode the body: %v", err)
		}
		if req.ID != "sg-maint-1" {
			t.Errorf("the body carried id %q, want sg-maint-1", req.ID)
		}
		w.Write([]byte(`{"code":0,"msg":"ok"}`))
	})
	defer srv.Close()

	if err := client.MarkComplete("sg-maint-1"); err != nil {
		t.Fatalf("MarkComplete: %v", err)
	}
}

// TestMarkComplete_RefusalIsAnAPIError: RDS answering a non-zero envelope is
// the caller's refusal, as on every other verb.
func TestMarkComplete_RefusalIsAnAPIError(t *testing.T) {
	t.Parallel()
	srv, client := testServer(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"code":7,"msg":"no such order"}`))
	})
	defer srv.Close()

	err := client.MarkComplete("sg-gone")
	if err == nil {
		t.Fatal("a refused mark must not report success")
	}
	if _, ok := errors.AsType[*APIError](err); !ok {
		t.Fatalf("the refusal is a VendorError: got %T", err)
	}
}
