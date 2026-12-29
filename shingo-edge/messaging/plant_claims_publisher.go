package messaging

import (
	"fmt"
	"log"
	"slices"
	"sync"
	"time"

	"shingo/protocol"
	"shingoedge/config"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// PlantClaimsPublisher publishes the Edge's claim set (the plant spec, whose
// source of truth the Edge stays) to Core on plant.claims, so Core's
// sourceability mirrors every process without the Edge being up. Triggers:
//   - PublishChanged: called by the spec-edit handlers on every style/claim
//     change (one message, for the process the edit touched).
//   - PublishAll on registration — Start calls it at boot, and the
//     SubjectEdgeRegistered handler calls it again on every re-register, which
//     covers Core restarting (Core sends EdgeRegisterRequest to an edge it does
//     not know, the edge re-registers, and the ack lands on that handler).
//   - SendClaims, from the engine's owned map (engine owned.go): Core quotes
//     its digests back on each heartbeat ack, and the engine re-publishes
//     exactly the processes whose digest differs from the one it holds, so a
//     lost publish heals within a heartbeat or two.
//   - a periodic full snapshot (snapshotInterval) as the last-resort safety net
//     for a change whose publish was lost outright — only while Core does not
//     speak feeds.
//
// Each message replaces Core's mirror of the one process it names, so the
// boot and periodic snapshots stand in for Kafka compaction without removing
// a process this Edge no longer has (SendClaims' empty report empties that).
// Loaders and unloaders (manual_swap claims) are left out: they enter as pool
// supply and demand, and their seats travel as the report's Positions.
type PlantClaimsPublisher struct {
	db        *store.DB
	stationID string
	// snapshotInterval is the full-snapshot cadence — the SAFETY NET, not the
	// delivery mechanism. Changes are published by PublishChanged, and a
	// register/re-register publishes a full snapshot, so this only has to catch
	// a change whose publish was lost entirely.
	//
	// It was 5 minutes, which cost ~65 messages an hour at Springfield (one per
	// process, twelve times an hour) for config that changes a few times a
	// shift. That made plant.claims 66% of all envelopes Core discarded for
	// expiry — 181 a day — and every one of them was carrying config identical
	// to the snapshot before it.
	snapshotInterval time.Duration

	stopOnce sync.Once
	stopCh   chan struct{}

	// CoreSpeaksFeeds reports whether the last heartbeat ack came from a Core
	// that quotes plant-claims digests back. While it does, the hourly
	// snapshot is redundant and skipped. Set at the composition root before
	// Start; nil (tests, an unwired publisher) keeps the snapshot running.
	CoreSpeaksFeeds func() bool

	// Reported and ReportedAll are told what this publisher just read and
	// sent, so the engine's cached claims family follows the spec without a
	// read of its own (engine ClaimsReported, ClaimsReportedAll): Reported
	// for one process (PublishChanged; styled false is a process with no
	// styles, which is no member), ReportedAll for every process (PublishAll),
	// with the ones whose read failed. nil (tests) tells nobody.
	Reported    func(process, digest string, styled bool)
	ReportedAll func(members map[string]string, unread map[string]bool)
	// Sent is told the processes whose reports this publisher has just put in
	// the outbox, after the enqueue (PublishChanged, SendClaims, PublishAll):
	// the engine asks the seat repair about the seats a claim write made in
	// them behind the report, so Core takes the claim first (engine
	// ClaimsSent). nil (tests) tells nobody.
	Sent func(processIDs []int64)

	DebugLog DebugLogFunc
}

// NewPlantClaimsPublisher creates a publisher for the given edge identity.
// Start begins the periodic snapshot loop and publishes one full snapshot
// immediately. snapshotInterval is the config's PlantClaims.SnapshotInterval;
// <= 0 uses config.DefaultPlantClaimsSnapshotInterval.
func NewPlantClaimsPublisher(db *store.DB, stationID string, snapshotInterval time.Duration) *PlantClaimsPublisher {
	if snapshotInterval <= 0 {
		snapshotInterval = config.DefaultPlantClaimsSnapshotInterval
	}
	return &PlantClaimsPublisher{
		db:               db,
		stationID:        stationID,
		snapshotInterval: snapshotInterval,
		stopCh:           make(chan struct{}),
	}
}

// Start publishes one full snapshot immediately (so a freshly-Booted Core
// gets the current spec without waiting for the first tick), then begins the
// periodic snapshot loop.
func (p *PlantClaimsPublisher) Start() {
	if err := p.PublishAll(); err != nil {
		log.Printf("plant_claims: initial publish: %v", err)
	}
	go p.loop()
}

// Stop halts the periodic loop.
func (p *PlantClaimsPublisher) Stop() {
	p.stopOnce.Do(func() { close(p.stopCh) })
}

func (p *PlantClaimsPublisher) loop() {
	ticker := time.NewTicker(p.snapshotInterval)
	defer ticker.Stop()
	for {
		select {
		case <-p.stopCh:
			return
		case <-ticker.C:
			p.snapshotTick()
		}
	}
}

// snapshotTick is one tick of the safety-net snapshot: a full PublishAll for
// an older Core, nothing for one that quotes digests back (the engine's owned
// map heals that Core's mirror on the heartbeat ack, process by process).
func (p *PlantClaimsPublisher) snapshotTick() {
	if p.CoreSpeaksFeeds != nil && p.CoreSpeaksFeeds() {
		return
	}
	if err := p.PublishAll(); err != nil {
		log.Printf("plant_claims: periodic publish: %v", err)
	}
}

// PublishChanged is the spec-change hook: the edit handlers call it after a
// style or claim mutation so Core sees the new spec before the periodic tick.
// It publishes one process's report, complete for that process; Core replaces
// its mirror per ProcessID (plantclaims.ReplaceProcess), leaving the others
// untouched. It goes through plain Enqueue, not EnqueueSnapshot, which deletes
// every unsent plant.claims row as superseded: a one-process report does not
// supersede a pending full snapshot's other processes. An outage holds a
// handful of tiny rows (edits are a few a shift), and the hourly snapshot
// supersedes them; delivery is by outbox id, so a row enqueued after a
// pending full snapshot lands after it and wins at Core.
func (p *PlantClaimsPublisher) PublishChanged(processID int64) error {
	proc, err := processes.GetLive(p.db.DB, processID)
	if err != nil {
		return fmt.Errorf("plant_claims: process %d: %w", processID, err)
	}
	report, err := p.reportFor(*proc)
	if err != nil {
		return fmt.Errorf("plant_claims: build %s: %w", proc.Name, err)
	}
	if p.Reported != nil {
		p.Reported(report.ProcessID, report.Digest, len(report.Styles) > 0)
	}
	if err := p.publishOne(report); err != nil {
		return err
	}
	p.sent(proc.ID)
	return nil
}

// sent tells Sent the processes whose reports are in the outbox.
func (p *PlantClaimsPublisher) sent(processIDs ...int64) {
	if p.Sent != nil && len(processIDs) > 0 {
		p.Sent(processIDs)
	}
}

// publishOne enqueues one process's report on plain Enqueue — see
// PublishChanged for why a one-process report must not supersede.
func (p *PlantClaimsPublisher) publishOne(report protocol.PlantClaimsReport) error {
	data, err := p.encode(report)
	if err != nil {
		return fmt.Errorf("plant_claims: build %s: %w", report.ProcessID, err)
	}
	if _, err := p.db.EnqueueOutbox(data, protocol.SubjectPlantClaims); err != nil {
		return fmt.Errorf("plant_claims: enqueue %s: %w", report.ProcessID, err)
	}
	return nil
}

// PublishAll reads the current plant spec and publishes one PlantClaimsReport
// per process. A process with zero sourceability-relevant claims still gets a
// report (empty styles) so Core drops its stale mirror. Returns an error only
// if the spec read itself fails; per-process publish errors are logged and
// skipped so one bad process can't block the rest.
func (p *PlantClaimsPublisher) PublishAll() error {
	procs, err := processes.List(p.db.DB)
	if err != nil {
		return err
	}
	// Build every process's payload first, then enqueue the whole set in ONE
	// call. EnqueueSnapshot supersedes the unsent predecessors, so this has to
	// be atomic across processes: enqueuing per-process would have each one
	// delete the payloads the previous ones just wrote, and Core would end up
	// mirroring a single process.
	payloads := make([][]byte, 0, len(procs))
	ids := make([]int64, 0, len(procs))
	members, unread := map[string]string{}, map[string]bool{}
	for _, proc := range procs {
		report, err := p.reportFor(proc)
		var data []byte
		if err == nil {
			data, err = p.encode(report)
		}
		if err != nil {
			// One unreadable process must not block the rest — the same
			// contract this loop had when it published per process.
			log.Printf("plant_claims: build %s: %v", proc.Name, err)
			unread[proc.Name] = true
			continue
		}
		if len(report.Styles) > 0 {
			members[proc.Name] = report.Digest
		}
		payloads = append(payloads, data)
		ids = append(ids, proc.ID)
	}
	if p.ReportedAll != nil {
		p.ReportedAll(members, unread)
	}
	if len(payloads) == 0 {
		return nil
	}
	if err := p.db.EnqueueSnapshotOutbox(payloads, protocol.SubjectPlantClaims); err != nil {
		return err
	}
	p.sent(ids...)
	return nil
}

// buildProcess reads one process's spec in TWO queries — its live styles and
// all of their claims — and groups in Go. It was one ListClaims per style
// inside the loop, ~(1 + styles) queries on a store pinned to a single
// connection, and every spec edit paid it for every process at the plant.
// Grouping by StyleID preserves what the per-style read gave: the claims
// arrive ordered by (style_id, sequence, core_node_name), so each style's
// slice is in ListClaims order and Core's Seq column does not churn.
func (p *PlantClaimsPublisher) buildProcess(proc processes.Process) ([]byte, error) {
	report, err := p.reportFor(proc)
	if err != nil {
		return nil, err
	}
	return p.encode(report)
}

// reportFor reads one process's report (the two queries buildProcess
// describes) and stamps its Digest, so every path that publishes it — and the
// claims family (ClaimsMembers), which the engine compares with what Core
// quotes back — carries the digest of exactly the value sent.
//
// Positions (the seats no claim names: loader windows and homes, FG drains)
// come back with the styles read, so a report is still two reads; a legacy
// manual_swap claim row's node joins them, since its claim is not published.
func (p *PlantClaimsPublisher) reportFor(proc processes.Process) (protocol.PlantClaimsReport, error) {
	styles, positions, err := processes.ListStylesAndPositionsByProcess(p.db.DB, proc.ID)
	if err != nil {
		return protocol.PlantClaimsReport{}, err
	}
	allClaims, err := processes.ListLiveClaimsByProcess(p.db.DB, proc.ID)
	if err != nil {
		return protocol.PlantClaimsReport{}, err
	}
	claimsByStyle := make(map[int64][]processes.NodeClaim, len(styles))
	for _, c := range allClaims {
		claimsByStyle[c.StyleID] = append(claimsByStyle[c.StyleID], c)
	}
	report := protocol.PlantClaimsReport{
		ProcessID: proc.Name,
		Styles:    make([]protocol.PlantClaimsStyle, 0, len(styles)),
	}
	for _, st := range styles {
		// Mark the running style. proc.ActiveStyleID is the field Edge itself
		// resolves claims through (requestedClaimAtNode keys on it), so publishing it
		// tells Core what Edge is already acting on rather than a second,
		// separately-maintained notion of "running".
		wire := protocol.PlantClaimsStyle{
			StyleID: st.Name,
			Active:  proc.ActiveStyleID != nil && *proc.ActiveStyleID == st.ID,
		}
		for _, c := range claimsByStyle[st.ID] {
			if c.IsLoaderNode() {
				// loaders/unloaders excluded — pool, not claims; the seat is
				// still named, for addressing
				positions = append(positions, c.CoreNodeName)
				continue
			}
			wire.Claims = append(wire.Claims, protocol.PlantClaim{
				CoreNodeName:           c.CoreNodeName,
				Role:                   c.Role,
				SwapMode:               c.SwapMode,
				PayloadCode:            c.PayloadCode,
				ContainmentDestination: c.ContainmentDestination,
				PartialDestination:     c.PartialDestination,
				AllowedPayloadCodes:    c.AllowedPayloads(),
				UOPCapacity:            c.UOPCapacity,
				ReorderPoint:           c.ReorderPoint,
				// The legs, copied verbatim off the stored claim, for Core's
				// loop compiler. An unset leg is "", which Core reads as not
				// reported, so nothing is normalised here; PairedCoreNode's
				// meaning by mode travels with SwapMode beside it, so Core
				// reads it as the Edge does.
				InboundSource:       c.InboundSource,
				OutboundDestination: c.OutboundDestination,
				PairedCoreNode:      c.PairedCoreNode,
			})
		}
		report.Styles = append(report.Styles, wire)
	}
	if len(positions) > 0 {
		slices.Sort(positions)
		report.Positions = slices.Compact(positions)
	}
	return withDigest(report)
}

// withDigest sets a report's Digest to protocol.ClaimsDigest of the rest of it.
func withDigest(report protocol.PlantClaimsReport) (protocol.PlantClaimsReport, error) {
	d, err := protocol.ClaimsDigest(report)
	if err != nil {
		return protocol.PlantClaimsReport{}, err
	}
	report.Digest = d
	return report, nil
}

// encode builds one process's envelope. It does NOT touch the outbox — the
// caller enqueues the whole set together, because a per-process enqueue would
// make each process supersede the last.
func (p *PlantClaimsPublisher) encode(report protocol.PlantClaimsReport) ([]byte, error) {
	env, err := protocol.NewDataEnvelope(
		protocol.SubjectPlantClaims,
		protocol.Address{Role: protocol.RoleEdge, Station: p.stationID},
		protocol.Address{Role: protocol.RoleCore},
		&report,
	)
	if err != nil {
		return nil, err
	}
	data, err := env.Encode()
	if err != nil {
		return nil, err
	}
	p.DebugLog.Log("built %s: %d styles", report.ProcessID, len(report.Styles))
	return data, nil
}
