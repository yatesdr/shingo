package domain

import "time"

// Part is one physical part under both its names: PartNumber, what CMS books
// against and a person calls it, and CATID, what a cell's PLC declares it is
// running (the Edge's wrong-part guard checks the live reading against the
// cat ids a style's produce payloads resolve to). Both live on one row because
// the cat id follows the part, not the cell: a consume cell combining four
// parts mints a new cat id for its output, and each input carries its own.
// An empty CATID is a part whose controls identity nobody has given; it adds
// nothing to a style's derived set, and a style's expected_catid, when set,
// is the set instead.
// Scar: domain-part-catid-follows-the-part
type Part struct {
	ID          int64     `json:"id"`
	PartNumber  string    `json:"part_number"`
	CATID       string    `json:"catid"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}
