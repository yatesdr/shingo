// Command gatetime records the verdicts of the gate's test steps:
//
//	go test -json ... | gatetime testset -tags TAGS -record FILE
//
// prints the text go test would have printed and appends each verdict to FILE
// (testset.go). The gate runs it under GATE_TESTSET=on
// (scripts/gate-testsets.sh).
package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) < 2 || os.Args[1] != "testset" {
		fmt.Fprintln(os.Stderr, "usage: go test -json ... | gatetime testset -tags TAGS -record FILE")
		os.Exit(2)
	}
	os.Exit(testsetMain(os.Args[2:]))
}
