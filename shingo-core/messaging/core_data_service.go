package messaging

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"strconv"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingocore/dispatch"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/demands"
	"shingocore/store/heartbeat"
	"shingocore/store/plantclaims"
	"shingocore/store/registry"
)

// heartbeatRetentionDays is the cell_part_events retention window.
const heartbeatRetentionDays = 90

// binUOPDeltaRetentionDays is the raw bin_uop_delta retention window. The
// permanent records that outlive it are bin_uop_exception and
// bin_uop_delta_daily.
const binUOPDeltaRetentionDays = 90

// coreDataResponder is how CoreDataService publishes: CoreHandler, through
// the outbox.
type coreDataResponder interface {
	dbg(format string, args ...any)
	replyData(env *protocol.Envelope, subject string, payload any)
	sendData(subject, stationID string, payload any)
}

// ThresholdMonitor is the surface CoreDataService needs from the engine's
// threshold monitor. The count handlers notify it with the payload code
// (OnBinUOPDelta, OnBucketApplied), and it re-reads the payload's total
// itself. Nothing in this package calls OnThresholdChanges.
type ThresholdMonitor interface {
	OnThresholdChanges(changes []demands.RegistryChange)
	OnBinUOPDelta(payloadCode string, delta int)
	OnBucketApplied(payloadCode string)
	// Resync makes the monitor's bindings for one station agree with
	// demand_registry, engaging what was added and dropping what was deleted.
	// It is called after the station's registry is re-derived: on a register
	// (HandleEdgeRegister) and, for a station whose rows changed, after a
	// report that names positions (rederiveLoaderOwners).
	Resync(stationID string)
}

// CoreDataService handles the Edge → Core data subjects (registration,
// heartbeat, counts, plant claims, the feeds) that the composition root
// registers on its subject router (buildSubjectRouter).
type CoreDataService struct {
	db             *store.DB
	inventoryDelta *service.InventoryDeltaService
	// linesideDivergence compares each lineside report against Core's replica
	// (the report is a checksum and triggers no evaluation).
	linesideDivergence *service.LinesideDivergenceService
	resp               coreDataResponder
	thresholdMonitor   ThresholdMonitor
	// sourcingReport builds one station's sourcing snapshot for the heartbeat
	// compare (FeedSourcing); ok false before the monitor's first pass.
	sourcingReport func(station string) (protocol.SourcingStateReport, bool)
	// plantTimezone is the plant zone as configured, never Core's resolved
	// zone (protocol.EdgeHeartbeatAck.Timezone says why), echoed on every
	// heartbeat ack. Unset propagates nothing, as an unconfigured Core does.
	plantTimezone string
	// askKinds is the ask kinds this Core answers, for the ack (SetAskKinds).
	askKinds func() []string
	// ephemeralTopic is the ephemeral topic this Core verified, "" for none
	// (SetEphemeralTopic); nil names none.
	ephemeralTopic func() string
	// cellTickEmitter, if set, fires once per tick row inserted
	// (SetCellTickEmitter); nil in tests and headless runs.
	cellTickEmitter func(station string, processID, styleID int64, recordedAt time.Time)
	// binCountEmitter, if set, fires once per count delta applied to a bin
	// (SetBinCountEmitter); nil in tests and headless runs.
	binCountEmitter func(binID int64)
	// faultGrace / faultNoticeAfter are config durations echoed onto faulted
	// order snapshots so a reconciling Edge can render the fault line and its
	// clock. Optional (see SetFaultWindow); zero means the snapshot carries the
	// status without the clock.
	faultGrace       time.Duration
	faultNoticeAfter time.Duration
	// feeds is the feed-digest memo, the per-station send records and the
	// flags they raise (feeds.go). Built by NewCoreDataService.
	feeds *feedState
	// bins is every Edge's bins watch list (bins_feed.go). Built by
	// NewCoreDataService.
	bins *binsFeed
	// lines answers a levelled group's line for the bins snapshot
	// (SetGroupLinesFunc). Optional; nil: no groups.
	lines groupLinesFunc
}

// SetThresholdMonitor wires the engine's threshold monitor: the count
// handlers notify it, and a re-derived station is re-engaged in it (Resync).
// Optional; nil notifies nothing.
func (s *CoreDataService) SetThresholdMonitor(tm ThresholdMonitor) {
	s.thresholdMonitor = tm
}

// SetSourcingReport installs the build of one station's sourcing snapshot the
// FeedSourcing compare sends (engine.SourceabilityMonitor.StationReport). nil
// leaves the key unknown: out of the ack, never sent.
func (s *CoreDataService) SetSourcingReport(fn func(station string) (protocol.SourcingStateReport, bool)) {
	s.sourcingReport = fn
}

