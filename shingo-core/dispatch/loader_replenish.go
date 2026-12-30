package dispatch

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)

	"github.com/google/uuid"

	"shingo/protocol"
	"shingo/protocol/lockcheck"
	"shingocore/dispatch/plan"
	"shingocore/internal/lockorder"
	"shingocore/store/loaders"
	"shingocore/store/orders"
)

// Core originates a loader's replenishment itself: it notices a loop below
// threshold, works out how many carriers and which windows, and creates the
// orders, all on this side; the Edge sizes nothing. The callers are the
// threshold monitor (ThresholdMonitor.fireSignalCached, the threshold origin)
// and the loader ask's door (www/doors.go, a person's ask or a release's), each
// stating its origin (ReplenishOrigin). loader_place.go and
// binresolver/loader_source.go are the rest of the loader's dispatch.

// ReplenishOrigin is why a loader is being asked to take carriers, stated by the
// caller. It decides how the ask is sized and what it subtracts.
type ReplenishOrigin string

const (
	// ReplenishByThreshold: a loop fell below its threshold. Sized from the
	// reading (BinsToReachThreshold); subtracts the demand episode's live
	// orders; refused at an operator-driven loader.
	ReplenishByThreshold ReplenishOrigin = "threshold"
	// ReplenishByOperator: a person asked for Want carriers. Sized as asked, and
	// limited by the windows and not by the demand: what stands at or is coming
	// to a window keeps that window alone (plan.LoaderWindows), and the demand's
	// orders at the others are not subtracted.
	// PIN: TestScenario_LoaderWindow_ABinForEachWindow
	ReplenishByOperator ReplenishOrigin = "operator"
	// ReplenishBySideCycle: a release offered an unloader its parts (the side
	// cycle's full-in; ReplenishRequest.Payloads, decided in order). Sized as asked
	// (one each); it has no episode, so each part subtracts its own live orders
	// across the loader's windows and stops for a bin of it standing on a target
	// window (ReadPartAtLoader). An automatic ask a person's loader still takes.
	ReplenishBySideCycle ReplenishOrigin = "side_cycle"
)

// ReplenishRequest names a loop that has fallen below its threshold, a
// person's ask, or a release's full-in (Origin).
type ReplenishRequest struct {
	// Origin is why the loader is asked; see ReplenishOrigin. Stated, never
	// defaulted: a request without one is refused.
	Origin ReplenishOrigin
	// OrderType is the carrier pull each order is: OrderTypeRetrieveEmpty for a
	// loader's empties, OrderTypeRetrieve for an unloader's fulls. Its sourcing
	// intent (SourceIntentForType) is what the open-ask count reads.
	OrderType protocol.OrderType
	// StationID is the Edge station the resulting orders belong to. Not a return
	// address — Core originates these — but every order carries a station and the
	// Edge board filters on it.
	StationID string
	// LoaderID is the loader to replenish.
	LoaderID int64
	// PayloadCode is the part that ran low, or the part a person asks for. The
	// side-cycle origin does not read it: it names its parts in Payloads.
	PayloadCode string
	// Payloads are the parts a release's full-in offers (the side-cycle origin
	// only), in the order the asker walks them. They are decided in that order
	// under the one loader lock, each seeing the orders the ones before it made,
	// and each has its own outcome (ReplenishResult.Parts).
	Payloads []string
	// MemberNode is the specific member node the reading came from, or "". It
	// routes a dedicated loader's carrier to the position that actually reported
	// low rather than to whichever position sorts first.
	MemberNode string
	// Threshold and CurrentUOP are the reading that triggered this.
	Threshold  int
	CurrentUOP int
	// PerBinCapacity is how many units of the payload fit in one carrier, from
	// the payload catalog. Zero means the catalog has no answer, and the request
	// is refused rather than guessed at.
	PerBinCapacity int
	// OriginID and OriginClass attach the orders to the demand episode that
	// prompted them. Core mints the episode locally, so unlike the wire path
	// there is no sender's claim to classify — these are used as given.
	OriginID    string
	OriginClass string
	// Want is how many carriers an operator or side-cycle ask is for, sized as
	// given instead of from a reading (Threshold, CurrentUOP and PerBinCapacity
	// are not read for those origins). The threshold origin does not read it.
	Want int
	// SourceNode, when set, is where this ask's carriers come from in place of
	// the loader's inbound source: a manual request that names its source. A
	// loader fed directly (no inbound source) takes a named source's carriers.
	SourceNode string
	// AnySource, read only with SourceNode "", is an ask that names no source
	// and has Core search the plant, as an order request naming none does: the
	// orders are made with no source, even at a loader fed directly.
	AnySource bool
	// SkipAutoConfirm is written on every order made (Need.SkipAutoConfirm):
	// the stuck-delivered sweep leaves a carrier a person confirms.
	SkipAutoConfirm bool
	// Seen, on the operator origin, is what the person saw as they pressed: the
	// carriers ordered to the loader since are subtracted (subtracted). Nil
	// subtracts none of them.
	Seen *protocol.LoaderSeen
	// Act, on the operator origin, is the act the person's request came as, ""
	// for an ask. Its orders are named after it, and those an earlier try of it
	// made are its own: Created has them, and only the rest are ordered.
	// PIN: TestWindowActs_ARequest (www)
	Act string
}

