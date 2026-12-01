// Package scenemap parses a SEER robot's own map file (.smap) into the two
// things RDS does not expose: the declared areas and the reflector positions
// (RDS's /scene lists no advanced areas, and no endpoint lists reflectors).
//
// It does not parse the drivable network (advancedCurveList): Core holds the
// same curves in scene_edges from RDS, and a second queryable copy on another
// transport would leave nothing saying which wins. The curves stay in the
// archived blob, and scene_edges is the answer to "where is lane X".
package scenemap

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// ClassReflectorArea and ClassLocConfigArea are the two area kinds seen at
// Springfield. The class is what predicts lost confidence readings (every
// ReflectorArea carrying traffic lost a share of them, neither LocConfigArea
// any), so compare on it, not on the instance name.
const (
	ClassReflectorArea = "ReflectorArea"
	ClassLocConfigArea = "LocConfigArea"
)

// Map is the parsed subset of a .smap worth keeping in a database.
type Map struct {
	Name       string
	Resolution float64
	Areas      []Area
	Reflectors []Reflector
}

// Area is one declared region on the robot's map.
type Area struct {
	// Name is the map's instanceName, zero-padded as stored ("08"). The robot
	// reports it unpadded (rbk_report.area_ids carries "8"), so a join on the
	// literal strings returns no rows and no error: pass anything from the
	// wire through NormalizeAreaID first.
	Name  string
	Class string
	// Polygon is the boundary, in order, and not closed: the last vertex does
	// not repeat the first (PointInPolygon closes it).
	Polygon []Point
	// ColorPen and ColorBrush are ARGB integers from the vendor's editor,
	// kept for provenance and excluded from every hash: they are the editor's
	// defaults per class, not a decision about this area (Fingerprint).
	ColorPen   int64
	ColorBrush int64
	// Properties are the typed key/values the editor writes. UseAutoReloc
	// lives here and is localization-relevant; TextFontSize lives here and
	// is not.
	Properties map[string]any
}

// Reflector is one reflector position.
type Reflector struct {
	Index int
	Kind  string // plane | cylinder
	// Width is metres, absent on some cylinders, so a pointer: 0.0 would claim
	// a zero-width reflector, a measurement nobody made.
	// PIN: TestParse_AbsentWidthIsNotZero
	Width *float64
	X     float64
	Y     float64
}

// Point is a map coordinate in metres, Y up.
type Point struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// ── the wire shape ─────────────────────────────────────────────────────────

type rawMap struct {
	Header struct {
		MapName    string  `json:"mapName"`
		Resolution float64 `json:"resolution"`
	} `json:"header"`
	Areas []struct {
		ClassName    string  `json:"className"`
		InstanceName string  `json:"instanceName"`
		PosGroup     []Point `json:"posGroup"`
		Attribute    struct {
			ColorPen   int64 `json:"colorPen"`
			ColorBrush int64 `json:"colorBrush"`
		} `json:"attribute"`
		Property []rawProperty `json:"property"`
	} `json:"advancedAreaList"`
	// Reflectors is reflectorPosList, not rssiPosList beside it: that is the
	// laser scan cloud (thousands of bare {x, y}), which the vendor's protocol
	// document labels ambiguously. Counted, it reports thousands of reflectors
	// in a plant with dozens. PIN: TestParse_ScanCloudIsNotTheReflectorList
	Reflectors []struct {
		Type  string   `json:"type"`
		Width *float64 `json:"width"`
		X     float64  `json:"x"`
		Y     float64  `json:"y"`
	} `json:"reflectorPosList"`
}

type rawProperty struct {
	Key         string   `json:"key"`
	Type        string   `json:"type"`
	BoolValue   *bool    `json:"boolValue"`
	Int32Value  *int64   `json:"int32Value"`
	DoubleValue *float64 `json:"doubleValue"`
	StringValue *string  `json:"stringValue"`
}