// SetFaultWindow wires the two config durations the order reconcile puts on a
// faulted order's snapshot (attachFaultWindow): how long it has been faulted,
// and when Core gives up. Optional: unset, the snapshot carries the status and
// no clock, as an older Core's does.
func (s *CoreDataService) SetFaultWindow(grace, noticeAfter time.Duration) {
	s.faultGrace, s.faultNoticeAfter = grace, noticeAfter
}

// SetCellTickEmitter wires a callback invoked for each tick row inserted into
// cell_part_events. The composition root points it at the engine event bus,
// which SetupEngineListeners rebroadcasts as the SSE cell-heartbeat. Optional;
// may be nil. Set before messages are consumed.
func (s *CoreDataService) SetCellTickEmitter(fn func(station string, processID, styleID int64, recordedAt time.Time)) {
	s.cellTickEmitter = fn
}

// SetBinCountEmitter wires a callback invoked for each count delta applied to
// a bin (HandleBinUOPDelta). The composition root points it at the engine
// event bus as EventBinRowChanged, which SetupEngineListeners rebroadcasts as
// the SSE bin-row. Optional; may be nil. Set before messages are consumed.
func (s *CoreDataService) SetBinCountEmitter(fn func(binID int64)) {
	s.binCountEmitter = fn
}

// NewCoreDataService constructs a CoreDataService. It registers no subject:
// the composition root registers each HandleX method (buildSubjectRouter), so
// every subject Core handles is listed in cmd/shingocore.
func NewCoreDataService(db *store.DB, resp coreDataResponder, announce service.EpochAnnounce) *CoreDataService {
	return &CoreDataService{
		db:                 db,
		inventoryDelta:     service.NewInventoryDeltaService(db, service.NewBinManifestService(db, announce), announce),
		linesideDivergence: service.NewLinesideDivergenceService(db),
		resp:               resp,
		feeds:              newFeedState(),
		bins:               newBinsFeed(),
	}
}

// SetPlantTimezone installs the configured plant zone echoed to edges on every
// heartbeat ack. Pass the RAW config value, not a resolved location: empty must
// stay empty so an unconfigured Core propagates nothing.
func (s *CoreDataService) SetPlantTimezone(tz string) { s.plantTimezone = tz }

// SetAskKinds injects the ask kinds this Core answers (the ask server's
// registered kinds), which every heartbeat ack advertises. Set once at the
// composition root; unset advertises none, and an Edge then asks nothing.
func (s *CoreDataService) SetAskKinds(fn func() []string) { s.askKinds = fn }

// SetEphemeralTopic injects the read of the ephemeral topic Core's messaging
// client verified (Client.EphemeralTopic), which every registration and every
// heartbeat ack names (protocol.EdgeHeartbeatAck.EphemeralTopic). Read at send
// time, so the attempt that verifies (at a connect or a retry each minute) is
// what the next registration or ack says. Set once at the composition root;
// unset names none, and no Edge then touches the topic.
func (s *CoreDataService) SetEphemeralTopic(fn func() string) { s.ephemeralTopic = fn }

// ephemeralTopicName is the topic to name on a registration or ack.
func (s *CoreDataService) ephemeralTopicName() string {
	if s.ephemeralTopic == nil {
		return ""
	}
	return s.ephemeralTopic()
}

// asksFor is the ack's Asks: nil when none are registered.
func (s *CoreDataService) asksFor() []string {
	if s.askKinds == nil {
		return nil
	}
	if kinds := s.askKinds(); len(kinds) > 0 {
		return kinds
	}
	return nil
}

