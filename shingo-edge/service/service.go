// Package service is shingo-edge's service layer: the surface handlers and
// the engine reach the persistence layer through. Each service takes the
// shared *store.DB and owns one domain:
//
//	admin_service.go       admin users and their auth lookup
//	catalog_service.go     the payload catalog synced from Core
//	changeover_service.go  a process's changeovers
//	counter_service.go     reporting points, counter snapshots, hourly counts
//	flow_preset_service.go a process's flow presets (recipes)
//	order_service.go       order queries (the lifecycle is orders.Manager's)
//	process_service.go     processes, process nodes and their runtime rows
//	shift_service.go       production shifts
//	station_service.go     operator stations, their nodes and their views
//	style_service.go       styles and their node claims
//
// StationService's views span several files (station_*.go).
package service
