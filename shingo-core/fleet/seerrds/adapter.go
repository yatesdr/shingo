// Package seerrds is the fleet.Backend over SEER's RDS fleet manager: it maps
// Core's vendor-neutral orders, robots and scene to the rds client and back.
package seerrds

import (
	"encoding/json"
	"fmt"
	"log"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"time"

	"shingocore/fleet"
	"shingocore/rds"

	"github.com/google/uuid"
	"shingo/protocol/lockcheck"
	"shingocore/internal/lockorder"
)

// Config holds the configuration for creating a Seer RDS adapter.
type Config struct {
	BaseURL      string
	Timeout      time.Duration
	PollInterval time.Duration
	FaultGrace   time.Duration
	DebugLog     func(string, ...any)
}

// Adapter wraps an rds.Client to implement fleet.TrackingBackend and the
// optional fleet capabilities, each under its own section heading below.
type Adapter struct {
	client       *rds.Client
	pollInterval time.Duration
	faultGrace   time.Duration
	poller       *rds.Poller
	debugLog     func(string, ...any)

	// sceneMu guards the scene envelope captured from the most recent
	// GetRobotsStatus: written by the robot poll, read through GetSceneState
	// by any goroutine, HTTP handlers among them.
	sceneMu    lockcheck.RWMutex[lockorder.SeerScene]
	sceneState fleet.SceneState
	// sceneSeen is false until the first envelope lands: every field of
	// SceneState has a legitimate empty value, so none can say "never
	// observed".
	sceneSeen bool
}

// New creates a new Seer RDS adapter.
func New(cfg Config) *Adapter {
	client := rds.NewClient(cfg.BaseURL, cfg.Timeout)
	client.DebugLog = cfg.DebugLog
	return &Adapter{
		client:       client,
		pollInterval: cfg.PollInterval,
		faultGrace:   cfg.FaultGrace,
		debugLog:     cfg.DebugLog,
	}
}

// --- fleet.Backend ---

// CreateOrder is fleet.Backend's create. It posts a block-based /setOrder:
// each block carries its Location and BinTask (the per-block fields SEER acts
// on) and a placeholder GoodsID (orderID+"_goods"), which matters only if
// SEER goods-binding is active. req.Complete selects the lifecycle
// (fleet.CreateOrderRequest.Complete).
// PIN: TestWireBytes_CreateAndAppendBodies
func (a *Adapter) CreateOrder(req fleet.CreateOrderRequest) (fleet.TransportOrderResult, error) {
	goodsID := req.OrderID + "_goods"
	blocks := make([]rds.Block, len(req.Blocks))
	for i, b := range req.Blocks {
		blocks[i] = rds.Block{
			BlockID:   b.BlockID,
			Location:  b.Location,
			BinTask:   b.BinTask,
			Operation: "",
			GoodsID:   goodsID,
		}
	}

	rdsReq := &rds.SetOrderRequest{
		ID:         req.OrderID,
		ExternalID: req.ExternalID,
		Vehicle:    req.Vehicle,    // pinned robot; "" omitted → the fleet assigns
		Group:      req.RobotGroup, // SEER robot-dispatch group; "" omitted → vendor default assignment
		KeyRoute:   req.KeyRoute,   // robot-selection hint; nil omitted → SEER auto-picks
		KeyTask:    req.KeyTask,    // robot-selection hint ("load"/"unload"); "" omitted → SEER auto-picks
		Blocks:     blocks,
		Complete:   req.Complete,
		Priority:   req.Priority,
	}
	if err := a.client.CreateOrder(rdsReq); err != nil {
		return fleet.TransportOrderResult{}, err
	}
	return fleet.TransportOrderResult{VendorOrderID: req.OrderID}, nil
}

func (a *Adapter) CancelOrder(vendorOrderID string) error {
	return a.client.TerminateOrder(&rds.TerminateRequest{
		ID:             vendorOrderID,
		DisableVehicle: false,
	})
}

func (a *Adapter) SetOrderPriority(vendorOrderID string, priority int) error {
	return a.client.SetPriority(vendorOrderID, priority)
}

func (a *Adapter) Ping() error {
	_, err := a.client.Ping()
	return err
}

func (a *Adapter) Name() string {
	return "SEER RDS"
}

func (a *Adapter) MapState(vendorState string) string {
	return MapState(vendorState)
}

func (a *Adapter) IsTerminalState(vendorState string) bool {
	return IsTerminalState(vendorState)
}

