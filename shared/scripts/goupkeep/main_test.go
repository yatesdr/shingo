package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// The report govulncheck writes, cut to what ReadReport reads. A finding comes
// once per level it holds at: the module's and the package's name no function.
const (
	reportHead = `{"config":{"protocol_version":"v1.0.0","scanner_name":"govulncheck","db_last_modified":"2026-12-16T21:59:06Z","go_version":"go1.27.5","scan_level":"symbol"}}
{"SBOM":{"go_version":"go1.27.5","modules":[{"path":"app"},{"path":"example.com/lib","version":"v0.3.5"}]}}
{"progress":{"message":"Checking the code against the vulnerabilities..."}}
{"osv":{"id":"GO-1-1","summary":"a crash"}}
`
	notCalled = `{"finding":{"osv":"GO-1-1","fixed_version":"v0.3.7","trace":[{"module":"example.com/lib","version":"v0.3.5"}]}}
{"finding":{"osv":"GO-1-1","fixed_version":"v0.3.7","trace":[{"module":"example.com/lib","version":"v0.3.5","package":"example.com/lib/p"}]}}
`
	calledFixed = `{"finding":{"osv":"GO-1-1","fixed_version":"v0.3.7","trace":[{"module":"example.com/lib","version":"v0.3.5","package":"example.com/lib/p","function":"Parse"},{"module":"app","package":"app","function":"main"}]}}
`
	calledStdlib = `{"finding":{"osv":"GO-1-2","fixed_version":"v1.27.6","trace":[{"module":"stdlib","version":"v1.27.5","package":"net/http","receiver":"*Client","function":"Do"},{"module":"app","package":"app","function":"main"}]}}
`
	calledNoFix = `{"finding":{"osv":"GO-1-3","trace":[{"module":"example.com/lib","version":"v0.3.5","package":"example.com/lib/p","function":"Open"},{"module":"app","package":"app","function":"main"}]}}
`
)

func TestScan(t *testing.T) {
	t.Parallel()
	ack := "# id | reason | lifts\nGO-1-3 | only a trusted file is opened | a fixed version is out\n"
	for _, c := range []struct {
		name, report, acks string
		todo               bool
		input              bool // no verdict: errInput
		says               string
	}{
		{"nothing called", reportHead + notCalled, "", false, false, "app: 0 called, 2 modules, go1.27.5"},
		{"called, with a fix", reportHead + notCalled + calledFixed + calledFixed, "", true, false,
			"FAIL app calls example.com/lib/p.Parse, https://pkg.go.dev/vuln/GO-1-1 in example.com/lib v0.3.5: fixed in v0.3.7, go get example.com/lib@v0.3.7\n"},
		{"called by two symbols", reportHead + calledFixed + strings.Replace(calledFixed, "Parse", "ParseAll", 1), "", true, false, "app calls example.com/lib/p.Parse and 1 more, "},
		{"called in the standard library", reportHead + calledStdlib, "", true, false, "net/http.Client.Do, https://pkg.go.dev/vuln/GO-1-2 in stdlib v1.27.5: fixed in Go 1.27.6, move the go line"},
		{"called, no fix, nobody read it", reportHead + calledNoFix, "", true, false, "no fix yet"},
		{"called, no fix, acknowledged", reportHead + calledNoFix, ack, false, false, "acknowledged: app calls example.com/lib/p.Open"},
		{"acknowledged, and a fix came", reportHead + strings.Replace(calledNoFix, `"GO-1-3",`, `"GO-1-3","fixed_version":"v0.4.0",`, 1), ack, true, false, "fixed in v0.4.0"},
		{"acknowledged, no longer called", reportHead + notCalled, ack, true, false, "FAIL GO-1-3 is acknowledged and nothing calls it now"},
		{"an acknowledgement with no condition", reportHead, "GO-1-3 | a reason |\n", false, true, "is not \"ID | reason | what lifts it\""},
		{"an empty report", "", "", false, true, "protocol"},
		{"another Go", strings.ReplaceAll(reportHead, "go1.27.5", "go1.26.0"), "", false, true, "the go line is go1.27.5"},
		{"a coarser scan", strings.Replace(reportHead, `"symbol"`, `"module"`, 1), "", false, true, "cannot say what is called"},
		{"no module", strings.SplitAfter(reportHead, "\n")[0], "", false, true, "lists no module"},
		{"another protocol", strings.Replace(reportHead, "v1.0.0", "v2.0.0", 1), "", false, true, "v2.0.0"},
		{"cut short", reportHead + calledFixed[:40], "", false, true, "unexpected EOF"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			acks, report := filepath.Join(dir, "acks"), filepath.Join(dir, "report")
			testutil.MustNoErr(t, os.WriteFile(acks, []byte(c.acks), 0o600), "write the list")
			testutil.MustNoErr(t, os.WriteFile(report, []byte(c.report), 0o600), "write the report")
			var out strings.Builder
			todo, err := run("scan", "go1.27.5", acks, []string{"app=" + report}, nil, &out)
			if got := errors.Is(err, errInput); got != c.input || (err != nil && !c.input) {
				t.Fatalf("err %v, want no verdict = %v", err, c.input)
			}
			if err != nil {
				out.WriteString(err.Error())
			}
			if todo != c.todo || !strings.Contains(out.String(), c.says) {
				t.Errorf("todo %v, want %v, and to read %q in:\n%s", todo, c.todo, c.says, out.String())
			}
			if strings.Count(out.String(), "FAIL") > 1 {
				t.Errorf("the finding is named more than once:\n%s", out.String())
			}
		})
	}
	if _, err := run("scan", "go1.27.5", os.DevNull, nil, nil, &strings.Builder{}); !errors.Is(err, errInput) {
		t.Errorf("no report at all: err %v, want no verdict", err)
	}
}

