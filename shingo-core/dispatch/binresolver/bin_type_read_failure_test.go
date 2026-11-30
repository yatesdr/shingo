package binresolver

import (
	"errors"
	"testing"

	"shingocore/store/bins"
)

// bin_type_read_failure_test.go: binTypeAllowed's dispositions, each asserted
// apart so no edit can merge two and still pass. An unreadable node_bin_types
// list refuses, an empty one allows, a nil carrier type allows, and a declared
// set is respected; each test fixes one input and varies nothing else.

func ptrTo[T any](v T) *T { return &v }

// TestBinTypeAllowed_NilTypeAllows pins that a nil carrier type narrows
// nothing, the reading every untyped resolve depends on.
func TestBinTypeAllowed_NilTypeAllows(t *testing.T) {
	t.Parallel()

	f := newFakeStore()
	f.effBinTypes[42] = []*bins.BinType{{ID: 7, Code: "FITS"}}
	r := &GroupResolver{DB: f}

	if !r.binTypeAllowed(42, nil) {
		t.Error("a nil carrier type was refused at a node that declares a set.\n\n" +
			"nil means the resolver could not work out what is being placed, not that " +
			"it is placing something unacceptable. Refusing here would close every " +
			"declared node to every order whose carrier could not be identified.")
	}
}

// TestBinTypeAllowed_ReadFailureRefuses pins that a list that could not be
// read is not an empty list: the carrier is refused, and the store resolver
// moves to the next slot.
//
// Scar: one condition once did two jobs, so a database fault opened every node
// to every carrier for as long as the read failed, unseen by any operator:
//
//	if err != nil || len(bts) == 0 { return true }
func TestBinTypeAllowed_ReadFailureRefuses(t *testing.T) {
	t.Parallel()

	f := newFakeStore()
	f.effBinTypesErr = errors.New("connection reset by peer")
	r := &GroupResolver{DB: f}

	if r.binTypeAllowed(42, ptrTo(int64(7))) {
		t.Error("an unreadable node_bin_types list allowed the carrier.\n\n" +
			"A list that could not be read is not an empty list. Allowing here opens " +
			"every node to every bin type for as long as the read keeps failing, and " +
			"nothing in the plant says so — the slot just takes a carrier that does " +
			"not fit. Refusing is recoverable: the resolver tries the next candidate.")
	}
}

// TestBinTypeAllowed_EmptyListAllows is the arm that does not move with it:
// node_bin_types is a restriction, not a whitelist that defaults closed, and
// failing closed on an empty list would close every undeclared slot.
func TestBinTypeAllowed_EmptyListAllows(t *testing.T) {
	t.Parallel()

	f := newFakeStore() // no error, no declarations
	r := &GroupResolver{DB: f}

	if !r.binTypeAllowed(42, ptrTo(int64(7))) {
		t.Error("a node with no declared bin types refused a carrier; node_bin_types " +
			"is a restriction, not a default-closed whitelist")
	}
}

// TestBinTypeAllowed_DeclaredSetIsRespected is the ordinary path, present so the
// two dispositions above are read against a working case rather than in
// isolation.
func TestBinTypeAllowed_DeclaredSetIsRespected(t *testing.T) {
	t.Parallel()

	f := newFakeStore()
	f.effBinTypes[42] = []*bins.BinType{{ID: 7, Code: "FITS"}}
	r := &GroupResolver{DB: f}

	if !r.binTypeAllowed(42, ptrTo(int64(7))) {
		t.Error("a declared bin type was refused at its own node")
	}
	if r.binTypeAllowed(42, ptrTo(int64(9))) {
		t.Error("an undeclared bin type was allowed at a node that declares a set")
	}
}