// StartHeartbeatMaintenance creates the cell_part_events partitions for this
// month and next, then launches the daily pass: partitions ahead, the 90-day
// partition drop, and the bin_uop_delta roll-up and purge on the same ticker.
// Call once at the composition root; the goroutine lives as long as the
// process.
func (s *CoreDataService) StartHeartbeatMaintenance() {
	if err := s.db.EnsureHeartbeatPartitions(clock.Now().UTC()); err != nil {
		log.Printf("core_handler: ensure heartbeat partitions at boot: %v", err)
	}
	go func() {
		t := time.NewTicker(24 * time.Hour)
		defer t.Stop()
		for range t.C {
			now := clock.Now().UTC()
			if err := s.db.EnsureHeartbeatPartitions(now); err != nil {
				log.Printf("core_handler: ensure heartbeat partitions: %v", err)
			}
			if dropped, err := s.db.DropOldHeartbeatPartitions(heartbeatRetentionDays, now); err != nil {
				log.Printf("core_handler: drop old heartbeat partitions: %v", err)
			} else if dropped > 0 {
				log.Printf("core_handler: dropped %d expired heartbeat partition(s)", dropped)
			}
			// Yesterday's roll-up: complete, still inside the raw window,
			// and redone by the next pass if this one fails (the upsert is
			// idempotent per day).
			if rolled, err := s.db.RollupBinUOPDeltaDay(now.AddDate(0, 0, -1)); err != nil {
				log.Printf("core_handler: rollup bin_uop_delta_daily: %v", err)
			} else if rolled > 0 {
				log.Printf("core_handler: rolled up %d bin_uop_delta_daily row(s) for %s",
					rolled, now.AddDate(0, 0, -1).UTC().Format("2006-01-02"))
			}
			// The raw delta purge: delta rows only, the exceptions ledger and
			// the daily roll-up being the permanent record
			// (audit.PurgeOldBinUOPDelta).
			if purged, err := s.db.PurgeOldBinUOPDelta(binUOPDeltaRetentionDays, now); err != nil {
				log.Printf("core_handler: purge old bin_uop_ledger delta rows: %v", err)
			} else if purged > 0 {
				log.Printf("core_handler: purged %d expired bin_uop_delta audit row(s)", purged)
			}
		}
	}()
}

// HandleProductionTicks projects one Edge poll pass's ticks (production.ticks)
// into cell_part_events for the heartbeat dashboards: one multi-row INSERT,
// synchronously, keyed on (station_uid, edge_snapshot_id, recorded_at), and one
// cell-tick emit per row inserted. A re-sent page is a no-op; a restored Edge's
// reused ids carry new timestamps and are new rows. Synchronous because a
// dropped tick reads as a stop (ComputeStops), which MTBF and Lost count. A page
// the INSERT refuses is retried row by row (heartbeat.InsertPartEvents), as the
// Edge has moved past it: each row still refused is logged and counted on
// edge_registry.tick_rejected (the count history page's tick feed panel). The
// station is the envelope's; the body names none.
// PIN: TestProductionTicks_BatchProjectsSynchronously, TestProductionTicks_BadRowDoesNotSinkThePage,
// TestProductionTick_ReusedIDAfterRestore
func (s *CoreDataService) HandleProductionTicks(env *protocol.Envelope, p *protocol.ProductionTicks) {
	station := env.Src.Station
	events := make([]heartbeat.PartEvent, len(p.Ticks))
	for i, t := range p.Ticks {
		events[i] = heartbeat.PartEvent{
			StationUID:     station,
			RecordedAt:     t.RecordedAt,
			EdgeSnapshotID: t.EdgeSnapshotID,
			CountValue:     t.CountValue,
			Delta:          t.Delta,
			Anomaly:        t.Anomaly,
			ProcessID:      t.ProcessID,
			StyleID:        t.StyleID,
		}
	}
	s.projectTicks(station, events)
}

// projectTicks inserts and emits for the rows that were new.
func (s *CoreDataService) projectTicks(station string, events []heartbeat.PartEvent) {
	if len(events) == 0 {
		return
	}
	inserted, rejected := s.db.InsertCellPartEvents(events)
	for _, r := range rejected {
		log.Printf("core_handler: production tick rejected station=%s edge_snapshot_id=%d recorded_at=%s: %v",
			station, r.Event.EdgeSnapshotID, r.Event.RecordedAt.UTC().Format(time.RFC3339Nano), r.Err)
	}
	if len(rejected) > 0 {
		if err := s.db.AddTickRejected(station, len(rejected)); err != nil {
			log.Printf("core_handler: count %d rejected production tick(s) station=%s: %v", len(rejected), station, err)
		}
	}
	if replays := len(events) - len(inserted) - len(rejected); replays > 0 {
		s.resp.dbg("production ticks station=%s: %d new, %d already projected", station, len(inserted), replays)
	}
	if s.cellTickEmitter == nil {
		return
	}
	for _, e := range inserted {
		s.cellTickEmitter(e.StationUID, e.ProcessID, e.StyleID, e.RecordedAt)
	}
}

