// loader_service.go — CRUD for the Core-owned bin_loaders aggregate (loader
// refactor: Core authors loader config; the Nodes-page Create-Loader UI and the
// per-payload UOP-threshold editors call this). Every mutating call re-derives
// demand_registry from the aggregate and fires the threshold monitor, so a
// config edit engages immediately; the Edge takes the new LoaderInfos with the
// node list, which Core re-sends when the nodes digest it quotes changes.

package service

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"shingo/protocol"
	"strings"

	"shingocore/domain"
	"shingocore/store"
	"shingocore/store/demands"
	"shingocore/store/inventory"
	"shingocore/store/loaders"
)

// ThresholdNotifier is the monitor hook the service fires after a re-derive.
// engine.ThresholdMonitor satisfies it; declared here so service does not import
// engine (which would be a cycle).
type ThresholdNotifier interface {
	OnThresholdChanges(changes []demands.RegistryChange)
}

// ErrConsumeThreshold refuses a consume loader set to threshold replenishment.
//
// The combination is storable (the CHECK constraint on replenishment is
// role-blind), and its thresholds would mean nothing. Core derives them into
// demand_registry and would fire retrieve orders at the loader, but all three
// loader-resolution tiers on the threshold path ask for the produce role, so a
// consume loader is never resolved. The Edge drains a consume loader whatever
// its stored replenishment, so the loader drains like any other while the
// thresholds it shows are acted on by nothing. The existing misconfiguration
// warning stays silent, because that one only catches threshold mode with no
// threshold VALUE, and this loader has values.
//
// Refusing it at the door keeps a setting off the page that nothing reads. A
// consume threshold mode may exist one day (the drain is a replenishment problem
// too), and when it does, this error is what a reader will grep to find every
// place that has to change.
var ErrConsumeThreshold = errors.New("an unloader cannot be threshold-driven: consume loaders drain, and nothing acts on a consume threshold")

// checkReplenishment rejects the one role/replenishment pair that is storable
// but inert. Shared by Create and Update so a loader cannot be edited into a
// shape it could not have been created in.
func checkReplenishment(role, replenishment string) error {
	if role == loaders.RoleConsume && replenishment == loaders.ReplenishmentThreshold {
		return ErrConsumeThreshold
	}
	return nil
}

// ErrAcceptPartialsProduce refuses accept_partials on a produce loader. The
// setting relaxes the drain-window rule, which exists only for consume loaders;
// on a produce loader it would be stored, shown, and do nothing.
var ErrAcceptPartialsProduce = errors.New("only an unloader can accept partial carriers: the full-carrier rule it relaxes applies to consume loaders only")

// ErrAcceptPartialsPartialHome refuses accept_partials on a loader whose windows
// are a produce claim's partial home. The home holds unfinished carriers to be
// called back and finished; accept_partials would have the same windows unload
// them. The two cannot both hold, so the setting is refused rather than one
// quietly winning.
var ErrAcceptPartialsPartialHome = errors.New("this loader's windows are a partial home: a claim keeps unfinished carriers there to finish them, so its windows cannot also take partials to unload")

// ErrAutoPushProduce refuses auto_push on a produce loader. It re-pulls an
// unloader's next full when a window frees; a produce loader pulls no fulls, so
// it would be stored, shown, and do nothing.
var ErrAutoPushProduce = errors.New("only an unloader can re-pull its next full: a produce loader pulls no fulls")

// LoaderService wraps the bin_loaders store CRUD with the demand re-derive.
type LoaderService struct {
	db       *store.DB
	notifier ThresholdNotifier
	// FeedDoors: every loader write goes through the plant-wide door after it
	// (rederive, SyncPairs): every station's node list carries the loaders.
	FeedDoors
}

// NewLoaderService constructs the service. notifier may be nil (re-derive still
// rewrites demand_registry; it just skips the immediate monitor nudge).
func NewLoaderService(db *store.DB, notifier ThresholdNotifier) *LoaderService {
	return &LoaderService{db: db, notifier: notifier}
}

// ── Reads (no re-derive) ──────────────────────────────────────────────

func (s *LoaderService) List() ([]loaders.Loader, error) { return s.db.ListLoaders() }
func (s *LoaderService) Get(id int64) (*loaders.Loader, error) {
	return s.db.GetLoader(id)
}
func (s *LoaderService) Payloads(loaderID int64) ([]loaders.Payload, error) {
	return s.db.ListLoaderPayloads(loaderID)
}
func (s *LoaderService) Homes(loaderID int64) ([]loaders.Home, error) {
	return s.db.ListLoaderHomes(loaderID)
}

// PayloadsOrHomes is a loader's part list: its configured payloads, or for a
// dedicated loader with none, the payload codes pinned on its homes, once each
// (the pinned home is the binding).
func (s *LoaderService) PayloadsOrHomes(loaderID int64) ([]loaders.Payload, error) {
	payloads, err := s.Payloads(loaderID)
	if err != nil || len(payloads) > 0 {
		return payloads, err
	}
	homes, err := s.Homes(loaderID)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, hm := range homes {
		if hm.PayloadCode != "" && !seen[hm.PayloadCode] {
			seen[hm.PayloadCode] = true
			payloads = append(payloads, loaders.Payload{LoaderID: loaderID, PayloadCode: hm.PayloadCode})
		}
	}
	return payloads, nil
}