// ReplenishResult is what happened, in enough detail to explain a quiet run.
//
// A result with Created empty is the COMMON case and not a failure: the loader
// is already full, or every window has something on the way, or the loop was not
// really below its threshold by the time this ran. Each of those is named
// separately so a reader is never left inferring which.
type ReplenishResult struct {
	// Want is how many carriers the loop needed, before any bounding. It is the
	// sizing answer, not a plan.
	Want int
	// Created is the orders actually made, one per window.
	Created []*orders.Order
	// HeldBy names each window that could not take a carrier, and why. A window
	// with a bin already at it, or an order already inbound, appears here.
	HeldBy map[string]string
	// Skipped explains a run that created nothing for a reason that is not
	// per-window: at threshold, no capacity figure, loader serves no such
	// payload. Empty when the per-window detail in HeldBy is the whole story,
	// but for a person's ask, whose windows it names in words (heldWords).
	Skipped string
	// Unread is the read that failed behind Skipped or a held window, nil where
	// Core read what it decided on. An ask that made nothing for want of it is
	// Core's failure, not an answer about the loader.
	// PIN: TestDoors_AFaultIsNeverARefusal (www)
	Unread error
	// Parts is a side-cycle ask's outcome per part, in the order asked; Created
	// is every part's orders together. Nil for the other origins.
	Parts []ReplenishPart
}

// ReplenishPart is one part's outcome in a side-cycle ask: the orders made for
// it, or why none (Skipped: a full of the part standing on a target window,
// one already coming; or HeldBy, each target window and its cause).
type ReplenishPart struct {
	PayloadCode string
	Created     []*orders.Order
	HeldBy      map[string]string
	Skipped     string
}

// LoaderReplenishConfig is the loader configuration ReplenishLoader decides
// from, already read. Passed in rather than read here so the decision is
// testable against a shape without a database, and so the caller controls how
// often the config is fetched.
type LoaderReplenishConfig struct {
	Layout        string
	FunnelWindows bool
	Homes         []loaders.Home
	// NodeNames maps each home's position node id to its name.
	NodeNames map[int64]string
	Payloads  []loaders.Payload
	// Replenishment is how this loader is meant to be fed: threshold-driven, or
	// operator-driven. An operator-driven loader refuses the threshold origin —
	// see ReplenishLoader.
	Replenishment string
	// InboundSource is where the carriers are retrieved from (a loader's
	// empties, an unloader's fulls), and the only answer to that question. Blank
	// means the loader is fed directly (press, forklift or reach truck) and Core
	// creates no carrier pull for it unless an ask names its own source
	// (ReplenishRequest.SourceNode) or has Core search the plant (AnySource). An
	// empty's order whose source group is dry parks under the finder's scoped
	// cause (finder-group-empty, or finder-no-empty-of-type for a mix) and does not
	// widen; the wait releases when a carrier lands in the group. That no-widen
	// rule is the finder's, not this field's.
	InboundSource string
}

// LoadReplenishConfig assembles the configuration ReplenishLoader decides from.
//
// Split from the decision so the decision stays testable against a shape with no
// database in the loop, and so a caller replenishing several payloads at one
// loader can read the config once.
//
// Returns (zero, false, nil) for a loader that does not exist or is archived —
// an absent loader is a normal answer at a decision point, not a failure. A read
// error is a failure and is returned as one: deciding replenishment against
// config Core could not read is how a loader gets fed from the wrong place.
func (d *Dispatcher) LoadReplenishConfig(loaderID int64) (LoaderReplenishConfig, bool, error) {
	if loaderID <= 0 {
		return LoaderReplenishConfig{}, false, nil
	}
	cfg, err := d.db.GetLoaderConfig(loaderID)
	if err != nil {
		return LoaderReplenishConfig{}, false, fmt.Errorf("loader %d config: %w", loaderID, err)
	}
	if cfg == nil || cfg.Loader.ArchivedAt != nil {
		return LoaderReplenishConfig{}, false, nil
	}
	names, err := d.db.LoaderMemberNodeNames(loaderID)
	if err != nil {
		return LoaderReplenishConfig{}, false, fmt.Errorf("loader %d member nodes: %w", loaderID, err)
	}
	return LoaderReplenishConfig{
		Layout:        cfg.Loader.Layout,
		FunnelWindows: cfg.Loader.FunnelWindows,
		Homes:         cfg.Homes,
		NodeNames:     names,
		Payloads:      cfg.Payloads,
		Replenishment: cfg.Loader.Replenishment,
		InboundSource: cfg.Loader.InboundSource,
	}, true, nil
}