// ReleaseOrder appends blocks to a staged RDS order, pinned to the robot that
// is already on it. The vehicle read is a refusal point: a read that does not
// answer (RDS's "no such order" arrives as one) refuses, as does an answer
// naming no robot. PIN: TestReleaseOrder_RefusesWhenVehicleReadFails
// PIN: TestReleaseOrder_RefusesWhenNoVehicleIsAssigned
//
// The same read lists the blocks RDS holds: a segment it holds any of is not
// sent (fleet.RefuseHeld). Held as sent, the append landed before, and the
// poller is armed for the next wait as after a fresh append.
// PIN: TestReleaseOrder_ASegmentRDSAlreadyHoldsIsNotSentAgain
// PIN: TestReleaseOrder_ASegmentHeldAtAnotherLocationIsRefused
//
// A mark-complete (no blocks) is /markComplete: an empty append leaves the order
// open. It neither reads nor refuses, and RDS's error comes back as it came.
// PIN: TestReleaseOrder_MarkCompleteNeitherReadsNorRefuses
// PIN: TestHardRelease_AnEmptySegmentIsRefused (dispatch: the engineer's release)
func (a *Adapter) ReleaseOrder(vendorOrderID string, blocks []fleet.OrderBlock, complete bool) error {
	rdsBlocks := make([]rds.Block, len(blocks))
	for i, b := range blocks {
		rdsBlocks[i] = rds.Block{BlockID: b.BlockID, Location: b.Location, BinTask: b.BinTask}
	}

	if len(rdsBlocks) == 0 {
		return a.client.MarkComplete(vendorOrderID)
	}

	detail, err := a.client.GetOrderDetails(vendorOrderID)
	if err != nil {
		return fleet.NotSent(fmt.Errorf("release %s: the vehicle read did not answer, refusing to append %d blocks blind: %w",
			vendorOrderID, len(rdsBlocks), err))
	}
	if err := fleet.RefuseHeld(vendorOrderID, heldBlocks(detail.Blocks), blocks); err != nil {
		if ans, _ := fleet.AsHeld(err); ans.Held == fleet.HeldAll && !complete && a.poller != nil {
			a.poller.ExpectNextWait(vendorOrderID, rdsBlocks[len(rdsBlocks)-1].BlockID)
		}
		return err
	}
	if detail.Vehicle == "" {
		return fleet.NotSent(fmt.Errorf("release %s: RDS holds the order but names no assigned vehicle; refusing to append %d blocks with no robot to pin them to",
			vendorOrderID, len(rdsBlocks)))
	}

	// Pin the vehicle that's already assigned to the staged order so RDS
	// doesn't re-dispatch to a different robot when adding post-wait blocks.
	log.Printf("adapter: release pinning vehicle %s for order %s", detail.Vehicle, vendorOrderID)
	if err := a.client.AddBlocks(vendorOrderID, rdsBlocks, complete, detail.Vehicle); err != nil {
		return err
	}
	// An open order sends the robot on to its next wait; the poller must
	// report it parking there even if it never reads the RUNNING between.
	if !complete && a.poller != nil {
		a.poller.ExpectNextWait(vendorOrderID, rdsBlocks[len(rdsBlocks)-1].BlockID)
	}
	return nil
}

var (
	_ fleet.SegmentReader = (*Adapter)(nil)
	_ fleet.NextWaitArmer = (*Adapter)(nil)
)

// ExpectNextWait is fleet.NextWaitArmer: the poller armed as after an append.
func (a *Adapter) ExpectNextWait(vendorOrderID, lastBlockID string) {
	if a.poller != nil {
		a.poller.ExpectNextWait(vendorOrderID, lastBlockID)
	}
}

// HeldBlocks is fleet.SegmentReader: the blocks RDS's order detail lists for
// the order, finished ones included, with the id, location and bin task each
// was sent with. Settling an owed segment rests on RDS listing every block
// added to an open order this way, which no plant test has confirmed yet.
func (a *Adapter) HeldBlocks(vendorOrderID string) ([]fleet.HeldBlock, error) {
	detail, err := a.client.GetOrderDetails(vendorOrderID)
	if err != nil {
		return nil, fmt.Errorf("read the blocks of %s: %w", vendorOrderID, err)
	}
	return heldBlocks(detail.Blocks), nil
}

// heldBlocks is RDS's block list as fleet.CompareHeld reads it.
func heldBlocks(blocks []rds.BlockDetail) []fleet.HeldBlock {
	held := make([]fleet.HeldBlock, len(blocks))
	for i, b := range blocks {
		held[i] = fleet.HeldBlock{ID: b.BlockID, Location: b.Location, BinTask: b.BinTask}
	}
	return held
}