// Quotas is how many carriers of each type the loader wants on hand.
func (s *LoaderService) Quotas(loaderID int64) ([]loaders.Quota, error) {
	return s.db.ListLoaderQuotas(loaderID)
}

// WindowBinTypes is what each window can physically take, keyed by position
// node id: its node's Allowed Bin Types as dispatch reads them
// (GetEffectiveBinTypes, a group child's inherited list included), the
// window's one carrier list (owner, sixth answers item 5, 2026-11-28). A window
// absent from the map takes anything. One read a window.
func (s *LoaderService) WindowBinTypes(loaderID int64) (map[int64][]string, error) {
	homes, err := s.db.ListLoaderHomes(loaderID)
	if err != nil {
		return nil, err
	}
	out := map[int64][]string{}
	for _, h := range homes {
		bts, err := s.db.GetEffectiveBinTypes(h.PositionNodeID)
		if err != nil {
			return nil, fmt.Errorf("window %d's Allowed Bin Types: %w", h.PositionNodeID, err)
		}
		for _, bt := range bts {
			out[h.PositionNodeID] = append(out[h.PositionNodeID], bt.Code)
		}
	}
	return out, nil
}

// ── Writes (re-derive after each) ─────────────────────────────────────

// Create persists a new loader and re-derives. Takes primitives (not a store
// type) so www handlers can call it without importing the store. Empty layout
// defaults to shared_window; empty replenishment defaults role-aware
// (produce→threshold, consume→operator). The loader's identity is the surrogate
// id returned here; member nodes are dragged in afterward. Returns the new id.
//
// funnelWindows is accepted here because the KIND of loader is a property of
// the loader, not of its members — the same way layout is, which create has
// always taken. The form asks it first, as the question that decides which
// other questions appear, so a create that dropped it contradicted the screen
// that sent it.
func (s *LoaderService) Create(name, role, layout, replenishment, outboundDest, inboundSource string, funnelWindows bool) (int64, error) {
	return s.CreateLoader(LoaderCreate{
		Name: name, Role: role, Layout: layout, Replenishment: replenishment,
		OutboundDest: outboundDest, InboundSource: inboundSource, FunnelWindows: funnelWindows,
	})
}

// LoaderCreate is CreateLoader's argument: everything a loader can be set up
// with, so the form asks each question once, at create, instead of creating
// the loader and then editing it to reach the rest.
type LoaderCreate struct {
	Name           string
	Role           string
	Layout         string
	Replenishment  string
	OutboundDest   string
	InboundSource  string
	FunnelWindows  bool
	AcceptPartials bool
	AutoPush       bool
	// FedDirectly: fed straight from a process, not from an inbound source.
	// When set, InboundSource is stored blank whatever was sent.
	FedDirectly bool
	// PulledDirectly: the carriers this loader finishes are pulled straight off
	// its windows by the process. When set, OutboundDest is stored blank
	// whatever was sent.
	PulledDirectly bool
	// Drains: the part-less carrier states an unloader drains from its inbound
	// source beside its fulls (loaders.DrainStates), refused where a box cannot
	// hold (checkDrains). Absent drains nothing.
	Drains []protocol.CarrierState
}

// CreateLoader is Create with the settings Update takes, refused on the same
// terms.
func (s *LoaderService) CreateLoader(in LoaderCreate) (int64, error) {
	layout, replenishment := in.Layout, in.Replenishment
	if layout == "" {
		layout = loaders.LayoutSharedWindow
	}
	if replenishment == "" {
		// Role-aware default: a produce loader is threshold-driven (UOP threshold replenishment
		// autoreorder); a consume loader (unloader) is always operator (the
		// window-queue drain — no consume threshold mode today).
		if in.Role == loaders.RoleConsume {
			replenishment = loaders.ReplenishmentOperator
		} else {
			replenishment = loaders.ReplenishmentThreshold
		}
	}
	if err := checkReplenishment(in.Role, replenishment); err != nil {
		return 0, err
	}
	if in.AcceptPartials && in.Role != loaders.RoleConsume {
		return 0, ErrAcceptPartialsProduce
	}
	if in.AutoPush && in.Role != loaders.RoleConsume {
		return 0, ErrAutoPushProduce
	}
	inbound := in.InboundSource
	if in.FedDirectly {
		inbound = ""
	}
	if err := s.checkInboundSource(inbound); err != nil {
		return 0, err
	}
	if err := s.checkFlowEndpoints(in.Role, inbound, in.OutboundDest); err != nil {
		return 0, err
	}
	drains, err := loaders.NewDrainStates(in.Drains)
	if err != nil {
		return 0, err
	}
	hidesIdle, showsAll := boardDefaults(replenishment)
	l := loaders.Loader{
		Name: in.Name, Role: in.Role, Layout: layout,
		Replenishment: replenishment, OutboundDest: in.OutboundDest,
		InboundSource: inbound, FunnelWindows: in.FunnelWindows,
		AcceptPartials: in.AcceptPartials, AutoPush: in.AutoPush, FedDirectly: in.FedDirectly,
		PulledDirectly: in.PulledDirectly,
		BoardHidesIdle: hidesIdle, BoardShowsAllParts: showsAll,
		Drains: drains,
	}
	if err := s.checkDrains(&l); err != nil {
		return 0, err
	}
	if _, err := s.plainGroupName(nil, in.Name); err != nil {
		return 0, err
	}
	id, err := s.db.CreateLoader(l)
	if err != nil {
		return 0, err
	}
	// A new loader's group is made with it (R288), empty until its positions
	// are added (loader_group.go). One whose group cannot be made is archived.
	l.ID = id
	if _, _, err := s.keepGroup(&l, loaderPair{}, makeAlways); err != nil {
		if derr := s.db.DeleteLoader(id); derr != nil {
			log.Printf("loader_service: loader %q: its group failed and it could not be archived: %v", in.Name, derr)
		}
		return 0, err
	}
	s.rederive()
	return id, nil
}