// HandleBinUOPDelta routes a count message from the envelope's station to the
// InventoryDeltaService, which applies it to bins.uop_remaining. Errors go to
// the log (the Edge sends these from its outbox and gets no reply), and the
// applier records a payload mismatch and a stale generation as exceptions. A
// skip (uop.ErrInventoryDeltaSkipped, which lists its kinds) is debug-logged
// with the applier's reason. There is no reconciler: Core's count reaches the
// Edge only through declarations (docs/uop-architecture.md, "Operational
// characteristics").
func (s *CoreDataService) HandleBinUOPDelta(env *protocol.Envelope, d *protocol.BinUOPDelta) {
	station := env.Src.Station
	if err := s.inventoryDelta.ApplyBinUOPDelta(station, d); err != nil {
		if errors.Is(err, service.ErrInventoryDeltaSkipped) {
			s.resp.dbg("bin_uop_delta skipped station=%s bin=%d seq=%d epoch=%d: %v",
				station, d.BinID, d.SequenceID, d.Epoch, err)
			return
		}
		log.Printf("core_handler: apply BinUOPDelta station=%s bin=%d seq=%d delta=%d reason=%s: %v",
			station, d.BinID, d.SequenceID, d.Delta, d.Reason, err)
		return
	}
	s.resp.dbg("bin_uop_delta applied station=%s bin=%d seq=%d wire_delta=%d net=%s reason=%s",
		station, d.BinID, d.SequenceID, d.Delta, netString(d.Net), d.Reason)
	if s.binCountEmitter != nil {
		s.binCountEmitter(d.BinID)
	}

	// Notify the UOP-threshold monitor, which hands the check off the reader:
	// it re-reads the payload's authoritative total (the just-applied write
	// included) a moment later and checks its thresholds.
	if s.thresholdMonitor != nil && d.PayloadCode != "" {
		s.thresholdMonitor.OnBinUOPDelta(d.PayloadCode, d.Delta)
	}

	// A debug line for a delta that is production (isProductionReason). The
	// production history is bin_uop_ledger and its daily roll-up.
	if isProductionReason(d.Reason) && d.PayloadCode != "" && d.Delta != 0 {
		qty := int64(d.Delta)
		if qty < 0 {
			qty = -qty
		}
		s.resp.dbg("production via bin_uop_delta: payload=%s station=%s qty=%d reason=%s",
			d.PayloadCode, station, qty, d.Reason)
	}
}

// netString renders a count message's running net for a log line: "none" for
// a message from an Edge that does not send one.
func netString(net *int64) string {
	if net == nil {
		return "none"
	}
	return strconv.FormatInt(*net, 10)
}

// isProductionReason reports whether a bin_uop_delta reason is production, for
// HandleBinUOPDelta's debug line: produce_tick (a part is made), and
// consume_tick and its A/B-cycling variant ab_fallthrough (a sub drawn down as
// it goes into a downstream assembly). capture_reduction (a pull to lineside
// on release) and operator_correction (a count fix) move or correct material
// and are not production.
func isProductionReason(reason protocol.BinUOPDeltaReason) bool {
	switch reason {
	case protocol.ReasonProduceTick, protocol.ReasonConsumeTick, protocol.ReasonABFallthrough:
		return true
	default:
		return false
	}
}

// HandleLinesideBucketLevel routes a lineside pile level to the
// InventoryDeltaService, which sets Core's mirror row to it. A skip (a
// duplicate or a late level) is debug-logged; any other refusal is logged.
func (s *CoreDataService) HandleLinesideBucketLevel(env *protocol.Envelope, l *protocol.LinesideBucketLevel) {
	station := env.Src.Station
	if err := s.inventoryDelta.ApplyLinesideBucketLevel(station, l); err != nil {
		if errors.Is(err, service.ErrInventoryDeltaSkipped) {
			s.resp.dbg("lineside_bucket_level skipped station=%s core_node=%q payload=%q state=%s seq=%d: %v",
				station, l.CoreNodeName, l.PayloadCode, l.State, l.SequenceID, err)
			return
		}
		log.Printf("core_handler: apply LinesideBucketLevel station=%s core_node=%q payload=%q state=%s seq=%d qty=%d: %v",
			station, l.CoreNodeName, l.PayloadCode, l.State, l.SequenceID, l.Qty, err)
		return
	}
	s.resp.dbg("lineside_bucket_level applied station=%s core_node=%q payload=%q state=%s seq=%d qty=%d drained=%d",
		station, l.CoreNodeName, l.PayloadCode, l.State, l.SequenceID, l.Qty, l.Drained)

	// A level changes on-hand (an active pile counts), so the payload is
	// re-evaluated, off the reader. A stranded level changes nothing the count
	// reads; its evaluation is one bindings lookup, later, and keeps this path
	// branch-free.
	if s.thresholdMonitor != nil {
		s.thresholdMonitor.OnBucketApplied(l.PayloadCode)
	}
}

