package rds

import "log"

// --- Scene types (the /scene API's shape) ---

type SceneResponse struct {
	Response
	Scene *Scene `json:"scene,omitempty"`
}

type Pos3D struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	Z float64 `json:"z"`
}

type SceneProperty struct {
	Key         string   `json:"key"`
	Type        string   `json:"type"`
	StringValue string   `json:"stringValue,omitempty"`
	BoolValue   *bool    `json:"boolValue,omitempty"`
	Int32Value  *int     `json:"int32Value,omitempty"`
	DoubleValue *float64 `json:"doubleValue,omitempty"`
	Tag         string   `json:"tag,omitempty"`
	Value       string   `json:"value,omitempty"`
}

// FindProperty searches a property slice for a key.
func FindProperty(props []SceneProperty, key string) (SceneProperty, bool) {
	for _, p := range props {
		if p.Key == key {
			return p, true
		}
	}
	return SceneProperty{}, false
}

type AdvancedPoint struct {
	ClassName    string          `json:"className"`
	InstanceName string          `json:"instanceName"`
	Desc         string          `json:"desc,omitempty"`
	Dir          float64         `json:"dir"`
	IgnoreDir    bool            `json:"ignoreDir,omitempty"`
	Pos          Pos3D           `json:"pos"`
	Property     []SceneProperty `json:"property,omitempty"`
}

// CurveEnd is one endpoint of an advanced curve: the advanced point it
// attaches to (by instance name) plus its raw position.
type CurveEnd struct {
	InstanceName string `json:"instanceName"`
	Pos          Pos3D  `json:"pos"`
}

// AdvancedCurve is a drivable path segment between two advanced points
// (className e.g. "StraightPath", "BezierPath", "DegenerateBezier"; the
// instance name is conventionally "<from>-<to>").
//
// ControlPos1/ControlPos2 are the segment's two cubic-Bezier control handles,
// in the start→end direction. SEER writes them as top-level siblings of
// startPos/endPos, not inside Property, which carries no geometry. Some
// segments omit both keys, so they are pointers: absent stays absent instead
// of collapsing into a coordinate at the origin. Vendor properties beyond the
// endpoints and the handles are not modeled.
// PIN: TestAdvancedCurve_ControlPointsSurviveDecode
type AdvancedCurve struct {
	ClassName    string          `json:"className"`
	InstanceName string          `json:"instanceName"`
	StartPos     CurveEnd        `json:"startPos"`
	EndPos       CurveEnd        `json:"endPos"`
	ControlPos1  *Pos3D          `json:"controlPos1,omitempty"`
	ControlPos2  *Pos3D          `json:"controlPos2,omitempty"`
	Property     []SceneProperty `json:"property,omitempty"`
}

// ControlPoints returns the curve's two cubic-Bezier handles and whether they
// describe real geometry. The scene says "no handles" two ways: the keys
// omitted, or {0,0,0} twice. The origin is a real map coordinate, but an
// all-zero pair read as geometry drags a straight aisle through (0,0), so the
// pair reads as absent. PIN: TestAdvancedCurve_ZeroSentinelIsNotGeometry
//
// Either handle all-zero disqualifies the pair: taking a real handle for the
// sentinel costs sub-metre accuracy, the reverse tens of metres. A mixed pair
// (no plant scene has produced one) is drawn straight and logged, so the
// assumption breaking is seen. PIN: TestAdvancedCurve_MixedHandlesAnnounceThemselves
func (c AdvancedCurve) ControlPoints() (Pos3D, Pos3D, bool) {
	if c.ControlPos1 == nil || c.ControlPos2 == nil {
		return Pos3D{}, Pos3D{}, false
	}
	zero1, zero2 := *c.ControlPos1 == (Pos3D{}), *c.ControlPos2 == (Pos3D{})
	if zero1 != zero2 {
		log.Printf("WARNING rds scene: MIXED control handles on %s %q — one handle is the "+
			"all-zero sentinel and the other is real (controlPos1=%+v controlPos2=%+v); "+
			"drawn STRAIGHT. No plant scene has produced this pair before, so either SEER "+
			"changed how it spells no-handles or this segment carries one real handle "+
			"shingo is discarding — read the scene before trusting this lane's length",
			c.ClassName, c.InstanceName, *c.ControlPos1, *c.ControlPos2)
	}
	if zero1 || zero2 {
		return Pos3D{}, Pos3D{}, false
	}
	return *c.ControlPos1, *c.ControlPos2, true
}

type BinLocation struct {
	ClassName    string          `json:"className"`
	InstanceName string          `json:"instanceName"`
	Desc         string          `json:"desc,omitempty"`
	PointName    string          `json:"pointName"`
	GroupName    string          `json:"groupName,omitempty"`
	Pos          Pos3D           `json:"pos"`
	Property     []SceneProperty `json:"property,omitempty"`
}

type BinLocationGroup struct {
	BinLocationList []BinLocation `json:"binLocationList"`
}

type SceneMap struct {
	MapName string `json:"mapName"`
	MD5     string `json:"md5"`
	RobotID string `json:"robotId"`
}

type LogicalMap struct {
	AdvancedPoints   []AdvancedPoint    `json:"advancedPoints,omitempty"`
	BinLocationsList []BinLocationGroup `json:"binLocationsList,omitempty"`
	AdvancedCurves   []AdvancedCurve    `json:"advancedCurves,omitempty"`
	AdvancedBlocks   []any              `json:"advancedBlocks,omitempty"`
	AdvancedAreaList []any              `json:"advancedAreaList,omitempty"`
}

type Area struct {
	Name       string     `json:"name"`
	LogicalMap LogicalMap `json:"logicalMap"`
	Maps       []SceneMap `json:"maps,omitempty"`
	Pos        *Pos3D     `json:"pos,omitempty"`
}

type SceneRobotEntry struct {
	ID       string          `json:"id"`
	Property []SceneProperty `json:"property,omitempty"`
}

type RobotGroup struct {
	Name     string            `json:"name"`
	Desc     string            `json:"desc,omitempty"`
	Robot    []SceneRobotEntry `json:"robot,omitempty"`
	Property []SceneProperty   `json:"property,omitempty"`
}

type Scene struct {
	Areas       []Area       `json:"areas,omitempty"`
	RobotGroups []RobotGroup `json:"robotGroup,omitempty"`
	BlockGroups []any        `json:"blockGroup,omitempty"`
	Doors       []any        `json:"doors,omitempty"`
	Labels      []any        `json:"labels,omitempty"`
	Lifts       []any        `json:"lifts,omitempty"`
	BinAreas    []any        `json:"binAreas,omitempty"`
	BinMonitors []any        `json:"binMonitors,omitempty"`
	Terminals   []any        `json:"terminals,omitempty"`
	Desc        string       `json:"desc,omitempty"`
}

type PingResponse struct {
	Product string `json:"product"`
	Version string `json:"version"`
}
