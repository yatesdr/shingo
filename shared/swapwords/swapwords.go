// Package swapwords is the one table of the swap types' words as the screens
// say them: "Index Swap", "2‑Robot Swap", "1‑Robot Swap", "Sequential A/B".
// It lives in shared/ because both modules print them: an engineer who sets a
// line up on the Edge and tests it from Core's Test Orders page (its
// template's swapWord) should find one word for one choreography. The Edge's
// chips draw from composer-model.js's MODES, held to this table through
// domain.SwapModeWord. The hyphen in two of them is U+2011 (non-breaking), so
// a chip does not wrap mid-word.
//
// PIN: TestSwapModeWordsMatchTheModel, TestTestOrdersPage_NamesEachSwapTypeFromTheOneTable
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