// boardDefaults is a new station's board settings: what the board did before
// they were settings, when both followed replenishment (v157 backfilled the
// same rule). A threshold station hides its idle cards and lists only what a
// running style needs; an operator-ordered one shows every card and every part.
func boardDefaults(replenishment string) (hidesIdle, showsAllParts bool) {
	return replenishment == loaders.ReplenishmentThreshold, replenishment == loaders.ReplenishmentOperator
}

// Update changes a loader's editable fields and re-derives. role + the surrogate id
// are the identity and stay fixed; layout/replenishment default to
// the current value when blank. The flow endpoints (inbound/outbound) are
// passed through verbatim.
//
// funnelWindows is settable at Create as well as here. It used to be editable
// only on this path, on the reasoning that a loader is created before its
// windows are dragged in, so at creation there was nothing to funnel. That held
// while the control was a checkbox on a form about members. It stopped holding
// when the kind became the form's first question — the operator now answers it
// before anything else, and a create that ignored the answer silently produced
// a spread loader and then re-rendered the form showing it.
// LoaderUpdate is Update's argument. A struct rather than a parameter list
// because the list had reached two trailing booleans, where a call site says
// `..., true, false)` and only the signature knows which is which.
type LoaderUpdate struct {
	ID            int64
	Name          string
	Layout        string
	Replenishment string
	OutboundDest  string
	InboundSource string
	FunnelWindows bool
	// AcceptPartials: an unloader may be fed partly drained carriers. Consume
	// only; set on a saved loader.
	AcceptPartials bool
	// AutoPush: an unloader re-pulls its next full when a window frees. Consume
	// only; set on a saved loader, like AcceptPartials.
	AutoPush bool
	// FedDirectly: fed straight from a process. When set, InboundSource is
	// stored blank whatever was sent.
	FedDirectly bool
	// PulledDirectly: the carriers this loader finishes are pulled straight off
	// its windows by the process. When set, OutboundDest is stored blank
	// whatever was sent. Any loader but a pair's stage 1
	// (ErrPulledDirectlyStageOne).
	PulledDirectly bool
	// BoardHidesIdle: the Edge board leaves off cards and homes with nothing
	// to do. Display only; any station.
	BoardHidesIdle bool
	// BoardShowsAllParts: the Edge board lists every part the station takes,
	// not only what a running style needs. Display only; any station.
	BoardShowsAllParts bool
	// NoClearPartials: Clear partials is off (loaders.Loader.NoClearPartials).
	// A full-row write like the rest: absent leaves the clear on.
	NoClearPartials bool
	// StationUID: the Edge that works the station, by its station uid
	// (loaders.Loader.StationUID). Trimmed; a newly picked uid must be an
	// enrolled Edge's (checkEdge). A full-row write like the rest: absent
	// picks no Edge.
	StationUID string
	// Drains: the part-less carrier states an unloader drains from its inbound
	// source (loaders.DrainStates). A full-row write like the rest: absent
	// drains nothing. Checked on every save that leaves a box on (checkDrains).
	Drains []protocol.CarrierState
}

// ErrUnknownEdge refuses a station's Edge pick naming a station uid Core holds
// no edge_registry row for. Wrapped with the uid: `no Edge with station uid "X"`.
var ErrUnknownEdge = errors.New("no Edge with station uid")

// checkEdge is the Edge uid a save stores: want, trimmed. Blank is valid and
// picks no Edge. A uid other than the one stored must be an enrolled Edge's
// (edge_registry.station_uid). The uid already stored is kept unchecked: the
// page sends it back with every other setting (a full-row write), so a station
// whose Edge has left the registry can still save the rest.
func (s *LoaderService) checkEdge(stored, want string) (string, error) {
	uid := strings.TrimSpace(want)
	if uid == "" || uid == stored {
		return uid, nil
	}
	if _, err := s.db.GetEdgeByUID(uid); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("%w %q", ErrUnknownEdge, uid)
		}
		return "", fmt.Errorf("read the Edge %q: %w", uid, err)
	}
	return uid, nil
}

// checkAcceptPartials refuses accept_partials where it cannot hold: a produce
// loader has no partly filled carriers to unload, and a loader whose windows
// are a partial home keeps them there to be finished.
func (s *LoaderService) checkAcceptPartials(cur *loaders.Loader, want bool) error {
	if !want {
		return nil
	}
	if cur.Role != loaders.RoleConsume {
		return ErrAcceptPartialsProduce
	}
	if cur.AcceptPartials {
		return nil
	}
	home, err := s.db.LoaderWindowIsPartialHome(cur.ID)
	if err != nil {
		return fmt.Errorf("read whether loader %d's windows are a partial home: %w", cur.ID, err)
	}
	if home {
		return ErrAcceptPartialsPartialHome
	}
	return nil
}

