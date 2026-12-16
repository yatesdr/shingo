package readerspin

import (
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// goldens is the four goldens: this tree's halves and the release before's.
var goldens = []string{EdgeGoldenFile, CoreGoldenFile,
	filepath.Join(BeforeDir, EdgeGoldenFile), filepath.Join(BeforeDir, CoreGoldenFile)}

// TestNamedDifferences_ClassEveryValue holds named-differences.json to the
// four goldens (this tree's and the release before's): every value any of
// them records is classed by exactly one row, as one a later step keeps the
// same, one a named decision changes, or one awaiting the owner's decision;
// and every pattern and checkpoint a row names covers a recorded value (a row
// that covers nothing is a typo or a value that has gone).
func TestNamedDifferences_ClassEveryValue(t *testing.T) {
	t.Parallel()
	rows, err := Differences()
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	checkpoints := map[string]bool{}
	for _, f := range goldens {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v; write it with the half's -update-readers-pin run "+
				"(the PIN list in readerspin.go names both; the release before's, %s)", f, err, BeforeRegen)
		}
		got := GoldenKeys(string(raw))
		if len(got) == 0 {
			t.Fatalf("%s records no values", f)
		}
		keys = append(keys, got...)
		for _, line := range strings.Split(string(raw), "\n") {
			if name, ok := strings.CutPrefix(line, "# "); ok {
				checkpoints[strings.Fields(name)[0]] = true
			}
		}
	}
	used := map[*Difference]map[string]bool{}
	for _, k := range keys {
		row, pattern, err := Classify(rows, k)
		if err != nil {
			t.Errorf("%v: exactly one row of %s must class each value; a new value a ruling changes is a "+
				"STOP for the lead (the table closed at Step 1)", err, DifferencesFile)
			continue
		}
		if used[row] == nil {
			used[row] = map[string]bool{}
		}
		used[row][pattern] = true
	}
	for i := range rows {
		for _, cp := range rows[i].Checkpoints {
			if !checkpoints[cp] {
				t.Errorf("row %d names checkpoint %q, which no golden records: fix the row", i, cp)
			}
		}
		for _, p := range rows[i].Keys {
			if !used[&rows[i]][p] {
				t.Errorf("row %d's pattern %q classes no recorded value: fix it or take it out of %s", i, p, DifferencesFile)
			}
		}
	}
}

// goldenValues is a golden's values by key, and its checkpoints.
func goldenValues(t *testing.T, f string) (map[string]string, map[string]bool) {
	t.Helper()
	raw, err := os.ReadFile(f)
	if err != nil {
		t.Fatalf("read %s: %v; write it with the half's -update-readers-pin run "+
			"(the PIN list in readerspin.go names both; the release before's, %s)", f, err, BeforeRegen)
	}
	values, checkpoints := map[string]string{}, map[string]bool{}
	for _, line := range strings.Split(string(raw), "\n") {
		if name, ok := strings.CutPrefix(line, "# "); ok {
			checkpoints[strings.Fields(name)[0]] = true
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, " = "); ok {
			values[k] = v
		}
	}
	return values, checkpoints
}

