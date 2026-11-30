package www

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// TestParseReleaseRequest_RejectsBareBody: an empty body is an error naming
// called_by, suitable for a 400.
//
// Scar: in a plant test a bare-body POST to a release endpoint reached Core
// with called_by="" and remaining_uop=<nil>, which skipped the manifest sync
// with nothing said.
func TestParseReleaseRequest_RejectsBareBody(t *testing.T) {
	t.Parallel()
	r := httptest.NewRequest(http.MethodPost, "/release", nil)
	// httptest.NewRequest with nil body sets ContentLength = 0.

	_, err := parseReleaseRequest(r)
	if err == nil {
		t.Fatal("parseReleaseRequest accepted bare body, want error")
	}
	if !strings.Contains(err.Error(), "called_by") {
		t.Errorf("error %q does not mention called_by", err.Error())
	}
}

// TestParseReleaseRequest_DefaultsEmptyCalledBy: a well-formed JSON body with
// a missing or blank called_by is defaulted to "operator_station", not
// refused. The audit stays attributable (the order's process node and
// station id name the station), and refusing the operator's RELEASE is the
// worse outcome.
func TestParseReleaseRequest_DefaultsEmptyCalledBy(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		body string
	}{
		{"missing", `{}`},
		{"empty", `{"called_by": ""}`},
		{"whitespace", `{"called_by": "   "}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/release",
				bytes.NewBufferString(tc.body))
			r.ContentLength = int64(len(tc.body))

			req, err := parseReleaseRequest(r)
			if err != nil {
				t.Fatalf("parseReleaseRequest rejected body %q: %v", tc.body, err)
			}
			if req.CalledBy != "operator_station" {
				t.Errorf("CalledBy = %q, want %q", req.CalledBy, "operator_station")
			}
		})
	}
}

// TestParseReleaseRequest_RejectsMalformedJSON verifies that a malformed
// body is surfaced as an error rather than falling through. The decoder's
// error is returned as-is; the callers pass it to writeError.
func TestParseReleaseRequest_RejectsMalformedJSON(t *testing.T) {
	t.Parallel()
	body := `{"called_by": "ok", "qty_by_part": 123}` // qty_by_part should be a map
	r := httptest.NewRequest(http.MethodPost, "/release", bytes.NewBufferString(body))
	r.ContentLength = int64(len(body))

	_, err := parseReleaseRequest(r)
	if err == nil {
		t.Fatal("parseReleaseRequest accepted malformed body, want error")
	}
}

// TestParseReleaseRequest_AcceptsWellFormedBody verifies the happy path:
// a body with called_by and any combination of disposition + qty_by_part
// is accepted, and every field flows through to the returned struct.
func TestParseReleaseRequest_AcceptsWellFormedBody(t *testing.T) {
	t.Parallel()
	body := `{"disposition": "capture_lineside", "qty_by_part": {"PART-A": 5}, "called_by": "stephen-station-7"}`
	r := httptest.NewRequest(http.MethodPost, "/release", bytes.NewBufferString(body))
	r.ContentLength = int64(len(body))

	req, err := parseReleaseRequest(r)
	testutil.MustNoErr(t, err, "parseReleaseRequest")
	if req.Disposition != "capture_lineside" {
		t.Errorf("Disposition = %q, want %q", req.Disposition, "capture_lineside")
	}
	if req.CalledBy != "stephen-station-7" {
		t.Errorf("CalledBy = %q, want %q", req.CalledBy, "stephen-station-7")
	}
	if req.QtyByPart["PART-A"] != 5 {
		t.Errorf("QtyByPart[PART-A] = %d, want 5", req.QtyByPart["PART-A"])
	}
}

// TestParseReleaseRequest_AcceptsMinimalBody verifies that a body carrying
// only called_by (no disposition, no qty_by_part) is accepted: a release
// with no chosen disposition, which the engine maps to the zero-value
// ReleaseDisposition (no manifest action at Core).
func TestParseReleaseRequest_AcceptsMinimalBody(t *testing.T) {
	t.Parallel()
	body := `{"called_by": "orders-page"}`
	r := httptest.NewRequest(http.MethodPost, "/release", bytes.NewBufferString(body))
	r.ContentLength = int64(len(body))

	req, err := parseReleaseRequest(r)
	testutil.MustNoErr(t, err, "parseReleaseRequest")
	if req.CalledBy != "orders-page" {
		t.Errorf("CalledBy = %q, want %q", req.CalledBy, "orders-page")
	}
	if req.Disposition != "" {
		t.Errorf("Disposition = %q, want empty", req.Disposition)
	}
	if req.QtyByPart != nil {
		t.Errorf("QtyByPart = %v, want nil", req.QtyByPart)
	}
}