func (s *LoaderService) Update(in LoaderUpdate) error {
	id, name, layout, replenishment := in.ID, in.Name, in.Layout, in.Replenishment
	outboundDest, inboundSource, funnelWindows := in.OutboundDest, in.InboundSource, in.FunnelWindows
	cur, err := s.db.GetLoader(id)
	if err != nil {
		return err
	}
	if cur == nil {
		return fmt.Errorf("loader %d not found", id)
	}
	if layout == "" {
		layout = cur.Layout
	}
	if replenishment == "" {
		replenishment = cur.Replenishment
	}
	// cur.Role, not a parameter: role is the identity and Update never changes it,
	// so this checks the pair that will actually be stored.
	if err := checkReplenishment(cur.Role, replenishment); err != nil {
		return err
	}
	cur.Layout = layout
	cur.Replenishment = replenishment
	cur.OutboundDest = outboundDest
	if in.FedDirectly {
		inboundSource = ""
	}
	if err := s.checkInboundSource(inboundSource); err != nil {
		return err
	}
	if err := s.checkFlowEndpoints(cur.Role, inboundSource, outboundDest); err != nil {
		return err
	}
	cur.InboundSource = inboundSource
	cur.FedDirectly = in.FedDirectly
	if in.PulledDirectly && cur.SecondStageLoaderID != nil {
		return ErrPulledDirectlyStageOne
	}
	cur.PulledDirectly = in.PulledDirectly
	cur.FunnelWindows = funnelWindows
	if err := s.checkAcceptPartials(cur, in.AcceptPartials); err != nil {
		return err
	}
	cur.AcceptPartials = in.AcceptPartials
	if in.AutoPush && cur.Role != loaders.RoleConsume {
		return ErrAutoPushProduce
	}
	cur.AutoPush = in.AutoPush
	cur.BoardHidesIdle = in.BoardHidesIdle
	cur.BoardShowsAllParts = in.BoardShowsAllParts
	cur.NoClearPartials = in.NoClearPartials
	if cur.StationUID, err = s.checkEdge(cur.StationUID, in.StationUID); err != nil {
		return err
	}
	if cur.Drains, err = loaders.NewDrainStates(in.Drains); err != nil {
		return err
	}
	if err := s.checkDrains(cur); err != nil {
		return err
	}
	pair, err := s.pairFor(cur)
	if err != nil {
		return err
	}
	if err := s.checkSavedGroupNames(cur, name, pair); err != nil {
		return err
	}
	cur.Name = name
	if err := s.db.UpdateLoader(*cur); err != nil {
		return err
	}
	// The groups are found by the column, so a rename carries the same ones
	// (TestPairRename_KeepsItsGroup).
	if err := s.renameGroup(cur, pair); err != nil {
		return err
	}
	// The save makes the loader's group if it has none and needs one
	// (loader_group.go), from the positions that are free; one standing in
	// another group is left there and the page names it (R289, R290; LeftOut). Half of a pair: stage 1's destination is derived
	// from stage 2 (a stage-1 OutboundDest sent here is replaced), and a stage
	// 2's inbound source is what switches the pair between pull and direct.
	if err := s.keepGroups(cur, pair, makeIfNeeded); err != nil {
		return err
	}
	s.rederive()
	return nil
}

// checkSavedGroupNames refuses a save of cur under name, before anything is
// written, when a group it names could take no name some other node lacks
// (ErrGroupNameTaken): a renamed loader's group, a renamed pair's two, or the
// group a first save makes. A stage 2's name names no group.
func (s *LoaderService) checkSavedGroupNames(cur *loaders.Loader, name string, p loaderPair) error {
	one, two := p.one, p.two
	renamed := *cur
	renamed.Name = name
	if one == nil {
		_, err := s.plainGroupName(cur, name)
		return err
	}
	if one.ID != cur.ID {
		return s.checkGroupName(cur, stageGroupName(one, cur))
	}
	for _, stage := range []*loaders.Loader{one, two} {
		if err := s.checkGroupName(stage, stageGroupName(&renamed, stage)); err != nil {
			return err
		}
	}
	return nil
}

