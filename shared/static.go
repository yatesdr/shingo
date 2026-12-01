// Package shared holds what Core and Edge must present or answer identically:
// the UI assets both serve (CSS tokens, status classes, the one-job JS
// modules), cross-surface answers and cross-module test fixtures in its
// subpackages. It is not the home for infrastructure; that is protocol/. See
// docs/ui-style-guide.md for the UI half and docs/shared-layer-promotion.md
// for what may be promoted here. Each binary serves Files at /static/shared/
// through shared/assets (an assets.Mount), and its templates name an asset as
// {{assetURL "/static/shared/tokens.css"}}, a module entry as an inline
// import.
package shared

import (
	"embed"
	"io/fs"
)

//go:embed *.css *.js *.svg
var assets embed.FS

// Files is the read-only filesystem of shared UI assets, at its top level, for
// an assets.Mount.
var Files fs.FS = assets
