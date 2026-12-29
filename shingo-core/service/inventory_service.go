package service

import (
	"shingocore/store"
	"shingocore/store/inventory"
)

// InventoryService exposes the aggregated inventory view used by the
// inventory page and API, so handlers do not reach *store.DB. It stands alone
// because inventory rollups cross bins, payloads and nodes. Its db is
// InventoryQueryStore (inventory_query_store.go), which *store.DB satisfies.
type InventoryService struct {
	db InventoryQueryStore
}

func NewInventoryService(db InventoryQueryStore) *InventoryService {
	return &InventoryService{db: db}
}

// List returns the aggregated inventory rows (bin type + payload +
// node counts).
func (s *InventoryService) List() ([]inventory.Row, error) {
	return s.db.ListInventory()
}

// ListLinesideBuckets returns every lineside_buckets row joined to
// node hierarchy so the Bins page renders the lineside piles
// alongside its bins table. Read-only: the rows are a
// mirror of the Edge's piles, and Core never writes a pile.
func (s *InventoryService) ListLinesideBuckets() ([]inventory.BucketRow, error) {
	return s.db.ListLinesideBuckets()
}

// OpenReportDivergences lists every open report_divergence episode, oldest
// first: a carrier or bucket where the Edge's lineside report and Core's
// replica still disagree (see lineside_divergence.go). Blank on a good day.
// Read by the dashboard's count anomalies (handleDashboard). Never nil on
// success.
func (s *InventoryService) OpenReportDivergences() ([]store.OpenReportDivergence, error) {
	out, err := s.db.ListOpenReportDivergences()
	if err == nil && out == nil {
		out = []store.OpenReportDivergence{}
	}
	return out, err
}
