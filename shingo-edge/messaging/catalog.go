package messaging

import (
	"sort"

	"shingo/protocol"
	"shingoedge/store/counters"
)

// BuildCellCatalog groups an edge's production counters by PLCName into the
// cell catalog the edge sends on registration. Each distinct PLC becomes one
// cell; the counters on that PLC become its process bindings. The catalog
// describes the plant's wiring, so a counter switched off is included too —
// liveness is a separate signal. Order is deterministic (cell label, then
// process id) so re-registration with the same counters produces a
// byte-identical payload (no spurious upserts on the core side).
func BuildCellCatalog(made []counters.LineCounter) []protocol.CellCatalogEntry {
	byPLC := map[string][]protocol.CellProcessBinding{}
	for _, p := range made {
		if p.PLCName == "" {
			continue
		}
		byPLC[p.PLCName] = append(byPLC[p.PLCName], protocol.CellProcessBinding{
			ProcessID: p.ProcessID,
			StyleID:   p.StyleID,
			PLCName:   p.PLCName,
			TagName:   p.TagName,
		})
	}
	out := make([]protocol.CellCatalogEntry, 0, len(byPLC))
	for label, procs := range byPLC {
		sort.Slice(procs, func(i, j int) bool { return procs[i].ProcessID < procs[j].ProcessID })
		out = append(out, protocol.CellCatalogEntry{CellLabel: label, Processes: procs})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CellLabel < out[j].CellLabel })
	return out
}
