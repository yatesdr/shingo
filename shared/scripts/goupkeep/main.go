// Command goupkeep reads the two lists that say whether the Go this repo is
// built with has fallen behind: govulncheck's findings and go.dev's releases.
// .github/workflows/upkeep.yml runs it every week, through scripts/vuln-scan.sh
// for the first.
//
//	scan -go 1.27.5 -ack FILE NAME=FILE...  judge govulncheck -format json
//	                                        reports, one per binary (Scan)
//	support -go 1.27.5 <dl.json             judge the go line against go.dev's
//	                                        list of releases (Support)
//	next -go 1.27.5 <dl.json                print the newest Go of a newer minor,
//	                                        a release candidate too, or nothing
//
// dl.json is https://go.dev/dl/?mode=json&include=all. Exit 0 = nothing to do,
// 1 = something to do, 2 = the input is not what it should be, which is neither.
// From shared/: go run ./scripts/goupkeep support -go 1.27.5 <dl.json
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

const usage = "usage: goupkeep scan -go X.Y.Z -ack FILE NAME=REPORT... | support -go X.Y.Z <dl.json | next -go X.Y.Z <dl.json"

// errInput marks an input that cannot be judged: no verdict comes of it.
var errInput = errors.New("cannot judge")

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	flags := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	goLine := flags.String("go", "", "go.work's go line, such as 1.27.5")
	ack := flags.String("ack", "", "scan: the acknowledged findings (scripts/vuln-acknowledged.txt)")
	_ = flags.Parse(os.Args[2:])
	todo, err := run(os.Args[1], "go"+*goLine, *ack, flags.Args(), os.Stdin, os.Stdout)
	switch {
	case err != nil:
		fmt.Fprintf(os.Stderr, "FAIL goupkeep %s: %v\n", os.Args[1], err)
		os.Exit(2)
	case todo:
		os.Exit(1)
	}
}

// run is one command; todo says it printed something a person must do.
func run(cmd, goVersion, ackFile string, args []string, in io.Reader, out io.Writer) (todo bool, err error) {
	switch cmd {
	case "scan":
		acks, err := readAcks(ackFile)
		if err != nil {
			return false, err
		}
		var reports []Report
		for _, a := range args {
			name, file, ok := strings.Cut(a, "=")
			if !ok {
				return false, fmt.Errorf("%w: %q is not NAME=REPORT", errInput, a)
			}
			f, err := os.Open(file)
			if err != nil {
				return false, err
			}
			r, err := ReadReport(name, f)
			_ = f.Close()
			if err != nil {
				return false, err
			}
			reports = append(reports, r)
		}
		return Scan(out, goVersion, acks, reports)
	case "support", "next":
		releases, err := ReadReleases(in)
		if err != nil {
			return false, err
		}
		if cmd == "support" {
			return Support(out, goVersion, releases)
		}
		if n := Next(goVersion, releases); n != "" {
			fmt.Fprintln(out, n)
		}
		return false, nil
	}
	return false, fmt.Errorf("%w: %s", errInput, usage)
}
