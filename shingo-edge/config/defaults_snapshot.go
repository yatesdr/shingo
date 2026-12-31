package config

import (
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"
)

// The shipped defaults, rendered so a change to one is a diff: what every
// installation runs when its yaml says nothing, scattered across Defaults()
// and accessor fallbacks, where a one-character retune is invisible in review.
// A plant's own override does not touch the rendering. Regenerate with `make
// defaults-snapshot`; TestDefaultsSnapshotIsCurrent fails with that command in
// its message.

// DefaultsSnapshotPath is the committed rendering, relative to the module root.
const DefaultsSnapshotPath = "config/defaults.snapshot.txt"

// DefaultsRegenCommand is the exact command the staleness test names.
const DefaultsRegenCommand = "make defaults-snapshot"

// RenderDefaults produces the stable text rendering of the shipped defaults.
//
// Two sections, because a raw field dump is not the whole story:
//
//   - FIELDS — Defaults()'s fields, what an installation with an empty yaml
//     holds.
//   - RESOLVED — values computed by accessors that apply a fallback. These are
//     the ones that matter most and the ones a field dump misses entirely: a
//     nil *float64 tells a reviewer nothing, while "margin at reorder_point 50
//     = 5" is the behaviour.
func RenderDefaults() string {
	var b strings.Builder
	b.WriteString("# shingo-edge shipped defaults — generated, do not edit by hand.\n")
	b.WriteString("# See config/defaults_snapshot.go. Regenerate: " + DefaultsRegenCommand + "\n\n")

	b.WriteString("[FIELDS]\n")
	// Defaults(), not a zero value: this is what Load() starts from before any
	// yaml is read, so it is what an installation with an empty config actually
	// runs on. A zero-value dump would be a page of empty strings that only
	// changes when a FIELD is added — missing the thing this file exists to
	// catch, which is somebody editing a shipped VALUE.
	cfg := Defaults()
	lines := renderStruct("", reflect.ValueOf(cfg).Elem())
	sort.Strings(lines)
	for _, l := range lines {
		b.WriteString(l + "\n")
	}

	b.WriteString("\n[RESOLVED]\n")
	// Behaviour, not storage. A reviewer reading "hysteresis_percent = <nil>"
	// learns nothing; the margin at a representative reorder point is the thing
	// that would actually change.
	for _, rp := range []int{0, 5, 10, 50, 100, 300} {
		b.WriteString(fmt.Sprintf("demand.hysteresis_margin(reorder_point=%d) = %d\n", rp, cfg.HysteresisMargin(rp)))
	}
	b.WriteString(fmt.Sprintf("demand.default_hysteresis_percent = %g\n", DefaultHysteresisPercent))
	b.WriteString(fmt.Sprintf("demand.min_hysteresis_uop = %d\n", MinHysteresisUOP))
	return b.String()
}

// renderStruct walks exported fields, using yaml tag names where present so the
// rendering matches what an operator would write in a config file.
func renderStruct(prefix string, v reflect.Value) []string {
	var out []string
	t := v.Type()
	for i := range t.NumField() {
		f := t.Field(i)
		if f.PkgPath != "" {
			continue // unexported
		}
		name := f.Name
		if tag := f.Tag.Get("yaml"); tag != "" && tag != "-" {
			name = strings.Split(tag, ",")[0]
		} else if tag == "-" {
			continue
		}
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		fv := v.Field(i)
		if fv.Kind() == reflect.Struct && fv.Type() != reflect.TypeFor[time.Time]() {
			out = append(out, renderStruct(path, fv)...)
			continue
		}
		if isSecretField(f, name) {
			// Not rendered: Defaults() generates a random session secret, so
			// the file would differ from itself every run, and a rendered
			// secret is a committed one. Whether it is set still shows.
			out = append(out, path+" = "+secretState(fv))
			continue
		}
		out = append(out, path+" = "+renderValue(fv))
	}
	return out
}

func renderValue(v reflect.Value) string {
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			// A nil pointer is how "unset, use the fallback" is spelled. Say so
			// rather than printing an address.
			return "<unset>"
		}
		return renderValue(v.Elem())
	case reflect.Slice, reflect.Map:
		if v.IsNil() || v.Len() == 0 {
			return "<empty>"
		}
		return fmt.Sprintf("%v", v.Interface())
	case reflect.Int64:
		// time.Duration is an int64; print it as a duration or the number is
		// meaningless in review.
		if v.Type() == reflect.TypeFor[time.Duration]() {
			return time.Duration(v.Int()).String()
		}
		return fmt.Sprintf("%d", v.Int())
	default:
		return fmt.Sprintf("%v", v.Interface())
	}
}

// secretMarkers are the field-name words isSecretField treats as a secret.
// Secret detection has three layers, because a credential in git cannot be
// taken back:
//
//  1. an explicit `snapshot:"secret"` struct tag, which a rename cannot defeat;
//  2. this field-name heuristic, for a field whose author did not know the tag
//     (it misses a token field named `bearer` or `pat`);
//  3. a scan of the rendered output (ScanForUnredactedSecrets) that fails the
//     test if anything got through anyway.
var secretMarkers = []string{"secret", "password", "key", "token", "credential", "passwd", "auth"}

func isSecretField(f reflect.StructField, name string) bool {
	if tag := f.Tag.Get("snapshot"); tag == "secret" {
		return true
	}
	lower := strings.ToLower(name + " " + f.Name)
	for _, m := range secretMarkers {
		if strings.Contains(lower, m) {
			return true
		}
	}
	return false
}

// secretLike matches a rendered VALUE that looks like a credential regardless
// of what its field is called: a long unbroken run of hex or base64-ish
// characters is not a hostname, a path or a duration.
var secretLike = regexp.MustCompile(`[A-Za-z0-9+/=_-]{24,}`)

// ScanForUnredactedSecrets returns the rendered lines whose value looks like a
// credential; empty is the only acceptable result. It is the backstop that
// makes a miss by the two detectors above loud, and deliberately dumb: it does
// not know what a secret is, only that a 24-character opaque blob has no
// business in a defaults file.
func ScanForUnredactedSecrets(rendered string) []string {
	var bad []string
	for line := range strings.SplitSeq(rendered, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		_, value, found := strings.Cut(line, " = ")
		if !found || strings.HasPrefix(value, "<") {
			continue
		}
		if secretLike.MatchString(value) {
			bad = append(bad, line)
		}
	}
	return bad
}

// secretState reports only whether a secret has a value, never what it is.
// "generated" vs "unset" is the reviewable fact — a default that stopped being
// generated would change this line.
func secretState(v reflect.Value) string {
	if v.Kind() == reflect.String {
		if v.String() == "" {
			return "<unset>"
		}
		return "<set: generated or shipped>"
	}
	return "<redacted>"
}