// episodeOutstanding counts the live orders a demand episode has already
// created — the carriers it is still waiting on.
//
// A blank origin returns zero with no read at all, and that is not merely an
// optimisation. orders.origin_id is a UUID column that rejects "", so the query
// would ERROR rather than match nothing, and the fail-closed caller would then
// refuse to replenish every unattributed loader in the plant.
func (d *Dispatcher) episodeOutstanding(originID string) (int, error) {
	if originID == "" {
		return 0, nil
	}
	return d.db.CountLiveOrdersByOrigin(originID)
}

// subtracted is what an ask subtracts from its want, by origin, or why it
// orders nothing at all. The threshold origin subtracts the episode's live
// orders (episodeOutstanding), and a person's request what was ordered since it
// was pressed (orderedSince) and nothing of the episode. The side cycle has no
// episode, so it asks the loader in one statement (ReadPartAtLoader):
// the part's live orders of this intent across the loader's windows are
// subtracted, and a bin of the part standing on a target window stops the ask,
// as the Edge's unloaderPullsCovered does. Every read fails closed: what cannot
// be read as coming is not created again, and the read is the error.
// PIN: TestConsumeVectors_Core, TestLoaderRetrieveDoor_ACopyThatLandsAnHourLate
func (d *Dispatcher) subtracted(req ReplenishRequest, cfg LoaderReplenishConfig, in loaders.DeliveryTargetsInput, intent string) (int, string, error) {
	switch req.Origin {
	case ReplenishByOperator:
		return d.orderedSince(req, in)
	case ReplenishByThreshold:
		n, err := d.episodeOutstanding(req.OriginID)
		if err != nil {
			d.dbg("loader_replenish loader=%d payload=%s: read outstanding for origin %s: %v",
				req.LoaderID, req.PayloadCode, req.OriginID, err)
			return 0, "could not read what this demand already ordered; not adding to it", err
		}
		return n, "", nil
	}
	windows := make([]string, 0, len(cfg.Homes))
	for _, h := range cfg.Homes {
		if name := cfg.NodeNames[h.PositionNodeID]; name != "" {
			windows = append(windows, name)
		}
	}
	targets, _ := loaders.DeliveryTargets(in)
	names := make([]string, len(targets))
	for i, t := range targets {
		names[i] = t.NodeName
	}
	part, err := d.db.ReadPartAtLoader(windows, names, req.PayloadCode, intent)
	if err != nil {
		d.dbg("loader_replenish loader=%d payload=%s: read the part at the loader: %v", req.LoaderID, req.PayloadCode, err)
		return 0, "could not read what is already coming for this part; not adding to it", err
	}
	for _, n := range names {
		if part.Standing[n] {
			return 0, fmt.Sprintf("a full of %s already stands at %s; nothing more until it is cleared", req.PayloadCode, n), nil
		}
	}
	return part.Live, "", nil
}

// orderedSince is how many carriers were ordered for the station to req's
// windows since a person pressed req, and why req orders none when that is all it
// wants. A request that says nothing
// of what was seen is not late, or is an older station's: none.
func (d *Dispatcher) orderedSince(req ReplenishRequest, in loaders.DeliveryTargetsInput) (int, string, error) {
	if req.Seen == nil {
		return 0, "", nil
	}
	carrier, part := "an empty", ""
	if req.OrderType == OrderTypeRetrieve {
		carrier, part = "a full of "+req.PayloadCode, req.PayloadCode
	}
	targets, _ := loaders.DeliveryTargets(in)
	names := make([]string, len(targets))
	for i, t := range targets {
		names[i] = t.NodeName
	}
	at, err := d.db.CarriersOrderedSince(names, req.OrderType, part, req.StationID, *req.Seen)
	if err != nil {
		d.dbg("loader_replenish loader=%d payload=%s: read what was ordered since the press: %v", req.LoaderID, req.PayloadCode, err)
		return 0, "could not read what was ordered since this was pressed; not adding to it", err
	}
	if len(at) < req.Want {
		return len(at), "", nil
	}
	return len(at), fmt.Sprintf("%s was ordered to %s after this was pressed; press again for another", carrier, strings.Join(at, ", ")), nil
}