// HandleEdgeRegister registers the envelope's station (the body names none),
// introducing it first when Core has no row for its uid: an Edge may introduce
// itself, never say which existing station it is (registry.IntroduceEdge leaves
// it unclaimed and unnamed until a person claims it). It keeps a non-empty cell
// catalog, answers edge.registered with any hostname or instance conflict, then
// re-derives the station's demand registry from Core's loader aggregate and
// re-engages the threshold monitor for it (the monitor reads the registry once
// at boot, so a threshold seeded while the station was away engages now).
// PIN: TestHandleEdgeRegister_ANewEdgeIsIntroducedAndThenKnown, TestIntroduce_CannotTakeOverAnotherStation,
// TestHandleEdgeRegisterPin_DerivesRegistry, TestHandlers_TheStationIsTheEnvelopes
func (s *CoreDataService) HandleEdgeRegister(env *protocol.Envelope, p *protocol.EdgeRegister) {
	uid := env.Src.Station
	log.Printf("core_handler: edge registered: uid=%s (hostname=%s, instance=%s, version=%s, schema_version=%d)",
		uid, p.Hostname, p.Instance, p.Version, p.SchemaVersion)

	// Three answers arrive on a plain int with omitempty:
	//   - n >= 1: the edge's applied version, stored as vN.
	//   - absent: an edge older than the field, or one at v0 (omitempty makes
	//     them byte-identical). Stored as v0, not NULL: both mean the schema
	//     before the versioned runner.
	//   - -1: the edge could not read its version at boot. Stored as NULL,
	//     which /edges shows as "unknown".
	// Every register overwrites the column, an older edge's v0 over a newer
	// version included: it records what is, not what was.
	var schemaVersion sql.NullInt64
	if p.SchemaVersion >= 0 {
		schemaVersion = sql.NullInt64{Int64: int64(p.SchemaVersion), Valid: true}
	}

	conflict, err := s.db.RegisterEdge(uid, p.Hostname, p.Instance, p.Version, p.Timezone, schemaVersion)
	if errors.Is(err, registry.ErrUnknownStation) {
		// A minted uid reaches no other station's row, so introducing it is
		// safe; it runs unclaimed, its work attributed to its own uid alone.
		if _, ierr := s.db.IntroduceEdge(uid, p.Hostname, p.Version); ierr != nil &&
			!errors.Is(ierr, registry.ErrAlreadyEnrolled) {
			log.Printf("core_handler: introduce unknown station %s: %v", uid, ierr)
			return
		}
		// Re-register so the binding lease, instance and conflict detection all
		// run against the row exactly as they would for any other station.
		conflict, err = s.db.RegisterEdge(uid, p.Hostname, p.Instance, p.Version, p.Timezone, schemaVersion)
	}
	if err != nil {
		log.Printf("core_handler: register edge %s: %v", uid, err)
		return
	}

	// The cell catalog: for an Edge older than edge.cells, the only way its
	// cells reach Core. Non-empty only: an Edge older than the catalog and one
	// with no cells send the same bytes, so a register never empties a
	// station's cells (edge.cells can, HandleEdgeCells). A failure is logged.
	if len(p.Catalog) > 0 {
		// Kept at digest "", which no Edge holds, so the owned map asks a
		// current Edge for its edge.cells and only that confirms the family.
		// PIN: TestScenario_TwoEdges_EveryOwnedFamilyConverges
		if err := s.db.UpsertEdgeCells(uid, edgeCellsOf(p.Catalog), ""); err != nil {
			log.Printf("core_handler: upsert edge_cells for %s: %v", uid, err)
		}
	}

	// The ack carries the conflict so it lands in the Edge's journal too (its
	// edge.registered handler logs the message). With two Pis on one uid it
	// reaches whichever holds the partition, so Core's journal and the
	// conflict_* columns are the record and this is the extra copy.
	msg := "registered"
	if conflict != nil {
		msg = "registered, BUT " + conflict.String() +
			" — enroll the second edge as its own station on Core and put ITS station_uid in that Pi's shingoedge.yaml"
	}
	s.resp.replyData(env, protocol.SubjectEdgeRegistered,
		&protocol.EdgeRegistered{StationID: uid, Message: msg, EphemeralTopic: s.ephemeralTopicName()})
	s.resp.dbg("reply published: subject=edge.registered station=%s", uid)

	// Idempotent, and it logs its own outcome, a failure included. Its change
	// list is not read: Resync re-engages the station whole.
	_, _, _ = s.db.DeriveDemandRegistry(uid)
	if s.thresholdMonitor != nil {
		s.thresholdMonitor.Resync(uid)
	}
}

