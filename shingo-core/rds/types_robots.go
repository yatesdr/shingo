package rds

// --- Robot types ---

// RobotsStatusResponse is the /robotsStatus envelope. Report is per robot; the
// fields beside it are fleet-wide and belong to no robot (fleet.SceneState
// carries them).
type RobotsStatusResponse struct {
	Response
	Report []RobotStatus `json:"report,omitempty"`
	// SceneMD5 hashes the RDS scene that scenesync mirrors into
	// scene_points/scene_edges: the engine re-syncs the scene when it moves,
	// beside a daily floor and every fleet reconnect (Engine.mapSyncLoop).
	// It is not rbk_report.current_map_md5, which hashes the robot's own
	// onboard .smap; either can move without the other.
	SceneMD5 string `json:"scene_md5"`
	// DisablePaths / DisablePoints are the lanes and points an operator has
	// switched off in RoboShop. A disabled lane gathers no samples, so a map
	// drawn from telemetry alone shows it as never driven.
	DisablePaths  []DisabledID `json:"disable_paths"`
	DisablePoints []DisabledID `json:"disable_points"`
	// ModelMD5 is carried for the record only: one value per RDS, matching
	// no robot's #1500 model file, so it is not a map gate or a per-robot or
	// fleet-consistency signal.
	ModelMD5 string `json:"model_md5"`
}

// DisabledID is the vendor's one-key wrapper around a disabled lane or point
// id. It is an object rather than a bare string on the wire; unwrapping it
// here keeps that shape out of every consumer.
type DisabledID struct {
	ID string `json:"id"`
}

type RobotStatus struct {
	UUID             string         `json:"uuid"`
	VehicleID        string         `json:"vehicle_id"`
	ConnectionStatus int            `json:"connection_status"`
	Dispatchable     bool           `json:"dispatchable"`
	IsError          bool           `json:"is_error"`
	ProcBusiness     bool           `json:"procBusiness"`
	NetworkDelay     int            `json:"network_delay"`
	BasicInfo        RobotBasicInfo `json:"basic_info"`
	RbkReport        RbkReport      `json:"rbk_report"`
	// IsLoaded is the robot-level "carrying something" bool, beside the deck's
	// jack.jack_isFull: a third opinion on "is the bin still on this robot",
	// so a disagreement among the three shows the inference is unsafe.
	IsLoaded     bool `json:"isLoaded"`
	CurrentOrder any  `json:"current_order"`
	// UnfinishedPath is the route RDS has planned for the robot and not yet
	// driven: bare point ids ("12", not "LM12"), the current point first, the
	// destination last; empty on an idle robot. finished_path also lists the
	// current point, so joining the two would draw it twice, and
	// area_resources_occupied[].path_occupied[] is traffic-control bookkeeping,
	// not a route; both are left off. The engine names the ids from the synced
	// scene (scenesync.PointIndex), which this package never sees.
	// PIN: TestGetRobotsStatus_UnfinishedPath
	UnfinishedPath []string `json:"unfinished_path"`
	// UndispatchableReason is RDS's own account of why a robot is not taking
	// work (fleet.Undispatchable).
	UndispatchableReason UndispatchableReason `json:"undispatchable_reason"`
	// LockInfo is who holds control of the robot. A robot whose lock another
	// holder has (undispatchable_reason.unlock != 0) stays undispatchable after
	// being set dispatchable, until control is released to RDS.
	LockInfo LockInfo `json:"lock_info"`
}

// LockInfo is RDS's per-robot control lock: whether one is held, and by whom.
type LockInfo struct {
	Locked   bool   `json:"locked"`
	NickName string `json:"nick_name"`
	IP       string `json:"ip"`
}

// UndispatchableReason is the seven-field struct RDS publishes per robot.
// CurrentMapInvalid is RDS holding a connected robot out of service for being
// on a map the fleet is not running (with DispatchableStatus 2).
type UndispatchableReason struct {
	CurrentMapInvalid  bool `json:"current_map_invalid"`
	UnconfirmedReloc   bool `json:"unconfirmed_reloc"`
	LowBattery         bool `json:"low_battery"`
	Disconnect         bool `json:"disconnect"`
	Suspended          bool `json:"suspended"`
	DispatchableStatus int  `json:"dispatchable_status"`
	Unlock             int  `json:"unlock"`
}