// outstandingOwner names whose live orders an origin subtracted, for the
// sentence a person reads.
func outstandingOwner(o ReplenishOrigin) string {
	if o == ReplenishBySideCycle {
		return "this part"
	}
	return "this demand"
}

// ReplenishLoader decides and creates a loader's replenishment orders, in this
// order: size the ask (the threshold origin from the reading, whole carriers,
// a negative reading sized from zero; a person's ask or a release's full-in
// as asked); subtract what is already coming (subtracted); resolve the windows
// and bound the ask by them, want = min(sizing, free windows); check each
// window at decision time and skip the blocked ones by name. One order per
// window: a window holds one physical carrier. The capacity check alone cannot
// see an order created but not yet sourced (it counts claimed bins), so the
// subtraction stops a dry market being asked again every pass. Nothing to do
// is a result with a reason, not an error.
// PIN: TestReplenishLoader_DoesNotReAskForWhatThisDemandAlreadyOrdered
func (d *Dispatcher) ReplenishLoader(req ReplenishRequest, cfg LoaderReplenishConfig) (ReplenishResult, error) {
	res := ReplenishResult{HeldBy: map[string]string{}}

	// A loader with no identity has no configuration to decide from. Legacy
	// bindings carry no loader id, and a request built from one would silently
	// resolve against an empty config and create nothing while looking like it
	// tried.
	if req.LoaderID <= 0 {
		res.Skipped = "request names no loader (a legacy binding with no loader id); nothing to replenish against"
		return res, nil
	}

	// The origin and the pull are stated, never inferred: an operator-driven
	// loader's refusal below is the threshold origin's alone, and inferring the
	// origin from Want once let "a person asked" and "no automatic asks" read as
	// one test.
	switch req.Origin {
	case ReplenishByThreshold, ReplenishByOperator, ReplenishBySideCycle:
	default:
		res.Skipped = fmt.Sprintf("request states no origin (%q); threshold, operator or side_cycle", req.Origin)
		return res, nil
	}
	intent, ok := carrierPullIntent(req.OrderType)
	if !ok {
		res.Skipped = fmt.Sprintf("a loader takes empties or fulls, not %q", req.OrderType)
		return res, nil
	}

	// An operator-driven loader is not replenished by threshold: a produce loader
	// set to operator replenishment can keep a leftover threshold, and the monitor
	// fires at it. A person's ask and a release's full-in are answered (Core
	// stores every unloader as operator-driven, and the full-in is an automatic
	// ask a person's loader still takes).
	if cfg.Replenishment == loaders.ReplenishmentOperator && req.Origin == ReplenishByThreshold {
		res.Skipped = "loader is operator-driven: a person stages it, so no carriers are ordered automatically"
		d.dbg("loader_replenish loader=%d payload=%s: operator-driven, not replenishing", req.LoaderID, req.PayloadCode)
		return res, nil
	}

	// A loader nobody retrieves for. Blank source is a real, supported
	// configuration — the loader is fed by hand — and creating a carrier pull for
	// it would send a robot to fetch from nowhere. A source the ask names
	// (SourceNode) is where its carriers come from instead, and an ask that
	// has Core search the plant (AnySource) is made with none.
	if req.SourceNode == "" && !req.AnySource {
		req.SourceNode = cfg.InboundSource
	}
	if req.SourceNode == "" && !req.AnySource {
		res.Skipped = "loader has no inbound source: it is fed directly, so Shingo pulls no carriers for it"
		return res, nil
	}

	want := req.Want
	if req.Origin == ReplenishByThreshold {
		var outcome SizingOutcome
		var detail string
		want, outcome, detail = BinsToReachThreshold(req.Threshold, req.CurrentUOP, req.PerBinCapacity)
		if outcome != SizingOK {
			res.Skipped = detail
			d.dbg("loader_replenish loader=%d payload=%s outcome=%s: %s", req.LoaderID, req.PayloadCode, outcome, detail)
			return res, nil
		}
	} else if want <= 0 {
		res.Skipped = fmt.Sprintf("the %s ask names no carriers", req.Origin)
		return res, nil
	}
	if req.Origin == ReplenishBySideCycle && len(req.Payloads) == 0 {
		res.Skipped = "a release's full-in names no part"
		return res, nil
	}
	res.Want = want

	// One decision at a time per loader: what is coming is read, the windows
	// chosen and the orders inserted under the loader's lock, so a second ask
	// reads the first one's orders (TestPortedBudget_OneDecisionAtATimePerLoader).
	// The acquires run after the lock is let go, by a panic too: each takes the
	// scan lock and may dispatch, and the next decision counts the rows.
	// PIN: TestReplenishLoader_APanicLetsTheLoaderGo
	err := func() error {
		mu := d.loaderLock(req.LoaderID)
		mu.Lock()
		defer mu.Unlock()
		if req.Origin == ReplenishBySideCycle {
			return d.replenishPartsLocked(req, cfg, intent, want, &res)
		}
		return d.replenishLocked(req, cfg, intent, want, &res)
	}()
	for _, o := range res.Created {
		d.AcquireStanding(o.ID)
	}
	return res, err
}