// HandleEdgeCells applies the envelope's station's whole cell catalog
// (protocol.SubjectEdgeCells): the cells it names are the station's and every
// other cell of the station's goes stale (UpsertEdgeCells), so an empty catalog
// empties them, which a register never does. The digest is kept with the rows
// (EdgeCellsDigest). A message with no sender is dropped: cells kept under ""
// would be live cells every production dashboard lists
// (HeartbeatService.derivedCatalogCells). There is no registry check: it would
// refuse a new Edge's catalog until its register introduced the row.
// PIN: TestHandleEdgeCells_TheCatalogIsTheStationsWholeSet
func (s *CoreDataService) HandleEdgeCells(env *protocol.Envelope, p *protocol.CellCatalog) {
	station := env.Src.Station
	if station == "" {
		log.Printf("core_handler: edge.cells with no sending station (%d cells) — dropped", len(p.Cells))
		return
	}
	if err := s.db.UpsertEdgeCells(station, edgeCellsOf(p.Cells), p.Digest); err != nil {
		log.Printf("core_handler: apply edge.cells for %s (%d cells): %v", station, len(p.Cells), err)
	}
}

// edgeCellsOf is a wire cell catalog as edge_cells rows: a cell's process
// bindings kept as the JSON the API serves back. A cell whose bindings do not
// marshal is skipped.
func edgeCellsOf(catalog []protocol.CellCatalogEntry) []store.EdgeCell {
	cells := make([]store.EdgeCell, 0, len(catalog))
	for _, e := range catalog {
		bindings, err := json.Marshal(e.Processes)
		if err != nil {
			continue
		}
		cells = append(cells, store.EdgeCell{CellLabel: e.CellLabel, Bindings: bindings})
	}
	return cells
}

// HandleEdgeHeartbeat marks the envelope's station alive (the body names none)
// and acks it with the feeds and the owned map. It creates no row: from a uid
// Core holds no row for it sends edge.register_request instead.
// PIN: TestCoverage_UpdateHeartbeat_UnknownStationIsRefusedAndWritesNothing,
// TestHandleEdgeRegister_ANewEdgeIsIntroducedAndThenKnown
//
// The same UPDATE stamps the Edge's clock offset: the envelope's ts minus Core's
// clock now, so every delay between them reads as the Edge being behind (its
// outbox, the broker, the wait behind the messages ahead on the one reader, the
// scan lock a door ahead waits for). A heartbeat with no ts leaves the last.
// The Edge's own reading, from the ack's ServerTS, carries no such wait.
// PIN: TestHeartbeatOffset_CarriesAtMostTwoPassesOfTheScanLock
func (s *CoreDataService) HandleEdgeHeartbeat(env *protocol.Envelope, p *protocol.EdgeHeartbeat) {
	station := env.Src.Station
	var clockOffsetMS *int64
	if !env.Timestamp.IsZero() {
		ms := env.Timestamp.Sub(clock.Now()).Milliseconds()
		clockOffsetMS = &ms
	}
	displayName, found, err := s.db.UpdateHeartbeat(station, p.Timezone,
		store.TickLag{Pending: p.TickPending, OldestUnsentAgeMS: p.TickOldestUnsentAgeMS}, clockOffsetMS)
	if err != nil {
		// Acked anyway: withheld, every Edge would read a database fault as an
		// outage and run its gap reconcile. The feeds answer only what could
		// be read, and no register request goes out on a row not checked.
		log.Printf("core_handler: update heartbeat for %s: %v — acking without the registry write", station, err)
	}

	// Feeds: Core's digest for every key the heartbeat named that Core could
	// read, and the feeds whose digests differ are sent. The ack always
	// carries a map.
	feeds := s.answerFeeds(station, p.Feeds)
	// The owned map: every family the heartbeat named. The two read from the
	// database stay off an ack whose registry write failed, so the Edge
	// republishes nothing on the strength of a database that is failing.
	var owned map[string]protocol.OwnedAnswer
	if p.Owned != nil {
		owned = s.answerOwned(station, p.Owned, err == nil)
	}
	// The station's name, read back by the registry write itself; none (nil)
	// when that write failed or found no row, so the Edge keeps what it holds.
	var name *string
	if err == nil && found {
		name = &displayName
	}
	s.resp.replyData(env, protocol.SubjectEdgeHeartbeatAck,
		&protocol.EdgeHeartbeatAck{
			StationID:   station,
			ServerTS:    clock.Now().UTC(),
			Timezone:    s.plantTimezone,
			DisplayName: name,
			Feeds:       feeds,
			Owned:       owned,
			Asks:        s.asksFor(),
			// Core's verified topic, afresh on every ack: absent, the Edge
			// closes its ephemeral reader and writer (protocol/ephemeral.go).
			EphemeralTopic: s.ephemeralTopicName(),
		})

	if err == nil && !found {
		log.Printf("core_handler: heartbeat from unenrolled station %s, requesting registration", station)
		s.resp.sendData(protocol.SubjectEdgeRegisterRequest, station,
			&protocol.EdgeRegisterRequest{Reason: "station not enrolled"})
	}
}

