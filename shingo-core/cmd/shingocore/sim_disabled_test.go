//go:build !sim

package main

import (
	"errors"
	"go/build"
	"slices"
	"testing"

	"shingocore/config"
)

// TestProductionBuild_NoPageFaultIsInstalled: in a build without the sim tag
// the page fault main installs is nil, even under a config that turns sim on,
// so every log page commits as the store applies it.
func TestProductionBuild_NoPageFaultIsInstalled(t *testing.T) {
	cfg := config.Defaults()
	cfg.Sim.Enabled = true
	if simLogPageFault(cfg) != nil {
		t.Fatal("a production build installs a log page fault; want none")
	}
}

// TestProductionBuild_NoPageRigIsCompiledIn: the rigs' package has no file a
// build without the sim tag compiles, and neither Core's binary nor its web
// package imports it there, so a production binary cannot carry a page rig.
func TestProductionBuild_NoPageRigIsCompiledIn(t *testing.T) {
	ctx := build.Default
	ctx.BuildTags = nil
	_, err := ctx.ImportDir("../../simrig", 0)
	if _, ok := errors.AsType[*build.NoGoError](err); !ok {
		t.Fatalf("shingocore/simrig under a production build: err %v; want no Go file compiled (every file //go:build sim)", err)
	}
	for _, dir := range []string{".", "../../www"} {
		pkg, err := ctx.ImportDir(dir, 0)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(pkg.Imports, "shingocore/simrig") {
			t.Fatalf("%s's production files import shingocore/simrig", pkg.ImportPath)
		}
	}
}
