package fleet

import (
	"encoding/json"
	"math"
	"strings"
	"time"
)

// RobotLister provides robot status and control capabilities.
// Web handlers type-assert Backend to this interface.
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
// payload editor can offer them as a picker. Web handlers type-assert Backend
// to this interface; backends without it (e.g. the simulator) degrade to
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

// BinTaskChecker is the OPTIONAL backend capability for querying which binTask
// actions are configured at given storage locations (SEER /binCheck). It backs
// config-time validation of a payload's advanced load sequence: the configured
// task names must exist at every location the payload loads at. Web/engine
// callers type-assert Backend to this interface; backends without it (the
// simulator) degrade to unverified — exactly like RobotGroupLister.
type BinTaskChecker interface {
	CheckLocationTasks(locations []string) ([]LocationTasks, error)
}

// VendorProxy exposes the vendor API base URL for raw proxy requests.
type VendorProxy interface {
	BaseURL() string
}

// MissionRegistry is the OPTIONAL backend capability for asking whether the
// fleet still holds a mission Core believes in.
//
// It exists for exactly one question, asked once, at boot: Core reloads its
// non-terminal orders into the tracker and starts driving them again, and
// nothing has ever checked that the fleet on the other side agrees those
// missions exist. Against a real RDS that check is nearly always redundant —
// the server is a separate durable process and a Core restart does not touch
// it. Against the in-process simulator it is the whole story: a restart empties
// the fleet, and Core resumes commanding missions nobody holds (§R.98).
//
// Read-only and advisory by construction. It answers a question; it decides
// nothing. Backends without it degrade to unasked, exactly like RobotGroupLister.
type MissionRegistry interface {
	HasOrder(vendorOrderID string) bool
}

// ReleasedOrderRearmer is an optional interface for backends whose tracker
// must be told, at boot, that an order was already released past a wait and
// left open (order 112 across a restart). RearmReleased re-tracks it armed on
// the last block the fleet holds for it, so the robot still standing at the
// old wait is not reported as parked at the next one. Backends without it
// (the in-process simulator, which loses its missions on a restart) skip it.
type ReleasedOrderRearmer interface {
	RearmReleased(vendorOrderID string) error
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
	// Confidence is the vendor's localization confidence, 0.0–1.0.
	// RelocStatus is the localization state machine (0=FAILED, 1=SUCCESS,
	// 2=RELOCING, 3=COMPLETED); Confidence is only meaningful outside
	// RELOCING. See rds.RbkReport for the full enum.
	//
	// A Confidence of exactly -0.0 is the vendor's "no estimate here"
	// sentinel and is explained by AreaIDs, not by the robot being lost.
	Confidence  float64
	RelocStatus int
	// AreaIDs is the robot's current advanced-area membership on its own
	// map (rbk_report.area_ids), nil or empty for most of the plant. It is
	// the only thing that distinguishes "confidence unavailable in this
	// zone" from "this robot is losing localization", so it travels with
	// every sample rather than being resolved later — RDS keeps no history
	// of it and its /scene advancedAreaList is empty.
	AreaIDs []string
	// MapMD5 hashes the robot's own loaded map. It is per robot on purpose:
	// a fleet is not guaranteed to be on one map, and when it is not, every
	// place-keyed statistic computed from these robots is mixing two frames.
	// See rds.RbkReport.CurrentMapMD5.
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
	// JackState is the deck's at-rest state: 1 = a bin is up, 3 = the deck is
	// empty. See rds.JackReport.JackState for the full enum and for why there
	// is no unload EVENT to listen for.
	//
	// This is the primary "is the bin still on the robot" signal, with
	// JackIsFull and IsLoaded as corroboration and LiftHeight as the fallback
	// proxy for a fleet that does not report the state.
	JackState  int
	JackIsFull bool
	IsLoaded   bool
	// TableAngle is the jack table's angle in the robot's frame, radians
	// (rds.RbkReport.Spin). Read against a node's turn angle by TableOnAngle.
	TableAngle float64
	BatteryV   float64
	BatteryA   float64
	// Battery pack telemetry. Nothing in this system has ever retained a
	// battery time-series — RDS has no column for it and its
	// t_batterylevelrecord is empty — so this poll is the only place it can
	// come from. BatteryMaxChargeA/V carry the vendor's -1.0 "unknown"
	// sentinel at some plants and are not always a measurement.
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
	// Suspended is now read from the fleet rather than asserted. It was
	// hardcoded false while Undispatchable.Suspended sat unread on the wire.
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
	// plan AND when any id could not be named: no route is drawn rather than
	// a wrong one, and nothing estimates one in its place (owner ruling,
	// shared-map 2026-11-14).
	Path []string `json:"path,omitempty"`
	// Moving says the robot is driving, written by the engine's poll
	// (Engine.markRobotMotion) beside Path: it moved past the fleet's jitter
	// within the last few seconds. Every reader takes it from here, so none has
	// to watch two of its own samples first.
	Moving bool `json:"moving"`
}

