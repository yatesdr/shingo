package engine

import "time"

// plc_tag_poll.go — the CATID monitor's polling cadence and debounce, and the
// WarLink value coercion it and the slot watch share.

const (
	// plcPollInterval is how often the CATID monitor re-reads its tag from
	// the WarLink cache. The cache's freshness is WarLink's own cadence; this
	// interval sets how quickly the monitor reacts to a value already there.
	plcPollInterval = 500 * time.Millisecond

	// plcEdgeDebounce is how long a tag must hold a new value before the
	// monitor confirms it (applyCatidEdge). PLC restarts and fault recovery
	// can toggle values briefly; this keeps single-tick flicker from driving
	// a state change.
	plcEdgeDebounce = 2 * time.Second
)

// plcTagInt64 coerces a WarLink tag value (any) to int64.
// WarLink delivers numeric tag values as float64 over JSON; PLC
// integer types come through that path. Falls back to int / int32 /
// int64 / float32 for completeness.
func plcTagInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int32:
		return int64(n), true
	case int64:
		return n, true
	case float32:
		return int64(n), true
	case float64:
		return int64(n), true
	}
	return 0, false
}
