package rds

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"shingo/protocol/testutil"
)

// TestGeneralRobokitAPI_RejectsWhatRDSActuallyReturns pins the proxy guard
// against the bodies Springfield's RDS returned: a refusal in `code`, one in
// the documented `ret_code`, and a status-ok envelope that relayed nothing.
//
// Scar: the status probe read only `ret_code`, which RDS does not send, and
// nothing checked for a relay that returned no payload, so every failed relay
// came back as success. Only the map parse refused those bodies, by luck: an
// error body that parsed as an empty map would have versioned every area and
// reflector to gone in one sync.
func TestGeneralRobokitAPI_RejectsWhatRDSActuallyReturns(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{
			// The error shape RDS sends: `code`, not `ret_code`.
			name: "non-zero code",
			body: `{"code":50001,"create_on":"2026-08-07T19:14:26Z","msg":"generalRobokitAPI error: cmd is not json object"}`,
			want: "code 50001",
		},
		{
			// The documented spelling, kept because the vendor uses one and
			// documents the other.
			name: "non-zero ret_code",
			body: `{"ret_code":1001,"err_msg":"robot unreachable"}`,
			want: "ret_code 1001",
		},
		{
			// The one a status field cannot catch: RDS accepts the call, does
			// not reach the robot, and reports success in 56 bytes.
			name: "status ok but nothing relayed",
			body: `{"code":0,"create_on":"2026-08-07T19:13:26Z","msg":"ok"}`,
			want: "relayed no payload",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK) // the proxy always says 200
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c := NewClient(srv.URL, time.Second)
			got, err := c.GeneralRobokitAPI(GeneralRobokitRequest{
				Vehicle: "AMR-01", Port: RobokitPortConfig, Code: RobokitCodeDownloadMap,
			}, 5*time.Second)
			if err == nil {
				t.Fatalf("accepted a failed relay as success (%d bytes) -- this is the "+
					"only guard on the path, and downstream refusal is luck rather "+
					"than design: an error body that PARSED as an empty map would "+
					"version every area and reflector to gone", len(got))
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want it to mention %q", err, tc.want)
			}
		})
	}
}

// TestGeneralRobokitAPI_AcceptsARelayedPayload pins that a short but genuine
// payload passes the size floor, unaltered.
func TestGeneralRobokitAPI_AcceptsARelayedPayload(t *testing.T) {
	t.Parallel()
	body := `{"code":0,"msg":"ok","current_map":"SPRAMRMAP","current_map_md5":"a54877","map_files_info":[{"name":"SPRAMRMAP","size":7654321}],"padding":"` +
		strings.Repeat("x", 120) + `"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, time.Second)
	got, err := c.GeneralRobokitAPI(GeneralRobokitRequest{
		Vehicle: "AMR-01", Port: RobokitPortStatus, Code: RobokitCodeModelFile,
	}, 5*time.Second)
	testutil.MustNoErr(t, err, "rejected a genuine payload")
	if len(got) != len(body) {
		t.Errorf("got %d bytes, want %d -- the body must arrive unaltered, or the "+
			"content hash over it means nothing", len(got), len(body))
	}
}

// TestRobokitCommand_AcceptsTheRobotsAckAndNothingElse pins that a command is
// judged by the robot's ret_code, not by the size floor: the robot's whole
// answer to #3057 (its fixture, as a Hopkinsville robot sent it) is 57 bytes,
// which the payload floor would refuse every time.
func TestRobokitCommand_AcceptsTheRobotsAckAndNothingElse(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		body string
		want string // "" = accepted
	}{
		{name: "the robot's ack", body: `{"create_on":"2026-11-11T04:34:09.607+0800","ret_code":0}`},
		{name: "RDS error envelope", body: `{"code":50001,"msg":"generalRobokitAPI error: cmd is not json object"}`, want: "code 50001"},
		{name: "robot refusal", body: `{"ret_code":40000,"err_msg":"spin not allowed"}`, want: "ret_code 40000"},
		{
			// RDS answered and the robot did not: the envelope the payload floor
			// exists for, which a command must refuse on the missing ret_code.
			name: "RDS ok with no robot answer",
			body: `{"code":0,"create_on":"2026-08-07T19:13:26Z","msg":"ok"}`,
			want: "no ret_code",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got GeneralRobokitRequest
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Errorf("decode request: %v", err)
				}
				if _, err := w.Write([]byte(tc.body)); err != nil {
					t.Errorf("write the reply: %v", err)
				}
			}))
			defer srv.Close()

			err := NewClient(srv.URL, time.Second).TurnTable("AMR-05", 1.57, 5*time.Second)
			if tc.want == "" {
				testutil.MustNoErr(t, err, "refused the robot's ack")
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
			if got.Vehicle != "AMR-05" || got.Port != RobokitPortNav || got.Code != RobokitCodeSpin {
				t.Errorf("sent vehicle=%q port=%d code=%d, want AMR-05 %d %d",
					got.Vehicle, got.Port, got.Code, RobokitPortNav, RobokitCodeSpin)
			}
			cmd, err := json.Marshal(got.Cmd)
			testutil.MustNoErr(t, err, "marshal the sent cmd")
			if string(cmd) != `{"robot_spin_angle":1.57,"spin_direction":0}` {
				t.Errorf("sent cmd %s, want the absolute angle by the nearest way", cmd)
			}
		})
	}
}
