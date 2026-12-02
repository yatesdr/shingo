// Command defaultssnapshot writes the committed rendering of shingo-edge's
// shipped defaults (config.RenderDefaults, to config.DefaultsSnapshotPath): how
// the Edge behaves when nobody has said otherwise. With the rendering
// committed, retuning a default is a diff a reviewer can question rather than
// a one-character edit nobody sees.
//
// Run it with `make defaults-snapshot`. No Docker and no database: it renders
// config.Defaults(), what Load starts from before any yaml is read.
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"shingoedge/config"
)

func main() {
	out := config.DefaultsSnapshotPath
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "defaultssnapshot: create %s: %v\n", filepath.Dir(out), err)
		os.Exit(1)
	}
	// LF endings, explicitly — the repo is eol=lf.
	if err := os.WriteFile(out, []byte(config.RenderDefaults()), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "defaultssnapshot: write %s: %v\n", out, err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "defaultssnapshot: wrote %s\n", out)
}
