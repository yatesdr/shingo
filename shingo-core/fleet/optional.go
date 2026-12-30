package fleet

import (
	"encoding/json"
	"math"
	"strings"
	"time"
)

// RobotLister provides robot status and control capabilities. The engine's
// robot poll and the web handlers type-assert Backend to this interface.
type RobotLister interface {
	GetRobotsStatus() ([]RobotStatus, error)
	SetAvailability(vehicleID string, available bool) error
	RetryFailed(vehicleID string) error
	ForceComplete(vehicleID string) error
}

// NodeOccupancyProvider provides node location occupancy details.
type NodeOccupancyProvider interface {
	GetNodeOccupancy(groups ...string) ([]OccupancyDetail, error)
}

// SceneSyncer provides access to the fleet's physical scene layout.
type SceneSyncer interface {
	GetSceneAreas() ([]SceneArea, error)
}

// RobotGroup is a vendor-neutral named robot-dispatch group from the scene
// (e.g. a "1500kg" group). A payload's robot_group is picked from this list.
type RobotGroup struct {
	Name string `json:"name"`
	Desc string `json:"desc,omitempty"`
}

// RobotGroupLister exposes the fleet's configured robot-dispatch groups so the
// payload editor can offer them as a picker. Engine.RobotGroups type-asserts
// Backend to it; a backend without it (the simulator) degrades the editor to
// free-text entry.
type RobotGroupLister interface {
	GetRobotGroups() ([]RobotGroup, error)
}

// LocationTasks reports the binTask actions configured at one storage location,
// as returned by a fleet backend's location/bin check (SEER /binCheck). TaskNames
// is the set of binTask action names valid at Location — empty when the location
// exists but has none, or when it doesn't exist. Exists mirrors the vendor's
// per-location existence flag so callers can tell "no such location"
// (couldn't verify) apart from "location present but missing a key" (a hard fail).
type LocationTasks struct {
	Location  string
	Exists    bool
	TaskNames []string
	// TaskArgs is each task's parameters as the fleet holds them, raw and keyed
	// by task name (SEER: the binTask entry's value, e.g. Wait's
	// {"operation":"Wait","recognize":true,"recfile":…}). The table-turn door
	// (dispatch, turnWaitKeysRefusal) reads the recognize of every wait key the
	// location lists, Wait and each carrier family's, to decide whether a table
	// may turn there. Nil when the fleet reports none.
	TaskArgs map[string]json.RawMessage
}

// BinTaskChecker is the optional backend capability for querying which binTask
// actions are configured at given storage locations (SEER /binCheck). It backs
// the save-time checks of a payload's advanced load sequence (the engine) and
// of a table-turn node's wait keys (dispatch); a backend without it (the
// simulator) leaves both unverified.
type BinTaskChecker interface {
	CheckLocationTasks(locations []string) ([]LocationTasks, error)
}

// VendorProxy exposes the vendor API base URL for raw proxy requests.
type VendorProxy interface {
	BaseURL() string
}

// MissionRegistry is the optional backend capability for asking whether the
// fleet still holds a mission Core believes in. The engine asks it at boot,
// once per order it reloads into the tracker, and only logs the ones missing.
// The in-process simulator implements it, since a restart empties it; the
// SEER adapter does not (RDS is a separate process a restart leaves alone),
// and a backend without it is not asked.
type MissionRegistry interface {
	HasOrder(vendorOrderID string) bool
}

// ReleasedOrderRearmer is an optional interface for backends whose tracker
// must be told, at boot, that an order was already released past a wait and
// left open. RearmReleased re-tracks it armed on
// the last block the fleet holds for it, so the robot still standing at the
// old wait is not reported as parked at the next one. Backends without it
// (the in-process simulator, which loses its missions on a restart) skip it.
type ReleasedOrderRearmer interface {
	RearmReleased(vendorOrderID string) error
}

// NextWaitArmer is an optional interface for backends whose tracker reports a
// robot parked at its next wait only once told that a segment sent it there
// (rds.Poller.ExpectNextWait); lastBlockID is the segment's last block. A
// backend arms it itself after an append it answered; dispatch arms it for a
// segment it settled as held, whose append was never answered. Backends
// without it are not asked.
type NextWaitArmer interface {
	ExpectNextWait(vendorOrderID, lastBlockID string)
}