// loaderLock is one loader's decision lock (ReplenishLoader, DrainLoader),
// made on first use; its rank is lockorder.LoaderBudget.
func (d *Dispatcher) loaderLock(loaderID int64) *lockcheck.Mutex[lockorder.LoaderBudget] {
	m, _ := d.loaderLocks.LoadOrStore(loaderID, &lockcheck.Mutex[lockorder.LoaderBudget]{})
	return m.(*lockcheck.Mutex[lockorder.LoaderBudget])
}

// deliveryInput is the delivery-target question for req's part at cfg's loader.
func deliveryInput(req ReplenishRequest, cfg LoaderReplenishConfig) loaders.DeliveryTargetsInput {
	return loaders.DeliveryTargetsInput{
		Layout:        cfg.Layout,
		FunnelWindows: cfg.FunnelWindows,
		Homes:         cfg.Homes,
		NodeNames:     cfg.NodeNames,
		Payloads:      cfg.Payloads,
		Member:        req.MemberNode,
		PayloadCode:   req.PayloadCode,
	}
}

// replenishPartsLocked is a side-cycle ask's parts, decided one after another
// with the loader's lock held: each part is replenishLocked for that part, so
// it subtracts its own live fulls, stops for a full of it standing, and sees
// the windows the parts before it took. Its outcome is res.Parts.
//
// ONCE NO WINDOW IS FREE, NOTHING MORE IS READ. A part whose window choice
// leaves every one of its target windows taken (held, or given an order) tells
// every later part with the same targets its answer: held, by the same
// causes, with no statement. At a one-window unloader offered twenty parts
// that is one part's reads and nineteen answered from it.
func (d *Dispatcher) replenishPartsLocked(req ReplenishRequest, cfg LoaderReplenishConfig, intent string, want int, res *ReplenishResult) error {
	full := map[string]map[string]string{} // a target set none of which is free -> each window's cause
	for _, p := range req.Payloads {
		one := req
		one.PayloadCode = p
		targets, _ := loaders.DeliveryTargets(deliveryInput(one, cfg))
		names := make([]string, len(targets))
		for i, t := range targets {
			names[i] = t.NodeName
		}
		key := strings.Join(names, "|")
		if held, ok := full[key]; ok && len(names) > 0 {
			res.Parts = append(res.Parts, ReplenishPart{PayloadCode: p, HeldBy: maps.Clone(held)})
			continue
		}
		part := ReplenishResult{HeldBy: map[string]string{}}
		err := d.replenishLocked(one, cfg, intent, want, &part)
		res.Parts = append(res.Parts, ReplenishPart{PayloadCode: p, Created: part.Created, HeldBy: part.HeldBy, Skipped: part.Skipped})
		res.Created = append(res.Created, part.Created...)
		if part.Unread != nil {
			res.Unread = part.Unread
		}
		if err != nil {
			return err
		}
		// A window a part's ask was issued at is held by that ask's row (it holds
		// its window from its issue), so a later part's choice would name it
		// reserved.
		taken := maps.Clone(part.HeldBy)
		for _, o := range part.Created {
			taken[o.DeliveryNode] = "window-reserved"
		}
		free := false
		for _, n := range names {
			if _, ok := taken[n]; !ok {
				free = true
				break
			}
		}
		if !free && part.Skipped == "" {
			full[key] = taken
		}
	}
	return nil
}