// Delete archives a loader and re-derives. The archive is a soft delete: the
// row stays for its history and ListLoaders stops returning it, and what it
// held (positions, parts, carrier mix) is released (loaders.DeleteLoader).
//
// THE LOADER'S GROUPS GO WITH IT (brief M eighth answers, orphans): each group
// Core keeps for it, found by its row's column, is dropped, which gives its
// positions back to the grid (nodes.DeleteGroup). A GROUP A CLAIM OR ANOTHER
// LIVE LOADER NAMES IS KEPT, and the delete refuses before anything is
// written, by the group delete's own rule (refuseNamedGroup, census F-24) with
// the loaders this delete archives counted as archived: a pair's stage 1
// sends to its stage 2's group, and that does not keep it. Before, a pair's
// delete dropped its groups through the store, past that rule, though claims
// named them (m-seat8's drift). Pin:
// TestApiDeleteLoader_ItsGroupGoesWithItUnlessSomethingNamesIt (www).
//
// A two-stage unloader is one unloader to the plant, so deleting either stage
// deletes the pair: a stage 2 left behind would sit on the page as an unloader
// nothing feeds, and a stage 1 left behind would send carts to nothing.
func (s *LoaderService) Delete(id int64) error {
	l, err := s.db.GetLoader(id)
	if err != nil {
		return err
	}
	if l == nil {
		return fmt.Errorf("loader %d not found", id)
	}
	p, err := s.pairFor(l)
	if err != nil {
		return err
	}
	going := []*loaders.Loader{l}
	if p.one != nil {
		going = []*loaders.Loader{p.one, p.two}
	}
	ids := make([]int64, 0, len(going))
	for _, g := range going {
		ids = append(ids, g.ID)
	}
	var groups []*domain.Node
	for _, g := range going {
		grp := s.groupOf(g)
		if grp == nil {
			continue
		}
		if err := refuseNamedGroup(s.db, grp, ids); err != nil {
			return fmt.Errorf("delete %s: %w", l.Name, err)
		}
		groups = append(groups, grp)
	}
	for _, grp := range groups {
		if err := s.db.DeleteNodeGroup(grp.ID); err != nil {
			return fmt.Errorf("drop the group %s of %s: %w", grp.Name, l.Name, err)
		}
	}
	for _, g := range going {
		if err := s.db.DeleteLoader(g.ID); err != nil {
			return fmt.Errorf("archive %s: %w", g.Name, err)
		}
	}
	s.rederive()
	return nil
}

// SetPayload assigns (or updates) a shared_window payload binding + threshold.
// (The bin-count floor is retired — replenishment is operator or UOP-threshold,
// never bin-count.) by says who set the threshold and how, for
// its audit row (recordThreshold); omitted, it is a manual change by "system".
func (s *LoaderService) SetPayload(loaderID int64, payloadCode string, uopThreshold int, by ...ThresholdBy) error {
	prior, err := s.db.ListLoaderPayloads(loaderID)
	if err != nil {
		return err
	}
	old := 0
	for _, p := range prior {
		if p.PayloadCode == payloadCode {
			old = p.UOPThreshold
		}
	}
	if err := s.db.UpsertLoaderPayload(loaders.Payload{
		LoaderID: loaderID, PayloadCode: payloadCode, UOPThreshold: uopThreshold,
	}); err != nil {
		return err
	}
	s.recordThreshold(inventory.ThresholdAuditPayload, loaderID, payloadCode, old, uopThreshold, by)
	s.rederive()
	return nil
}

// ThresholdBy says who set a UoP threshold and how: Source is
// ThresholdManual (typed) or ThresholdCalculated (the calculator's suggestion,
// applied as it stood).
type ThresholdBy struct {
	Actor  string
	Source string
}

// The two threshold sources an audit row records.
const (
	ThresholdManual     = "manual"
	ThresholdCalculated = "calculated"
)

// recordThreshold writes the one audit_log row a UoP threshold change leaves:
// entity loader_home (by position node) or loader_payload (by loader), action
// uop_threshold, values ThresholdAuditValues. Nothing is written when the
// value did not move. The /inventory page's provenance reads the latest one
// (inventory.LoopBindings). A failed write is logged, not returned: the
// threshold is saved and in force, and refusing the save over its history
// would leave the plant on the old value.
func (s *LoaderService) recordThreshold(entity string, entityID int64, payloadCode string, old, new int, by []ThresholdBy) {
	if old == new || payloadCode == "" {
		return
	}
	b := ThresholdBy{}
	if len(by) > 0 {
		b = by[0]
	}
	if b.Source != ThresholdCalculated {
		b.Source = ThresholdManual
	}
	if b.Actor == "" {
		b.Actor = "system"
	}
	ov, nv := ThresholdAuditValues(payloadCode, old, new, b.Source)
	if err := s.db.AppendAudit(entity, entityID, inventory.ThresholdAuditAction, ov, nv, b.Actor); err != nil {
		log.Printf("loader_service: threshold audit %s %d %s: %v", entity, entityID, payloadCode, err)
	}
}

// SetQuota declares how many carriers of one bin type a loader wants on hand.
// want=0 is meaningful ("none of this type"); RemoveQuota drops the line.
//
// The mix is INTENT and belongs to the loader. It is a preference, not a cap:
// never-2N still bounds how many carriers exist, and this only decides which
// type is fetched next inside that bound.
func (s *LoaderService) SetQuota(loaderID, binTypeID int64, want int) error {
	bt, err := s.db.GetBinType(binTypeID)
	if err != nil {
		return fmt.Errorf("carrier type %d: %w", binTypeID, err)
	}
	if bt.Bare {
		return fmt.Errorf("%w (%s)", ErrQuotaBare, bt.Code)
	}
	if err := s.db.UpsertLoaderQuota(loaders.Quota{
		LoaderID: loaderID, BinTypeID: binTypeID, Want: want,
	}); err != nil {
		return err
	}
	s.rederive()
	return nil
}

// RemoveQuota drops one line of a loader's declared mix. Dropping every line
// returns the loader to first-come-first-served, which is where it started.
func (s *LoaderService) RemoveQuota(loaderID, binTypeID int64) error {
	if err := s.db.RemoveLoaderQuota(loaderID, binTypeID); err != nil {
		return err
	}
	s.rederive()
	return nil
}

