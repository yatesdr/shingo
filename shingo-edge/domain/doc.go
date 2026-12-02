// Package domain holds shingo-edge's persistence-free data types and the pure
// rules over them: processes, styles, nodes and their claims, changeovers,
// orders, stations, shifts, counters, lineside buckets, and the shapes the
// operator station renders. The store sub-packages alias these names
// (processes.Process is domain.Process), so engine, service and www use them
// without the store; depguard's www-no-direct-store keeps www off it.
//
// The package should not import shingoedge/store, open a database, the network
// or a file; its one database/sql import is driver.Valuer on the state enums.
package domain
