package orders

import (
	"testing"

	"shingo/protocol/testutil"
)

// TestListReleaseIntentNodes_OnlyUnsentIntents pins the intent worker's sweep
// (boot and the 15 s floor) to the intents it can act on. A sent intent stays on
// the row until Core stages the leg again or it ends, so a sweep over every
// intent would visit nearly every released order's node each 15 s to find
// nothing; an ended order is never swept.
func TestListReleaseIntentNodes_OnlyUnsentIntents(t *testing.T) {
	db := openWindowDB(t)
	for _, r := range []struct {
		uuid, status, intent string
		node                 int64
	}{
		{"held", "staged", `{"station_wait":0,"purpose":"swap"}`, 1},
		{"sent", "in_transit", `{"station_wait":0,"purpose":"swap","sent_at":"2026-10-01T00:00:00Z"}`, 2},
		{"none", "staged", ``, 3},
		{"ended", "confirmed", `{"station_wait":0,"purpose":"swap"}`, 4},
	} {
		_, err := db.Exec(`INSERT INTO orders (uuid, status, process_node_id, release_intent) VALUES (?, ?, ?, ?)`,
			r.uuid, r.status, r.node, r.intent)
		testutil.MustNoErr(t, err, "insert "+r.uuid)
	}
	got, err := ListReleaseIntentNodes(db)
	testutil.MustNoErr(t, err, "ListReleaseIntentNodes")
	if len(got) != 1 || got[0] != 1 {
		t.Errorf("swept nodes %v, want [1]: only an unsent intent on a live order has work for the floor", got)
	}
}

// TestReleaseIntent_TheHoldMarksOnlyTheReleaseItNames pins the two writers of a
// release Core holds while it settles. Sending records the release's envelope
// and takes off any hold an earlier release carried; the hold marks the
// release only while the row still holds the one sent at the time read (a CAS
// on sent_at), so a hold read before a newer send marks nothing.
func TestReleaseIntent_TheHoldMarksOnlyTheReleaseItNames(t *testing.T) {
	db := openWindowDB(t)
	res, err := db.Exec(`INSERT INTO orders (uuid, status, release_intent) VALUES ('leg', 'staged', ?)`,
		`{"station_wait":0,"purpose":"swap","sent_at":"t0","env":"e0","unsettled":true}`)
	testutil.MustNoErr(t, err, "insert")
	rowID, err := res.LastInsertId()
	id := testutil.Must(t, rowID, err, "LastInsertId")
	intent := func() string {
		var raw string
		testutil.MustNoErr(t, db.QueryRow(`SELECT release_intent FROM orders WHERE id = ?`, id).Scan(&raw), "read")
		return raw
	}

	testutil.MustNoErr(t, MarkReleaseIntentSent(db, id, "t1", "e1"), "send")
	if got, want := intent(), `{"station_wait":0,"purpose":"swap","sent_at":"t1","env":"e1"}`; got != want {
		t.Errorf("sent:\n got  %s\n want %s", got, want)
	}
	if marked, err := MarkReleaseIntentUnsettled(db, id, "t0"); err != nil || marked {
		t.Errorf("a hold of the earlier release marked %v (%v), want nothing marked", marked, err)
	}
	if got, want := intent(), `{"station_wait":0,"purpose":"swap","sent_at":"t1","env":"e1"}`; got != want {
		t.Errorf("after a hold of the earlier release:\n got  %s\n want %s", got, want)
	}
	if marked, err := MarkReleaseIntentUnsettled(db, id, "t1"); err != nil || !marked {
		t.Errorf("the hold of the release out marked %v (%v), want it marked", marked, err)
	}
	if got, want := intent(), `{"station_wait":0,"purpose":"swap","sent_at":"t1","env":"e1","unsettled":true}`; got != want {
		t.Errorf("held:\n got  %s\n want %s", got, want)
	}
}