// Undispatchable is the fleet's own account of why a robot is not taking
// work — vendor-neutral mirror of RDS's undispatchable_reason.
//
// MapInvalid is the field with no other source in the system, and it is not
// hypothetical: Hopkinsville 2026-08-06 had a connected robot held out of
// service with MapInvalid true while the rest of the fleet ran a different
// map. Status is the vendor's own enum rather than a bool because it
// distinguishes "dispatchable" from the several ways of not being so.
type Undispatchable struct {
	MapInvalid       bool
	UnconfirmedReloc bool
	LowBattery       bool
	Disconnect       bool
	Suspended        bool
	Status           int
	Unlock           int
	// LockHolder is who holds control of the robot ("nick@ip"), "" when no
	// one does. Unlock != 0 with a holder that is not the fleet manager is a
	// robot someone else is driving: setting it dispatchable changes nothing
	// until control is released.
	LockHolder string
}

// SceneState carries the fleet-wide facts that arrive on the /robotsStatus
// ENVELOPE rather than on any robot in it.
//
// It is read back from a cache rather than fetched, and that is deliberate.
// Core already polls /robotsStatus every 2 seconds; adding a second call for
// data that is already arriving is the exact shape of bug this whole line of
// work exists because of. The adapter captures the envelope on the way past.
type SceneState struct {
	// SceneMD5 hashes the RDS scene.
	SceneMD5 string
	// ModelMD5 is the envelope's robot-model hash, carried for the record.
	// Measured live 2026-11-19: fleet-grain (one value per RDS, identical
	// across plants and robot families) and equal to no robot's #1500 file
	// — so nothing may gate, badge or compare on it. It rides here because
	// here is where envelope-level facts live; the day its meaning is
	// understood, the carry is already done.
	ModelMD5 string
	// DisabledPaths are lane ids an operator switched off. A disabled lane
	// accumulates no samples, so a map drawn from telemetry alone shows it
	// as never-driven — true of the data, false of the plant, and false in
	// the reassuring direction. This is what tells the difference.
	DisabledPaths  []string
	DisabledPoints []string
	// ObservedAt is when the envelope was captured.
	ObservedAt time.Time
}

// SceneStateProvider is implemented by fleet backends that can report the
// scene-level envelope. Optional: a backend without it has no scene hash and
// no disabled-lane list, which every consumer must tolerate.
//
// THE BOOL IS NOT OPTIONAL AND IT IS NOT DEFENSIVE. It reports whether the
// envelope has EVER been observed, and it exists because the two states this
// type can be in are indistinguishable by value: "we have not polled yet" and
// "nothing is disabled" both produce an empty DisabledPaths. Springfield has
// four disabled lanes right now, so during every window before the first
// successful poll — boot, reconnect, a backend that does not implement this
// at all — a consumer reading the slice alone renders those four as enabled.
// That is precisely the false reassurance the field was carried to prevent.
//
// Returning (SceneState, bool) rather than leaning on ObservedAt.IsZero()
// makes the distinction impossible to skip rather than merely available: the
// caller cannot get the value without also being handed the question. This is
// "no data, zero and not applicable must look different" (see
// docs/ui-style-guide.md) enforced at the type, which is where that rule says
// it belongs — a renderer cannot recover a difference that was destroyed
// upstream.
type SceneStateProvider interface {
	GetSceneState() (SceneState, bool)
}

// RobotMapDownloader fetches one robot's onboard map verbatim.
//
// Optional, and separate from every other fleet call because it is a different
// SHAPE of call: megabytes, on demand, from one named robot, rather than the
// fleet-wide poll everything else here does. A backend without it simply has no
// area or reflector data — which is the state Core was in before this existed.
//
// THIS IS NOT A POLL AND MUST NOT BECOME ONE. The map is fetched only when the
// hash already arriving on /robotsStatus has moved. The original design refused
// a second connection to every robot because RDS already aggregates; asking RDS
// to relay one call to one robot keeps that.
//
// Returns the bytes the robot sent, unaltered. The content hash is taken over
// them, so any re-encoding on the way through would destroy the only thing that
// makes "this map is unchanged" answerable.
type RobotMapDownloader interface {
	DownloadRobotMap(vehicleID, mapName string) ([]byte, error)
}