// VendorCommand represents a raw vendor command for debugging/testing.
type VendorCommand struct {
	Type          string
	RobotID       string
	Location      string
	ConfigID      string
	DispatchType  string
	MapName       string
	OrderID       string
	ContainerName string
	GoodsID       string
}

// VendorCommandResult holds the result of a vendor command.
type VendorCommandResult struct {
	VendorOrderID string // non-empty for order-creating commands
	State         string // COMPLETED, FAILED, CREATED
	Detail        string // error details if failed
}

// VendorOrderDetail holds the detail of a vendor order for status polling.
type VendorOrderDetail struct {
	State      string
	IsTerminal bool
	Raw        any // vendor-specific detail for API consumers
}

// VendorCommander executes raw vendor-specific commands for debugging/testing.
type VendorCommander interface {
	ExecuteVendorCommand(cmd VendorCommand) (*VendorCommandResult, error)
	GetVendorOrderDetail(vendorOrderID string) (*VendorOrderDetail, error)
}

// FireAlarmStatus is a vendor-neutral representation of fire alarm state.
type FireAlarmStatus struct {
	IsFire    bool   `json:"is_fire"`
	ChangedAt string `json:"changed_at"` // ISO timestamp from vendor, empty if never triggered
}

// FireAlarmController provides fire alarm control for supported fleet backends.
// Web handlers type-assert Backend to this interface.
type FireAlarmController interface {
	GetFireAlarmStatus() (*FireAlarmStatus, error)
	SetFireAlarm(on bool, autoResume bool) error
}

// RobotStatus is a vendor-neutral representation of a robot's state.
type RobotStatus struct {
	VehicleID    string
	Connected    bool
	Available    bool
	Busy         bool
	Emergency    bool
	Blocked      bool
	IsError      bool
	BatteryLevel float64
	Charging     bool
	CurrentMap   string
	Model        string
	IP           string
	X            float64
	Y            float64
	Angle        float64
	// Confidence is the vendor's localization confidence, 0.0–1.0, meaningful
	// outside RELOCING; RelocStatus is the localization state (0 FAILED,
	// 1 SUCCESS, 2 RELOCING, 3 COMPLETED). A Confidence of exactly -0.0 is the
	// vendor's "no estimate here", explained by AreaIDs. rds.RbkReport has both.
	Confidence  float64
	RelocStatus int
	// AreaIDs is the robot's current advanced-area membership on its own map
	// (rds.RbkReport.AreaIDs), usually empty. It tells "no confidence in this
	// zone" from "losing localization", and travels with every sample because
	// RDS keeps no history of it.
	AreaIDs []string
	// MapMD5 hashes the robot's own loaded map (rds.RbkReport.CurrentMapMD5).
	// It is per robot: a fleet need not be on one map, and a place-keyed
	// statistic over robots on two maps mixes two frames.
	MapMD5         string
	NetworkDelay   int
	CurrentStation string
	LastStation    string
	OdoTotal       float64
	OdoToday       float64
	SessionMs      int64
	TotalMs        int64
	LiftCount      int
	LiftHeight     float64
	LiftError      int
	// JackState is the deck's state: 1 = a bin is up, 3 = the deck is empty, at
	// rest (rds.JackReport.JackState has the enum). It is the primary "is the
	// bin still on the robot" signal (service.RobotCarryingBin), with
	// JackIsFull and IsLoaded as corroboration and LiftHeight the fallback.
	JackState  int
	JackIsFull bool
	IsLoaded   bool
	// TableAngle is the jack table's angle in the robot's frame, radians
	// (rds.RbkReport.Spin). Read against a node's turn angle by TableOnAngle.
	TableAngle float64
	BatteryV   float64
	BatteryA   float64
	// Battery pack telemetry: RDS keeps no battery history, so this poll is the
	// one source of it. BatteryMaxChargeA/V may carry the vendor's -1.0
	// "unknown" (rds.RbkReport.BatteryMaxChargeCurr).
	BatteryTemp       float64
	BatteryCycle      int
	BatteryChargeA    float64
	BatteryChargeV    float64
	BatteryMaxChargeA float64
	BatteryMaxChargeV float64
	BatteryManualConn bool
	CtrlTemp          float64
	CtrlHumi          float64
	CtrlVoltage       float64
	Version           string
	TaskStatus        int
	// Suspended is the fleet's own flag (Undispatchable.Suspended).
	Suspended      bool
	Undispatchable Undispatchable
	Alarms         []RobotAlarm
	// PathIDs is the route the fleet has planned for the robot and not yet
	// driven, in the fleet's own point ids, the current point first; empty
	// when it has no plan. The ids are the vendor's (RDS sends bare point
	// numbers), so nothing outside the engine reads them and they are kept
	// out of the JSON: the engine's poll names them into Path.
	PathIDs []string `json:"-"`
	// Path is PathIDs as scene point names, written by the engine's poll
	// (Engine.resolveRobotPaths) before the robot reaches the robot cache,
	// /api/robots or the robot-update frame. Empty when the robot has no
	// plan and when any id could not be named: no route is drawn rather than
	// a wrong one, and nothing estimates one in its place.
	Path []string `json:"path,omitempty"`
	// Moving says the robot is driving, written by the engine's poll
	// (Engine.markRobotMotion) beside Path: it moved past the fleet's jitter
	// within the last few seconds. Every reader takes it from here, so none has
	// to watch two of its own samples first.
	Moving bool `json:"moving"`
}