// HandleOrderStatusRequest answers an Edge's reconcile in two halves: a
// snapshot per UUID the Edge named, so it corrects a stale status, and
// (Unlisted) every non-terminal order Core holds for that station that the Edge
// did not name, so an order it has no row for gets one. The second half is the
// only repair of an order projection the outbox dead-lettered (order.projected
// is not in protocol/must_arrive.go). An older Core sends the first half only.
func (s *CoreDataService) HandleOrderStatusRequest(env *protocol.Envelope, req *protocol.OrderStatusRequest) {
	resp := &protocol.OrderStatusResponse{Orders: make([]protocol.OrderStatusSnapshot, 0, len(req.OrderUUIDs))}
	asked := make(map[string]bool, len(req.OrderUUIDs))
	for _, orderUUID := range req.OrderUUIDs {
		asked[orderUUID] = true
		snap := protocol.OrderStatusSnapshot{OrderUUID: orderUUID}
		order, err := s.db.GetOrderByUUID(orderUUID)
		if err == nil && order != nil {
			snap.Found = true
			snap.Status = string(order.Status)
			snap.ErrorDetail = order.ErrorDetail
			snap.QueueReason = order.QueueReason
			snap.QueueCode = order.QueueCode
			snap.Version = order.Version
			s.attachFaultWindow(&snap, order.ID, order.Status)
		}
		resp.Orders = append(resp.Orders, snap)
	}
	resp.Unlisted = s.unlistedFor(env.Src.Station, asked)
	s.resp.replyData(env, protocol.SubjectOrderStatusResponse, resp)
}

// attachFaultWindow puts the fault clock on a faulted order's snapshot: one
// read per faulted order (idx_order_history_order), none for any other status.
// A read failure or no faulted row leaves the clock off, and the Edge shows the
// status word without a sentence: one unreadable history row must not cost the
// reconcile the Edge's whole order list.
func (s *CoreDataService) attachFaultWindow(snap *protocol.OrderStatusSnapshot, orderID int64, status protocol.Status) {
	if status != protocol.StatusFaulted || s.faultNoticeAfter <= 0 {
		return
	}
	snap.FaultNoticeAfterS = int(s.faultNoticeAfter.Seconds())
	h, err := s.db.LatestOrderHistoryForStatus(orderID, protocol.StatusFaulted)
	if err != nil {
		log.Printf("core_handler: fault window for order %d: %v — snapshot goes without the clock", orderID, err)
		return
	}
	if h == nil {
		return
	}
	since := h.CreatedAt
	deadline := since.Add(s.faultGrace)
	snap.FaultSince = &since
	snap.FaultDeadline = &deadline
	if h.Ref != nil && !h.Ref.Empty() {
		snap.FaultRef = h.Ref
	}
}

// unlistedFor collects the asking station's active orders that the Edge did not
// name. The station is the envelope's, never the body's: an Edge is healed only
// with its own orders. A read failure returns nothing rather than failing the
// reply: the snapshots asked for still go, and the next reconcile retries.
func (s *CoreDataService) unlistedFor(stationID string, asked map[string]bool) []protocol.OrderProjection {
	if stationID == "" {
		return nil
	}
	active, err := s.db.ListActiveOrdersByStation(stationID)
	if err != nil {
		log.Printf("core_handler: order reconcile for %s: listing active orders: %v — replying with snapshots only", stationID, err)
		return nil
	}
	var out []protocol.OrderProjection
	for _, o := range active {
		if o == nil || o.EdgeUUID == "" || asked[o.EdgeUUID] {
			continue
		}
		out = append(out, dispatch.ProjectionFor(o))
	}
	if len(out) > 0 {
		log.Printf("core_handler: order reconcile for %s: %d order(s) it has no row for — sending them down", stationID, len(out))
	}
	return out
}