// replenishLocked is ReplenishLoader's subtraction, window choice and inserts
// for one part, with the loader's lock held. It fills res and returns a
// write's error.
func (d *Dispatcher) replenishLocked(req ReplenishRequest, cfg LoaderReplenishConfig, intent string, want int, res *ReplenishResult) error {
	in := deliveryInput(req, cfg)

	if req.Act != "" {
		made, err := d.db.OrdersMadeForAct(coreAskPrefix(intent), req.Act, want)
		if err != nil {
			res.Skipped, res.Unread = "could not read what was ordered for this press; not adding to it", err
			return nil
		}
		// Core may have stopped before it sent the station one it had made.
		for _, o := range made {
			d.projectCoreAsk(o)
		}
		res.Created = append(res.Created, made...)
		if want -= len(made); want == 0 {
			return nil
		}
		req.Want = want
	}

	// What is already coming, subtracted from what this ask is about to ask for:
	// each origin's own question (subtracted).
	outstanding, skip, unread := d.subtracted(req, cfg, in, intent)
	if skip != "" {
		res.Skipped, res.Unread = skip, unread
		return nil
	}
	if remaining := want - outstanding; remaining < want {
		if remaining <= 0 {
			res.Skipped = fmt.Sprintf("%s already has %d carrier(s) outstanding for a need of %d; nothing more to order until they land or die",
				outstandingOwner(req.Origin), outstanding, want)
			d.dbg("loader_replenish loader=%d payload=%s: want=%d already-outstanding=%d — nothing to add",
				req.LoaderID, req.PayloadCode, want, outstanding)
			return nil
		}
		want = remaining
	}

	if NegativeCurrentUOP(req.CurrentUOP) {
		// Logged, not suppressed. A negative total means material moved off the
		// books, which is exactly when the loop needs stock — but the number that
		// produced this ask is known-bad and the record should say so.
		d.dbg("loader_replenish loader=%d payload=%s currentUOP=%d is negative — sized the gap from 0 (ledger is off the books; ordering continues)",
			req.LoaderID, req.PayloadCode, req.CurrentUOP)
	}

	// The window choice is the planner's (plan.LoaderWindows): the delivery
	// targets, each gated at decision time by the capacity verdict and by
	// whether this ask's intent is already asked for there, up to the ask. See it
	// for why the target list is the bound and why the open ask is counted from
	// any origin.
	w := d.pure.LoaderWindows(in, want, intent)
	if w.Targets == 0 || w.Budget <= 0 {
		res.Skipped = fmt.Sprintf("loader %d has no delivery target for payload %q", req.LoaderID, req.PayloadCode)
		d.dbg("loader_replenish loader=%d payload=%s: no target", req.LoaderID, req.PayloadCode)
		return nil
	}
	res.HeldBy = w.HeldBy
	for node, err := range w.ReadErrs {
		d.dbg("loader_replenish loader=%d payload=%s window=%s: could not be read: %v",
			req.LoaderID, req.PayloadCode, node, err)
		res.Unread = fmt.Errorf("read window %s: %w", node, err)
	}
	for _, t := range w.Chosen {
		order, err := d.admitReplenishOrder(req, t, intent, len(res.Created)+1)
		if errors.Is(err, ErrWindowTaken) {
			// A WINDOW LOST SINCE THE CHOICE READ IT FREE is no order (the ask
			// holds its window from its issue, and the issue was refused with
			// nothing written): it is held as the choice would now hold it, and
			// the loop asks at its next window.
			res.HeldBy[t.NodeName] = "window-reserved"
			continue
		}
		if err != nil {
			// Stop rather than press on. A failure here is a write failure or a
			// refused reference, and the windows after this one would fail the same
			// way; returning what was created keeps the caller's picture true.
			d.dbg("loader_replenish loader=%d payload=%s window=%s: %v", req.LoaderID, req.PayloadCode, t.NodeName, err)
			return err
		}
		res.Created = append(res.Created, order)
	}
	if req.Origin == ReplenishByOperator && len(res.Created) == 0 {
		res.Skipped = heldWords(res.HeldBy)
	}

	// The decision record. want= is what the loop needed, targets= how many places
	// there were to put it, created= what was made, held= how many windows refused
	// one. A run where want greatly exceeds targets is the over-ordering shape
	// being correctly refused, and it should be visible as such rather than
	// looking like a loader that under-delivered.
	d.dbg("loader_replenish loader=%d payload=%s want=%d budget=%d targets=%d created=%d held=%d",
		req.LoaderID, req.PayloadCode, res.Want, w.Budget, w.Targets, len(res.Created), len(res.HeldBy))
	return nil
}

