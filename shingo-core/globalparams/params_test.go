package globalparams

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// The fixture is a REAL #1400 response — Springfield AMR-02, SJV-SW600,
// v3.4.8.0011, pulled read-only 2026-12-10 through the RDS relay — with its
// four RFC1918 values rewritten to TEST-NET 192.0.2.x (the plant-addresses
// rule the deviceconfig fixtures follow). The census pins are the numbers
// measured live that day: 552 params, 20 non-null plugins, 22 modified from
// default. Same param surface measured on Hopkinsville's W1500SL on the same
// firmware; AMR-01 on v3.4.8.6111 measured 561 (firmware diverges the set,
// the model does not).
const fixturePath = "testdata/amr02-sjvsw600-1400.json"

func loadFixture(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return raw
}

// TestParse_Census pins the fixture's measured shape: the parse skips the
// null plugins (SoundPlayer, TaskManager measured null) and the scalar
// top-level keys (create_on, ret_code) BY SHAPE — the plugin set varies with
// firmware, so no allowlist — and a body with no parameters at all is an
// error (the relay's bare-envelope belt-under).
func TestParse_Census(t *testing.T) {
	set, _, err := Parse(loadFixture(t))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(set) != 20 {
		t.Errorf("plugins = %d, want 20 (the 23 key set minus null plugins and scalars)", len(set))
	}
	rows := set.Rows()
	if len(rows) != 552 {
		t.Errorf("params = %d, want 552 (measured live)", len(rows))
	}
	modified := 0
	for _, r := range rows {
		if r.Modified() {
			modified++
		}
	}
	if modified != 22 {
		t.Errorf("modified = %d, want 22 (the plant-wide safety tuning measured live)", modified)
	}
}

// TestParse_RejectsEmptyBody: the relay can answer HTTP 200 with a bare
// status envelope (measured at Springfield 2026-08-07); GeneralRobokitAPI's
// size floor catches the usual case, and this is the belt under it — an
// empty or scalar-only body must not parse as "a robot with no parameters".
func TestParse_RejectsEmptyBody(t *testing.T) {
	for name, body := range map[string]string{
		"bare status":  `{"code":0,"msg":"ok"}`,
		"null plugins": `{"SoundPlayer":null,"TaskManager":null}`,
		"scalars only": `{"create_on":"2026-12-10T16:48:53Z","ret_code":0}`,
	} {
		if _, _, err := Parse([]byte(body)); err == nil {
			t.Errorf("%s: parsed a body with no parameters", name)
		}
	}
}

// TestParse_PerEntrySkipping pins round 1 indigo-kestrel #1 and round 2
// indigo-kestrel #3/#4: one malformed entry (a firmware writing "advanced"
// as 0/1, a non-object entry, a literal null) costs THAT param — never its
// whole plugin — the skip is counted, never silent, a plugin whose every
// entry fails vanishes while others survive, and a body where everything
// fails still errors with the count in the message. The fixture's plugin
// bodies are all clean (measured: 552 entries, zero skips), so this writes
// the shapes by hand.
func TestParse_PerEntrySkipping(t *testing.T) {
	body := `{
		"MoveFactory": {
			"MaxSpeed": {"value": 0.33, "defaultValue": 1.0, "type": "double"},
			"BadNumber": {"value": 0.33, "defaultValue": 1.0, "type": "double", "advanced": 0},
			"NotAnObject": 5,
			"IsNull": null,
			"MaxAcc": {"value": 0.5, "defaultValue": 1.0, "type": "double"}
		},
		"NetProtocol": {
			"RobotName": {"value": "AMR-02", "defaultValue": "AMB-01", "type": "string"}
		},
		"AllBad": {
			"a": {"advanced": 0},
			"b": 5
		},
		"create_on": "2026-12-10T16:48:53Z",
		"SoundPlayer": null
	}`
	set, skipped, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if skipped != 5 {
		t.Errorf("skipped = %d, want 5 (BadNumber's numeric advanced, NotAnObject's non-object body, IsNull's literal null, AllBad's two failed entries)", skipped)
	}
	if len(set) != 2 {
		t.Fatalf("plugins = %d, want 2 — MoveFactory and NetProtocol; AllBad (every entry failed) must vanish", len(set))
	}
	if len(set["MoveFactory"]) != 2 {
		t.Errorf("MoveFactory params = %d, want the 2 good ones (MaxSpeed, MaxAcc)", len(set["MoveFactory"]))
	}
	if _, ok := set["MoveFactory"]["MaxSpeed"]; !ok {
		t.Error("MaxSpeed lost to its sibling's malformed entry")
	}
}

