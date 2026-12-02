// Package material maps a bin's movement across a CMS boundary, and a CLEAR at
// one, into CMS transaction records. It persists nothing and emits nothing: it
// takes a narrow read-only Store (store.go), walks the node tree to the CMS
// boundary (FindCMSBoundary) and returns the *cms.Transaction rows for the caller
// to write; nothing to record is a nil slice and a nil error. The engine wrapper
// (engine/cms_transactions.go) persists them (store.DB.CreateCMSTransactions) and
// emits EventCMSTransaction, so this package is tested with a hand-rolled fake
// store and no database. A node is a boundary exactly when it is synthetic and
// carries the cms_storeroom property (CMSStoreroomProperty), whose value names
// its storeroom; nothing is a boundary by its position in the tree.
package material
