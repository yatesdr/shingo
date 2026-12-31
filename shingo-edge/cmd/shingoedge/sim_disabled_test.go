//go:build !sim

package main

import (
	"errors"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"reflect"
	"slices"
	"testing"

	"shingo/protocol"
	"shingoedge/config"
)

// TestProductionBuild_TheInboundHookIsTheRouter: in a build without the sim
// tag the inbound hook hands back the function it was given, even under a
// config that turns sim on, so the words from Core reach the router with
// nothing in between.
func TestProductionBuild_TheInboundHookIsTheRouter(t *testing.T) {
	calls := 0
	next := func(*protocol.Envelope) { calls++ }
	cfg := config.Defaults()
	cfg.Sim.Enabled = true
	got := simInboundHook(cfg, next)
	if reflect.ValueOf(got).Pointer() != reflect.ValueOf(next).Pointer() {
		t.Fatal("the production inbound hook wrapped the router; want the router itself")
	}
	got(&protocol.Envelope{Type: protocol.TypeData})
	if calls != 1 {
		t.Fatalf("the router was called %d times for one word; want 1", calls)
	}
}

// TestProductionBuild_NoRigIsCompiledIn: the rigs' package has no file a build
// without the sim tag compiles, the Edge binary's production files import it
// nowhere, and the backup rig's directory storage is outside the backup
// package's production files, so a production binary cannot carry a rig.
func TestProductionBuild_NoRigIsCompiledIn(t *testing.T) {
	ctx := build.Default
	ctx.BuildTags = nil
	_, err := ctx.ImportDir("../../simrig", 0)
	if _, ok := errors.AsType[*build.NoGoError](err); !ok {
		t.Fatalf("shingoedge/simrig under a production build: err %v; want no Go file compiled (every file //go:build sim)", err)
	}
	pkg, err := ctx.ImportDir(".", 0)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(pkg.Imports, "shingoedge/simrig") {
		t.Fatal("cmd/shingoedge's production files import shingoedge/simrig")
	}
	backupPkg, err := ctx.ImportDir("../../backup", 0)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(backupPkg.GoFiles, "sim_storage.go") || !slices.Contains(backupPkg.IgnoredGoFiles, "sim_storage.go") {
		t.Fatalf("backup/sim_storage.go under a production build: compiled %v, ignored %v; want it ignored",
			backupPkg.GoFiles, backupPkg.IgnoredGoFiles)
	}
}

// TestProductionBuild_TheCountedPollCarriesNoKillRig: in a build without the
// sim tag the engine compiles the counted poll's rig calls from
// sim_poll_rig_off.go, whose functions have no statement, and not
// sim_poll_rig.go; it imports no rig; and the Edge opens its store without the
// statement counter whose fault is the rig's (sim_statements.go).
func TestProductionBuild_TheCountedPollCarriesNoKillRig(t *testing.T) {
	ctx := build.Default
	ctx.BuildTags = nil
	eng, err := ctx.ImportDir("../../engine", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(eng.GoFiles, "sim_poll_rig_off.go") || slices.Contains(eng.GoFiles, "sim_poll_rig.go") ||
		!slices.Contains(eng.IgnoredGoFiles, "sim_poll_rig.go") {
		t.Fatalf("engine under a production build compiles %v, ignores %v; want sim_poll_rig_off.go compiled and sim_poll_rig.go ignored",
			eng.GoFiles, eng.IgnoredGoFiles)
	}
	if slices.Contains(eng.Imports, "shingoedge/simrig") {
		t.Fatal("the engine's production files import shingoedge/simrig")
	}
	f, err := parser.ParseFile(token.NewFileSet(), "../../engine/sim_poll_rig_off.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	funcs := 0
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok {
			funcs++
			if fn.Body == nil || len(fn.Body.List) != 0 {
				t.Errorf("the production %s has a body; want it empty", fn.Name.Name)
			}
		}
	}
	if funcs != 2 {
		t.Errorf("sim_poll_rig_off.go declares %d functions; want pollBegun and pollEnded", funcs)
	}
	cmd, err := ctx.ImportDir(".", 0)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(cmd.GoFiles, "sim_statements.go") || !slices.Contains(cmd.IgnoredGoFiles, "sim_statements.go") {
		t.Fatalf("cmd/shingoedge under a production build compiles %v; want sim_statements.go ignored", cmd.GoFiles)
	}
}