// heldWords says why no window could take the bin a person asked for: what
// stands at or is coming to each.
func heldWords(held map[string]string) string {
	words := make([]string, 0, len(held))
	for _, node := range slices.Sorted(maps.Keys(held)) {
		switch held[node] {
		case string(plan.CauseDropoffOccupied):
			words = append(words, "a bin stands at "+node)
		case string(plan.CauseDropoffInflight), "window-reserved", "window-order-open":
			words = append(words, "a bin is coming to "+node)
		default:
			words = append(words, "could not look at "+node)
		}
	}
	return strings.Join(words, "; ")
}

// admitReplenishOrder builds and admits one carrier pull through
// AdmitCoreAsk, the admission body wire-originated orders go through, so a
// Core-originated order gets the same reference checks, synthetic-destination
// resolution and insert rather than a second writer. n is which of the ask's
// orders it is, from 1.
func (d *Dispatcher) admitReplenishOrder(req ReplenishRequest, t loaders.Target, intent string, n int) (*orders.Order, error) {
	prefix, name := coreAskPrefix(intent), ""
	if req.Act != "" {
		name = orders.ActOrderUUID(prefix, req.Act, n)
	}
	order, err := d.AdmitCoreAsk(CoreAskSpec{
		UUIDPrefix:      prefix,
		UUID:            name,
		OrderType:       req.OrderType,
		StationID:       req.StationID,
		SourceNode:      req.SourceNode,
		DeliveryNode:    t.NodeName,
		PayloadCode:     req.PayloadCode,
		OriginID:        req.OriginID,
		OriginClass:     req.OriginClass,
		SkipAutoConfirm: req.SkipAutoConfirm,
	})
	if err != nil {
		return nil, fmt.Errorf("admit replenishment for loader %d at %s: %w", req.LoaderID, t.NodeName, err)
	}
	return order, nil
}

// coreAskPrefix marks a loader ask's orders (CoreAskSpec.UUIDPrefix), an empty's
// or a full's.
func coreAskPrefix(intent string) string {
	if intent == SourceIntentFull {
		return "core-u1-"
	}
	return "core-l1-"
}

