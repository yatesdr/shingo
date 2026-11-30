package main

// `gatetime testset -tags TAGS -record FILE` sits between `go test -json` and
// the log a gate step writes, when the gate runs with GATE_TESTSET=on
// (scripts/gate-testsets.sh): it prints the text the step's log has always
// held, and appends one line per verdict to FILE,
//
//	<tags> TAB <package> TAB <test> TAB <pass|fail|skip>
//
// with "-" as the test for the package's own verdict. The text is every output
// and build-output event's Output, each package's held and written whole when
// its own verdict comes, as `go test -v` prints it: -json interleaves the
// events of packages that run at once, and the gate's readers take a line's
// package from the `ok` or `FAIL` line that ends its block (skips_of,
// scripts/gate-logs.sh). A build's output and a line that is not a JSON event
// (go's own stderr, which the gate merges in) are written at once; a package
// the stream ends before its verdict is written at the end. Under -json go
// test asks the binary for its verbose stream, so the log holds the `=== RUN`
// and `--- PASS` lines a plain run leaves out, as -v's does.
//
// The records' reader is testsets_compare (scripts/gate-testsets.sh), which
// holds the Windows side's set against the Linux side's for one tree.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
)

func testsetMain(args []string) int {
	fs := flag.NewFlagSet("testset", flag.ContinueOnError)
	tags := fs.String("tags", "none", "the -tags the go test ran with, for the record")
	record := fs.String("record", "", "the file each verdict is appended to")
	if err := fs.Parse(args); err != nil || *record == "" || fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "usage: go test -json ... | gatetime testset -tags TAGS -record FILE")
		return 2
	}
	f, err := os.OpenFile(*record, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintln(os.Stderr, "gatetime testset:", err)
		return 1
	}
	err = testset(os.Stdin, os.Stdout, f, *tags)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "gatetime testset:", err)
		return 1
	}
	return 0
}

// testEvent is the part of a test2json event testset reads.
type testEvent struct {
	Action  string `json:"Action"`
	Package string `json:"Package"`
	Test    string `json:"Test"`
	Output  string `json:"Output"`
}

// testset copies in to out as text and appends each verdict to rec.
func testset(in io.Reader, out, rec io.Writer, tags string) error {
	r := bufio.NewReaderSize(in, 1<<20)
	h := &heldText{w: bufio.NewWriter(out), pkgs: map[string]*bytes.Buffer{}}
	rw := bufio.NewWriter(rec)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			if werr := testsetLine(line, h, rw, tags); werr != nil {
				return werr
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	if err := h.rest(); err != nil {
		return err
	}
	if err := h.w.Flush(); err != nil {
		return err
	}
	return rw.Flush()
}

func testsetLine(line []byte, h *heldText, rw *bufio.Writer, tags string) error {
	var e testEvent
	if line[0] != '{' || json.Unmarshal(line, &e) != nil || e.Action == "" {
		_, err := h.w.Write(line)
		return err
	}
	switch e.Action {
	case "output", "build-output":
		return h.text(e.Package, e.Output)
	case "pass", "fail", "skip":
		if e.Package == "" {
			return nil
		}
		test := e.Test
		if test == "" {
			test = "-"
			if err := h.done(e.Package); err != nil {
				return err
			}
		}
		_, err := fmt.Fprintf(rw, "%s\t%s\t%s\t%s\n", tags, e.Package, test, e.Action)
		return err
	}
	return nil
}

// heldText is the text out: each package's held until its own verdict, the
// rest written at once.
type heldText struct {
	w     *bufio.Writer
	pkgs  map[string]*bytes.Buffer
	order []string // the packages in the order they first printed
}

func (h *heldText) text(pkg, s string) error {
	if pkg == "" {
		_, err := h.w.WriteString(s)
		return err
	}
	b := h.pkgs[pkg]
	if b == nil {
		b = new(bytes.Buffer)
		h.pkgs[pkg] = b
		h.order = append(h.order, pkg)
	}
	b.WriteString(s)
	return nil
}

// done writes pkg's text whole.
func (h *heldText) done(pkg string) error {
	b := h.pkgs[pkg]
	if b == nil {
		return nil
	}
	delete(h.pkgs, pkg)
	_, err := h.w.Write(b.Bytes())
	return err
}

// rest writes what the stream ended before its package's verdict.
func (h *heldText) rest() error {
	for _, pkg := range h.order {
		if err := h.done(pkg); err != nil {
			return err
		}
	}
	return nil
}
