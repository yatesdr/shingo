package messaging

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingo/shared/kafkareader"
	"shingoedge/config"
)

// TestKafkaWriterSetsRequiredAcks pins that every kafkago.Writer
// literal in the package, the durable writer to Core and the ephemeral one
// alike, sets RequiredAcks (newDurableWriter says why), and BatchTimeout to
// writerBatchTimeout, which is under kafka-go's one-second default (it says
// why). It reads the source, as shingo-core's messaging guard of the same
// name does: a composite literal is the shape that lost each field once.
func TestKafkaWriterSetsRequiredAcks(t *testing.T) {
	t.Parallel()
	if writerBatchTimeout >= time.Second {
		t.Errorf("writerBatchTimeout = %v, want under kafka-go's 1s default: a synchronous Publish waits it out", writerBatchTimeout)
	}

	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	testutil.MustNoErr(t, err, "read package dir")

	found := 0
	for _, entry := range entries {
		path := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			sel, ok := lit.Type.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Writer" {
				return true
			}
			if ident, ok := sel.X.(*ast.Ident); !ok || ident.Name != "kafkago" {
				return true
			}
			found++
			set := map[string]ast.Expr{}
			for _, elt := range lit.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					if key, ok := kv.Key.(*ast.Ident); ok {
						set[key.Name] = kv.Value
					}
				}
			}
			if _, ok := set["RequiredAcks"]; !ok {
				t.Errorf("%s:%d: kafkago.Writer literal does not set RequiredAcks: "+
					"it will publish at RequireNone and the drainer will treat "+
					"broker rejections as successful sends",
					path, fset.Position(lit.Pos()).Line)
			}
			bt, hasBT := set["BatchTimeout"]
			switch id, ok := bt.(*ast.Ident); {
			case !hasBT:
				t.Errorf("%s:%d: kafkago.Writer literal does not set BatchTimeout: "+
					"kafka-go's 1s default holds every synchronous Publish a second; "+
					"set it to writerBatchTimeout",
					path, fset.Position(lit.Pos()).Line)
			case !ok || id.Name != "writerBatchTimeout":
				t.Errorf("%s:%d: kafkago.Writer literal sets BatchTimeout to %s, not the "+
					"bound checked above; set it to writerBatchTimeout",
					path, fset.Position(lit.Pos()).Line, types.ExprString(bt))
			}
			return true
		})
	}

	if found == 0 {
		t.Fatal("no kafkago.Writer composite literal found: the writers moved or " +
			"changed shape; re-point this guard rather than deleting it")
	}
}

// TestReaders_TakeTheSharedSettings pins the settings on the readers the Edge
// builds, read off each built reader's Config: the group reader Subscribe
// makes, and the ephemeral topic's, take kafkareader.MaxWait; the group reader
// takes the configured session timeout, and one Load would have refused (a
// config built in code) is built with the default, never handed to kafka-go,
// which panics on a negative one.
func TestReaders_TakeTheSharedSettings(t *testing.T) {
	t.Parallel()
	// No broker answers here: Connect contacts none, and the group reader's
	// joins fail in the background until Close.
	groupReader := func(session time.Duration) (maxWait, sessionTimeout time.Duration) {
		m := config.MessagingConfig{Kafka: config.KafkaConfig{
			Brokers: []string{"127.0.0.1:1"}, GroupID: "shingo-edge-pin", SessionTimeout: session}}
		c := NewClient(func() config.MessagingConfig { return m })
		testutil.MustNoErr(t, c.Connect(), "connect")
		testutil.MustNoErr(t, c.Subscribe("shingo.pin", func([]byte) {}), "subscribe")
		defer c.Close()
		c.mu.RLock()
		defer c.mu.RUnlock()
		rc := c.kafkaR.Config()
		return rc.MaxWait, rc.SessionTimeout
	}
	maxWait, session := groupReader(15 * time.Second)
	if maxWait != kafkareader.MaxWait {
		t.Errorf("the group reader's MaxWait = %v, want kafkareader.MaxWait (%v): build it through newGroupReader", maxWait, kafkareader.MaxWait)
	}
	if session != 15*time.Second {
		t.Errorf("the group reader's SessionTimeout = %v, want the configured 15s", session)
	}
	for _, bad := range []time.Duration{-time.Second, 0, time.Second, 31 * time.Minute} {
		if _, got := groupReader(bad); got != config.DefaultSessionTimeout {
			t.Errorf("a group reader configured with session %v is built with %v, want config.DefaultSessionTimeout (%v)",
				bad, got, config.DefaultSessionTimeout)
		}
	}

	eph := newEphemeralReader([]string{"127.0.0.1:1"}, "shingo.pin.ephemeral")
	ephCfg := eph.Config()
	_ = eph.Close()
	if ephCfg.MaxWait != kafkareader.MaxWait {
		t.Errorf("the ephemeral reader's MaxWait = %v, want kafkareader.MaxWait (%v): build it through newEphemeralReader", ephCfg.MaxWait, kafkareader.MaxWait)
	}
}

