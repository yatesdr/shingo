package inventory

import "time"

// DeltaCursor is how far Core applied one bin scope of a station's count
// messages, as the deleted delta applier left it: the highest seq applied and
// the running net that message carried (applied_net), with the Edge-time end
// of its window. The count fence reads it (BinCursors).
//
// AppliedNet is nil when the scope has only ever been applied from messages
// that carried no net (an Edge built before the running net), and on every
// row that existed before v126. AppliedWindowEnd is nil on rows not applied
// since v126.
type DeltaCursor struct {
	LastSeq          int64
	AppliedNet       *int64
	AppliedWindowEnd *time.Time
}
