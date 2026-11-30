// Package domain holds the pure data types shingo-core's layers share: bins,
// bin types, nodes, payloads, orders and their children (manifests, node
// properties, order-bin junctions), audit and history rows, scene and
// edge-registry rows, telemetry shapes, test commands and node-tile state.
// dispatch, engine, service and www import it rather than store, whose
// sub-packages keep the names as aliases (type Bin = domain.Bin); www may not
// import store at all (depguard's www-no-direct-store in .golangci.yml).
//
//   - No import of shingocore/store; no database connection, network or I/O
//     (the standard library and shingo/protocol only).
//   - A method reads its own type's fields alone (Bin.ParseManifest).
//   - A query filter that crosses the handler/service boundary lives here
//     (TelemetryFilter); store turns it into SQL.
//   - Scan functions, column lists and anything needing a schema stay in store.
package domain
