//go:build docker

package engine

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/bins"
)

// TestB2Pin_RecoveryBirth is the carried-bin recovery door's row in the birth
// golden (cmd/seeddev planner_births_docker_test.go holds the other doors). The
// golden records only this door's refusal: its INSERT needs a dispatchable
// robot in the engine's robot cache (robotCanTakeARecoveryOrder), which only
// robotRefreshLoop fills, and the golden stops that loop. Here cacheRobot fills
// it, and the same AFTER INSERT trigger catches the row as the INSERT wrote it:
// a `move` born `pending`, station-less, from the robot's carrier node to the
// slot chooseDeclared picks in a claim's declared source group, carrying the bin
// and its payload, source intent on_deck, origin no_demand, and no projection.
func TestB2Pin_RecoveryBirth(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewTrackingBackend()
	eng := newTestEngine(t, db, backend)

	dest, binID := declaredChildFor(t, eng, db, "B2R", true)
	bin, err := db.GetBin(binID)
	testutil.MustNoErr(t, err, "read the carried bin")
	// After the fixture, so only the door's own INSERT is caught.
	for _, q := range []string{
		`CREATE TABLE golden_births AS SELECT * FROM orders WITH NO DATA`,
		`ALTER TABLE golden_births ADD COLUMN born_cart bigint`,
		`CREATE FUNCTION golden_birth() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN INSERT INTO golden_births SELECT NEW.*, (SELECT ob.bin_id FROM order_bins ob WHERE ob.order_id = NEW.id
				ORDER BY ob.pick_step NULLS FIRST, ob.id LIMIT 1); RETURN NEW; END $$`,
		`CREATE TRIGGER golden_birth AFTER INSERT ON orders FOR EACH ROW EXECUTE FUNCTION golden_birth()`,
	} {
		_, err := db.DB.Exec(q)
		testutil.MustNoErr(t, err, q)
	}
	var outboxBefore int
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM outbox`).Scan(&outboxBefore), "outbox mark")

	order, _, err := eng.RecoverCarriedBin(bin.ID, "operator:test")
	testutil.MustNoErr(t, err, "recover carried bin")

	type birth struct {
		orderType, status, station, source, delivery, payload, intent, originClass, originID string
		binID                                                                                *int64
		quantity                                                                             int64
		steps                                                                                string
		resolvedAt                                                                           bool
	}
	var b birth
	testutil.MustNoErr(t, db.DB.QueryRow(`
		SELECT order_type, status, COALESCE(station_uid,''), COALESCE(source_node,''), COALESCE(delivery_node,''),
		       COALESCE(payload_code,''), COALESCE(source_intent,''), COALESCE(origin_class,''),
		       COALESCE(origin_id::text,''), born_cart, quantity, COALESCE(steps_json,''), destination_resolved_at IS NOT NULL
		FROM golden_births WHERE id = $1`, order.ID).Scan(&b.orderType, &b.status, &b.station, &b.source, &b.delivery,
		&b.payload, &b.intent, &b.originClass, &b.originID, &b.binID, &b.quantity, &b.steps, &b.resolvedAt), "read the birth")

	want := birth{
		orderType: "move", status: "pending", station: "", source: bins.CarrierNodePrefix + "AMR-B2R", delivery: dest.Name,
		payload: bin.PayloadCode, intent: "on_deck", originClass: "no_demand", originID: "", quantity: 1,
	}
	if b.orderType != want.orderType || b.status != want.status || b.station != want.station ||
		b.source != want.source || b.delivery != want.delivery || b.payload != want.payload ||
		b.intent != want.intent || b.originClass != want.originClass || b.originID != want.originID ||
		b.quantity != want.quantity || b.steps != "" || b.resolvedAt {
		t.Errorf("recovery birth moved.\n got: %+v\nwant: %+v (no steps, no destination-resolved stamp)", b, want)
	}
	if b.binID == nil || *b.binID != bin.ID {
		t.Errorf("recovery birth carries bin %v, want %d", b.binID, bin.ID)
	}
	var births int
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT COUNT(*) FROM golden_births WHERE id <> $1`,
		order.ID).Scan(&births), "other births")
	if births != 0 {
		t.Errorf("recovery wrote %d other order rows at birth, want 0", births)
	}
	var projected int
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT COUNT(*) FROM outbox WHERE id > $1 AND msg_type = 'data.order.projected'`,
		outboxBefore).Scan(&projected), "projections")
	if projected != 0 {
		t.Errorf("recovery projected %d time(s), want 0: it does not route through admission", projected)
	}
}