// Undispatchable is the fleet's own account of why a robot is not taking
// work, a vendor-neutral mirror of RDS's undispatchable_reason. MapInvalid is
// the fleet's verdict that a connected robot is on a map it is not running.
// Status is the vendor's enum, not a bool: it tells the several ways of not
// being dispatchable apart.
type Undispatchable struct {
	MapInvalid       bool
	UnconfirmedReloc bool
	LowBattery       bool
	Disconnect       bool
	Suspended        bool
	Status           int
	Unlock           int
	// LockHolder names who holds the robot's controls ("nick@ip"), the fleet
	// manager too, "" when nobody does. Whether that is a person is Unlock's
	// to say (HeldByPerson).
	LockHolder string
}

// HeldByPerson reports that a person has the robot's controls: Unlock is 1 then,
// 0 while the fleet has it, 2 while nobody does, and frozen at its last value
// while the robot is off the network. Not LockHolder, which names the fleet too.
// PIN: TestHeldByPerson_TheCapturedRow
func (r RobotStatus) HeldByPerson() bool {
	return r.Connected && r.Undispatchable.Unlock == 1
}

// SceneState carries the fleet-wide facts that arrive on the /robotsStatus
// envelope rather than on any robot in it. The adapter captures the envelope
// on the robot poll's way past (protocol.RobotPollInterval) and serves it from
// that cache, so it costs no call of its own.
type SceneState struct {
	// SceneMD5 hashes the RDS scene.
	SceneMD5 string
	// ModelMD5 is the envelope's robot-model hash, carried for the record. It
	// is one value per RDS and matches no robot's #1500 model file, so nothing
	// should gate, badge or compare on it.
	ModelMD5 string
	// DisabledPaths are lane ids an operator switched off. A disabled lane
	// gathers no samples, so a map drawn from telemetry alone shows it as
	// never driven; this tells the two apart.
	DisabledPaths  []string
	DisabledPoints []string
	// ObservedAt is when the envelope was captured.
	ObservedAt time.Time
}

// SceneStateProvider is implemented by fleet backends that can report the
// scene-level envelope. Optional: a backend without it has no scene hash and
// no disabled-lane list, which every consumer must tolerate.
//
// The bool says whether the envelope has been observed at all. "Not polled
// yet" and "nothing disabled" both give an empty DisabledPaths, so a consumer
// reading the slice alone draws disabled lanes as enabled after every boot or
// reconnect. Returning it beside the value, rather than leaning on
// ObservedAt.IsZero(), hands every caller the question: "no data, zero and not
// applicable look different" (docs/ui-style-guide.md) held at the type.
type SceneStateProvider interface {
	GetSceneState() (SceneState, bool)
}

// RobotMapDownloader fetches one robot's onboard map verbatim. Optional, and
// apart from the other fleet calls because it is a different shape of call:
// megabytes, on demand, from one named robot, through RDS's relay rather than
// a connection to the robot. A backend without it has no area or reflector
// data.
//
// It should not become a poll: the engine fetches when the map hash arriving
// on /robotsStatus moves, or once a day (Engine.mapSyncPass). It returns the
// bytes the robot sent, unaltered: the content hash is taken over them, and a
// re-encoding would make "this map is unchanged" unanswerable.
type RobotMapDownloader interface {
	DownloadRobotMap(vehicleID, mapName string) ([]byte, error)
}

