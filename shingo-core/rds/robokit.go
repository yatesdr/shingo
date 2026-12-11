package rds

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// The Robokit proxy: how Core reaches a robot's own map, its model file, its
// table turn, and once an hour a parked robot's laser frame (rds/lidar.go).
//
// RDS's own HTTP surface has no area or reflector endpoint (its /scene returns
// advancedAreaList: []): they exist only in each robot's onboard .smap, on
// Robokit ports a plant network may not route from Core. /generalRobokitAPI
// relays a Robokit call to a named robot and port over RDS's own connection
// to it. It should stay off the robot poll: the map is fetched on a hash
// change (fleet.RobotMapDownloader), the laser frame once per parked robot per
// hour (engine/robot_lidar.go).

// Robokit port numbers.
const (
	RobokitPortStatus  = 19204
	RobokitPortControl = 19205
	RobokitPortNav     = 19206
	RobokitPortConfig  = 19207
)

// Robokit API codes used here.
const (
	RobokitCodeDownloadMap = 4011 // robot_config_downloadmap
	RobokitCodeModelFile   = 1500 // robot_status_model_req — the Device Config model file
	RobokitCodeParams      = 1400 // robot_status_params_req — the global parameter set
)

// GeneralRobokitRequest is the proxy envelope.
type GeneralRobokitRequest struct {
	Vehicle string `json:"vehicle"`
	Port    int    `json:"port"`
	Code    int    `json:"code"`
	Cmd     any    `json:"cmd,omitempty"`
	// command marks a call that changes something on the robot and has no
	// payload (RobokitCommand): the empty-relay floor does not apply to it, and
	// the robot's ret_code is read instead. Not on the wire.
	command bool
}

// GeneralRobokitAPI relays a Robokit call through RDS and returns the raw
// response body. Raw bytes, not a decoded struct: a map is megabytes of JSON
// of which the caller parses a few lists and archives the rest compressed, and
// the archived bytes are the bytes the robot sent, which is what makes a
// content hash mean anything (a re-marshal would drift key order).
//
// It refuses a relay that failed under an HTTP 200, and a payload call that
// relayed nothing (minRelayedBody).
// PIN: TestGeneralRobokitAPI_RejectsWhatRDSActuallyReturns
func (c *Client) GeneralRobokitAPI(req GeneralRobokitRequest, timeout time.Duration) ([]byte, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("rds robokit marshal: %w", err)
	}
	fullURL := c.url("/generalRobokitAPI")
	c.dbg("-> POST %s vehicle=%s port=%d code=%d", fullURL, req.Vehicle, req.Port, req.Code)
	start := time.Now()

	// Its own client: a map download is orders of magnitude slower than any
	// other call here, and the shared timeout, tuned for the robot poll, would
	// turn a working fetch into what reads as a robot fault.
	hc := &http.Client{Timeout: timeout}
	resp, err := hc.Post(fullURL, "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("rds robokit POST: %w", err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("rds robokit read: %w", err)
	}
	c.dbg("<- POST /generalRobokitAPI %d %d bytes in %dms",
		resp.StatusCode, len(data), time.Since(start).Milliseconds())
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("rds robokit: HTTP %d: %s", resp.StatusCode, truncate(data, 256))
	}
	// A failed relay (unreachable robot, bad map name, refused port) comes
	// back HTTP 200 with a non-zero status in the body: RDS sends `code`, its
	// docs say `ret_code`, so both are read. Trusted, an error body would be
	// archived as a map with every reflector gone.
	// PIN: TestGeneralRobokitAPI_RejectsWhatRDSActuallyReturns
	var probe struct {
		Code    *int   `json:"code"`
		RetCode *int   `json:"ret_code"`
		Msg     string `json:"msg"`
		ErrMsg  string `json:"err_msg"`
	}
	if err := json.Unmarshal(data, &probe); err == nil {
		status, field := (*int)(nil), ""
		if probe.RetCode != nil && *probe.RetCode != 0 {
			status, field = probe.RetCode, "ret_code"
		} else if probe.Code != nil && *probe.Code != 0 {
			status, field = probe.Code, "code"
		}
		if status != nil {
			msg := probe.ErrMsg
			if msg == "" {
				msg = probe.Msg
			}
			return nil, fmt.Errorf("rds robokit: vehicle %s port %d code %d returned %s %d: %s",
				req.Vehicle, req.Port, req.Code, field, *status, msg)
		}
	}
	// A payload call that relayed nothing is a failure too: RDS can accept
	// the call, not reach the robot, and answer a bare {"code":0,"msg":"ok"},
	// which no status field catches; only the size does. A command
	// (RobokitCommand) has no payload and is judged by the robot's ret_code.
	// PIN: TestGeneralRobokitAPI_RejectsWhatRDSActuallyReturns
	if !req.command && len(data) < minRelayedBody {
		return nil, fmt.Errorf(
			"rds robokit: vehicle %s port %d code %d relayed no payload (%d bytes, status ok) -- "+
				"RDS accepted the call and did not reach the robot; the proxy is not relaying",
			req.Vehicle, req.Port, req.Code, len(data))
	}
	return data, nil
}

// minRelayedBody is the smallest body that could contain a relayed payload
// rather than a bare status envelope (RDS's OK envelope is 56 bytes). It is
// crude on purpose: every payload asked for (a map list, a laser frame, a map)
// is far larger, so it needs no response's shape.
const minRelayedBody = 200

