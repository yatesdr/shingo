package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"testing"

	"shingo/protocol/testutil"
)

// TestShutdown_TheConsumerClosesBeforeTheEngineStops reads Core's shutdown off
// main.go, as main() cannot run in a test: main's deferred calls run
// last-registered first, and in that order the inbound consumer's Close comes
// before the engine's Stop, and both before the database's Close. The Close
// waits for the message in hand (messaging.Client.Close), so that message is
// handled with the engine and the database still up. The runner of the
// stations' acts stops before the engine too, for the same reason.
// PIN: TestCoreHandler_AnOrderCutInHalfIsCreatedOnceAfterRedelivery
//
// Scar: closed after the engine and the database, the consumer's stop cut the
// handler mid-message, and the redelivery was dropped as a duplicate.
func TestShutdown_TheConsumerClosesBeforeTheEngineStops(t *testing.T) {
	body := mainBody(t)
	// The calls each defer on main's own frame makes, in the order main
	// registers them. A function literal's own defers (a goroutine's, a
	// closure's) are not main's, so literals are not walked except as the
	// deferred call itself.
	var registered [][]string
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.DeferStmt:
			registered = append(registered, deferredCalls(n.Call))
			return false
		}
		return true
	})
	var run []string
	for i := len(registered) - 1; i >= 0; i-- {
		run = append(run, registered[i]...)
	}
	at := func(name string) int {
		for i, c := range run {
			if c == name {
				return i
			}
		}
		t.Fatalf("main's deferred calls never make %s; they run %v", name, run)
		return -1
	}
	consumer, engine, database := at("msgClient.Close"), at("eng.Stop"), at("db.Close")
	if consumer > engine || engine > database {
		t.Errorf("main's shutdown runs %v: msgClient.Close must run before eng.Stop, and eng.Stop before db.Close. "+
			"Close the consumer inside the defer that stops the engine, before eng.Stop()", run)
	}
	if at("actRunner.Stop") > engine {
		t.Errorf("main's shutdown runs %v: actRunner.Stop must run before eng.Stop, for an act's door runs on the engine", run)
	}
}

// TestFreezeWatch_RunsOnceEverythingIsOnIt: main registers each loop and each
// condition on the freeze watch before it starts it, for a running watch reads
// its list with no lock. Among them are the scan worker, the runner of the
// stations' acts, and the robots' wait for what came while Core was away.
func TestFreezeWatch_RunsOnceEverythingIsOnIt(t *testing.T) {
	var on []string
	var runs, late token.Pos
	ast.Inspect(mainBody(t), func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		name := callName(c)
		takes := name == "watch.Loop" || name == "watch.Condition"
		for _, a := range c.Args {
			if id, ok := a.(*ast.Ident); ok && id.Name == "watch" {
				takes = true
			}
		}
		switch {
		case name == "watch.Run":
			runs = c.Pos()
		case takes && name != "www.SetLiveness":
			on, late = append(on, name), c.Pos()
		}
		return true
	})
	if runs == token.NoPos || late > runs {
		t.Errorf("main puts %v on the freeze watch, the last after watch.Run or with none: start it after them", on)
	}
	for _, want := range []string{"eng.WatchScanWorker", "actRunner.Watch", "msgClient.Watch"} {
		if !slices.Contains(on, want) {
			t.Errorf("main puts %v on the freeze watch, want %s among them", on, want)
		}
	}
}

// TestCatchUp_IsOnBeforeTheEngineStarts: main starts the wait for what came while
// Core was away before the engine, whose boot scan sends robots, and has it wired
// to the runner of the stations' acts before Core reads its first message: no act
// starts while Core reads, and each that waited is tried before a robot goes.
func TestCatchUp_IsOnBeforeTheEngineStarts(t *testing.T) {
	var made []string
	ast.Inspect(mainBody(t), func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			call := callName(c)
			for _, a := range c.Args {
				if x, ok := a.(*ast.SelectorExpr); ok && (call == "actRunner.HoldWhile" || call == "msgClient.PressesFirst") {
					call += "(" + x.Sel.Name + ")"
				}
			}
			made = append(made, call)
		}
		return true
	})
	last := -1
	for _, call := range []string{"msgClient.ExpectBacklog", "eng.Start", "actRunner.HoldWhile(Reading)", "msgClient.PressesFirst(CaughtUp)", "msgClient.Subscribe"} {
		at := slices.Index(made, call)
		if at <= last {
			t.Errorf("main makes %s at %d of its calls, want it once, after the one before it at %d", call, at, last)
		}
		last = max(last, at)
	}
}

// mainBody is func main's, as main.go has it.
func mainBody(t *testing.T) *ast.BlockStmt {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	testutil.MustNoErr(t, err, "parse main.go")
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "main" {
			return fn.Body
		}
	}
	t.Fatal("main.go declares no func main")
	return nil
}

// deferredCalls names the calls a deferred call makes: the call itself, or,
// for a function literal, every call in its body in source order.
func deferredCalls(call *ast.CallExpr) []string {
	lit, ok := call.Fun.(*ast.FuncLit)
	if !ok {
		return []string{callName(call)}
	}
	var names []string
	ast.Inspect(lit.Body, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			names = append(names, callName(c))
		}
		return true
	})
	return names
}

// callName is a call's receiver and name, "x.F" or "F".
func callName(c *ast.CallExpr) string {
	switch fn := c.Fun.(type) {
	case *ast.SelectorExpr:
		if x, ok := fn.X.(*ast.Ident); ok {
			return x.Name + "." + fn.Sel.Name
		}
		return fn.Sel.Name
	case *ast.Ident:
		return fn.Name
	}
	return ""
}