// DeviceConfigReader fetches one robot's Device Config model file verbatim
// (RoboKit #1500 through the RDS relay), the document the Robots page's
// Device Config tab flattens into comparison rows. Like RobotMapDownloader it
// is one named robot, on demand, not a poll. A backend without it (the
// simulator) has no Device Config pull, and the tab's Pull button gates on
// the type assertion.
//
// It returns the bytes the robot sent, unaltered, and the caller sanitizes
// before storing (deviceconfig.Sanitize in the pull handler): the file carries
// a wifi password in the clear.
type DeviceConfigReader interface {
	ReadDeviceConfig(vehicleID string) ([]byte, error)
}

// GlobalParamsReader fetches one robot's global parameter set verbatim
// (RoboKit #1400 through the RDS relay) — the set the Robots page's Global
// Parameter tab compares. Optional, with DeviceConfigReader's charter
// exactly: one named robot, on demand, never a poll. A backend without it
// (the simulator) has no global parameter pull, and the tab's Pull button
// gates on the type assertion rather than the page guessing.
// Returns the bytes the robot sent, unaltered — THE CALLER SANITIZES
// BEFORE STORING (the family discipline). READ-ONLY, and there is
// deliberately no writer sibling: the tab is a view, never another write
// path onto the robots.
type GlobalParamsReader interface {
	ReadGlobalParams(vehicleID string) ([]byte, error)
}

// TableTurner is the optional backend capability for turning a robot's jack
// table while it stands at a node, before it lifts or sets down there
// (dispatch's table turn). A backend without it cannot turn a table, and the
// node page refuses a turn angle on such a fleet
// (Dispatcher.CheckTableTurnProperty) rather than hold every lift there for a
// turn that cannot come. The turn is sent while the robot is parked at a
// wait: recognize, drive-under and lift run as one robot task with no gap to
// turn in.
type TableTurner interface {
	// OrderVehicle names the robot the fleet holds vendorOrderID on, read from
	// the fleet at the moment of asking; "" when it names none.
	OrderVehicle(vendorOrderID string) (string, error)
	// TurnTable turns vehicleID's table to rad, an ABSOLUTE angle in the
	// robot's frame, by the nearest way. Sending it twice turns it once, so a
	// retry is safe. It returns when the fleet has taken the command, not when
	// the table is there: TableOnAngle over the next status says that.
	TurnTable(vehicleID string, rad float64) error
}

// TableTurnTolerance is how close the table must read to its angle, radians
// (about 2°): a robot sent 1.57 settles at 1.569.
const TableTurnTolerance = 0.035

// TaskStatusRunning is Robokit's task_status while the robot is executing a
// task. A #3057 holds it for the whole turn (2 from the send until the table
// settles, then 4), so a table that reads its angle while the task still runs
// has not finished turning.
const TaskStatusRunning = 2

// TableOnAngle reports whether a robot's table has finished turning to want:
// the WRAPPED difference is within TableTurnTolerance (so -π and π are the same
// angle) and the robot is not still running the turn.
func TableOnAngle(r RobotStatus, want float64) bool {
	return r.TaskStatus != TaskStatusRunning && AngleWithin(r.TableAngle, want, TableTurnTolerance)
}

// AngleWithin reports whether two angles in radians are within tol of each
// other the short way round.
func AngleWithin(a, b, tol float64) bool {
	d := math.Atan2(math.Sin(a-b), math.Cos(a-b))
	return math.Abs(d) <= tol
}

// RobotAlarm is a vendor-neutral active robot alarm. Its JSON tags match
// domain's seerRobotAlarm, so a marshaled []RobotAlarm snapshotted onto a
// mission feeds domain.PrimaryFailureReason directly.
//
// Times and Timestamp are the vendor's repeat count and last-raised time (unix
// seconds), as OrderMessage carries them. The hourly onset count
// (engine/robot_hours.go) reads Timestamp: a code that stays in the list but
// whose Timestamp moved was raised again, which a present/absent diff of two
// polls cannot see. Zero means the vendor did not say.
type RobotAlarm struct {
	Code      int    `json:"code"`
	Severity  string `json:"severity"` // fatal | error | warning | notice
	Desc      string `json:"desc"`
	Times     int    `json:"times,omitempty"`
	Timestamp int64  `json:"timestamp,omitempty"`
}

