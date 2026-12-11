package main

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// THE PATTERNS ARE THE BASH GUARDS' PATTERNS, translated from POSIX ERE (what
// `git grep -E` and `grep -E` read) to RE2. The languages are the same; two
// spellings differ. A backslash inside a bracket is literal in ERE, so ERE's
// `[\]?` (an optional backslash) is `\\?` here, and `\s` is spelled
// `[[:space:]]`, which RE2 reads as GNU grep reads `\s` (it includes \v). Where
// a rule needs the extent of a match and not just its presence (plant
// addresses), every alternative is bounded so that leftmost-longest and
// leftmost-first pick the same match.

// --- plant-addresses -------------------------------------------------------
//
// No tracked text file carries a private IPv4 address (RFC 1918: 10/8,
// 172.16/12, 192.168/16) but in 192.168.1.0/24, the docs' "your server here"
// range: a capture from a live fleet carries the site's addressing and looks
// like test data. Test literals use TEST-NET-1/2/3 (RFC 5737). The rule is
// generic, since a list of protected networks would itself leak them. Binary
// files are skipped; the exemption is per address, so an example cannot
// shelter a real one on its line. The Go twin over the RDS adapter's fixtures
// is shingo-core/fleet/seerrds/testdata_scan_test.go.

// octet is 0-255.
const octet = `(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])`

// privateRe is bounded both sides: not preceded by a digit or dot (so 110.x and
// 1.10.x.y are not read as 10/8), not followed by a digit or by ".digit" (so a
// longer dotted run is not an address). A sentence-ending "." is allowed.
var privateRe = regexp.MustCompile(`(^|[^0-9.])(10\.` + octet + `\.` + octet + `|172\.(1[6-9]|2[0-9]|3[01])\.` + octet +
	`|192\.168\.` + octet + `)\.` + octet + `([^0-9.]|\.[^0-9]|\.?$)`)

// privateAddrs returns the non-exempt private addresses in one line. It scans
// as the guard's awk loop did: each search resumes at the last character of the
// previous match, which may be the next address's leading boundary.
func privateAddrs(s string) []string {
	var out []string
	for {
		loc := privateRe.FindStringIndex(s)
		if loc == nil {
			return out
		}
		a := s[loc[0]:loc[1]]
		if r, size := utf8.DecodeRuneInString(a); r < '0' || r > '9' {
			a = a[size:]
		}
		a = strings.TrimRightFunc(a, func(r rune) bool { return r < '0' || r > '9' })
		if !strings.HasPrefix(a, "192.168.1.") {
			out = append(out, a)
		}
		_, size := utf8.DecodeLastRuneInString(s[:loc[1]])
		s = s[loc[1]-size:]
		if utf8.RuneCountInString(s) <= 1 {
			return out
		}
	}
}

func plantAddresses(t *tree) result {
	var fs []Finding
	for _, f := range t.files {
		if f.data == nil || f.binary() || !mayHoldPrivate(f.data) {
			continue
		}
		eachLine(f.data, func(n int, line []byte) {
			if !mayHoldPrivate(line) {
				return
			}
			for _, a := range privateAddrs(string(line)) {
				fs = append(fs, Finding{File: f.path, Line: n, Why: "private IPv4 address " + a})
			}
		})
	}
	return result{fs, "no private IPv4 in tracked files"}
}

// mayHoldPrivate is a cheap prefilter: every match holds one of these.
func mayHoldPrivate(b []byte) bool {
	return bytes.Contains(b, []byte("10.")) || bytes.Contains(b, []byte("172.")) || bytes.Contains(b, []byte("192.168."))
}

// --- synthetic-part-numbers ------------------------------------------------
//
// No committed file carries a string shaped like a customer part number, or a
// plant PLC struct name (no example: this file is scanned too). Node and plant
// names are shingo's vocabulary and stay. The shapes, not known strings:
//
//	shape   five digits, a dash, three to six alphanumerics, a dot, two digits.
//	        THE DOT IS WHAT MAKES IT A PART NUMBER and not a timestamp: Go's
//	        reference time matches the digits and the dash, and not the dot. The
//	        dot may be backslash-escaped, because a JS regex literal spells it so.
//	no-dot  the same with its dot dropped: five digits, a dash, a block with a
//	        letter in it, two digits, then a non-alphanumeric or the end. The
//	        letter keeps the Go reference time (all digits) out.
//	prefix  a prefix in place of the five digits: a dash, a DIGIT-LED block with
//	        a letter in it, a dot (escaped or not), two digits. Digit-led keeps
//	        the synthetic SYN-PART07A.06 (letter-led) out.
//	struct  MES_, a P, the press number, an underscore: the plants publish one
//	        MES struct per process, named for the press. Synthetic structs
//	        (MES_Press_A1) keep the MES_ convention and do not match.
//
// A code with its separators replaced by spaces is ordinary prose and not
// covered. Every tracked file is read, binary too, but *.png, *.jpg and *.pdf.
// Scar: repolint-part-numbers-in-fixtures
var (
	partRe = regexp.MustCompile(`[0-9]{5}-[0-9A-Z]{3,6}\\?\.[0-9]{2}` +
		`|[0-9]{5}-[0-9A-Z]{0,5}[A-Z][0-9A-Z]{0,5}[0-9]{2}([^0-9A-Za-z.]|$)` +
		`|-[0-9][0-9A-Z]{0,4}[A-Z][0-9A-Z]{0,4}\\?\.[0-9]{2}`)
	structRe = regexp.MustCompile(`MES_P[0-9]+_`)
)