// RearmReleased is fleet.ReleasedOrderRearmer: one detail read for the order's
// blocks, then the poller re-tracks it seeded WAITING and armed on the last
// block RDS holds (rds.Poller.TrackReleased). A read that fails leaves the
// plain Track boot already did, and says so.
func (a *Adapter) RearmReleased(vendorOrderID string) error {
	if a.poller == nil {
		return nil
	}
	detail, err := a.client.GetOrderDetails(vendorOrderID)
	if err != nil {
		return fmt.Errorf("rearm %s: the order read did not answer: %w", vendorOrderID, err)
	}
	last := ""
	if n := len(detail.Blocks); n > 0 {
		last = detail.Blocks[n-1].BlockID
	}
	a.poller.TrackReleased(vendorOrderID, last)
	return nil
}

func (a *Adapter) Reconfigure(cfg fleet.ReconfigureParams) {
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = 10 * time.Second
	}
	a.client.Reconfigure(cfg.BaseURL, timeout)
	// Grace applies to FAILED entries recorded from here on, so the config
	// page takes effect without a restart; orders already counting down keep
	// the deadline they were stamped with.
	if cfg.FaultGrace > 0 {
		a.faultGrace = cfg.FaultGrace
		if a.poller != nil {
			a.poller.SetGraceDuration(cfg.FaultGrace)
		}
	}
}

// --- fleet.TrackingBackend ---

func (a *Adapter) InitTracker(emitter fleet.TrackerEmitter, resolver fleet.OrderIDResolver) {
	bridge := &emitterBridge{emitter: emitter}
	resolverBridge := &resolverBridge{resolver: resolver}
	a.poller = rds.NewPoller(a.client, bridge, resolverBridge, a.pollInterval, a.faultGrace)
	a.poller.DebugLog = a.debugLog
}

func (a *Adapter) Tracker() fleet.OrderTracker {
	return a.poller
}

// --- fleet.RobotLister ---

func (a *Adapter) GetRobotsStatus() ([]fleet.RobotStatus, error) {
	resp, err := a.client.GetRobotsStatusFull()
	if err != nil {
		return nil, err
	}
	// Capture the fleet-wide envelope on the way past: the robot poll
	// already brings scene_md5 and the disabled lanes, so they cost no call.
	a.sceneMu.Lock()
	a.sceneState, a.sceneSeen = mapSceneState(resp, time.Now()), true
	a.sceneMu.Unlock()

	result := make([]fleet.RobotStatus, len(resp.Report))
	for i, r := range resp.Report {
		result[i] = mapRobotStatus(r)
	}
	return result, nil
}

// GetSceneState implements fleet.SceneStateProvider: the bool is false until
// the first robot poll lands, and the interface says why it is not optional.
// PIN: TestSceneState_NeverPolledIsNotNothingDisabled
func (a *Adapter) GetSceneState() (fleet.SceneState, bool) {
	a.sceneMu.RLock()
	defer a.sceneMu.RUnlock()
	return a.sceneState, a.sceneSeen
}

// mapDownloadTimeout is what one .smap fetch is allowed. A map is megabytes
// over the relay, and the client's own timeout, tuned for the robot poll, would
// turn a working fetch into what reads as a robot fault. Ninety seconds is far
// above a measured transfer and still bounded; the fetch is rare, so a
// generous ceiling costs nothing.
const mapDownloadTimeout = 90 * time.Second

// DownloadRobotMap implements fleet.RobotMapDownloader.
func (a *Adapter) DownloadRobotMap(vehicleID, mapName string) ([]byte, error) {
	return a.client.DownloadMap(vehicleID, mapName, mapDownloadTimeout)
}

// modelFetchTimeout is what one #1500 model fetch is allowed: about a second
// for a few hundred kilobytes through the relay, so 30 s is wide margin and
// still bounded. As with the map, the client's poll-tuned timeout should not
// cap a payload fetch.
const modelFetchTimeout = 30 * time.Second

// paramsFetchTimeout is what one #1400 global-parameter fetch is allowed.
// Measured live at both plants: ~0.5 s, ~100 KB. Ten times the
// measurement, same headroom rule as the model — a slow robot answers, a
// capped timeout would turn a working pull into a robot fault.
const paramsFetchTimeout = 10 * time.Second