// value returns the typed field, ignoring the base64 `value` twin every
// property also carries (the ASCII rendering, "MA==" for 0, for the editor).
func (p rawProperty) value() any {
	switch {
	case p.BoolValue != nil:
		return *p.BoolValue
	case p.Int32Value != nil:
		return *p.Int32Value
	case p.DoubleValue != nil:
		return *p.DoubleValue
	case p.StringValue != nil:
		return *p.StringValue
	}
	return nil
}

// Parse reads a .smap payload: Robokit #4011's response body verbatim, the
// map object itself with no envelope. A body with no header.mapName is an
// error.
func Parse(payload []byte) (*Map, error) {
	var raw rawMap
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, fmt.Errorf("scenemap: parse: %w", err)
	}
	if raw.Header.MapName == "" {
		return nil, fmt.Errorf("scenemap: payload has no header.mapName — " +
			"this is not a .smap, or the download returned an error body")
	}
	m := &Map{Name: raw.Header.MapName, Resolution: raw.Header.Resolution}

	for _, a := range raw.Areas {
		area := Area{
			Name:       a.InstanceName,
			Class:      a.ClassName,
			Polygon:    a.PosGroup,
			ColorPen:   a.Attribute.ColorPen,
			ColorBrush: a.Attribute.ColorBrush,
		}
		if len(a.Property) > 0 {
			area.Properties = make(map[string]any, len(a.Property))
			for _, p := range a.Property {
				if v := p.value(); v != nil {
					area.Properties[p.Key] = v
				}
			}
		}
		m.Areas = append(m.Areas, area)
	}
	for i, r := range raw.Reflectors {
		m.Reflectors = append(m.Reflectors, Reflector{
			Index: i, Kind: r.Type, Width: r.Width, X: r.X, Y: r.Y,
		})
	}
	return m, nil
}

// NormalizeAreaID makes a robot-reported area id comparable to a map-stored
// one: the robot reports "8", the map stores "08". It zero-pads to the map's
// form, which is what lands in the database, rather than stripping. Only a
// numeric id is padded; any other passes through untouched, as nothing says
// area names are numeric.
func NormalizeAreaID(id string) string {
	s := strings.TrimSpace(id)
	if s == "" {
		return ""
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return s
	}
	return fmt.Sprintf("%02d", n)
}

// ReflectorsInside counts the reflectors that fall within an area's polygon.
// The number is provenance, not a predictor: worth storing ("this reflector
// zone holds zero reflectors" is actionable), but it should not drive a mark,
// a badge or a band, as the count inside a zone does not predict the
// no-estimate rate (its sign runs backwards). The class does.
func (m *Map) ReflectorsInside(a Area) int {
	n := 0
	for _, r := range m.Reflectors {
		if PointInPolygon(Point{X: r.X, Y: r.Y}, a.Polygon) {
			n++
		}
	}
	return n
}

// PointInPolygon reports whether p lies inside the polygon, by ray casting.
// The polygon is not closed on the wire, so the loop wraps the last vertex to
// the first itself; without that, one edge drops and points leak along it.
// PIN: TestPointInPolygon_ClosesTheRingItself
func PointInPolygon(p Point, poly []Point) bool {
	if len(poly) < 3 {
		return false
	}
	inside := false
	for i, j := 0, len(poly)-1; i < len(poly); j, i = i, i+1 {
		pi, pj := poly[i], poly[j]
		if (pi.Y > p.Y) == (pj.Y > p.Y) {
			continue
		}
		x := (pj.X-pi.X)*(p.Y-pi.Y)/(pj.Y-pi.Y) + pi.X
		if p.X < x {
			inside = !inside
		}
	}
	return inside
}

// Bounds returns the polygon's axis-aligned bounding box.
func Bounds(poly []Point) (minX, minY, maxX, maxY float64) {
	if len(poly) == 0 {
		return 0, 0, 0, 0
	}
	minX, minY = math.Inf(1), math.Inf(1)
	maxX, maxY = math.Inf(-1), math.Inf(-1)
	for _, p := range poly {
		minX, minY = math.Min(minX, p.X), math.Min(minY, p.Y)
		maxX, maxY = math.Max(maxX, p.X), math.Max(maxY, p.Y)
	}
	return minX, minY, maxX, maxY
}