// TestKafkaReaders_AreBuiltOnlyInReaderGo pins that the module builds a
// kafka-go reader only in messaging/reader.go: it reads every Go file of the
// module, tests too, and fails on a reference to kafka-go's NewReader or
// ReaderConfig anywhere else, under whatever name the file imports kafka-go.
// A reader built elsewhere would miss kafkareader.MaxWait and the session
// timeout (TestReaders_TakeTheSharedSettings reads them off the built ones).
func TestKafkaReaders_AreBuiltOnlyInReaderGo(t *testing.T) {
	t.Parallel()
	const root, home = "..", "messaging/reader.go"
	outside, inHome := kafkaReaderRefs(t, root, home)
	if inHome == 0 {
		t.Fatalf("the walk found no kafka-go NewReader in %s: the constructor moved or was renamed; "+
			"re-point this guard to it rather than deleting it", home)
	}
	for _, at := range outside {
		t.Errorf("%s builds a kafka-go reader outside %s: build it with newGroupReader or "+
			"newEphemeralReader there (or a constructor beside them that calls newReader), so it "+
			"takes kafkareader.MaxWait and the session timeout", at, home)
	}
}

// kafkaReaderRefs walks every .go file under root and returns each reference
// to kafka-go's NewReader or ReaderConfig outside home (a path relative to
// root) as "file:line (name)", and how many NewReader references home holds.
func kafkaReaderRefs(t *testing.T, root, home string) (outside []string, inHome int) {
	t.Helper()
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); path != root && (n == "testdata" || n == "vendor" || n == "node_modules" || strings.HasPrefix(n, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		name := ""
		for _, imp := range f.Imports {
			if strings.Trim(imp.Path.Value, `"`) != "github.com/segmentio/kafka-go" {
				continue
			}
			name = "kafka"
			if imp.Name != nil {
				name = imp.Name.Name
			}
		}
		if name == "" || name == "_" {
			return nil
		}
		ast.Inspect(f, func(n ast.Node) bool {
			var sym string
			var pos token.Pos
			switch n := n.(type) {
			case *ast.SelectorExpr:
				if x, ok := n.X.(*ast.Ident); ok && x.Name == name {
					sym, pos = n.Sel.Name, n.Pos()
				}
			case *ast.Ident:
				if name == "." {
					sym, pos = n.Name, n.Pos()
				}
			}
			if sym != "NewReader" && sym != "ReaderConfig" {
				return true
			}
			if rel == home {
				if sym == "NewReader" {
					inHome++
				}
				return true
			}
			outside = append(outside, fmt.Sprintf("%s:%d (%s)", rel, fset.Position(pos).Line, sym))
			return true
		})
		return nil
	})
	testutil.MustNoErr(t, err, "read the module's source")
	return outside, inHome
}