// ReadDeviceConfig implements fleet.DeviceConfigReader: raw #1500 bytes,
// unaltered — the pull handler sanitizes credentials before storing.
func (a *Adapter) ReadDeviceConfig(vehicleID string) ([]byte, error) {
	return a.client.GetRobotModel(vehicleID, modelFetchTimeout)
}

// ReadGlobalParams fetches the #1400 response for one robot — the Global
// Parameter tab's pull. Same charter as ReadDeviceConfig: read-only, on
// demand, never a poll, bytes verbatim. No write sibling exists and none
// ever will: the tab is read-only, period.
func (a *Adapter) ReadGlobalParams(vehicleID string) ([]byte, error) {
	return a.client.ListRobotParams(vehicleID, paramsFetchTimeout)
}

// The capability is compile-checked like its siblings (TableTurner,
// LidarFrameReader, DeviceConfigReader): losing the method fails the build,
// rather than surfacing as a runtime 501 from the handler's type assertion.
var (
	_ fleet.DeviceConfigReader = (*Adapter)(nil)
	_ fleet.GlobalParamsReader = (*Adapter)(nil)
)

func (a *Adapter) SetAvailability(vehicleID string, available bool) error {
	dispatchType := "undispatchable_unignore"
	if available {
		dispatchType = "dispatchable"
	}
	return a.client.SetDispatchable(&rds.DispatchableRequest{
		Vehicles: []string{vehicleID},
		Type:     dispatchType,
	})
}

func (a *Adapter) RetryFailed(vehicleID string) error {
	return a.client.RedoFailed(&rds.RedoFailedRequest{
		Vehicles: []string{vehicleID},
	})
}

func (a *Adapter) ForceComplete(vehicleID string) error {
	return a.client.ManualFinish(&rds.ManualFinishRequest{
		Vehicles: []string{vehicleID},
	})
}

// --- fleet.NodeOccupancyProvider ---

func (a *Adapter) GetNodeOccupancy(groups ...string) ([]fleet.OccupancyDetail, error) {
	bins, err := a.client.GetBinDetails(groups...)
	if err != nil {
		return nil, err
	}
	result := make([]fleet.OccupancyDetail, len(bins))
	for i, b := range bins {
		result[i] = fleet.OccupancyDetail{
			ID:       b.ID,
			Occupied: b.Filled,
			Status:   b.Status,
		}
	}
	return result, nil
}

// --- fleet.VendorProxy ---

func (a *Adapter) BaseURL() string {
	return a.client.BaseURL()
}

// --- fleet.SceneSyncer ---

func (a *Adapter) GetSceneAreas() ([]fleet.SceneArea, error) {
	scene, err := a.client.GetScene()
	if err != nil {
		return nil, err
	}
	areas := make([]fleet.SceneArea, len(scene.Areas))
	for i, rdsArea := range scene.Areas {
		fa := fleet.SceneArea{Name: rdsArea.Name}
		for _, ap := range rdsArea.LogicalMap.AdvancedPoints {
			label := ""
			if p, ok := rds.FindProperty(ap.Property, "label"); ok {
				label = p.StringValue
			}
			propsJSON, _ := json.Marshal(ap.Property)
			fa.AdvancedPoints = append(fa.AdvancedPoints, fleet.ScenePoint{
				ClassName:      ap.ClassName,
				InstanceName:   ap.InstanceName,
				Label:          label,
				Dir:            ap.Dir,
				PosX:           ap.Pos.X,
				PosY:           ap.Pos.Y,
				PosZ:           ap.Pos.Z,
				PropertiesJSON: string(propsJSON),
			})
		}
		for _, blg := range rdsArea.LogicalMap.BinLocationsList {
			for _, bin := range blg.BinLocationList {
				label := ""
				if p, ok := rds.FindProperty(bin.Property, "label"); ok {
					label = p.StringValue
				}
				propsJSON, _ := json.Marshal(bin.Property)
				fa.BinLocations = append(fa.BinLocations, fleet.ScenePoint{
					ClassName:      bin.ClassName,
					InstanceName:   bin.InstanceName,
					Label:          label,
					PointName:      bin.PointName,
					GroupName:      bin.GroupName,
					PosX:           bin.Pos.X,
					PosY:           bin.Pos.Y,
					PosZ:           bin.Pos.Z,
					PropertiesJSON: string(propsJSON),
				})
			}
		}
		// Advanced curves are the drivable path segments between advanced
		// points — the scene's real connectivity. Skip degenerate entries
		// with no endpoint names (nothing to join them to).
		for _, c := range rdsArea.LogicalMap.AdvancedCurves {
			if c.StartPos.InstanceName == "" && c.EndPos.InstanceName == "" {
				continue
			}
			e := fleet.SceneEdge{
				ClassName:    c.ClassName,
				InstanceName: c.InstanceName,
				FromName:     c.StartPos.InstanceName,
				ToName:       c.EndPos.InstanceName,
				FromX:        c.StartPos.Pos.X,
				FromY:        c.StartPos.Pos.Y,
				ToX:          c.EndPos.Pos.X,
				ToY:          c.EndPos.Pos.Y,
			}
			// The shape between the endpoints, when the scene states one.
			// ControlPoints already rejects the all-zero pair SEER writes on
			// straight segments, so a nil here means "the fleet drives this
			// straight", never "we lost it".
			if c1, c2, ok := c.ControlPoints(); ok {
				e.Ctrl1 = &fleet.ScenePos{X: c1.X, Y: c1.Y}
				e.Ctrl2 = &fleet.ScenePos{X: c2.X, Y: c2.Y}
			}
			fa.Edges = append(fa.Edges, e)
		}
		areas[i] = fa
	}
	return areas, nil
}

