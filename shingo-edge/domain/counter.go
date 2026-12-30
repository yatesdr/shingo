package domain

// HourlyCount is one process and style's counted parts in one UTC hour, added
// to by the production counter's strokes (HourlyTracker.HandleDelta): a
// station counter's are not the line's parts. BucketStart is the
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

// NodeCounter is one Counted at binding: a position and the station counter
// it is counted at (nil: the production counter).
type NodeCounter struct {
	NodeID    int64
	CounterID *int64
}