// ErrNotAWindowOf refuses a carrier list for a node that is no window of the
// loader the request names.
var ErrNotAWindowOf = errors.New("that node is not a window of this loader")

// SetWindowBinTypes replaces what ONE window can physically take, written as
// its node's Allowed Bin Types: the window's one carrier list, the list the
// nodes page shows and every reader asks (binresolver.CarrierAllowedAt; owner,
// sixth answers item 5, 2026-11-28). The types given are written as the nodes
// page's "Selected types only" writes them (bin_type_mode specific). None
// clears the node's own list and gives it the mode the nodes page's form gives
// a node with nothing of its own: inherit from its parent group, or any type
// when it stands in no group. Pin: www
// TestLoaderWindowBinTypes_ReadsAndWritesTheNodesAllowedBinTypes.
//
// Physical, so it belongs to the window rather than the loader — a slot either
// fits a carrier or it does not. When the floor is rebuilt somebody edits this;
// Shingo does not model why.
func (s *LoaderService) SetWindowBinTypes(loaderID, positionNodeID int64, binTypeIDs []int64) error {
	h, err := s.db.GetLoaderHomeByPositionNode(positionNodeID)
	if err != nil {
		return err
	}
	if h == nil || h.LoaderID != loaderID {
		return fmt.Errorf("%w (node %d, loader %d)", ErrNotAWindowOf, positionNodeID, loaderID)
	}
	n, err := s.db.GetNode(positionNodeID)
	if err != nil {
		return err
	}
	mode := "specific"
	if len(binTypeIDs) == 0 {
		mode = "all"
		if n.ParentID != nil {
			mode = "inherit"
		}
	}
	if err := s.db.SetNodeBinTypes(positionNodeID, binTypeIDs); err != nil {
		return err
	}
	if err := s.db.SetNodeProperty(positionNodeID, "bin_type_mode", mode); err != nil {
		return err
	}
	s.rederive()
	return nil
}

// SetHome assigns (or updates) a dedicated-position binding + threshold. A new
// position is appended at the end of the loader's order; re-setting an existing
// one preserves its place (the store ignores sort_order on conflict). payloadCode
// may be empty — the grid-drag drops a node first, then the operator assigns its
// payload via the inline picker. by is as on SetPayload.
func (s *LoaderService) SetHome(loaderID, positionNodeID int64, payloadCode, homeKind string, uopThreshold int, by ...ThresholdBy) error {
	// homeKind is the home/buffer discriminator; "" normalises to home in the store.
	// A BUFFER slot pins no payload (it holds whatever partial parks there), so a
	// payload sent alongside a buffer kind is dropped rather than trusted.
	switch homeKind {
	case "", loaders.HomeKindHome:
	case loaders.HomeKindBuffer:
		payloadCode = ""
	default:
		return fmt.Errorf("invalid home_kind %q (want %q or %q)", homeKind, loaders.HomeKindHome, loaders.HomeKindBuffer)
	}
	// A loader window/position must be a real physical slot — a node a bin can
	// actually sit in. Reject synthetic container nodes (a node group or a
	// lane) and missing nodes. Without this guard, assigning an empty
	// lane/group as a window yields a loader that dispatches into a location
	// with no slots ("synthetic node has no children") — the failure behind
	// the Springfield "lane 14" loader-window incident.
	node, err := s.db.GetNode(positionNodeID)
	if err != nil {
		return fmt.Errorf("loader window node %d not found: %w", positionNodeID, err)
	}
	if node.IsSynthetic {
		return fmt.Errorf("loader window must be a physical slot, not a %s container (%s)", node.NodeTypeCode, node.Name)
	}
	if err := s.checkPositionPayloads(loaderID, node); err != nil {
		return err
	}
	existing, err := s.db.ListLoaderHomes(loaderID)
	if err != nil {
		return err
	}
	isNew := true
	for _, h := range existing {
		if h.PositionNodeID == positionNodeID {
			isNew = false
		}
	}
	// A new position that stands in another group is refused where Core needs
	// it in the loader's own group (R289, R290); one that stands in no group
	// joins the group, which is made now if the loader has none (R287). A
	// re-set of a position the loader has (its part or threshold, the Inventory
	// page's too) makes no group.
	mk := keepOnly
	if isNew {
		if err := s.checkNewPosition(loaderID, node); err != nil {
			return err
		}
		if node.ParentID == nil {
			mk = makeIfNeeded
		}
	}
	if err := s.db.UpsertLoaderHome(loaders.Home{
		LoaderID: loaderID, PositionNodeID: positionNodeID, PayloadCode: payloadCode,
		Kind: homeKind, UOPThreshold: uopThreshold, SortOrder: len(existing),
	}); err != nil {
		return err
	}
	if err := s.keepLoaderGroups(loaderID, mk); err != nil {
		return fmt.Errorf("position %s: %w", node.Name, err)
	}
	old := 0
	for _, h := range existing {
		if h.PositionNodeID == positionNodeID && h.PayloadCode == payloadCode {
			old = h.UOPThreshold
		}
	}
	s.recordThreshold(inventory.ThresholdAuditHome, positionNodeID, payloadCode, old, uopThreshold, by)
	s.rederive()
	return nil
}