// --- fleet.RobotGroupLister ---

// GetRobotGroups returns the scene's named robot-dispatch groups (the picker
// source for a payload's robot_group). An RDS error propagates so the caller
// can degrade gracefully rather than show a stale list.
func (a *Adapter) GetRobotGroups() ([]fleet.RobotGroup, error) {
	scene, err := a.client.GetScene()
	if err != nil {
		return nil, err
	}
	groups := make([]fleet.RobotGroup, 0, len(scene.RobotGroups))
	for _, g := range scene.RobotGroups {
		groups = append(groups, fleet.RobotGroup{Name: g.Name, Desc: g.Desc})
	}
	return groups, nil
}

// --- fleet.BinTaskChecker ---

// CheckLocationTasks queries RDS (/binCheck) for the binTask actions configured
// at each given storage location and maps them to vendor-neutral LocationTasks.
// An RDS error propagates so config-time validation can degrade to "unverified"
// (save allowed, warn) rather than falsely reject. Each result's TaskNames is the
// set of binTask keys the location advertises; validation checks the configured
// sequence names against it.
func (a *Adapter) CheckLocationTasks(locations []string) ([]fleet.LocationTasks, error) {
	results, err := a.client.CheckBins(locations)
	if err != nil {
		return nil, err
	}
	out := make([]fleet.LocationTasks, 0, len(results))
	for _, r := range results {
		out = append(out, fleet.LocationTasks{
			Location:  r.ID,
			Exists:    r.Exist,
			TaskNames: r.Status.TaskNames(), // nil-safe: Status is nil when the bin doesn't exist
			TaskArgs:  r.Status.TaskArgs(),
		})
	}
	return out, nil
}

// --- fleet.TableTurner ---

var _ fleet.TableTurner = (*Adapter)(nil)

// tableTurnTimeout bounds one #3057 relay. The robot acks in milliseconds and
// the turn runs after the ack, so a call that takes longer is a relay that is
// not answering, and its callers in dispatch's table-turn hold should not
// stall behind it.
const tableTurnTimeout = 3 * time.Second

// OrderVehicle is fleet.TableTurner's vehicle read: the robot RDS holds the
// order on, from the order detail, at the moment the turn is sent. The same
// read ReleaseOrder makes before an append, bounded by the client's own
// timeout.
func (a *Adapter) OrderVehicle(vendorOrderID string) (string, error) {
	d, err := a.client.GetOrderDetails(vendorOrderID)
	if err != nil {
		return "", err
	}
	return d.Vehicle, nil
}

// TurnTable is fleet.TableTurner's turn: #3057 through RDS's relay
// (rds.Client.TurnTable), with its own short timeout. A failure is logged with
// the timeout, so a relay that stopped answering reads as that and not as a
// robot that refused.
func (a *Adapter) TurnTable(vehicleID string, rad float64) error {
	err := a.client.TurnTable(vehicleID, rad, tableTurnTimeout)
	if err != nil {
		log.Printf("adapter: table turn for %s to %.3f rad (timeout %s): %v", vehicleID, rad, tableTurnTimeout, err)
	}
	return err
}

// --- fleet.FireAlarmController ---

func (a *Adapter) GetFireAlarmStatus() (*fleet.FireAlarmStatus, error) {
	return a.client.GetFireAlarmStatus()
}

func (a *Adapter) SetFireAlarm(on bool, autoResume bool) error {
	return a.client.SetFireAlarm(on, autoResume)
}

