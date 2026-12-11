package testutil

import (
	"testing"
)

// MustNoErr fails the test if err is non-nil. The message is appended
// as a prefix to the error using "msg: %v" formatting. Use to collapse
// the repetitive `if err != nil { t.Fatalf(...) }` block:
//
//	testutil.MustNoErr(t, db.Insert(row), "insert row")
func MustNoErr(t *testing.T, err error, msg string) {
	t.Helper()
	if err != nil {
		if msg == "" {
			t.Fatalf("unexpected error: %v", err)
		} else {
			t.Fatalf("%s: %v", msg, err)
		}
	}
}

// Must returns v, failing the test as MustNoErr does when err is non-nil, for
// a lookup whose result the test reads. With `order, _ := db.GetOrder(id)` a
// failed lookup reports as a nil dereference on the next line and the error
// that said why is gone; under a loaded docker suite (a refused connection, a
// SASL timeout) every test downstream of the query panics that way. Must names
// the cause on the line that has it:
//
//	got, err := db.GetOrder(id)
//	order := Must(t, got, err, "reload order")
//
// Go's spec lets a multi-value call fill a parameter list by itself, not beside
// t and a message, so Must(t, db.GetOrder(id), "msg") does not compile.
func Must[T any](t *testing.T, v T, err error, msg string) T {
	t.Helper()
	MustNoErr(t, err, msg)
	return v
}
