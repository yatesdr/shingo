package main

import (
	"bytes"
	"strings"
	"testing"
)

// TestTestset_TextAndRecord: the text is every output event's Output in order
// with non-JSON lines passed through, and each pass, fail and skip becomes one
// record line, the package's own as "-".
func TestTestset_TextAndRecord(t *testing.T) {
	in := strings.Join([]string{
		`{"Action":"start","Package":"shingo/x"}`,
		`{"Action":"run","Package":"shingo/x","Test":"TestA"}`,
		`{"Action":"output","Package":"shingo/x","Test":"TestA","Output":"=== RUN   TestA\n"}`,
		`{"Action":"output","Package":"shingo/x","Test":"TestA","Output":"--- PASS: TestA (0.00s)\n"}`,
		`{"Action":"pass","Package":"shingo/x","Test":"TestA","Elapsed":0}`,
		`{"Action":"output","Package":"shingo/x","Test":"TestB/sub","Output":"    b_test.go:9: skipped\n"}`,
		`{"Action":"skip","Package":"shingo/x","Test":"TestB/sub","Elapsed":0}`,
		`{"Action":"output","Package":"shingo/x","Test":"TestC","Output":"    c_test.go:3: want 1\n"}`,
		`{"Action":"fail","Package":"shingo/x","Test":"TestC","Elapsed":0}`,
		`{"Action":"output","Package":"shingo/x","Output":"FAIL\tshingo/x\t0.01s\n"}`,
		`{"Action":"fail","Package":"shingo/x","Elapsed":0.01}`,
		`{"ImportPath":"shingo/y","Action":"build-output","Output":"y.go:1:1: expected package\n"}`,
		`{"ImportPath":"shingo/y","Action":"build-fail"}`,
		`go: a line from go's own stderr`,
		`not json at all {`,
	}, "\n") + "\n"
	var out, rec bytes.Buffer
	if err := testset(strings.NewReader(in), &out, &rec, "docker,lockcheck"); err != nil {
		t.Fatal(err)
	}
	wantOut := "=== RUN   TestA\n--- PASS: TestA (0.00s)\n    b_test.go:9: skipped\n    c_test.go:3: want 1\n" +
		"FAIL\tshingo/x\t0.01s\ny.go:1:1: expected package\ngo: a line from go's own stderr\nnot json at all {\n"
	if out.String() != wantOut {
		t.Errorf("text:\n%s\nwant:\n%s", out.String(), wantOut)
	}
	wantRec := "docker,lockcheck\tshingo/x\tTestA\tpass\n" +
		"docker,lockcheck\tshingo/x\tTestB/sub\tskip\n" +
		"docker,lockcheck\tshingo/x\tTestC\tfail\n" +
		"docker,lockcheck\tshingo/x\t-\tfail\n"
	if rec.String() != wantRec {
		t.Errorf("record:\n%s\nwant:\n%s", rec.String(), wantRec)
	}
}

// TestTestset_EachPackageWhole: -json interleaves the events of packages run
// at once, and the text holds each package's lines together, ended by its own
// ok or FAIL line, as go test -v prints them: the gate's skip check takes a
// line's package from the ok or FAIL line that ends its block (skips_of,
// scripts/gate-logs.sh), and read the interleaved text as another package's.
// A package the stream ends before its verdict is printed last; the records
// keep the order the verdicts came in.
func TestTestset_EachPackageWhole(t *testing.T) {
	in := strings.Join([]string{
		`{"Action":"start","Package":"shingo/a"}`,
		`{"Action":"start","Package":"shingo/b"}`,
		`{"Action":"output","Package":"shingo/a","Test":"TestA","Output":"=== RUN   TestA\n"}`,
		`{"Action":"output","Package":"shingo/b","Test":"TestB","Output":"=== RUN   TestB\n"}`,
		`{"Action":"output","Package":"shingo/b","Test":"TestB","Output":"    b_test.go:4: no node\n"}`,
		`{"Action":"output","Package":"shingo/a","Test":"TestA","Output":"--- PASS: TestA (0.00s)\n"}`,
		`{"Action":"pass","Package":"shingo/a","Test":"TestA","Elapsed":0}`,
		`{"Action":"output","Package":"shingo/b","Test":"TestB","Output":"--- SKIP: TestB (0.00s)\n"}`,
		`{"Action":"skip","Package":"shingo/b","Test":"TestB","Elapsed":0}`,
		`{"Action":"output","Package":"shingo/c","Test":"TestC","Output":"=== RUN   TestC\n"}`,
		`{"Action":"output","Package":"shingo/b","Output":"ok  \tshingo/b\t0.01s\n"}`,
		`{"Action":"pass","Package":"shingo/b","Elapsed":0.01}`,
		`go: a line from go's own stderr`,
		`{"Action":"output","Package":"shingo/a","Output":"ok  \tshingo/a\t0.02s\n"}`,
		`{"Action":"pass","Package":"shingo/a","Elapsed":0.02}`,
	}, "\n") + "\n"
	var out, rec bytes.Buffer
	if err := testset(strings.NewReader(in), &out, &rec, "lockcheck"); err != nil {
		t.Fatal(err)
	}
	wantOut := "=== RUN   TestB\n    b_test.go:4: no node\n--- SKIP: TestB (0.00s)\nok  \tshingo/b\t0.01s\n" +
		"go: a line from go's own stderr\n" +
		"=== RUN   TestA\n--- PASS: TestA (0.00s)\nok  \tshingo/a\t0.02s\n" +
		"=== RUN   TestC\n"
	if out.String() != wantOut {
		t.Errorf("text:\n%s\nwant:\n%s", out.String(), wantOut)
	}
	wantRec := "lockcheck\tshingo/a\tTestA\tpass\n" +
		"lockcheck\tshingo/b\tTestB\tskip\n" +
		"lockcheck\tshingo/b\t-\tpass\n" +
		"lockcheck\tshingo/a\t-\tpass\n"
	if rec.String() != wantRec {
		t.Errorf("record:\n%s\nwant:\n%s", rec.String(), wantRec)
	}
}

// TestTestset_LastLineWithoutNewline: a stream cut short still prints its tail.
func TestTestset_LastLineWithoutNewline(t *testing.T) {
	var out, rec bytes.Buffer
	if err := testset(strings.NewReader("partial line"), &out, &rec, "lockcheck"); err != nil {
		t.Fatal(err)
	}
	if out.String() != "partial line" || rec.Len() != 0 {
		t.Errorf("text %q, record %q", out.String(), rec.String())
	}
}