// --- fleet.VendorCommander ---

func (a *Adapter) ExecuteVendorCommand(cmd fleet.VendorCommand) (*fleet.VendorCommandResult, error) {
	switch cmd.Type {
	// Fire-and-forget commands
	case "pause":
		return a.fireAndForget(a.client.PauseNavigation([]string{cmd.RobotID}))
	case "resume":
		return a.fireAndForget(a.client.ResumeNavigation([]string{cmd.RobotID}))
	case "redo_failed":
		return a.fireAndForget(a.client.RedoFailed(&rds.RedoFailedRequest{Vehicles: []string{cmd.RobotID}}))
	case "manual_finish":
		return a.fireAndForget(a.client.ManualFinish(&rds.ManualFinishRequest{Vehicles: []string{cmd.RobotID}}))
	case "preempt":
		return a.fireAndForget(a.client.PreemptControl([]string{cmd.RobotID}))
	case "release":
		return a.fireAndForget(a.client.ReleaseControl([]string{cmd.RobotID}))
	case "confirm_reloc":
		return a.fireAndForget(a.client.ConfirmRelocalization([]string{cmd.RobotID}))
	case "clear_goods":
		return a.fireAndForget(a.client.ClearAllContainerGoods(cmd.RobotID))
	case "dispatchable":
		dt := cmd.DispatchType
		if dt == "" {
			dt = "dispatchable"
		}
		return a.fireAndForget(a.client.SetDispatchable(&rds.DispatchableRequest{Vehicles: []string{cmd.RobotID}, Type: dt}))
	case "switch_map":
		return a.fireAndForget(a.client.SwitchMap(cmd.RobotID, cmd.MapName))
	case "terminate":
		return a.fireAndForget(a.client.TerminateOrder(&rds.TerminateRequest{ID: cmd.OrderID}))
	case "bind_goods":
		return a.fireAndForget(a.client.BindContainerGoods(&rds.BindGoodsRequest{
			Vehicle: cmd.RobotID, ContainerName: cmd.ContainerName, GoodsID: cmd.GoodsID,
		}))
	case "unbind_goods":
		return a.fireAndForget(a.client.UnbindGoods(cmd.RobotID, cmd.GoodsID))
	case "unbind_container":
		return a.fireAndForget(a.client.UnbindContainerGoods(cmd.RobotID, cmd.ContainerName))

	// Order-creating commands
	case "move", "jack", "unjack", "charge":
		return a.executeOrderCommand(cmd)
	default:
		return nil, fmt.Errorf("unknown command type: %s", cmd.Type)
	}
}

func (a *Adapter) fireAndForget(err error) (*fleet.VendorCommandResult, error) {
	if err != nil {
		return &fleet.VendorCommandResult{State: "FAILED", Detail: err.Error()}, err
	}
	return &fleet.VendorCommandResult{State: "COMPLETED"}, nil
}

func (a *Adapter) executeOrderCommand(cmd fleet.VendorCommand) (*fleet.VendorCommandResult, error) {
	orderID := "tc-" + uuid.New().String()[:8]
	blockID := orderID + "-b1"

	block := rds.Block{BlockID: blockID, Location: cmd.Location}
	if cmd.Type == "jack" || cmd.Type == "unjack" {
		block.PostAction = &rds.PostAction{ConfigID: cmd.ConfigID}
	}

	rdsReq := &rds.SetOrderRequest{
		ID:       orderID,
		Vehicle:  cmd.RobotID,
		Blocks:   []rds.Block{block},
		Complete: true,
	}
	if err := a.client.CreateOrder(rdsReq); err != nil {
		return &fleet.VendorCommandResult{State: "FAILED", Detail: err.Error()}, err
	}
	return &fleet.VendorCommandResult{VendorOrderID: orderID, State: "CREATED"}, nil
}

// GetVendorOrderDetail reads one order's state. RDS holding no such order
// carries fleet.ErrNoSuchOrder, apart from a read that failed.
// PIN: TestGetVendorOrderDetail_NoSuchOrderIsItsOwnAnswer
func (a *Adapter) GetVendorOrderDetail(vendorOrderID string) (*fleet.VendorOrderDetail, error) {
	detail, err := a.client.GetOrderDetails(vendorOrderID)
	if err != nil {
		return nil, err
	}
	return &fleet.VendorOrderDetail{
		State:      string(detail.State),
		IsTerminal: detail.State.IsTerminal(),
		Raw:        detail,
	}, nil
}
