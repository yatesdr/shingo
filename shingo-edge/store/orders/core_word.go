package orders

import (
	"database/sql"
	"errors"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingoedge/store/internal/helpers"
)

// CoreWordRow is one word of Core's about an order, as the versioned applier
// writes it (orders.Manager.ApplyCoreWord): Core's status and the facts that
// ride it, at Core's version.
type CoreWordRow struct {
	Status string
	// RobotID "" keeps the stored robot: an empty robot on the wire is absent,
	// not a clear.
	RobotID string
	// ETA "" keeps the stored ETA.
	ETA string
	// QueueReason and QueueCode are written as given; the applier passes the
	// word's only while the order waits, and "" otherwise.
	QueueReason, QueueCode string
	// KeepFault leaves the stored fault clock as it is (a word that carries
	// none, the projection). Otherwise the clock is written as given, and the
	// applier gives one only while the order is faulted.
	KeepFault         bool
	FaultSince        *time.Time
	FaultDeadline     *time.Time
	FaultNoticeAfterS int
	FaultRef          string
	Version           int64
	// Plan is what the row keeps from a new plan Core sent with the word
	// (protocol.OrderUpdate.Steps); nil keeps the row's plan and everything
	// derived from it.
	Plan *PlanRow
}

// PlanRow is what an order's row keeps from a plan Core sent: the steps and
// the facts the Edge derives from steps and stores (Engine.planRowOf makes
// it). ApplyCoreWord writes it in the word's own statement.
type PlanRow struct {
	// StepsJSON is the plan's steps as sent (steps_json).
	StepsJSON string
	// ReleaseFacts is release.Facts over those steps (release_facts), as the
	// order's create computes them.
	ReleaseFacts string
	// DeliveryNode is the plan's last set-down (delivery_node); "" keeps the
	// stored one.
	DeliveryNode string
	// NoReceipt: the plan leaves no bin on the order's process node, so the
	// order confirms itself (auto_confirm set). false keeps the stored
	// auto_confirm: a plan that still leaves a bin there needs the receipt the
	// order already had, or not.
	NoReceipt bool
	// Departed: the plan says the order has departed its process
	// (Engine.planRowOf decides), so departed_at is stamped, once, as
	// MarkDeparted stamps it. false keeps the stored departed_at: a departure
	// is never cleared.
	Departed bool
}

// Delivery is what order.delivered has said of an order's bin, as the row
// keeps it (WriteDelivery): Dest is nil until that message has come.
type Delivery struct {
	BinID *int64
	Dest  *string
}

// ApplyCoreWord writes a word of Core's onto the order in ONE statement, and
// only if its version is newer than the last one applied: the compare is in the
// UPDATE's WHERE (core_version < ?), so two words applied at once cannot both
// land and an older one cannot overwrite a newer. It returns the delivery the
// row holds as the word lands, and reports whether it wrote.
//
// In the same statement: an ending status takes the release intent (the act's
// promise has no leg left) and the cancel intent (domain.CancelIntent), a move
// to staged stamps staged_at on the engine's clock (UpdateStatus's rule), and
// a new plan writes the steps and what the row keeps from them (PlanRow).
// PIN: TestCoreWord_NewStepsRedirectASupplyHome, TestCoreWord_AWordWithoutStepsLeavesThePlan
func ApplyCoreWord(db *sql.DB, id int64, w CoreWordRow) (got Delivery, wrote bool, err error) {
	terminal := protocol.IsTerminal(protocol.Status(w.Status))
	now := clock.Now().UTC().Format(helpers.TimeLayout)
	var plan PlanRow
	hasPlan := w.Plan != nil
	if hasPlan {
		plan = *w.Plan
	}
	err = db.QueryRow(`UPDATE orders SET
		status = ?,
		robot_id = CASE WHEN ? = '' THEN robot_id ELSE ? END,
		eta = CASE WHEN ? = '' THEN eta ELSE ? END,
		queue_reason = ?, queue_code = ?,
		fault_since = CASE WHEN ? THEN fault_since ELSE ? END,
		fault_deadline = CASE WHEN ? THEN fault_deadline ELSE ? END,
		fault_notice_after_s = CASE WHEN ? THEN fault_notice_after_s ELSE ? END,
		fault_ref = CASE WHEN ? THEN fault_ref ELSE ? END,
		release_intent = CASE WHEN ? THEN '' ELSE release_intent END,
		cancel_intent = CASE WHEN ? THEN '' ELSE cancel_intent END,
		staged_at = CASE WHEN ? = 'staged' AND status <> 'staged' THEN ? ELSE staged_at END,
		steps_json = CASE WHEN ? THEN ? ELSE steps_json END,
		release_facts = CASE WHEN ? THEN ? ELSE release_facts END,
		delivery_node = CASE WHEN ? <> '' THEN ? ELSE delivery_node END,
		auto_confirm = CASE WHEN ? THEN 1 ELSE auto_confirm END,
		departed_at = CASE WHEN ? AND departed_at IS NULL THEN ? ELSE departed_at END,
		core_version = ?,
		updated_at = datetime('now')
		WHERE id = ? AND core_version < ?
		RETURNING bin_id, delivered_dest`,
		w.Status,
		w.RobotID, w.RobotID,
		w.ETA, w.ETA,
		w.QueueReason, w.QueueCode,
		w.KeepFault, faultInstant(w.FaultSince),
		w.KeepFault, faultInstant(w.FaultDeadline),
		w.KeepFault, w.FaultNoticeAfterS,
		w.KeepFault, w.FaultRef,
		terminal, terminal,
		w.Status, now,
		hasPlan, plan.StepsJSON,
		hasPlan, plan.ReleaseFacts,
		plan.DeliveryNode, plan.DeliveryNode,
		plan.NoReceipt,
		plan.Departed, now,
		w.Version,
		id, w.Version).Scan(&got.BinID, &got.Dest)
	if errors.Is(err, sql.ErrNoRows) {
		return Delivery{}, false, nil
	}
	return got, err == nil, err
}

// WriteDelivery writes what order.delivered says of the order's bin, once: Core's
// bin id (nil keeps the one the row has) and the node the bin rests at. A row
// that has them is left as it is. It reports whether it wrote, and the order's
// status as they land: this write and Core's delivered (ApplyCoreWord) are one
// statement each, so the second of the two sees the first.
// PIN: TestDelivery_TheFollowOnsRunOnceAcrossARestart
func WriteDelivery(db *sql.DB, id int64, binID *int64, dest string) (status protocol.Status, wrote bool, err error) {
	err = db.QueryRow(`UPDATE orders SET bin_id = COALESCE(?, bin_id), delivered_dest = ?, updated_at = datetime('now')
		WHERE id = ? AND delivered_dest IS NULL
		RETURNING status`, binID, dest, id).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return status, err == nil, err
}

// NoteCoreVersion records that a word of Core's at version was read for an
// order whose status it does not move (one that has already ended), so an
// older word arriving later is known to be older. One statement; no-op when
// the version is not newer.
func NoteCoreVersion(db *sql.DB, id, version int64) error {
	_, err := db.Exec(`UPDATE orders SET core_version = ? WHERE id = ? AND core_version < ?`, version, id, version)
	return err
}