func syntheticPartNumbers(t *tree) result {
	var fs []Finding
	for _, f := range t.files {
		if f.data == nil || strings.HasSuffix(f.path, ".png") || strings.HasSuffix(f.path, ".jpg") ||
			strings.HasSuffix(f.path, ".pdf") {
			continue
		}
		eachLine(f.data, func(n int, line []byte) {
			if dashByDigit(line) {
				if m := partRe.Find(line); m != nil {
					fs = append(fs, Finding{File: f.path, Line: n, Why: fmt.Sprintf("customer-shaped part number %q", m)})
				}
			}
			if bytes.Contains(line, []byte("MES_P")) {
				if m := structRe.Find(line); m != nil {
					fs = append(fs, Finding{File: f.path, Line: n, Why: fmt.Sprintf("plant PLC struct name %q", m)})
				}
			}
		})
	}
	return result{fs, "no NNNNN-XXXXX.NN in any of its three shapes and no plant MES struct in tracked files"}
}

// dashByDigit is a prefilter: every part-number shape holds a dash with a digit
// on one side of it (five digits before, or a digit-led block after).
func dashByDigit(line []byte) bool {
	digit := func(i int) bool { return i >= 0 && i < len(line) && line[i] >= '0' && line[i] <= '9' }
	for i, c := range line {
		if c == '-' && (digit(i-1) || digit(i+1)) {
			return true
		}
	}
	return false
}

// --- swap-mode-literals ----------------------------------------------------
//
// No raw swap-mode string outside the canonical constants and the surfaces
// whose job is naming modes: forbidigo cannot match a string literal, and a
// new mode would leave a forgotten comparison site. Go: allowed in
// protocol/swap_mode.go and _test.go files. JavaScript, which has no typed
// constant, is allowed it in *.test.js, the flow composer's files (listed, not
// globbed, so the rest of the operator station keeps the rule), Core's
// test-orders.js, and manual_swap anywhere in the station, which picks a board
// and steers no robot. A hit on a line holding `: //` (a comment, a URL) goes.
var (
	swapModes = []string{"two_robot_press_index", "two_robot", "single_robot", "manual_swap", "sequential", "simple"}

	swapGoDirs   = []string{"protocol/", "shingo-core/", "shingo-edge/", "integration/"}
	swapJSDirs   = []string{"shingo-core/", "shingo-edge/"}
	swapGoSkip   = regexp.MustCompile(`(_test\.go:|protocol/swap_mode\.go:)`)
	swapComment  = regexp.MustCompile(`:[[:space:]]*//`)
	swapJSAllow  = regexp.MustCompile(`(\.test\.js:|^shingo-edge/www/static/js/pages/processes-desktop\.js:|^shingo-edge/www/static/operator-station/(composer-glyphs|composer-model|composer-render|flowspec-data|operator-flow)\.js:|^shingo-core/www/static/pages/test-orders\.js:)`)
	swapJSManual = regexp.MustCompile(`^shingo-edge/www/static/operator-station/`)
	swapJSQuote  = map[string]*regexp.Regexp{}
)

func init() {
	for _, m := range swapModes {
		swapJSQuote[m] = regexp.MustCompile("['\"`]" + m + "['\"`]")
	}
}

