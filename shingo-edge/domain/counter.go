package domain

import "time"

// HourlyCount is one process and style's counted parts in one UTC hour, added
// to on every counter delta (HourlyTracker.HandleDelta). BucketStart is the
// unix second at the start of that hour, not a plant-local date and hour: a
// stored zone would make a wrong or unset zone permanent, and the hour the
// local clock repeats each autumn would merge two hours into one row. The
// plant zone is applied on read (counters.DayBounds).
type HourlyCount struct {
	ID          int64 `json:"id"`
	ProcessID   int64 `json:"process_id"`
	StyleID     int64 `json:"style_id"`
	BucketStart int64 `json:"bucket_start"`
	Delta       int64 `json:"delta"`
}

// ReportingPoint is one PLC counter binding: the (PLC, tag) pair, the process
// and style it scores for, and the last polled count the next delta is taken
// from. WarlinkManaged is set when shingo enabled the tag's WarLink
// publishing, so a re-point or a removal unpublishes the tag only then
// (Engine.ManageReportingPointTag).
type ReportingPoint struct {
	ID         int64      `json:"id"`
	PLCName    string     `json:"plc_name"`
	TagName    string     `json:"tag_name"`
	StyleID    int64      `json:"style_id"`
	LastCount  int64      `json:"last_count"`
	LastPollAt *time.Time `json:"last_poll_at"`
	// LastPartAt is the engine's clock at the last read that counted a part
	// (nil until one); LastPollAt also moves on a read that counts none. Read
	// by the idle rule only, so it is not on the wire.
	LastPartAt     *time.Time `json:"-"`
	Enabled        bool       `json:"enabled"`
	WarlinkManaged bool       `json:"warlink_managed"`
	ProcessID      int64      `json:"process_id"`
}

// NodeCounter is one Counted at binding: a position and the station counter
// it is counted at (nil: the production counter).
type NodeCounter struct {
	NodeID    int64
	CounterID *int64
}