// DeviceConfigReader fetches one robot's Device Config model file verbatim
// (RoboKit #1500 through the RDS relay) — the document the Robots page's
// Device Config tab flattens into comparison rows.
//
// Optional, with RobotMapDownloader's charter exactly: one named robot, on
// demand, never a poll. A backend without it (the simulator) has no Device
// Config pull, and the tab's Pull button gates on the type assertion rather
// than the page guessing.
//
// Returns the bytes the robot sent, unaltered. THE CALLER SANITIZES BEFORE
// STORING: the live payload carries the ESP32 mesh wifi password in the
// clear (measured 2026-11-19, evidence/README.md), so raw fidelity matters
// for the parse and the hash, and the fingerprint policy belongs to the
// pull path, not to the wire adapter.
type DeviceConfigReader interface {
	ReadDeviceConfig(vehicleID string) ([]byte, error)
}

// GlobalParamsReader fetches one robot's global parameter set verbatim
// (RoboKit #1400 through the RDS relay) — the set the Robots page's Global
// Parameter tab compares.
//
// Optional, with DeviceConfigReader's charter exactly: one named robot, on
// demand, never a poll. A backend without it (the simulator) has no global
// parameter pull, and the tab's Pull button gates on the type assertion
// rather than the page guessing.
//
// Returns the bytes the robot sent, unaltered. THE CALLER SANITIZES BEFORE
// STORING (the family discipline; no credential-keyed param has been
// measured on either model, but the guard is the point). READ-ONLY, and
// there is deliberately no writer sibling: the tab is a view, never another
// write path onto the robots (June-incident discipline).
type GlobalParamsReader interface {
	ReadGlobalParams(vehicleID string) ([]byte, error)
}

// TableTurner is the OPTIONAL backend capability for turning a robot's jack
// table while it stands at a node, before it lifts or sets down there
// (dispatch's table turn). A backend without it cannot turn a table, and the
// node page refuses a turn angle on such a fleet rather than holding every
// lift there for a turn that cannot come.
//
// THE TURN IS SENT WHILE THE ROBOT IS PARKED AT A WAIT, never between blocks
// of one task: recognize, drive-under and lift run as one robot task with no
// gap in it (field test 2026-11-10, turntable-bintask-2026-11-10/BRIEF §2).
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
// (about 2°). The robot settled at 1.569 for a 1.57 send, 2026-11-10.
const TableTurnTolerance = 0.035

// TaskStatusRunning is Robokit's task_status while the robot is executing a
// task. A #3057 holds it for the whole turn (measured 2026-11-10: 2 from the
// send until the table settled, then 4), so a table that reads its angle while
// the task still runs has not finished turning.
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

// RobotAlarm is a vendor-neutral active robot alarm (Q-026). JSON tags match
// domain.PrimaryFailureReason's seerRobotAlarm so a marshaled []RobotAlarm
// feeds the failure classifier directly when snapshotted onto a mission.
//
// Times and Timestamp are the vendor's repeat count and last-raised time (unix
// seconds), carried as OrderMessage already carries them. The hourly onset
// count (engine/robot_hours.go) reads Timestamp: a code that stays in the list
// but whose Timestamp moved was raised again, which a present/absent diff of
// two polls cannot see. Zero means the vendor did not say.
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
// carried: every control handle in every plant scene has z = 0, and the map
// is a plan view that has nowhere to put a third axis.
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
// few numbers per lidar.
//
// Optional, and separate from every other fleet call for the same reason as
// RobotMapDownloader: a different SHAPE of call — tens of kilobytes from one
// named robot, rather than the fleet-wide poll everything else here does. A
// backend without it (the simulator) simply has no lidar data.
//
// THIS IS NOT A POLL AND MUST NOT BECOME ONE beyond a frame per parked robot
// per hour (engine/robot_lidar.go). The frame comes through the fleet
// manager's relay to the robot, never a connection from Core to a robot: RDS
// already aggregates, and asking it to relay one call to one robot keeps that.
//
// The beams are reduced and discarded inside the backend; nothing above it
// sees one.
type LidarFrameReader interface {
	ReadLidarFrames(vehicleID string) ([]LidarStats, error)
}

// LidarStats is one lidar's frame reduced. The rssi quartiles are over VALID
// beams only (by the robot's own valid flag, never by the rssi value) and nil
// when no beam was valid. NearValid counts valid beams closer than 0.3 m. It is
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
