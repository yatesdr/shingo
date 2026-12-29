package logship

import (
	"errors"
	"fmt"
	"math"
	"time"

	"shingo/protocol/clock"
	"shingoedge/store/stationlog"
)

// State is what the shipper is doing, as /status shows it.
type State string

const (
	// StateStarting: no answer from Core that names the log yet this run.
	StateStarting State = "starting"
	// StateShipping: Core takes the log in the Edge's era.
	StateShipping State = "shipping"
	// StateNotNamed: Core answers the heartbeat without the log (an older
	// Core). Nothing is sent; the log is kept Keep.
	StateNotNamed State = "not_named"
	// StateEra: Core's era is not the Edge's, Core names no row it has
	// applied in the Edge's era, and no row to move the Edge's rows from.
	StateEra State = "era"
	// StateGap: the row Core wants next, in the Edge's era or an older one
	// Core holds open, was purged before Core applied it.
	StateGap State = "gap"
)

// notReaching opens the words of every state in which no count reaches Core.
const notReaching = "counts are not reaching Core: "

// Status is the shipper as /status shows it: its state and its words for a
// person, the era and head the Edge writes at, and Core's applied row and
// how far behind the head it is (when Core names a row in that era: its own,
// or one it holds open below its own).
type Status struct {
	State   State  `json:"state"`
	Says    string `json:"says"`
	Era     int64  `json:"era"`
	Head    int64  `json:"head"`
	CoreEra int64  `json:"core_era,omitempty"`
	Applied int64  `json:"applied"`
	Behind  int64  `json:"behind"`
}

// Status reads the shipper's state and the log's head. One statement.
// PIN: TestLogShip_ACoreThatDoesNotNameTheLogGetsNothingAndStatusSaysSo
// PIN: TestLogShip_AGapInAnOlderEraCoreHoldsOpenShowsOnStatus
func (s *Shipper) Status() Status {
	head, err := stationlog.Head(s.db)
	s.mu.Lock()
	st := s.st
	s.mu.Unlock()
	out := Status{Era: head.Era, Head: head.ID, CoreEra: st.ans.Era, Applied: st.ans.Applied}
	if err != nil {
		out.Era, out.Head = st.era, st.seen
	}
	applied, inEra := appliedIn(&st.ans, st.era)
	if inEra {
		out.Applied = applied
	}
	switch {
	case !st.named && st.heard && st.sentHead && !st.everNamed:
		out.State, out.Says = StateNotNamed,
			notReaching+"Core answers without taking this Edge's log (an older Core); the log is kept and nothing is sent"
	case !st.everNamed:
		out.State, out.Says = StateStarting, "waiting for Core's first answer naming the log; nothing is sent before it"
	case st.rekey == nil && !inEra:
		out.State, out.Says = StateEra,
			fmt.Sprintf(notReaching+"Core is in era %d and this Edge writes in era %d, and Core names no row to move from", st.ans.Era, st.era)
	case st.gap > 0:
		out.State, out.Says = StateGap,
			fmt.Sprintf(notReaching+"Core wants row %d, and the oldest row above Core's this Edge still holds is %d", out.Applied+1, st.gap)
	case olderGap(st.older) != nil:
		o := olderGap(st.older)
		out.State, out.Says = StateGap,
			fmt.Sprintf(notReaching+"Core wants row %d in era %d, and the oldest row above Core's this Edge still holds there is %d", o.applied+1, o.era, o.gap)
	default:
		out.State = StateShipping
		out.Behind = max(0, out.Head-out.Applied)
		out.Says = fmt.Sprintf("shipping: Core holds the log through row %d, %d behind", out.Applied, out.Behind)
	}
	return out
}

// olderGap is the oldest era below the Edge's that Core holds open whose next
// row is gone (olderEra.gap), nil when none.
// PIN: TestLogShip_AGapInAnOlderEraCoreHoldsOpenShowsOnStatus
func olderGap(older []olderEra) *olderEra {
	for i := range older {
		if older[i].gap > 0 {
			return &older[i]
		}
	}
	return nil
}

// ErrNoAnswerYet is Lag before Core's first answer this run: the send cursor
// starts each run at row 0, so what Core holds is not known.
var ErrNoAnswerYet = errors.New("no answer from Core yet this run: what Core holds is not known")

// Lag is the counted reads the log holds that have not gone to Core: the point
// readings above the send cursor in the Edge's era that the old tick shipper
// would have sent (a delta above zero and a style), and the age in ms of the
// oldest, on the process clock (0 when none). Under a Core that does not take
// the log nothing goes, so every one held is counted. The readings history
// (protocol.LogEraReadingsHistory) is not counted: its newest rows, the ones
// Core can lack, go on the history's first pages (Shipper.shipHistory). One
// statement.
// PIN: TestLogShip_TheLagIsTheLiveReadsNotSent
func (s *Shipper) Lag() (pending, oldestAgeMS int64, err error) {
	s.mu.Lock()
	st := s.st
	s.mu.Unlock()
	if !st.heard || !st.walked {
		return 0, 0, ErrNoAnswerYet
	}
	pending, oldest, err := stationlog.Unsent(s.db, st.era, st.cursor, math.MaxInt64)
	if err != nil {
		return 0, 0, err
	}
	if pending == 0 {
		return 0, 0, nil
	}
	t, err := time.Parse(stationlog.TimeLayout, oldest)
	if err != nil {
		return pending, 0, fmt.Errorf("the oldest unsent reading's time %q: %w", oldest, err)
	}
	return pending, max(0, clock.Now().UTC().UnixMilli()-t.UnixMilli()), nil
}