// TestReadersPin_BeforeAndAfter holds every value this tree's halves record to
// the release before's run of the same script (before/, BeforeRegen), which is
// the old stream on the tree before the flip: this tree's halves start from
// its databases where the log begins, so from there on the two runs differ by
// the code alone. Each value this tree records, and each the release before
// records at a checkpoint this tree records, is held by the row that classes
// it: under a "same" row it reads the same on both sides; under a named or
// pending row it may move, and the row must move one value it classes
// (unless it awaits a lane, when none may move). A value only the release
// before records, before the log begins, is its alone.
func TestReadersPin_BeforeAndAfter(t *testing.T) {
	t.Parallel()
	rows, err := Differences()
	if err != nil {
		t.Fatal(err)
	}
	moved := map[*Difference]bool{}
	held := map[*Difference]bool{}
	for _, half := range []string{EdgeGoldenFile, CoreGoldenFile} {
		after, checkpoints := goldenValues(t, half)
		before, _ := goldenValues(t, filepath.Join(BeforeDir, half))
		keys := map[string]bool{}
		for k := range after {
			keys[k] = true
		}
		for k := range before {
			if parts := strings.SplitN(k, "/", 3); len(parts) == 3 && checkpoints[parts[1]] {
				keys[k] = true
			}
		}
		for k := range keys {
			row, _, err := Classify(rows, k)
			if err != nil {
				t.Errorf("%v (see TestNamedDifferences_ClassEveryValue)", err)
				continue
			}
			b, inBefore := before[k]
			a, inAfter := after[k]
			if !inBefore {
				b = "(not recorded)"
			}
			if !inAfter {
				a = "(not recorded)"
			}
			held[row] = true
			if inBefore == inAfter && a == b {
				continue
			}
			moved[row] = true
			if row.Class == ClassSame {
				t.Errorf("%s moved under a row classed same (%q): the release before reads %q, this tree %q. "+
					"A move no ruling names is a finding: a rig fault is fixed in the rig; a move a person would "+
					"see is a STOP for the owner, held meanwhile by a pending row naming the STOP", k,
					firstWords(row.Change), b, a)
			}
		}
	}
	for i := range rows {
		r := &rows[i]
		switch {
		case r.Class == ClassSame || !held[r]:
		case r.Awaits != "" && moved[r]:
			t.Errorf("row %d awaits %s, and a value it classes moved: drop its awaits if %s has landed, "+
				"else name what moved it", i, r.Awaits, r.Awaits)
		case r.Awaits == "" && !moved[r]:
			t.Errorf("row %d is a %s difference (%q), and every value it classes reads the same before and "+
				"after: the change it names is not there. Class it same, or name the lane it awaits", i, r.Class,
				firstWords(r.Change))
		}
	}
}

// firstWords is the start of a row's change text, to name the row by.
func firstWords(s string) string {
	if len(s) > 60 {
		return s[:60] + "..."
	}
	return s
}

// highEntropy is a run long enough to be a key or a hash.
var highEntropy = regexp.MustCompile(`[A-Za-z0-9+/=_$.\-]{20,}`)

// secretBits is the entropy, in bits a character, at or above which a run
// reads as a secret: a bcrypt hash is about 5, 32 random bytes in base64
// about 4.8; the files' highest is a tag name's, about 4 (a uuid, a sha256
// in hex and a name stay below it).
const secretBits = 4.4

// TestReleaseBefore_IsOfThisScriptAndHoldsNoSecret holds the release before's
// files (before/) to the checked-in script, by the sum each one names
// (BeforeHeader), and to holding no secret: no run of 20 or more key-like
// characters in a value at secretBits or more (workspace principle 9). A
// golden's keys are names, not values, and are not read. The dumps leave out
// the table that holds one (admin_users).
func TestReleaseBefore_IsOfThisScriptAndHoldsNoSecret(t *testing.T) {
	t.Parallel()
	want := ScriptSum()
	for _, f := range []string{EdgeGoldenFile, CoreGoldenFile, EdgeAtUpgradeFile, CoreAtUpgradeFile} {
		path := filepath.Join(BeforeDir, f)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v; make it with %s", path, err, BeforeRegen)
		}
		if got := BeforeHeader(string(raw)); got != want {
			t.Errorf("%s was made from the script with sha256 %q; script.json's is %s: make the release before "+
				"again with %s, then regenerate both halves (their -update-readers-pin runs)", path, got, want, BeforeRegen)
		}
		text := string(raw)
		if strings.HasSuffix(f, ".golden") {
			var values []string
			for _, line := range strings.Split(text, "\n") {
				if _, v, ok := strings.Cut(line, " = "); ok {
					values = append(values, v)
				}
			}
			text = strings.Join(values, "\n")
		}
		for _, run := range highEntropy.FindAllString(text, -1) {
			if bits := entropy(run); bits >= secretBits {
				t.Errorf("%s holds %q (%.2f bits a character), which reads as a secret: leave its table or column "+
					"out of the dump (before/port.diff) and make it again with %s", path, run, bits, BeforeRegen)
			}
		}
	}
}

// entropy is s's Shannon entropy in bits a character.
func entropy(s string) float64 {
	counts := map[rune]float64{}
	for _, r := range s {
		counts[r]++
	}
	n := float64(len([]rune(s)))
	var h float64
	for _, c := range counts {
		p := c / n
		h -= p * math.Log2(p)
	}
	return h
}