// ErrPositionHasNodePayloads refuses a dedicated loader position whose node
// restricts which parts it takes (node_payloads, its own or its group's).
var ErrPositionHasNodePayloads = errors.New("a dedicated loader's position takes the part pinned to it on the loader, " +
	"and this node already restricts which parts it takes")

// checkPositionPayloads refuses a node with a payload restriction as a
// position of a dedicated-positions loader. A POSITION'S PART IS ITS PIN, AND
// ONLY ITS PIN (bin_loader_homes.payload_code): the group pick asks a pinned
// member its part from the pin and reads no node_payloads for it
// (binresolver's payloadAllowedFor), so a restriction on the node would be a
// second answer to that question, read by some askers and not others. No
// loader position carries one at either plant (2026-11-29, the node trees),
// and no screen writes node_payloads (only seeddev does), so this is a door
// that should never refuse. A shared window's loader is not asked: its windows
// carry no pin. Pinned by TestLoaderService_SetHome_RefusesAPositionWithNodePayloads.
func (s *LoaderService) checkPositionPayloads(loaderID int64, node *domain.Node) error {
	l, err := s.db.GetLoader(loaderID)
	if err != nil {
		return err
	}
	if l == nil || l.Layout != loaders.LayoutDedicatedPositions {
		return nil
	}
	declared, err := s.db.GetEffectivePayloads(node.ID)
	if err != nil {
		return fmt.Errorf("read the payload restriction on %s: %w", node.Name, err)
	}
	if len(declared) == 0 {
		return nil
	}
	codes := make([]string, 0, len(declared))
	for _, p := range declared {
		codes = append(codes, p.Code)
	}
	return fmt.Errorf("%w: %s takes only %s. Clear that restriction on the node (or its group), then make it a position "+
		"and pin its part here", ErrPositionHasNodePayloads, node.Name, strings.Join(codes, ", "))
}

// RemoveHome clears a position from a loader; it leaves the loader's group too
// (a pair's window, its stage's).
func (s *LoaderService) RemoveHome(loaderID, positionNodeID int64) error {
	if err := s.db.RemoveLoaderHome(loaderID, positionNodeID); err != nil {
		return err
	}
	l, err := s.db.GetLoader(loaderID)
	if err != nil {
		return err
	}
	if l != nil {
		if err := s.leaveGroup(l, positionNodeID); err != nil {
			return err
		}
	}
	if err := s.keepLoaderGroups(loaderID, keepOnly); err != nil {
		return err
	}
	s.rederive()
	return nil
}

// checkNewPosition refuses node as a new position of loaderID when it stands
// in another group and Core keeps the loader's positions in its own
// (needsItsGroup: a dedicated loader's home or buffer, a pair's window stage 1
// sends carts into), in words that say what to do next
// (ErrWindowInAnotherGroup, R290). A node in no group, or in the loader's own
// group, is taken; so is a multi-window loader's window in a group the plant
// made, which stays there.
func (s *LoaderService) checkNewPosition(loaderID int64, node *domain.Node) error {
	if node.ParentID == nil {
		return nil
	}
	l, err := s.db.GetLoader(loaderID)
	if err != nil || l == nil {
		return err
	}
	if g := s.groupOf(l); g != nil && g.ID == *node.ParentID {
		return nil
	}
	p, err := s.pairFor(l)
	if err != nil || !needsItsGroup(l, p) {
		return err
	}
	parent, err := s.db.GetNode(*node.ParentID)
	if err != nil {
		return fmt.Errorf("read the group %s stands in: %w", node.Name, err)
	}
	return fmt.Errorf("%w (%s is in %s)", ErrWindowInAnotherGroup, node.Name, parent.Name)
}

// ReorderHomes rewrites the position order to match orderedNodeIDs (the
// grid-drag sequence).
func (s *LoaderService) ReorderHomes(loaderID int64, orderedNodeIDs []int64) error {
	if err := s.db.SetLoaderHomeOrder(loaderID, orderedNodeIDs); err != nil {
		return err
	}
	s.rederive()
	return nil
}

// RemovePayload drops a shared_window payload binding.
func (s *LoaderService) RemovePayload(loaderID int64, payloadCode string) error {
	if err := s.db.RemoveLoaderPayload(loaderID, payloadCode); err != nil {
		return err
	}
	s.rederive()
	return nil
}

// rederive rebuilds demand_registry from the aggregate for every station that
// could route this aggregate's demand, and nudges the threshold monitor. The
// target set is the UNION of stations already present in the registry AND every
// registered edge — keying only on existing registry rows can't bootstrap a
// station with zero rows yet, which is exactly what left a UI-authored loader
// with no demand routing until an edge reconnect/seed. Per-station scoping by
// node_stations is a documented refinement.
//
// DeriveDemandRegistry prints one line per station, a failure included, so a
// station that errors is skipped here without a second line. A refused
// derivation returns no changes, so the monitor is told nothing about it.
//
// Every loader write ends here, so this is also where it goes through the
// plant-wide change door: the node list carries every loader, its windows and
// the groups a two-stage pair makes.
func (s *LoaderService) rederive() {
	defer s.FeedsChangedPlantWide()
	stationSet := map[string]struct{}{}
	if stations, err := s.db.DemandRegistryStations(); err != nil {
		log.Printf("loader_service: rederive: list registry stations: %v", err)
	} else {
		for _, st := range stations {
			stationSet[st] = struct{}{}
		}
	}
	if edges, err := s.db.ListEdges(); err != nil {
		log.Printf("loader_service: rederive: list edges: %v", err)
	} else {
		for _, e := range edges {
			stationSet[e.StationUID] = struct{}{}
		}
	}
	for st := range stationSet {
		_, changes, err := s.db.DeriveDemandRegistry(st)
		if err != nil {
			continue
		}
		if s.notifier != nil && len(changes) > 0 {
			s.notifier.OnThresholdChanges(changes)
		}
	}
}