type RobotBasicInfo struct {
	IP           string   `json:"ip"`
	Model        string   `json:"model"`
	Version      string   `json:"version"`
	CurrentArea  []string `json:"current_area"`
	CurrentGroup string   `json:"current_group"`
	CurrentMap   string   `json:"current_map"`
	CtrlTemp     float64  `json:"controller_temp"`
	CtrlHumi     float64  `json:"controller_humi"`
	CtrlVoltage  float64  `json:"controller_voltage"`
}

type RbkReport struct {
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
	Angle float64 `json:"angle"`
	// Vx/Vy/W are the chassis velocity triple (m/s, m/s, rad/s). A parked
	// robot reports small non-zero noise (~1e-4), so these corroborate motion
	// and are no threshold: position delta between polls is the primary test.
	Vx float64 `json:"vx"`
	Vy float64 `json:"vy"`
	W  float64 `json:"w"`
	// Confidence is the robot's own localization confidence, 0.0–1.0. The
	// vendor's operator UI bands it >0.8 green, >0.3 yellow, else red; the
	// HMI tile reuses those cuts.
	//
	// SEER publishes a literal -0.0 as a sentinel: "no reflector-based
	// estimate here", read inside a map area whose reflectors are too few
	// (alarm 54018), with reloc_status unchanged. It is not a confidence of
	// zero and should not be averaged as one; AreaIDs explains it.
	Confidence float64 `json:"confidence"`
	// AreaIDs is the robot's current advanced-area membership from its own
	// onboard map ("8"), usually empty. It is not BasicInfo.CurrentArea, the
	// RDS scene's area ("Area-01", as scene_edges.area_name): only this one
	// explains the confidence sentinel, and RDS's /scene lists no advanced
	// areas and keeps no history, so a tick not stored here is gone.
	AreaIDs        []string `json:"area_ids"`
	BatteryLevel   float64  `json:"battery_level"`
	Charging       bool     `json:"charging"`
	CurrentStation string   `json:"current_station"`
	LastStation    string   `json:"last_station"`
	TaskStatus     int      `json:"task_status"`
	Blocked        bool     `json:"blocked"`
	Emergency      bool     `json:"emergency"`
	// RelocStatus is the localization state machine (Robokit API 1021 and the
	// rbk_report field table):
	//
	//	0 = FAILED    localization failed — the robot knows it is lost
	//	1 = SUCCESS   localization correct, operator-confirmed
	//	2 = RELOCING  actively relocating; the pose estimate is in flight
	//	3 = COMPLETED relocation finished but not yet operator-confirmed
	//
	// Only 2 makes Confidence meaningless. 0 and 3 are settled states that
	// mean different things and are both worth recording — see
	// store/robotconfidence for how they are kept but held out of statistics.
	RelocStatus         int         `json:"reloc_status"`
	Containers          []Container `json:"containers"`
	AvailableContainers int         `json:"available_containers"`
	TotalContainers     int         `json:"total_containers"`
	Odo                 float64     `json:"odo"`
	TodayOdo            float64     `json:"today_odo"`
	Time                int64       `json:"time"`
	TotalTime           int64       `json:"total_time"`
	Jack                JackReport  `json:"jack"`
	// Spin is the jack table's angle in the robot frame, radians, not the
	// chassis: SEER calls turning the table "spin" (#3057) and rotating the
	// body "turn" (#3056). A table sent 1.57 reads about 1.569 some 8 s later.
	// It is the read that says a table turn is done (fleet.TableOnAngle).
	Spin    float64   `json:"spin"`
	Voltage float64   `json:"voltage"`
	Current float64   `json:"current"`
	Alarms  RbkAlarms `json:"alarms"`
	// CurrentMapMD5 hashes the robot's own onboard .smap, which holds the
	// reflector positions and areas RDS does not expose. It is the change gate
	// for fetching the map (Engine.mapSyncPass), and, per robot, shows a fleet
	// split across maps: a sample from a robot on another map is snapped to a
	// scene it is not localizing against. The top-level model_md5 hashes the
	// robot model, not the map.
	CurrentMapMD5 string `json:"current_map_md5"`
	// CurrentMap is the loaded map's name, as basic_info.current_map; here so
	// a name and its hash read from one object.
	CurrentMap string `json:"current_map"`
	// Battery and thermal: RDS keeps no battery history, so this poll is the
	// one source of it (fleet.RobotStatus carries the block).
	BatteryTemperature float64 `json:"battery_temperature"`
	BatteryCycle       int     `json:"battery_cycle"`
	BatteryChargeCurr  float64 `json:"battery_charge_current"`
	BatteryChargeVolt  float64 `json:"battery_charge_voltage"`
	// MaxCharge* are the pack's rated ceilings, and may be -1.0, the vendor's
	// "unknown", not a negative current: a percentage-of-rated figure has to
	// test for it, as a ratio against -1 is silently backwards.
	BatteryMaxChargeCurr float64 `json:"battery_max_charge_current"`
	BatteryMaxChargeVolt float64 `json:"battery_max_charge_voltage"`
	BatteryManualConn    bool    `json:"battery_is_manually_connected"`
}