// CloseRequest commits what closes a person's request for carriers. Each of its
// orders had a transaction of its own, so there is none of theirs to close it in.
func (d *Dispatcher) CloseRequest(close func(*sql.Tx) error) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
	if err := close(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// CoreAskSpec is one Core-authored carrier pull: what differs between the two
// things Core asks for on its own initiative, the loader replenishment loop (a
// loader's empties, an unloader's fulls) and the kanban level keeper (empties).
// The order shape, the admit, the projection and the origin-class rule are
// AdmitCoreAsk's, one body for both.
type CoreAskSpec struct {
	// UUIDPrefix marks where the order came from, readably, without a join.
	// Edge-authored UUIDs are bare; Core's say so at a glance and in a log line.
	// "core-l1-" is the loader loop's empty, "core-u1-" its full (a release's
	// full-in), "core-mnt-" the level keeper. A new uuid follows it.
	UUIDPrefix string
	// UUID, where set, is the order's whole uuid instead (orders.ActOrderUUID).
	UUID string
	// OrderType is the pull: OrderTypeRetrieveEmpty or OrderTypeRetrieve. The
	// order's type, its sourcing intent, its received event and its projection
	// derive from it. Stated: a spec without one is refused.
	OrderType  protocol.OrderType
	StationID  string
	SourceNode string
	// DeliveryNode is the window the ask chose: a loader's window (the loop's
	// choice, plan.LoaderWindows) or the slot the keeper pre-resolved
	// (plan.KanbanSlot). The ask holds it from its issue (Need.Window); a
	// window another order holds refuses the ask (ErrWindowTaken), and each
	// caller goes on to its next window.
	DeliveryNode string
	// PayloadDesc is the human line on the Edge board card. The station's row
	// for a Core empty is projected without a payload code (AdmitCoreAsk), which
	// leaves the card with nothing to render — this is what it renders instead
	// ("empty 45x58x32").
	PayloadDesc string
	// PayloadCode is the part a loader's ask is for, written on Core's row in
	// the issue's INSERT. For a full it is the part the finder looks for. The
	// empty carrier is generic, but the order is the loader's demand for this
	// part: the lead-time readers (AvgL1QueueSeconds)
	// select on it, and the finder takes the carrier types the part may ride
	// from it. In the INSERT, not a write after it: a scanner pass outside the
	// door can read the row between the two and see a payload-less ask. Blank
	// for the level keeper, whose ask is for a carrier type, not a part.
	PayloadCode string
	OriginID    string
	OriginClass string
	// SkipAutoConfirm keeps the stuck-delivered sweep off the order
	// (Need.SkipAutoConfirm): a loader ask's carrier a person confirms.
	SkipAutoConfirm bool
}

// AdmitCoreAsk builds and admits one Core-authored carrier pull.
//
// It goes through admission, the same body wire-originated orders go through,
// and is issued through the one issue — so a Core-originated order gets the same
// reference checks, the same synthetic-destination resolution, and the same
// insert — holding its window from that issue (spec.DeliveryNode). A refused
// issue is no order: the error wraps ErrWindowTaken and nothing was written.
func (d *Dispatcher) AdmitCoreAsk(spec CoreAskSpec) (*orders.Order, error) {
	intent, ok := carrierPullIntent(spec.OrderType)
	if !ok {
		return nil, fmt.Errorf("a Core ask is an empty or a full pull, not %q", spec.OrderType)
	}
	order := &orders.Order{
		EdgeUUID:     cmp.Or(spec.UUID, spec.UUIDPrefix+uuid.New().String()),
		StationUID:   spec.StationID,
		OrderType:    spec.OrderType,
		Status:       StatusPending,
		Quantity:     1,
		SourceNode:   spec.SourceNode,
		DeliveryNode: spec.DeliveryNode,
		// No payload code on the admitted struct: admission would read the
		// payload catalog for it (checkOrderRefs), and the part is Core's own
		// configuration, not a sender's claim to check. It goes in the issue's
		// Need below, so the INSERT writes it.
		PayloadCode:  "",
		PayloadDesc:  spec.PayloadDesc,
		SourceIntent: intent,
		// Origin attaches locally. Unlike the wire path there is no sender's claim
		// to classify: Core opened this episode and knows what it is.
		OriginID:    spec.OriginID,
		OriginClass: spec.OriginClass,
	}
	// Origin class, stated rather than defaulted: an order carrying an episode id
	// is attached, and blank would stamp every Core ask an orphan. A caller that
	// supplies neither is unattributed, and orphan is the honest reading.
	if order.OriginClass == "" {
		if order.OriginID != "" {
			order.OriginClass = protocol.OriginClassAttached
		} else {
			order.OriginClass = protocol.OriginClassOrphan
		}
	}
	// Issued after admission's checks, holding its window (Need.Window) as a
	// pending slot row in the issue's transaction: a window another order holds
	// refuses the ask with nothing written (ErrWindowTaken). No pick rides the
	// row; the scanner picks the carrier.
	if lerr := d.lifecycle.admit(order, nil, func() error {
		window, err := d.db.GetNodeByDotName(order.DeliveryNode)
		if err != nil {
			return fmt.Errorf("read the ask's window %q: %w", order.DeliveryNode, err)
		}
		_, err = d.lifecycle.issue(order, Need{
			Type:            spec.OrderType,
			Station:         order.StationUID,
			RequestedBy:     order.RequestedBy,
			Ref:             order.EdgeUUID,
			Quantity:        order.Quantity,
			Desc:            order.PayloadDesc,
			PayloadCode:     spec.PayloadCode,
			OriginID:        order.OriginID,
			OriginClass:     order.OriginClass,
			SkipAutoConfirm: spec.SkipAutoConfirm,
			StationKnows:    true,
			Source:          order.SourceNode,
			Window:          window,
		}, plan.Plan{})
		return err
	}); lerr != nil {
		if lerr.Err != nil {
			return nil, lerr.Err
		}
		return nil, fmt.Errorf("%s: %s", lerr.Code, lerr.Detail)
	}
	// Received at its issue, as an Edge request is (CreateInboundOrder), with
	// Core's own values, so a watched window shows the ask inbound while it
	// queues. PIN: TestPinCoreAsk_TheAskIsReceivedAtBirth
	d.emitter.EmitOrderReceived(order.ID, order.EdgeUUID, order.Requester(), spec.OrderType, spec.PayloadCode, order.DeliveryNode)
	d.projectCoreAsk(order)
	return order, nil
}

// projectCoreAsk sends a Core ask's row to its station, because nobody on the
// Edge asked for this order. An empty is projected generic (the part is Core's
// bookkeeping until the loader fills it); a full carries its part, as the Edge's
// own full-in row does.
func (d *Dispatcher) projectCoreAsk(order *orders.Order) {
	projected := *order
	if SourcesEmpty(order.SourceIntent) {
		projected.PayloadCode = ""
	}
	d.lifecycle.projectOrder(&projected)
}
