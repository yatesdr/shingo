package domain

import "time"

// auto_reorder_switch.go — a line's auto-reorder switch: the line's setting,
// stored as its flips (auto_reorder_flips). The newest flip is the setting
// (Process.AutoReorderOff, read with the process row); a line never flipped
// is on. Off stops both keepers at every position of the line; turning it off
// or on writes nothing into their rows (keeper_state.go).

// AutoReorderFlip is one flip of a line's auto-reorder switch, as
// auto_reorder_flips records it: which way, who, from where (Processes or the
// station), and when (the engine's clock).
type AutoReorderFlip struct {
	ID        int64     `json:"id"`
	ProcessID int64     `json:"process_id"`
	TurnedOn  bool      `json:"turned_on"`
	By        string    `json:"by"`
	Source    string    `json:"source"`
	At        time.Time `json:"at"`
}

// Where a flip of the switch came from (AutoReorderFlip.Source).
const (
	FlipFromProcesses = "processes"
	FlipFromStation   = "station"
)

// AutoReorderSwitch is a line's switch as Processes shows it: the setting and
// the last flip (nil when the line was never flipped). Settings › Auto-reorder
// reads exactly these; the station setting is the process row's
// (auto_reorder_switch_hmi), read with the row.
type AutoReorderSwitch struct {
	On       bool             `json:"on"`
	LastFlip *AutoReorderFlip `json:"last_flip,omitempty"`
}
