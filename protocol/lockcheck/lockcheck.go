// Package lockcheck is the type a Core or Edge lock in its process's lock order
// is declared with: Mutex[R] or RWMutex[R], R a rank type its app writes once
// (shingo-core/internal/lockorder, shingo-edge/internal/lockorder; ranks.go).
//
// A production build gets the plain lock (plain.go): Mutex[R] is an alias of
// sync.Mutex and RWMutex[R] of sync.RWMutex, and R is ignored. A test or sim
// build (the lockcheck or sim build tag) gets the guard (guard.go): it fails
// loudly, with both stacks, when a goroutine takes a lock it already holds, or
// one ranked at or below a lock it holds.
package lockcheck

// Ranked is a lock's place in its process's lock order: the guard fails a take
// while the goroutine holds a lock of the same or a higher rank, a Nester's
// instances excepted. Name is what a failure prints.
// PIN: TestGuard_BackwardsFails, TestGuard_TwoOfOneRankFail
type Ranked interface {
	Rank() int
	Name() string
}

// Nester is a keyed lock class whose holders take several instances at once,
// and should take them through one helper that sorts them (the Edge's node and
// prime locks). The guard lets instances of such a class be held together; it
// still fails a second take of one instance.
// PIN: TestGuard_ANestingClassHoldsInstancesTogetherButNotOneTwice
type Nester interface {
	Nests() bool
}