// TestParse_AllBadBodyStillErrors pins the belt under the per-entry skip:
// a body whose plugins all fail entirely (or hold no good entry) is an
// error carrying the skip count — never "a robot with no parameters"
// stored silently (round 2, indigo-kestrel #3b).
func TestParse_AllBadBodyStillErrors(t *testing.T) {
	_, _, err := Parse([]byte(`{"MoveFactory": {"a": 5, "b": 6}, "NetProtocol": {"c": 7}}`))
	if err == nil {
		t.Fatal("all-bad body parsed as a valid empty set")
	}
	if !strings.Contains(err.Error(), "3 skipped") {
		t.Errorf("error = %q, want the skip count in the message", err)
	}
}

// TestEqual_FloatTolerance pins the 1e-4 rule with the live evidence: the
// worst measured noise is MaxSpinRotAcc 29.99999 vs 29.999999999999996
// (1e-5 — one firmware build truncates to five decimals); the smallest
// measured real modification is ObsExpansion 0.1 → 0.04 (6e-2). 1e-4 sits
// between; 1e-6 would not (it is below the noise).
func TestEqual_FloatTolerance(t *testing.T) {
	if !Equal("double", "29.99999", "29.999999999999996") {
		t.Error("float noise (1e-5 apart) must compare equal")
	}
	if Equal("double", "0.1", "0.04") {
		t.Error("0.06 apart is a real modification, must compare unequal")
	}
	if Equal("double", "1.0", "1.0") != true {
		t.Error("identical values compare equal")
	}
	if Equal("uint32", "20", "5") {
		t.Error("non-float types compare exactly")
	}
	if !Equal("string", "AMR-02", "AMR-02") || Equal("string", "AMR-02", "AMR-03") {
		t.Error("strings compare exactly")
	}
	if !Equal("", "true", "true") || Equal("", "true", "false") {
		t.Error("untyped values compare exactly")
	}
}

// TestRow_ModifiedFloatNoise: a row whose value differs from its default by
// float noise is NOT modified — the tab must not grow permanent noise rows
// on a mixed-firmware fleet.
func TestRow_ModifiedFloatNoise(t *testing.T) {
	r := Row{Plugin: "MoveFactory", Param: "MaxSpinRotAcc", Type: "double",
		Value: "29.99999", Default: "29.999999999999996"}
	if r.Modified() {
		t.Error("float noise must not read as modified")
	}
	r.Value = "30.0"
	if r.Modified() {
		t.Error("30.0 vs 29.999999999999996 is noise, not modified")
	}
	r.Value = "5.0"
	if !r.Modified() {
		t.Error("a real change must read as modified")
	}
}