// State returns a computed state string for the robot: offline, error, busy, paused, or ready.
func (r RobotStatus) State() string {
	if !r.Connected {
		return "offline"
	}
	if r.Emergency || r.Blocked {
		return "error"
	}
	if r.Busy {
		return "busy"
	}
	if !r.Available {
		return "paused"
	}
	return "ready"
}

// NotDispatchableWhy is the fleet's own reasons a robot is not taking work, in
// words for the robot pop-up; "" when it is dispatchable. When the fleet gives
// no reason the sentence says so rather than guessing.
func (r RobotStatus) NotDispatchableWhy() string {
	if r.Available {
		return ""
	}
	u := r.Undispatchable
	var why []string
	if u.Disconnect || !r.Connected {
		why = append(why, "disconnected")
	}
	if u.Unlock != 0 {
		s := "the fleet manager does not hold control"
		if u.LockHolder != "" {
			s += " (held by " + u.LockHolder + ")"
		}
		why = append(why, s)
	}
	if u.MapInvalid {
		why = append(why, "on a map the fleet manager is not using")
	}
	if u.UnconfirmedReloc {
		why = append(why, "relocalization not confirmed")
	}
	if u.LowBattery {
		why = append(why, "low battery")
	}
	if u.Suspended {
		why = append(why, "suspended")
	}
	if u.Status != 0 {
		why = append(why, "taken out of dispatch")
	}
	if len(why) == 0 {
		return "the fleet manager gives no reason"
	}
	return strings.Join(why, "; ")
}

// OccupancyDetail is a vendor-neutral representation of a location's occupancy status.
type OccupancyDetail struct {
	ID       string
	Occupied bool
	Status   int
}

// SceneArea represents a named area in the fleet scene containing points,
// locations, and the drivable path segments connecting them.
type SceneArea struct {
	Name           string
	AdvancedPoints []ScenePoint
	BinLocations   []ScenePoint
	Edges          []SceneEdge
}

// SceneEdge is a vendor-neutral drivable path segment between two scene
// points (SEER "advanced curves"). Endpoints carry both the point instance
// name and raw coordinates so consumers can use the segment even when an
// endpoint wasn't synced as a point.
//
// Ctrl1/Ctrl2 are the segment's cubic-Bezier control handles in the From→To
// direction, nil on a segment the fleet drives straight. A curved segment
// whose handles are dropped is drawn as its chord, which at Springfield puts
// the painted lane up to 1.30 m from the one the robot drives.
type SceneEdge struct {
	ClassName    string
	InstanceName string
	FromName     string
	ToName       string
	FromX        float64
	FromY        float64
	ToX          float64
	ToY          float64
	Ctrl1        *ScenePos
	Ctrl2        *ScenePos
}

// ScenePos is a plane coordinate in scene/world units. Only x and y are
// carried: the map is a plan view with nowhere to put a third axis.
type ScenePos struct {
	X float64
	Y float64
}

// ScenePoint is a vendor-neutral point in the fleet scene.
type ScenePoint struct {
	ClassName      string
	InstanceName   string
	PointName      string  // bin locations only
	GroupName      string  // bin locations only
	Label          string  // extracted from vendor properties
	Dir            float64 // advanced points only
	PosX           float64
	PosY           float64
	PosZ           float64
	PropertiesJSON string // raw JSON of vendor properties
}

// LidarFrameReader reads one laser frame from one named robot, reduced to a
// few numbers per lidar. Optional, and apart from the other fleet calls for
// RobotMapDownloader's reason: tens of kilobytes from one named robot, through
// the fleet manager's relay. A backend without it (the simulator) has no lidar
// data. It should stay at a frame per parked robot per hour
// (engine/robot_lidar.go). The beams are reduced and discarded inside the
// backend; nothing above it sees one.
type LidarFrameReader interface {
	ReadLidarFrames(vehicleID string) ([]LidarStats, error)
}

// LidarStats is one lidar's frame reduced. The rssi quartiles are over VALID
// beams only (by the robot's own valid flag, never by the rssi value) and nil
// when no beam was valid. NearValid counts valid beams closer than
// rds.LaserNearMetres. It is
// data collection only: nothing reads it as a dirt signal, and nothing
// compares one robot's frame with another's.
type LidarStats struct {
	Lidar        string // device_name as the robot reports it
	UseForLoc    bool
	Beams        int
	Valid        int
	RSSIMedValid *float64
	RSSIP25Valid *float64
	RSSIP75Valid *float64
	NearValid    int
}