func hasPrefixAny(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// swapHits returns one file's raw mode literals.
func swapHits(f *file) []Finding {
	goFile := strings.HasSuffix(f.path, ".go") && hasPrefixAny(f.path, swapGoDirs)
	jsFile := strings.HasSuffix(f.path, ".js") && hasPrefixAny(f.path, swapJSDirs) &&
		!strings.Contains("/"+f.path, "/node_modules/")
	if f.data == nil || !goFile && !jsFile || !namesAMode(f.data) {
		return nil
	}
	var fs []Finding
	eachLine(f.data, func(n int, line []byte) {
		full := "" // the guard's "path:line:text", built only for a line naming a mode
		for _, m := range swapModes {
			if !bytes.Contains(line, []byte(m)) {
				continue
			}
			if full == "" {
				full = fmt.Sprintf("%s:%d:%s", f.path, n, line)
			}
			switch {
			case goFile && bytes.Contains(line, []byte(`"`+m+`"`)) && !swapGoSkip.MatchString(full) && !swapComment.MatchString(full):
				fs = append(fs, Finding{File: f.path, Line: n, Why: fmt.Sprintf("raw swap-mode literal %q outside protocol/swap_mode.go and tests", m)})
			case jsFile && swapJSQuote[m].Match(line) && !swapJSAllow.MatchString(full) && !swapComment.MatchString(full) &&
				(m != "manual_swap" || !swapJSManual.MatchString(full)):
				fs = append(fs, Finding{File: f.path, Line: n, Why: fmt.Sprintf("raw swap-mode literal '%s' in JavaScript outside the surfaces that name modes", m)})
			}
		}
	})
	return fs
}

// namesAMode is a prefilter: a file with no mode name in it has no hit.
func namesAMode(b []byte) bool {
	for _, m := range swapModes {
		if bytes.Contains(b, []byte(m)) {
			return true
		}
	}
	return false
}

func swapModeLiterals(t *tree) result {
	var fs []Finding
	for _, f := range t.files {
		fs = append(fs, swapHits(f)...)
	}
	return result{fs, "no raw swap-mode string outside protocol/swap_mode.go, tests and the JS surfaces that name modes"}
}

// --- conflict-markers ------------------------------------------------------
//
// No tracked text file carries a merge-conflict marker line: Go fails to build
// on one, but Markdown, YAML, SQL and scripts carry it silently. A marker is a
// line of seven <, > or | then a space or the end, or exactly seven =; binary
// files are skipped, and a \r before the line end is part of the line.
// Scar: repolint-conflict-marker-in-changelog
var conflictRe = regexp.MustCompile(`^(<<<<<<<|>>>>>>>|\|\|\|\|\|\|\|)( |$)|^=======$`)

func conflictMarkers(t *tree) result {
	var fs []Finding
	for _, f := range t.files {
		if f.data == nil || f.binary() {
			continue
		}
		eachLine(f.data, func(n int, line []byte) {
			if len(line) >= 7 && strings.IndexByte("<>|=", line[0]) >= 0 && conflictRe.Match(line) {
				fs = append(fs, Finding{File: f.path, Line: n, Why: "merge-conflict marker line"})
			}
		})
	}
	return result{fs, fmt.Sprintf("%d tracked files, no marker line", len(t.files))}
}

// --- text-files ------------------------------------------------------------
//
// No tracked file with the text attribute set (`git check-attr text`; text=auto
// is not "set") is indexed -text (`git ls-files --eol`'s i/ column): a NUL
// byte makes Git index a file -text and ripgrep skip the whole file, which for
// a file declared text is corruption, never intent. mixed is allowed: that is a
// line-ending question.
// Scar: repolint-text-files-nul-in-gate
func textFiles(t *tree) result {
	var fs []Finding
	for _, f := range t.files {
		if f.eol == "-text" && f.text == "set" {
			fs = append(fs, Finding{File: f.path, Why: "is indexed -text but has the text attribute: the index copy contains a NUL byte or is binary"})
		}
	}
	return result{fs, fmt.Sprintf("%d tracked files, no text-attributed file indexed -text", len(t.files))}
}

// --- path-case -------------------------------------------------------------
//
// No two tracked paths, files or directories, differ only by case: the gate
// runs on a Windows worktree that folds case and a Linux mirror and CI that do
// not, so such a pair is two files on one side and one on the other. The
// second of each pair in index order is named. Paths fold with
// strings.ToLower, exact for ASCII; a pair Windows folds and Go's Unicode
// lower-casing does not is not looked for.
func pathCase(t *tree) result {
	var fs []Finding
	first := map[string]string{} // folded path -> the first path that folds to it
	seen := map[string]bool{}
	add := func(p string) {
		if seen[p] {
			return
		}
		seen[p] = true
		k := strings.ToLower(p)
		if q, ok := first[k]; ok {
			fs = append(fs, Finding{File: p, Why: "differs only by case from " + q})
			return
		}
		first[k] = p
	}
	for _, f := range t.files {
		for i := 0; i < len(f.path); i++ {
			if f.path[i] == '/' {
				add(f.path[:i]) // each directory above the file
			}
		}
		add(f.path)
	}
	return result{fs, fmt.Sprintf("%d tracked files and their directories, no two differ only by case", len(t.files))}
}
