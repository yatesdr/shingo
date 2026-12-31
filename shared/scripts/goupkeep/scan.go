package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
)

// Report is one binary's scan, read out of govulncheck -format json.
type Report struct {
	Name     string
	Protocol string
	Go       string // the Go the scan loaded the source with
	Level    string // symbol, or a coarser one that cannot say "called"
	DB       string // when the vulnerability database last changed
	Modules  int
	Called   []Finding
}

// Finding is a vulnerability whose code the binary calls, by one or more of its
// symbols: govulncheck writes a finding for each.
type Finding struct {
	ID, Module, Version, Fixed string
	Symbols                    []string
}

// message is the part of govulncheck's JSON stream (golang.org/x/vuln's
// internal/govulncheck.Message, protocol v1) this reads. A finding is written
// once per level it holds at: only at the symbol level does the trace's first
// frame, the vulnerable end, name a function.
type message struct {
	Config *struct {
		Protocol string `json:"protocol_version"`
		Go       string `json:"go_version"`
		Level    string `json:"scan_level"`
		DB       string `json:"db_last_modified"`
	} `json:"config"`
	SBOM *struct {
		Modules []struct {
			Path string `json:"path"`
		} `json:"modules"`
	} `json:"SBOM"`
	Finding *struct {
		OSV   string `json:"osv"`
		Fixed string `json:"fixed_version"`
		Trace []struct {
			Module   string `json:"module"`
			Version  string `json:"version"`
			Package  string `json:"package"`
			Function string `json:"function"`
			Receiver string `json:"receiver"`
		} `json:"trace"`
	} `json:"finding"`
}

// ReadReport reads one JSON stream.
func ReadReport(name string, in io.Reader) (Report, error) {
	r := Report{Name: name}
	for d := json.NewDecoder(in); ; {
		var m message
		if err := d.Decode(&m); errors.Is(err, io.EOF) {
			return r, nil
		} else if err != nil {
			return r, fmt.Errorf("%w: %s's report: %w", errInput, name, err)
		}
		if c := m.Config; c != nil {
			r.Protocol, r.Go, r.Level, r.DB = c.Protocol, c.Go, c.Level, c.DB
		}
		if m.SBOM != nil {
			r.Modules += len(m.SBOM.Modules)
		}
		if f := m.Finding; f != nil && len(f.Trace) > 0 && f.Trace[0].Function != "" {
			t := f.Trace[0]
			sym := t.Package + "." + t.Function
			if t.Receiver != "" {
				sym = t.Package + "." + strings.TrimPrefix(t.Receiver, "*") + "." + t.Function
			}
			i := slices.IndexFunc(r.Called, func(c Finding) bool { return c.ID == f.OSV && c.Module == t.Module })
			if i < 0 {
				i = len(r.Called)
				r.Called = append(r.Called, Finding{ID: f.OSV, Module: t.Module, Version: t.Version, Fixed: f.Fixed})
			}
			if !slices.Contains(r.Called[i].Symbols, sym) {
				r.Called[i].Symbols = append(r.Called[i].Symbols, sym)
			}
		}
	}
}

// Ack is a called finding with no fix that somebody has read.
type Ack struct{ ID, Reason, Lifts string }

// readAcks reads the acknowledged list: "ID | reason | what lifts it" lines,
// with # comments.
func readAcks(file string) ([]Ack, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var acks []Ack
	for n, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, "|")
		if len(f) != 3 || slices.ContainsFunc(f, func(s string) bool { return strings.TrimSpace(s) == "" }) {
			return nil, fmt.Errorf("%w: %s:%d is not \"ID | reason | what lifts it\"", errInput, file, n+1)
		}
		acks = append(acks, Ack{strings.TrimSpace(f[0]), strings.TrimSpace(f[1]), strings.TrimSpace(f[2])})
	}
	return acks, nil
}

// more is " and N more", or nothing.
func more(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf(" and %d more", n)
}

// Scan judges the reports. It has no verdict on one that did not see what it
// should have: another Go than goVersion (a scanner built with an older one
// skips what it cannot load), a level that cannot say "called", or no modules.
// A called finding is something to do when a fix exists or nobody acknowledged
// it; so is an acknowledgement nothing calls any more.
func Scan(out io.Writer, goVersion string, acks []Ack, reports []Report) (todo bool, err error) {
	if len(reports) == 0 {
		return false, fmt.Errorf("%w: no report given", errInput)
	}
	for _, r := range reports {
		switch {
		case r.Protocol != "v1.0.0":
			return false, fmt.Errorf("%w: %s's report speaks protocol %q, this reads v1.0.0", errInput, r.Name, r.Protocol)
		case r.Go != goVersion:
			return false, fmt.Errorf("%w: %s was scanned with %q, the go line is %s", errInput, r.Name, r.Go, goVersion)
		case r.Level != "symbol":
			return false, fmt.Errorf("%w: %s was scanned at level %q, which cannot say what is called", errInput, r.Name, r.Level)
		case r.Modules == 0:
			return false, fmt.Errorf("%w: %s's scan lists no module", errInput, r.Name)
		}
	}
	called := map[string]bool{}
	for _, r := range reports {
		fmt.Fprintf(out, "%s: %d called, %d modules, %s, database of %s\n", r.Name, len(r.Called), r.Modules, r.Go, r.DB)
		for _, f := range r.Called {
			called[f.ID] = true
			what := fmt.Sprintf("%s calls %s%s, https://pkg.go.dev/vuln/%s in %s %s", r.Name, f.Symbols[0], more(len(f.Symbols)-1), f.ID, f.Module, f.Version)
			i := slices.IndexFunc(acks, func(a Ack) bool { return a.ID == f.ID })
			switch {
			case f.Fixed != "" && f.Module == "stdlib":
				fmt.Fprintf(out, "FAIL %s: fixed in Go %s, move the go line\n", what, strings.TrimPrefix(f.Fixed, "v"))
			case f.Fixed != "":
				fmt.Fprintf(out, "FAIL %s: fixed in %s, go get %s@%s\n", what, f.Fixed, f.Module, f.Fixed)
			case i < 0:
				fmt.Fprintf(out, "FAIL %s: no fix yet; stop calling it, or give it a line in scripts/vuln-acknowledged.txt\n", what)
			default:
				fmt.Fprintf(out, "acknowledged: %s: %s (lifts when %s)\n", what, acks[i].Reason, acks[i].Lifts)
				continue
			}
			todo = true
		}
	}
	for _, a := range acks {
		if !called[a.ID] {
			fmt.Fprintf(out, "FAIL %s is acknowledged and nothing calls it now: delete its line from scripts/vuln-acknowledged.txt\n", a.ID)
			todo = true
		}
	}
	return todo, nil
}