func TestSupportAndNext(t *testing.T) {
	t.Parallel()
	const list = `[{"version":"go1.28rc1","stable":false},{"version":"go1.27.5","stable":true},{"version":"go1.27.10","stable":true},
{"version":"go1.27rc2","stable":false},{"version":"go1.26.12","stable":true},{"version":"go1.26.0","stable":true},{"version":"go1.25.9","stable":true},{"version":"go1.9.2rc2","stable":false}]`
	for _, c := range []struct {
		name, goVersion, list string
		todo, input           bool
		says, next            string
	}{
		{"the newest patch", "go1.27.10", list, false, false, "ok   go1.27.10 is supported (Go supports go1.27 and go1.26)\n", "go1.28rc1"},
		{"an older patch, of two digits", "go1.27.5", list, false, false, "NEWER go1.27.10 is out", "go1.28rc1"},
		{"the older supported minor", "go1.26.12", list, false, false, "NEWER go1.27.10 is out, a newer minor", "go1.28rc1"},
		{"out of support", "go1.25.9", list, true, false, "FAIL go1.25 is out of support", "go1.28rc1"},
		{"no newer minor", "go1.27.5", strings.Replace(list, "go1.28rc1", "go1.27rc1", 1), false, false, "ok ", ""},
		{"a version Go never released", "go1.27.11", list, false, true, "no release go1.27.11", "go1.28rc1"},
		{"an empty list", "go1.27.5", "[]", false, true, "0 stable minors", ""},
		{"a list cut short", "go1.27.5", list[:60], false, true, "go.dev's list", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var out strings.Builder
			todo, err := run("support", c.goVersion, "", nil, strings.NewReader(c.list), &out)
			if got := errors.Is(err, errInput); got != c.input || (err != nil && !c.input) {
				t.Fatalf("err %v, want no verdict = %v", err, c.input)
			}
			if err != nil {
				out.WriteString(err.Error())
			}
			if todo != c.todo || !strings.Contains(out.String(), c.says) {
				t.Errorf("todo %v, want %v, and to read %q in:\n%s", todo, c.todo, c.says, out.String())
			}
			out.Reset()
			if _, err := run("next", c.goVersion, "", nil, strings.NewReader(c.list), &out); err == nil && strings.TrimSpace(out.String()) != c.next {
				t.Errorf("next = %q, want %q", out.String(), c.next)
			}
		})
	}
}
