package www

import (
	"context"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)

	"shingo/protocol/lockcheck"
	"shingoedge/domain"
	"shingoedge/internal/lockorder"
)

// stationViewGroup coalesces concurrent builds of the SAME operator-station
// view into one, per station however many clients ask (a stale cached page
// included; loadView in operator.js caps one per board). Every DB operation
// serialises on one connection (store.Open: SetMaxOpenConns(1)), so builds of
// one station would queue behind each other and the write stream. The shared
// build runs on its own context, cancelled only when the last waiter goes: a
// client that disconnects stops waiting at once, a build others want
// survives, and one nobody wants is abandoned, freeing the connection.
// PIN: TestStationViewGroup_CoalescesConcurrentBuilds
type stationViewGroup struct {
	mu    lockcheck.Mutex[lockorder.StationView]
	calls map[int64]*stationViewCall
}

type stationViewCall struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int

	// Written once by the build goroutine before done is closed, so a reader
	// that observes the close sees them via that happens-before edge.
	view *domain.OperatorStationView
	err  error
}

func newStationViewGroup() *stationViewGroup {
	return &stationViewGroup{calls: make(map[int64]*stationViewCall)}
}

// do returns the view for stationID, running build at most once concurrently
// per station. Callers arriving while a build is in flight receive that
// build's result rather than starting another.
//
// build runs on the shared context described on the type — NOT on ctx. ctx
// governs only how long THIS caller is prepared to wait.
func (g *stationViewGroup) do(
	ctx context.Context,
	stationID int64,
	build func(context.Context) (*domain.OperatorStationView, error),
) (*domain.OperatorStationView, error) {
	g.mu.Lock()
	call := g.calls[stationID]
	if call == nil {
		// WithoutCancel: the build must outlive the request that started it, or
		// the first client to disconnect would kill a build the others are still
		// waiting on. Its lifetime is governed by the waiter count instead.
		buildCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		call = &stationViewCall{done: make(chan struct{}), cancel: cancel}
		g.calls[stationID] = call
		go func() {
			defer close(call.done)
			defer cancel()
			view, err := build(buildCtx)
			g.mu.Lock()
			call.view, call.err = view, err
			// Drop it before signalling so the next request starts a fresh build
			// rather than joining a finished one.
			if g.calls[stationID] == call {
				delete(g.calls, stationID)
			}
			g.mu.Unlock()
		}()
	}
	call.waiters++
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		call.waiters--
		abandoned := call.waiters == 0
		// Unpublish an abandoned call under the same lock that cancels it, so a
		// request arriving in the gap can never join a build that is about to be
		// torn down and receive a spurious context.Canceled.
		if abandoned && g.calls[stationID] == call {
			delete(g.calls, stationID)
		}
		g.mu.Unlock()
		if abandoned {
			call.cancel()
		}
	}()

	select {
	case <-call.done:
		return call.view, call.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