// HandlePlantClaims mirrors a plant-claims report for one process into
// process_styles and style_claims, replacing the process's rows whole on every
// message; the publisher leaves loaders and unloaders out (manual_swap claims),
// and nothing here filters by swap_mode. It rebuilds no index: the
// sourceability monitor rebuilds its own from these rows. A newer config_gen
// already held makes the replace a no-op, and zero, which every Edge sends, is
// always applied. A lost or reordered report is healed by the report row
// written after the replace (recordClaimsReport): its digest goes back on the
// station's heartbeat ack, and the Edge re-sends a process that differs.
func (s *CoreDataService) HandlePlantClaims(env *protocol.Envelope, report *protocol.PlantClaimsReport) {
	if report.ProcessID == "" {
		log.Printf("core_handler: plant.claims from %s: empty process_id — ignored", env.Src.Station)
		return
	}

	var styles []plantclaims.StyleRow
	var claims []plantclaims.ClaimRow
	for _, st := range report.Styles {
		styles = append(styles, plantclaims.StyleRow{
			ProcessID: report.ProcessID,
			StyleID:   st.StyleID,
			ConfigGen: report.ConfigGen,
			IsActive:  st.Active,
		})
		for i, c := range st.Claims {
			claims = append(claims, plantclaims.ClaimRow{
				ProcessID:              report.ProcessID,
				StyleID:                st.StyleID,
				CoreNodeName:           c.CoreNodeName,
				Role:                   c.Role,
				SwapMode:               c.SwapMode,
				PayloadCode:            c.PayloadCode,
				ContainmentDestination: c.ContainmentDestination,
				PartialDestination:     c.PartialDestination,
				AllowedPayloadCodes:    c.AllowedPayloadCodes,
				UOPCapacity:            c.UOPCapacity,
				ReorderPoint:           c.ReorderPoint,
				Seq:                    i,
				// The legs, mirrored as sent: an Edge too old to publish them
				// leaves them "", the record of what Core was told. A guessed
				// leg would be Core inventing an arc in the material loop.
				InboundSource:       c.InboundSource,
				OutboundDestination: c.OutboundDestination,
				PairedCoreNode:      c.PairedCoreNode,
			})
		}
	}

	// The publishing station is recorded with the process (process_styles.
	// station_uid), where the sourceability feed sends its verdicts. Two
	// stations publishing one process is a configuration mistake, logged
	// below; the mirror keeps the last writer.
	// PIN: TestHandlePlantClaims_RecordsThePublishingStation
	station := ""
	if env != nil {
		station = env.Src.Station
	}
	replaced, err := s.db.ReplacePlantClaimsFromStation(report.ProcessID, station, styles, claims, report.Positions, report.ConfigGen)
	if err != nil {
		log.Printf("core_handler: plant.claims mirror %s: %v", report.ProcessID, err)
		return
	}
	previous := replaced.PreviousStation
	s.recordClaimsReport(env, report)
	if replaced.ClaimedNodesMoved {
		s.claimedNodesMoved(station, previous)
	}
	if previous != "" && station != "" && previous != station {
		log.Printf("core_handler: plant.claims — process %s is published by two stations, %s and now %s; "+
			"keeping %s's (the last writer). A process belongs to one station: fix the plant spec on one of them",
			report.ProcessID, previous, station, station)
	}
	log.Printf("core_handler: plant.claims mirrored %s: %d styles, %d claims, %d positions (config_gen=%d)",
		report.ProcessID, len(styles), len(claims), len(report.Positions), report.ConfigGen)
	if len(report.Positions) > 0 {
		s.rederiveLoaderOwners()
	}
	s.ringProcessKanbans(report.ProcessID)
}

// rederiveLoaderOwners re-derives every station's loader rows after a report
// that names positions. A loader's rows belong to the station that owns its
// position (store.buildDemandRegistry), and the registry is derived when an Edge
// registers, before its first plant.claims: until the positions arrive no
// station owns the loader and every station holds it. Every station, not only
// the publisher: the row a position moves AWAY from is another station's.
// A station whose rows changed is re-engaged in the threshold monitor.
// PIN: TestPlantClaims_ALoaderPositionMovesItsRegistryRowsToItsStation
func (s *CoreDataService) rederiveLoaderOwners() {
	stations := map[string]bool{}
	if sts, err := s.db.DemandRegistryStations(); err == nil {
		for _, st := range sts {
			stations[st] = true
		}
	}
	if edges, err := s.db.ListEdges(); err == nil {
		for _, e := range edges {
			stations[e.StationUID] = true
		}
	}
	for st := range stations {
		if st == "" {
			continue
		}
		_, changes, err := s.db.DeriveDemandRegistry(st)
		if err == nil && len(changes) > 0 && s.thresholdMonitor != nil {
			s.thresholdMonitor.Resync(st)
		}
	}
}