// ErrInboundSourceUnresolved is returned when a claim's inbound source names a
// node that does not exist.
var ErrInboundSourceUnresolved = errors.New("inbound source does not resolve to a node")

// ErrSourceIsALane is returned when a loader's inbound source or outbound
// destination names a LANE. Lines name node groups or loader positions, never
// lanes (owner, 2026-10-03): a need that names a lane searches that lane only,
// so anything placed in a sibling lane of the same group is invisible to it.
var ErrSourceIsALane = errors.New(protocol.MsgLaneIsNotASource)

// ErrFullsFromAKanban is returned when a CONSUME loader's inbound source
// (where its fulls come from) names a kanban. A kanban holds empties:
// the store resolver refuses a carrier holding a part there, so
// fulls could be pulled from it but never put back into it. And an unloader
// never drains one, so the sentence says so too: this is the one
// refusal, whatever the drain boxes say, and no second one is spelled for them.
// The Edge's claim save says the shared stem (protocol.MsgFullsFromAKanban)
// alone, because an Edge claim has no drain boxes.
var ErrFullsFromAKanban = errors.New(protocol.MsgFullsFromAKanban + ", and its drain boxes drain nothing from one")

// checkFlowEndpoints is the second half of the save-time check: not whether the
// endpoints exist (checkInboundSource) but whether they are the KIND of node a
// source can be. Two refusals, both about places a bin could be put and never
// found again:
//
//   - a LANE as the inbound source or the outbound destination (ErrSourceIsALane);
//   - a KANBAN as an unloader's inbound source (ErrFullsFromAKanban):
//     the empties-only store refusal (binresolver.ResolveStore) means a full of
//     the part can be retrieved from it but not returned to it.
//
// The kanban test is store.DeclaresLevel, the one the drain re-asks of the
// same source before it pulls (a level can be declared after the save).
//
// A blank endpoint is valid, as it is for checkInboundSource.
func (s *LoaderService) checkFlowEndpoints(role, inboundSource, outboundDest string) error {
	for _, name := range []string{inboundSource, outboundDest} {
		if name == "" {
			continue
		}
		n, err := s.db.GetNodeByDotName(name)
		if err != nil || n == nil {
			continue // existence is checkInboundSource's question
		}
		if n.NodeTypeCode == protocol.NodeClassLANE {
			return fmt.Errorf("%w: %q", ErrSourceIsALane, name)
		}
	}
	if role != loaders.RoleConsume || inboundSource == "" {
		return nil
	}
	n, err := s.db.GetNodeByDotName(inboundSource)
	if err != nil || n == nil {
		return nil
	}
	isKanban, err := s.db.DeclaresLevel(n.ID)
	if err != nil {
		return fmt.Errorf("read kanban levels of %s: %w", inboundSource, err)
	}
	if isKanban {
		return fmt.Errorf("%w: %q", ErrFullsFromAKanban, inboundSource)
	}
	return nil
}

// checkInboundSource resolve-checks a claim's inbound source at SAVE TIME.
// MG3-3.
//
// ── IT WAS AN UNCHECKED STRING ──────────────────────────────────────────────
//
// inbound_source is typed by an operator, stored verbatim, and read months later
// by the source finder — which resolves it, gets nothing, and falls through to
// whatever its tier gates allow. A typo therefore produced no error at save, no
// error at read, and a silent change of sourcing behaviour that nobody could
// connect to the edit that caused it.
//
// It matters more now than it did. A kanban is named by exactly this
// field, and phase 3 makes naming it consequential: the group either serves this
// claim or fences it, and both of those are decisions about a node. A field that
// might name nothing at all cannot carry either.
//
// SAVE TIME IS THE ONLY PLACE THIS IS CHEAP. The operator is standing there and
// knows what they meant; at read time the finder has an order to place and no
// way to ask.
//
// BLANK IS VALID and means "no scoped source" — the overwhelmingly common case,
// and the reason this is a resolve-check rather than a required field.
//
// IT CHECKS EXISTENCE, NOT SUITABILITY. Whether a node is a sensible source for
// this claim is a judgement that depends on plant layout and on config that may
// be edited in any order; refusing a save on it would make the form unusable
// during a reconfiguration. Existence is the part that is always knowable and
// always wrong when it fails.
func (s *LoaderService) checkInboundSource(inboundSource string) error {
	if inboundSource == "" {
		return nil
	}
	node, err := s.db.GetNodeByDotName(inboundSource)
	if err != nil || node == nil {
		return fmt.Errorf("%w: %q", ErrInboundSourceUnresolved, inboundSource)
	}
	return nil
}
