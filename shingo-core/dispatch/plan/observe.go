package plan

import "sync/atomic"

// observe.go: the seam the zero-write tests watch the planner through. The
// planner is pure by type (a part takes only the read-only Reader), by lint
// (the planner-purity depguard rule) and by measurement: the zero-write tests
// run planner calls against a statement-counting store and assert that no
// statement inside one writes, locks or opens a transaction
// (cmd/seeddev/planner_zero_write_docker_test.go). With no Observer set, as in
// production, observe is one atomic load that returns a shared no-op.

// Observer is told when a planner part is entered and left. db is the reader the
// part reads through, which is how a test running cases in parallel tells its
// own calls from its neighbours'; part names the entry point. Calls nest (a
// complex step resolution picks, and picks resolve groups).
type Observer func(db any, part string, enter bool)

var observer atomic.Pointer[Observer]

// SetObserver installs o, or removes the observer when o is nil. For the
// zero-write tests only.
func SetObserver(o Observer) {
	if o == nil {
		observer.Store(nil)
		return
	}
	observer.Store(&o)
}

func noLeave() {}

// observe reports entering part and returns the call that reports leaving it:
// `defer observe(db, "pick")()`.
func observe(db any, part string) func() {
	o := observer.Load()
	if o == nil {
		return noLeave
	}
	(*o)(db, part, true)
	return func() { (*o)(db, part, false) }
}
