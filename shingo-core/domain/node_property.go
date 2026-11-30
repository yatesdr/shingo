package domain

import "time"

// NodeProperty is a single key/value attached to a node, the graph's extension
// point for a setting that does not warrant its own column: a node's bin-type
// mode, a station's mode, a lane group's gate points. Keys are opaque strings
// owned by the consumer; the store treats them as data. store/nodes aliases it
// as nodes.Property.
type NodeProperty struct {
	ID        int64     `json:"id"`
	NodeID    int64     `json:"node_id"`
	Key       string    `json:"key"`
	Value     string    `json:"value"`
	CreatedAt time.Time `json:"created_at"`
}
