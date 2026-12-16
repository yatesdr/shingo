//go:build docker

package audit_test

import (
	"reflect"
	"strconv"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/audit"
	"shingocore/store/stationlog"
)

// TestPurgeOldDeclarations_KeepsEachCartsLatestStay: the 90-day purge of the
// counts declared for carts keeps every declaration of a cart's latest stay
// (its highest stamp) however old, since a cart's fold starts from one of them
// (stationlog.Fold orders by stamp first), and purges the older stays' past 90
// days. Cart 1: stamp 5 at 91 days goes; its two at stamp 7, 91 and 120 days
// old, stay. Cart 2: stamp 3 at 91 days goes; stamp 4 at 10 days stays. Cart
// 3: stamp 2 at 89 days stays. Cart 4: one declaration, 400 days old, stays.
// Each cart's fold starts from the same declaration, with the same count,
// before the purge and after.
func TestPurgeOldDeclarations_KeepsEachCartsLatestStay(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	now := time.Now().UTC()
	for _, d := range []struct {
		bin, stamp  int64
		count, days int
	}{
		{1, 5, 10, 91}, {1, 7, 20, 120}, {1, 7, 30, 91},
		{2, 3, 40, 91}, {2, 4, 50, 10},
		{3, 2, 60, 89}, {3, 6, 70, 1},
		{4, 1, 80, 400},
	} {
		_, err := db.Exec(`INSERT INTO bin_declarations (bin_id, count, op, edge, stamp, declared_at)
			VALUES ($1, $2, 'cycle_count', false, $3, $4)`, d.bin, d.count, d.stamp, now.AddDate(0, 0, -d.days))
		testutil.MustNoErr(t, err, "a declaration")
	}
	folds := func() []string {
		var out []string
		for bin := int64(1); bin <= 4; bin++ {
			f, err := stationlog.Fold(db.DB, bin)
			testutil.MustNoErr(t, err, "a fold")
			out = append(out, f.From.Op+"|"+itoa(int64(f.Count))+"|"+itoa(f.From.Stamp))
		}
		return out
	}
	before := folds()
	purged, err := audit.PurgeOldDeclarations(db.DB, 90, now)
	testutil.MustNoErr(t, err, "the purge")
	var got []string
	r, err := db.Query(`SELECT bin_id || '|' || stamp || '|' || count FROM bin_declarations ORDER BY bin_id, stamp, count`)
	testutil.MustNoErr(t, err, "read the declarations")
	defer r.Close()
	for r.Next() {
		var s string
		testutil.MustNoErr(t, r.Scan(&s), "scan a declaration")
		got = append(got, s)
	}
	testutil.MustNoErr(t, r.Err(), "the declarations")
	want := []string{"1|7|20", "1|7|30", "2|4|50", "3|2|60", "3|6|70", "4|1|80"}
	if purged != 2 || !reflect.DeepEqual(got, want) {
		t.Errorf("the purge removed %d and left %q, want 2 removed and %q left", purged, got, want)
	}
	if after := folds(); !reflect.DeepEqual(after, before) {
		t.Errorf("the carts fold from %q after the purge, %q before: the purge moved where a fold starts", after, before)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