// TestValueString pins the canonical rendering: JSON numbers arrive as
// float64 and print without inventing digits, bools as true/false, strings
// verbatim, nil as "".
func TestValueString(t *testing.T) {
	cases := []struct {
		in   any
		want string
	}{
		{30.0, "30"},
		{29.999999999999996, "29.999999999999996"},
		{0.33, "0.33"},
		{true, "true"},
		{"AMR-02", "AMR-02"},
		{nil, ""},
	}
	for _, c := range cases {
		if got := ValueString(c.in); got != c.want {
			t.Errorf("ValueString(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestRows_DeterministicOrder: the row order (plugin, then param) must not
// depend on map iteration — the flat display's invisible sort.
func TestRows_DeterministicOrder(t *testing.T) {
	set, _, err := Parse(loadFixture(t))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	a, b := set.Rows(), set.Rows()
	if len(a) != len(b) {
		t.Fatalf("row counts differ between two Rows() calls: %d vs %d", len(a), len(b))
	}
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("row %d differs between two Rows() calls: %+v vs %+v", i, a[i], b[i])
		}
	}
}

// TestSanitize_FingerprintsCredentialKeys: no credential-keyed param exists
// in the measured sets of either model (2026-12-10, both plants — the guard
// is for the day one appears), so this test writes one and proves the
// discipline: the value never reaches the rows as itself, and the
// fingerprint still compares.
func TestSanitize_FingerprintsCredentialKeys(t *testing.T) {
	set := Set{"NetProtocol": {
		"password":  {Value: "hunter2", DefaultValue: "", Type: "string"},
		"RobotName": {Value: "AMR-02", DefaultValue: "AMB-01", Type: "string"},
	}}
	Sanitize(set)
	v := ValueString(set["NetProtocol"]["password"].Value)
	if v == "hunter2" || v == "" {
		t.Fatalf("password value = %q, want a fingerprint", v)
	}
	if len(v) < 20 {
		t.Errorf("fingerprint %q looks too short to be a sha256 hex", v)
	}
	if got := ValueString(set["NetProtocol"]["RobotName"].Value); got != "AMR-02" {
		t.Errorf("non-credential value altered: %q", got)
	}
}

// TestWithDisplay_CollisionQualifier: names unique across plugins show
// bare; the measured collisions (ModbusIP in DSPChassis and SeerRoller,
// ModbusPort ×3) get the plugin qualifier — the deviceconfig rule: the
// qualifier reappears only when needed.
func TestWithDisplay_CollisionQualifier(t *testing.T) {
	set, _, err := Parse(loadFixture(t))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	rows := WithDisplay(set.Rows())
	byName := map[string][]RobotRow{}
	for _, r := range rows {
		byName[r.Param] = append(byName[r.Param], r)
	}
	if len(byName["ModbusIP"]) != 2 {
		t.Fatalf("fixture ModbusIP rows = %d, want the measured 2", len(byName["ModbusIP"]))
	}
	for _, r := range byName["ModbusIP"] {
		want := "ModbusIP (" + r.Plugin + ")"
		if r.Display != want {
			t.Errorf("ModbusIP display = %q, want %q", r.Display, want)
		}
	}
	for _, r := range byName["MaxSpeed"] {
		if r.Display != "MaxSpeed" {
			t.Errorf("unique name MaxSpeed display = %q, want bare", r.Display)
		}
	}
}

// TestBuildView_UnionAndCells: two robots, one param set each — the union
// row carries both robots' (value, own-default) pairs, the display rules
// hold, and the master comparison is deliberately ABSENT (client-side by
// spec; the view ships pairs, not states).
func TestBuildView_UnionAndCells(t *testing.T) {
	mk := func(v, d string, group string) Pull {
		return Pull{Vehicle: "AMR-02", PulledAt: time.Date(2026, 12, 10, 17, 0, 0, 0, time.UTC), Rows: []Row{
			{Plugin: "MoveFactory", Param: "MaxSpeed", Value: v, Default: d, Group: group, Type: "double"},
			{Plugin: "MoveFactory", Param: "ObsDecDist", Value: "5.0", Default: "3.0", Group: "Safety", Type: "double"},
		}}
	}
	a := mk("0.33", "1.0", "Navigation")
	b := mk("0.33", "1.0", "Navigation")
	b.Vehicle = "AMR-03"
	b.Rows[1].Value = "3.0" // AMR-03 at its own default: the drift shape
	pulls := map[string]Pull{"AMR-02": a, "AMR-03": b}
	view := BuildView([]string{"AMR-02", "AMR-03"}, pulls)
	if len(view.Rows) != 2 {
		t.Fatalf("rows = %d, want the union 2", len(view.Rows))
	}
	if view.Rows[0].Param != "MaxSpeed" || view.Rows[0].Display != "MaxSpeed" {
		t.Errorf("first row = %+v, want MaxSpeed bare", view.Rows[0])
	}
	if view.Rows[0].Cells["AMR-02"] != (ViewCell{Value: "0.33", Default: "1.0"}) {
		t.Errorf("AMR-02 cell = %+v", view.Rows[0].Cells["AMR-02"])
	}
	if view.Rows[1].Cells["AMR-03"] != (ViewCell{Value: "3.0", Default: "3.0"}) {
		t.Errorf("AMR-03 ObsDecDist cell = %+v, want value==default (the drift pair)", view.Rows[1].Cells["AMR-03"])
	}
	if _, err := json.Marshal(view); err != nil {
		t.Errorf("view must marshal: %v", err)
	}
}

// TestBuildView_FleetDivergenceRow: a param only one robot has (the AMR-01
// firmware-presence case, 22/13 measured) still gets its union row, with a
// cell for the robot that has it and none for the robot that lacks it —
// the page renders the missing side as an absent cell.
func TestBuildView_FleetDivergenceRow(t *testing.T) {
	pulls := map[string]Pull{
		"AMR-01": {Vehicle: "AMR-01", Rows: []Row{
			{Plugin: "MoveFactory", Param: "BonjourEnabled", Value: "true", Default: "false", Type: "bool"},
		}},
		"AMR-02": {Vehicle: "AMR-02", Rows: []Row{
			{Plugin: "MoveFactory", Param: "MaxSpeed", Value: "0.33", Default: "1.0", Type: "double"},
		}},
	}
	view := BuildView([]string{"AMR-01", "AMR-02"}, pulls)
	if len(view.Rows) != 2 {
		t.Fatalf("rows = %d, want the union 2 (one param per robot)", len(view.Rows))
	}
	for _, r := range view.Rows {
		for _, v := range []string{"AMR-01", "AMR-02"} {
			if v == "AMR-02" && r.Param == "BonjourEnabled" {
				if _, ok := r.Cells[v]; ok {
					t.Errorf("AMR-02 must have no BonjourEnabled cell (firmware presence diff)")
				}
			}
		}
	}
}
