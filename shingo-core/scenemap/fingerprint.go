package scenemap

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strings"
)

// Fingerprinting: what counts as "this object changed". A hash over a map
// object is how a reader sees where a series breaks, and its scope can be
// wrong both ways. Too wide, and a zone's series breaks when someone changes
// its label font. Too narrow (geometry only), and a lane whose maxspeed a
// tech halved to fix localization reads as continuous: silent, and in the
// dangerous direction. So, two hashes over three classes of field:
//
//	shape       endpoints, handles, polygon vertices, reflector position
//	            → ShapeHash AND DefHash. Changing it RE-ATTRIBUTES samples:
//	              readings may now snap elsewhere, so the before and after
//	              populations are not the same floor.
//	behaviour   direction, speed, obstacle distances, useAutoReloc
//	            → DefHash only. Nothing re-snaps; the same floor under
//	              different rules.
//	cosmetic    colours, label font, label orientation
//	            → neither.
//
// The cosmetic set is an allow-list and everything unknown is included: a
// property a firmware update adds breaks the series conservatively and is
// reviewed. PIN: TestAreaFingerprint_UnknownPropertiesAreIncluded

// cosmeticKeys are the object properties that carry no measurable meaning,
// each with why. Adding one makes a class of edit invisible to every "did my
// change help" question.
var cosmeticKeys = map[string]string{
	"TextFontSize": "the size of the label drawn over the zone in the editor",
	"TextColor":    "label ink",
	"LineWidth":    "how thickly the editor draws the outline",
}

// IsCosmetic reports whether a property key is excluded from fingerprints.
func IsCosmetic(key string) bool { _, ok := cosmeticKeys[key]; return ok }

// CosmeticReason returns why a key is excluded, for the record.
func CosmeticReason(key string) string { return cosmeticKeys[key] }

// Fingerprint is one object's identity-of-content at a point in time.
type Fingerprint struct {
	// ShapeHash covers position only. A change here re-attributes samples.
	ShapeHash string
	// DefHash covers shape AND behaviour. A change here means the object is
	// not the same object, even if it did not move.
	DefHash string
}

// AreaFingerprint hashes one area. The colours are excluded though they are
// attributes, not properties: each class carries one identical pair (at
// Springfield, every ReflectorArea one and both LocConfigAreas another), a
// class default and not a per-area decision.
// PIN: TestAreaFingerprint_CosmeticEditsDoNotCount
func AreaFingerprint(a Area) Fingerprint {
	shape := newDigest()
	shape.str("area")
	shape.str(a.Name)
	// The class is shape, not behaviour: re-declaring a ReflectorArea as a
	// LocConfigArea changes what the polygon means though no vertex moved,
	// and the class is what predicts lost readings.
	shape.str(a.Class)
	for _, p := range a.Polygon {
		shape.float(p.X)
		shape.float(p.Y)
	}

	def := newDigest()
	def.str(shape.sum())
	for _, k := range sortedNonCosmetic(a.Properties) {
		def.str(k)
		def.str(fmt.Sprint(a.Properties[k]))
	}
	return Fingerprint{ShapeHash: shape.sum(), DefHash: def.sum()}
}

// ReflectorFingerprint hashes one reflector.
//
// A reflector has no behaviour, so both hashes cover the same fields and are
// deliberately not collapsed into one: callers compare Fingerprints without
// caring what kind of object produced them, and a type whose meaning changes
// per object is worse than a duplicated digest.
func ReflectorFingerprint(r Reflector) Fingerprint {
	d := newDigest()
	d.str("reflector")
	d.str(r.Kind)
	d.float(r.X)
	d.float(r.Y)
	// Absent width is hashed as absent, not as zero, so a width measured
	// later reads as the change it is.
	if r.Width == nil {
		d.str("width:absent")
	} else {
		d.float(*r.Width)
	}
	h := d.sum()
	return Fingerprint{ShapeHash: h, DefHash: h}
}

// sortedNonCosmetic returns an object's fingerprintable property keys in a
// stable order. Sorted because Go map iteration is randomised and a hash that
// changes between two runs over identical input is not a hash.
func sortedNonCosmetic(props map[string]any) []string {
	out := make([]string, 0, len(props))
	for k := range props {
		if IsCosmetic(k) {
			continue
		}
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// MaxVertexDelta is how far an object moved between two versions, in metres.
// The hash detects and this decides: coordinates are stored to three
// decimals, so a re-registration nudging the plant 2 mm changes every hash,
// and with the magnitude alongside, "moved 4 mm, series continues" and "moved
// 2.3 m, series breaks" are decided at query time. In the diff log, thousands
// of objects at millimetres reads as a rescan, a few at metres as a re-route.
//
// It returns +Inf when the versions cannot be compared vertex to vertex: a
// polygon that gained or lost a corner is a redraw, not a move.
func MaxVertexDelta(before, after []Point) float64 {
	if len(before) != len(after) {
		return math.Inf(1)
	}
	worst := 0.0
	for i := range before {
		d := math.Hypot(after[i].X-before[i].X, after[i].Y-before[i].Y)
		if d > worst {
			worst = d
		}
	}
	return worst
}

// ── digest ────────────────────────────────────────────────────────────────

type digest struct{ b strings.Builder }

func newDigest() *digest { return &digest{} }

func (d *digest) str(s string) { d.b.WriteString(s); d.b.WriteByte(0) }

// float writes a float in a form that round-trips exactly and renders one way
// only. %v would print 1e-07 for one value and 0.0000001 for another
// depending on magnitude, which would make the hash depend on formatting
// rather than on the number.
func (d *digest) float(f float64) {
	// Negative zero and zero are the same coordinate; normalise so a sign bit
	// arriving off the wire cannot look like a move. This map genuinely
	// carries negative zeros — SEER publishes -0.0 for a missing confidence
	// and the editor writes them into geometry too.
	if f == 0 {
		f = 0
	}
	d.b.WriteString(fmt.Sprintf("%.9g", f))
	d.b.WriteByte(0)
}

func (d *digest) sum() string {
	h := sha256.Sum256([]byte(d.b.String()))
	return hex.EncodeToString(h[:])
}
