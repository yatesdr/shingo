// Package swapwords is the one table of the swap types' words as the screens
// say them: "Index Swap", "2‑Robot Swap", "1‑Robot Swap", "Sequential A/B".
//
// It lives in shared/ because both modules print them and a disagreement
// reaches the floor: an engineer who sets a line up on the Edge's Processes
// page ("Index Swap") and tests it from Core's Test Orders page must find the
// same word for the same choreography (the owner's eighth answers: "Core's
// Test Orders page takes the swap type's word from the one table"). Core
// cannot import shingo-edge, so the table is here, beside the wire values in
// protocol it names (docs/shared-layer-promotion.md: both sides print it
// today, it depends on protocol alone, and a rename is wanted on both at
// once).
//
// The Edge's screens draw their chips and cards from composer-model.js's
// MODES, the JavaScript copy; shingo-edge/domain TestSwapModeWordsMatchTheModel
// holds it to this table, through domain.SwapModeWord, which reads it. Core's
// Test Orders page reads it through its template's swapWord
// (shingo-core/www TestTestOrdersPage_NamesEachSwapTypeFromTheOneTable).
//
// The hyphen in two of them is U+2011 (non-breaking): a chip that wraps
// mid-word is the thing it is there to prevent.
//
// DEPENDENCIES: stdlib and protocol only.
package swapwords

import "shingo/protocol"

// Word is the swap type's word as the screens say it, "" for a type no
// recipe can take (a loader's manual swap, the retired simple swap) or a name
// no type has: a sentence that would name one says the positions alone rather
// than inventing a word.
func Word(mode protocol.SwapMode) string {
	switch mode {
	case protocol.SwapModeTwoRobotPressIndex:
		return "Index Swap"
	case protocol.SwapModeTwoRobot:
		return "2‑Robot Swap"
	case protocol.SwapModeSingleRobot:
		return "1‑Robot Swap"
	case protocol.SwapModeSequential:
		return "Sequential A/B"
	}
	return ""
}
