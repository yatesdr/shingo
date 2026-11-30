package www

import (
	"fmt"
	"net/http"
	"testing"

	"shingo/protocol/testutil"
)

// TestApiDeleteStyle_RefusesActiveAndChangeoverTarget pins that a style a
// cell runs, or an open changeover is taking it to, is refused (409 with the
// reason) and stays live, while an idle style retires. Retiring drops the
// style's claims from Core's demand registry (the publisher walks live styles
// only): retiring the active style would end every demand of the running
// cell, and retiring a target would leave its changeover with no claims.
func TestApiDeleteStyle_RefusesActiveAndChangeoverTarget(t *testing.T) {
	t.Parallel()
	h, router := newAdminRouter(t)
	db := dbOf(h)
	cookie := authCookie(t, h)
	pid := seedProcess(t, db, "StyleDeleteGuardLine")

	mk := func(name string) int64 {
		id, err := db.CreateStyle(name, "", pid)
		if err != nil {
			t.Fatalf("CreateStyle %s: %v", name, err)
		}
		return id
	}
	active, target, idle := mk("SDG-Active"), mk("SDG-Target"), mk("SDG-Idle")
	testutil.MustNoErr(t, db.SetActiveStyle(pid, &active), "SetActiveStyle")
	if _, err := db.Exec(`INSERT INTO process_changeovers (process_id, from_style_id, to_style_id, state, called_by)
		VALUES (?, ?, ?, 'in_progress', 'test')`, pid, active, target); err != nil {
		t.Fatalf("seed changeover: %v", err)
	}

	del := func(id int64) *http.Response {
		return doRequest(t, router, "DELETE", fmt.Sprintf("/api/styles/%d", id), nil, cookie)
	}
	assertStatus(t, del(active), http.StatusConflict)
	assertStatus(t, del(target), http.StatusConflict)
	assertStatus(t, del(idle), http.StatusOK)

	for _, id := range []int64{active, target} {
		s, err := db.GetStyle(id)
		if err != nil {
			t.Fatalf("GetStyle %d: %v", id, err)
		}
		if s.DeletedAt != nil {
			t.Errorf("style %d was retired by a refused delete", id)
		}
	}
	if s, _ := db.GetStyle(idle); s == nil || s.DeletedAt == nil {
		t.Errorf("idle style was not retired")
	}
}