// RbkAlarms is the robot's active-alarm snapshot (SEER rbk_report.alarms).
// Severity is the array an alarm sits in:
// fatals > errors > warnings > notices. The flat top-level rbk_report.errors/
// warnings/… arrays carry a duplicate dynamic "<code>":<ts> key and are
// ignored in favor of this clean nested shape.
type RbkAlarms struct {
	Fatals   []RbkAlarm `json:"fatals"`
	Errors   []RbkAlarm `json:"errors"`
	Warnings []RbkAlarm `json:"warnings"`
	Notices  []RbkAlarm `json:"notices"`
}

// RbkAlarm is one SEER alarm: a 5xxxx robot code with a human desc. times is
// the repeat count; timestamp is unix seconds.
type RbkAlarm struct {
	Code      int    `json:"code"`
	Desc      string `json:"desc"`
	Times     int    `json:"times"`
	Timestamp int64  `json:"timestamp"`
	DateTime  string `json:"dateTime"`
}
type JackReport struct {
	JackLoadTimes int     `json:"jack_load_times"`
	JackHeight    float64 `json:"jack_height"`
	JackErrorCode int     `json:"jack_error_code"`
	// JackState is the deck's own state machine, Robokit's #11027
	// robot_status_jack_res enum:
	//
	//	0 loading   1 loading in place   2 unloading
	//	3 unloading in place             4 stop      0xFF execution failed
	//
	// 1 and 3 are the at-rest values: 1 a bin up on the deck (jack_height
	// about 0.06, jack_isFull true), 3 an empty deck. There is no unload
	// event: a set-down is a 2→3 change between polls, and jack_load_times
	// counts loads only, so it cannot stand in for one.
	JackState int `json:"jack_state"`
	// JackIsFull is the vendor's own "something is on the deck" bool, ingested
	// beside JackState because a disagreement between them would show the
	// inference is unsafe.
	JackIsFull bool `json:"jack_isFull"`
}

type Container struct {
	ContainerName string `json:"container_name"`
	GoodsID       string `json:"goods_id"`
	HasGoods      bool   `json:"has_goods"`
	Desc          string `json:"desc"`
}

type DispatchableRequest struct {
	Vehicles []string `json:"vehicles"`
	Type     string   `json:"type"` // "dispatchable", "undispatchable_unignore", "undispatchable_ignore"
}

type RedoFailedRequest struct {
	Vehicles []string `json:"vehicles"`
}

type ManualFinishRequest struct {
	Vehicles []string `json:"vehicles"`
}

type VehiclesRequest struct {
	Vehicles []string `json:"vehicles"`
}

type SwitchMapRequest struct {
	Vehicle string `json:"vehicle"`
	Map     string `json:"map"`
}