// RobokitCommand relays a Robokit command through RDS: a call that changes
// something on the robot and answers only whether it took it. Success is the
// robot's ret_code, present and zero. GeneralRobokitAPI refuses a non-zero
// `code` or `ret_code`; RDS's own {"code":0,"msg":"ok"} (RDS answered, the
// robot did not) is refused here for its missing ret_code, as a command's
// answer ({"create_on":…,"ret_code":0}, 57 bytes) is under the size floor.
// PIN: TestRobokitCommand_AcceptsTheRobotsAckAndNothingElse
func (c *Client) RobokitCommand(req GeneralRobokitRequest, timeout time.Duration) error {
	req.command = true
	data, err := c.GeneralRobokitAPI(req, timeout)
	if err != nil {
		return err
	}
	var probe struct {
		RetCode *int `json:"ret_code"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return fmt.Errorf("rds robokit: vehicle %s port %d code %d: the reply is not JSON (%v): %s",
			req.Vehicle, req.Port, req.Code, err, truncate(data, 256))
	}
	if probe.RetCode == nil {
		return fmt.Errorf("rds robokit: vehicle %s port %d code %d: RDS answered with no ret_code (%s) -- "+
			"RDS took the call and the robot did not answer it",
			req.Vehicle, req.Port, req.Code, truncate(data, 256))
	}
	return nil // GeneralRobokitAPI has already refused a non-zero ret_code
}

// RobokitCodeSpin is #3057, robot_task_spin_req: turn the jack table. SEER's
// names run the other way round from what they describe: "spin" (3057) turns
// the table, "turn" (3056) rotates the robot body.
const RobokitCodeSpin = 3057

// TurnTable sends #3057 on the navigation port: turn the robot's jack table to
// rad, an ABSOLUTE angle in the robot's frame, by the nearest way. Absolute on
// purpose: sending it twice turns the table once, so a retry after a lost
// answer is safe; increase_spin_angle, the relative form, would turn it twice.
// The robot holds task_status at 2 for the whole turn, about 8 s for 90°.
func (c *Client) TurnTable(vehicle string, rad float64, timeout time.Duration) error {
	return c.RobokitCommand(GeneralRobokitRequest{
		Vehicle: vehicle,
		Port:    RobokitPortNav,
		Code:    RobokitCodeSpin,
		Cmd:     TableSpinCmd{RobotSpinAngle: rad, SpinDirection: 0},
	}, timeout)
}

// TableSpinCmd is #3057's body. SpinDirection 0 is the nearest way round (1
// counterclockwise, -1 clockwise).
type TableSpinCmd struct {
	RobotSpinAngle float64 `json:"robot_spin_angle"`
	SpinDirection  int     `json:"spin_direction"`
}

// DownloadMap fetches a robot's .smap verbatim: #4011 on the config port,
// through the proxy. Read-only: it downloads a map, and uploads or switches
// none.
func (c *Client) DownloadMap(vehicle, mapName string, timeout time.Duration) ([]byte, error) {
	return c.GeneralRobokitAPI(GeneralRobokitRequest{
		Vehicle: vehicle,
		Port:    RobokitPortConfig,
		Code:    RobokitCodeDownloadMap,
		Cmd:     map[string]string{"map_name": mapName},
	}, timeout)
}

// GetRobotModel fetches a robot's model file (the document RoboShop's Device
// Config tab renders) verbatim, for the Robots page's Device Config matrix:
// #1500 (robot_status_model_req) on the status port, whose answer #11500 is a
// bare model, top-level keys {model, deviceTypes}, a few hundred kilobytes.
// Read-only and on demand, as fleet.DeviceConfigReader says; the pull handler
// sanitizes credentials before anything is stored.
func (c *Client) GetRobotModel(vehicle string, timeout time.Duration) ([]byte, error) {
	return c.GeneralRobokitAPI(GeneralRobokitRequest{
		Vehicle: vehicle,
		Port:    RobokitPortStatus,
		Code:    RobokitCodeModelFile,
	}, timeout)
}

// ListRobotParams fetches a robot's global parameters — the set RoboShop's
// Parameter Configuration screen edits — verbatim, for the Robots page's
// Global Parameter tab.
//
// #1400 (robot_status_params_req) on the STATUS port: an EMPTY cmd asks for
// all parameters of all plugins (plugin and param are both optional filters;
// the tab never narrows — the full set is what option B stores, measured
// live 2026-12-10: ~100 KB, ~0.5 s, 552 params / 20 plugins on SJV-SW600
// v3.4.8.0011, same surface on W1500SL). The response #11400 is parsed by
// the globalparams package, NOT here — this returns the bytes the robot
// sent, unaltered, and the sanitize-before-store policy stays in the pull
// handler with the layers.
//
// Read-only, on demand, never on the poll — the GetRobotModel charter.
// No write family is ever wrapped: the tab is read-only, period
// (globalparams project SUMMARY, resolved #10).
func (c *Client) ListRobotParams(vehicle string, timeout time.Duration) ([]byte, error) {
	return c.GeneralRobokitAPI(GeneralRobokitRequest{
		Vehicle: vehicle,
		Port:    RobokitPortStatus,
		Code:    RobokitCodeParams,
		Cmd:     map[string]any{},
	}, timeout)
}
