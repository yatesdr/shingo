// station_health.go — the station counters' health lines on the process's
// strip: stopped while the line produces, not one click per part, unreadable or
// not counted (the production counter's tag too), and a bound position that
// became an A/B pair. Tracked in memory as the strokes are counted, but for the deepest
// recent run-out, which is kept on the counter's row
// (line_counters.deepest_run_out, endRunOut). A counter's clicks are what the
// poll emits for it, the sum of its tags' for a two-tag counter, so the stop
// and the clicks per part read the sum.

package engine

import (
	"fmt"
	"sort"
	"sync"
	"time"

	"shingo/protocol/clock"
	"shingoedge/store"
	"shingoedge/store/counters"
	"shingoedge/store/processes"
)

const (
	// stationStopFloor is the production strokes a station may go without a
	// click before "stopped" can show at all, until a deeper run-out has been
	// seen: the first run-out is not mistaken for a stop.
	stationStopFloor = 20
	// stationRatioWindow is how many production intervals with a click the
	// clicks-per-part median reads, so a start-up lead lands in one of them.
	stationRatioWindow = 20
	// runOutDay is how long a run-out counts for before a new day of them
	// begins, at the station's next click (runOuts).
	runOutDay = 24 * time.Hour

	stationKindStopped    = "station_stopped"
	stationKindRatio      = "station_ratio"
	counterKindUnreadable = "counter_unreadable"
	stationKindPaired     = "station_paired"
)

// stationTrack is one station counter's running account, this boot's.
type stationTrack struct {
	processID int64
	// clicks since the last production stroke, and the production strokes
	// since the last click.
	clicksSinceProd int64
	prodSinceClick  int64
	// judged are those of the strokes since the last click that the station
	// was there to answer (stationsJudged): past the recent run-outs they are a
	// stop, and at the next click they are a run-out.
	judged  int64
	runOuts runOuts
	// ratios: clicks per production stroke over the last intervals that had a
	// click; a run-out's strokes with none say nothing about the tag.
	ratios []float64
}

// runOuts are a station counter's recent run-outs: the deepest of the day it
// last clicked in, and of the day before that. A day begins at the first click
// runOutDay after the last one's start, so days with no click are not counted
// and a stop that ended in a click is forgotten once a day passes without one
// as deep. A count of run-outs could not say that: where the two counters stand
// side by side, or a read takes several strokes, no depth tells a run-out from
// an ordinary click.
type runOuts struct {
	since         time.Time // the day's start; zero until this run's first click
	today, before int64
}

func (r runOuts) deepest() int64 { return max(r.today, r.before) }

// ended is r after a run-out of strokes that a click at at ended. kept is the
// deepest the counter's row has: a run of the Edge begins with it as the day
// before's.
func (r runOuts) ended(strokes int64, at time.Time, kept int64) runOuts {
	if r.since.IsZero() {
		r = runOuts{since: at, before: kept}
	} else if at.Sub(r.since) >= runOutDay {
		r = runOuts{since: at, before: r.today}
	}
	r.today = max(r.today, strokes)
	return r
}

// readState is a tag's last good read and last failure, and why what it read
// could not be counted, since when ("" once a count committed).
type readState struct {
	okAt, errAt time.Time
	err         string
	uncounted   string
	uncountedAt time.Time
}

// stationHealthTracker is the engine's in-memory account; the zero value works.
type stationHealthTracker struct {
	mu       sync.Mutex
	stations map[int64]*stationTrack // counter id → track
	reads    map[string]*readState   // "plc/tag" → read state
	// produced is each process's production strokes since boot: the account
	// of a counter that has not clicked since (snapshot).
	produced map[int64]int64
}

// onProductionStroke counts a process's production strokes, judged being the
// station counters they may be read against (stationsJudged).
func (h *stationHealthTracker) onProductionStroke(processID, delta int64, judged map[int64]bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id := range judged {
		h.track(id, processID)
	}
	if h.produced == nil {
		h.produced = map[int64]int64{}
	}
	h.produced[processID] += delta
	for id, s := range h.stations {
		if s.processID != processID {
			continue
		}
		s.prodSinceClick += delta
		if judged[id] {
			s.judged += delta
		}
		if s.clicksSinceProd > 0 {
			s.ratios = append(s.ratios, float64(s.clicksSinceProd)/float64(delta))
			if len(s.ratios) > stationRatioWindow {
				s.ratios = s.ratios[len(s.ratios)-stationRatioWindow:]
			}
		}
		s.clicksSinceProd = 0
	}
}

// track is a counter's account, begun as snapshot reads a counter with none.
// Caller holds mu.
func (h *stationHealthTracker) track(counterID, processID int64) *stationTrack {
	s := h.stations[counterID]
	if s == nil {
		if h.stations == nil {
			h.stations = map[int64]*stationTrack{}
		}
		s = &stationTrack{processID: processID, prodSinceClick: h.produced[processID]}
		h.stations[counterID] = s
	}
	return s
}

// startTrack begins a counter's account at zero: a counter made or moved to
// another tag while the line runs counts its strokes from then, not from boot.
func (h *stationHealthTracker) startTrack(counterID, processID int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stations == nil {
		h.stations = map[int64]*stationTrack{}
	}
	h.stations[counterID] = &stationTrack{processID: processID}
}

// onStationClick counts a station counter's clicks.
func (h *stationHealthTracker) onStationClick(counterID, processID, delta int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.track(counterID, processID)
	s.prodSinceClick = 0
	s.clicksSinceProd += delta
}

// endRunOut starts a counter's judged strokes over, its recent run-outs r.
func (h *stationHealthTracker) endRunOut(counterID, processID int64, r runOuts) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.track(counterID, processID)
	s.judged, s.runOuts = 0, r
}

func (h *stationHealthTracker) onRead(plcName, tagName string, failure string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, now := h.read(plcName, tagName), clock.Now()
	if failure == "" {
		r.okAt = now
		return
	}
	r.errAt, r.err = now, failure
}

// onCount is what became of the count of a tag's read: failure is why it rolled
// back, "" for one that committed. first: the failure begins a streak.
func (h *stationHealthTracker) onCount(plcName, tagName, failure string) (first bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.read(plcName, tagName)
	if first = failure != "" && r.uncounted == ""; first {
		r.uncountedAt = clock.Now()
	}
	r.uncounted = failure
	return first
}

// read is a tag's read state, begun empty. Caller holds mu.
func (h *stationHealthTracker) read(plcName, tagName string) *readState {
	if h.reads == nil {
		h.reads = map[string]*readState{}
	}
	r := h.reads[plcName+"/"+tagName]
	if r == nil {
		r = &readState{}
		h.reads[plcName+"/"+tagName] = r
	}
	return r
}

// snapshot copies one counter's track. A counter with none has not clicked
// since boot (nor been made or moved since): every production stroke of its
// process since boot is a stroke since its last click.
func (h *stationHealthTracker) snapshot(counterID, processID int64) stationTrack {
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.stations[counterID]
	if !ok {
		return stationTrack{processID: processID, prodSinceClick: h.produced[processID]}
	}
	c := *s
	c.ratios = append([]float64(nil), s.ratios...)
	return c
}

// deadTag is why a tag's strokes are not counted, and since when: it cannot be
// read ("unreadable"), or what it reads cannot be counted ("not counted").
type deadTag struct {
	is, why string
	at      time.Time
}

// dead is a tag's deadTag, false for one whose strokes are counted.
func (h *stationHealthTracker) dead(plcName, tagName string) (deadTag, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, ok := h.reads[plcName+"/"+tagName]
	switch {
	case !ok:
	case r.errAt.After(r.okAt):
		return deadTag{is: "unreadable", why: r.err, at: r.errAt}, true
	case r.uncounted != "":
		return deadTag{is: "not counted", why: r.uncounted, at: r.uncountedAt}, true
	}
	return deadTag{}, false
}

// median of the ratios (none: 0, false).
func median(v []float64) (float64, bool) {
	if len(v) == 0 {
		return 0, false
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2], true
	}
	return (s[n/2-1] + s[n/2]) / 2, true
}

// stationHealthItems: the process's counters' health lines.
func (e *Engine) stationHealthItems(processID int64) []CatidHealthItem {
	proc, err := e.db.GetProcess(processID)
	if err != nil || proc == nil {
		return nil
	}
	var items []CatidHealthItem
	if proc.CounterPLCName != "" && proc.CounterTagName != "" {
		if dead, bad := e.stationHealth.dead(proc.CounterPLCName, proc.CounterTagName); bad {
			items = append(items, CatidHealthItem{Kind: counterKindUnreadable, Severity: CatidHealthRed,
				Headline: fmt.Sprintf("Production counter %s %s", proc.CounterTagName, dead.is), Detail: dead.why, Since: &dead.at,
				Data: map[string]any{"plc_name": proc.CounterPLCName, "tag_name": proc.CounterTagName}})
		}
	}
	lcs, err := e.db.ListLineCounters(processID)
	if err != nil || len(lcs) == 0 {
		return items
	}
	nodes, _ := e.db.ListProcessNodesByProcess(processID)
	styles, _ := e.db.ListStylesByProcess(processID)
	styleIDs := make([]int64, len(styles))
	for i, s := range styles {
		styleIDs[i] = s.ID
	}
	claims, _ := e.db.NodeClaimsForStyles(styleIDs)
	judged := stationsJudged(proc, nodes, claims, "")
	for _, lc := range lcs {
		name := stationCounterName(lc)
		// Each of a two-tag counter's tags is read on its own, and either
		// failing loses that hand's clicks: each is its own line.
		for _, tag := range lc.Tags() {
			dead, bad := e.stationHealth.dead(lc.PLCName, tag)
			if !bad {
				continue
			}
			headline := fmt.Sprintf("Station counter %s %s", name, dead.is)
			if lc.TagName2 != "" {
				headline = fmt.Sprintf("Station counter %s: %s %s", name, tag, dead.is)
			}
			items = append(items, CatidHealthItem{Kind: counterKindUnreadable, Severity: CatidHealthRed,
				Headline: headline, Detail: dead.why, Since: &dead.at,
				Data: map[string]any{"counter_id": lc.ID, "plc_name": lc.PLCName, "tag_name": tag}})
		}
		for _, p := range pairedBindings(proc, nodes, styles, claims, lc.ID) {
			items = append(items, CatidHealthItem{Kind: stationKindPaired, Severity: CatidHealthAmber,
				Headline: fmt.Sprintf("%s became an A/B pair under %s — counted at the cell's counter while %s runs", p.node, p.style, p.style),
				Detail:   fmt.Sprintf("bound to %s; pairs are counted by the production counter", name),
				Data:     map[string]any{"counter_id": lc.ID, "node": p.node, "style": p.style}})
		}
		s := e.stationHealth.snapshot(lc.ID, processID)
		deepest := lc.DeepestRunOut
		if judged[lc.ID] && e.stationHealth.stopped(lc, s) {
			items = append(items, CatidHealthItem{Kind: stationKindStopped, Severity: CatidHealthAmber,
				Headline: fmt.Sprintf("Station counter %s stopped while the line produces", name),
				Detail:   fmt.Sprintf("%d strokes with no click; its deepest recent run-out is %d", s.judged, deepest),
				Data:     map[string]any{"counter_id": lc.ID, "strokes": s.judged, "deepest": deepest}})
		}
		// Quiet while a changeover is open (the station and the production
		// counter count different parts' strokes) or a run-out is: more than
		// one stroke since the last click, one being a pass that read the
		// production stroke before the station's click.
		if proc.TargetStyleID == nil && s.prodSinceClick <= 1 && len(s.ratios) >= stationRatioWindow {
			if m, _ := median(s.ratios); m < 0.75 || m > 1.5 {
				items = append(items, CatidHealthItem{Kind: stationKindRatio, Severity: CatidHealthAmber,
					Headline: fmt.Sprintf("Station counter %s: not one click per part", name),
					Detail:   fmt.Sprintf("%.1f clicks per part over the last %d strokes — a tag that counts something else (a weld gun?)", m, len(s.ratios)),
					Data:     map[string]any{"counter_id": lc.ID, "median": m}})
			}
		}
	}
	return items
}

// StationCounterCard is a station counter as its card reads it: the row; the
// median clicks per production stroke over the intervals read so far (nil
// before the first); the production strokes since its last click; and Stopped,
// by the strip's measure (stopped). The strip is also quiet while a
// changeover is open or the running style does not use the station; the card,
// which reads neither, keeps saying a stop that began before.
type StationCounterCard struct {
	counters.LineCounter
	Ratio             *float64 `json:"ratio"`
	RatioIntervals    int      `json:"ratio_intervals"`
	StrokesSinceClick int64    `json:"strokes_since_click"`
	Stopped           bool     `json:"stopped"`
}

// ListStationCounters returns a process's station counters as their cards
// read them ([] for none).
func (e *Engine) ListStationCounters(processID int64) ([]StationCounterCard, error) {
	list, err := e.db.ListLineCounters(processID)
	if err != nil {
		return nil, err
	}
	out := make([]StationCounterCard, 0, len(list))
	for _, lc := range list {
		s := e.stationHealth.snapshot(lc.ID, processID)
		c := StationCounterCard{LineCounter: lc, RatioIntervals: len(s.ratios), StrokesSinceClick: s.prodSinceClick,
			Stopped: e.stationHealth.stopped(lc, s)}
		if m, ok := median(s.ratios); ok {
			c.Ratio = &m
		}
		out = append(out, c)
	}
	return out, nil
}

// stopped: more judged strokes since the station's last click than its deepest
// recent run-out, and than stationStopFloor, with each of its tags counted: a
// dead one has a line of its own, and says nothing of clicks.
func (h *stationHealthTracker) stopped(lc counters.LineCounter, s stationTrack) bool {
	for _, tag := range lc.Tags() {
		if _, bad := h.dead(lc.PLCName, tag); bad {
			return false
		}
	}
	return s.judged > max(lc.DeepestRunOut, stationStopFloor)
}

// stationsJudged are the station counters a production stroke may be read
// against: those that count a position the running style uses, with no
// changeover open (a START names the target style on the process and its end
// clears it) and the stroke no catch-up, whose clicks were counted before it
// (catchUp, plc.CountedRead.CatchUp). Reads what the walk has read.
// PIN: TestHealth_TheStopLearnsOnlyFromStrokesItMayJudge
func stationsJudged(p *processes.Process, nodes []processes.Node, claims *store.NodeClaimSet, catchUp string) map[int64]bool {
	if p == nil || p.ActiveStyleID == nil || p.TargetStyleID != nil || catchUp != "" {
		return nil
	}
	var judged map[int64]bool
	for i := range nodes {
		if nodes[i].LineCounterID == nil {
			continue
		}
		claim := claims.Resolve(p, &nodes[i], store.ExactStyle(*p.ActiveStyleID))
		if claim == nil || countedAt(&nodes[i], claim) == 0 {
			continue
		}
		if judged == nil {
			judged = map[int64]bool{}
		}
		judged[*nodes[i].LineCounterID] = true
	}
	return judged
}

// pairedBinding is a position bound to a station counter whose claim under a
// live style names an A/B partner: while that style runs, the position is
// counted at the cell's counter (countedAt).
type pairedBinding struct{ node, style string }

// pairedBindings names each position counted at the counter and live style
// whose claim there became an A/B pair.
func pairedBindings(p *processes.Process, nodes []processes.Node, styles []processes.Style, claims *store.NodeClaimSet, counterID int64) []pairedBinding {
	var paired []pairedBinding
	for i := range nodes {
		if nodes[i].LineCounterID == nil || *nodes[i].LineCounterID != counterID {
			continue
		}
		for _, s := range styles {
			if c := claims.Resolve(p, &nodes[i], store.ExactStyle(s.ID)); c != nil && c.ABPartner() != "" {
				paired = append(paired, pairedBinding{node: nodes[i].Name, style: s.Name})
			}
		}
	}
	return paired
}

// stoppedSince is when the line last counted, by its production counter
// (made), once it has counted nothing for idle. stopped is false for a line that
// counted within it, and for one whose counter has not read since this Edge
// started, or is dead (readSinceBoot): a silence the station cannot hear is not
// a stopped line.
func (h *stationHealthTracker) stoppedSince(made *counters.LineCounter, now time.Time, idle time.Duration) (last time.Time, stopped bool) {
	if made.LastPollAt == nil || !h.readSinceBoot(made.PLCName, made.TagName) {
		return time.Time{}, false
	}
	return *made.LastPollAt, now.Sub(*made.LastPollAt) >= idle
}

// readSinceBoot reports whether a counter tag has read a number since this Edge
// started and is not dead: the counter the idle rule may trust (stoppedSince).
// dead alone cannot answer it, since it reads a tag with no read yet as
// counted, and that is every tag at boot.
func (h *stationHealthTracker) readSinceBoot(plcName, tagName string) bool {
	if _, bad := h.dead(plcName, tagName); bad {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	r, ok := h.reads[plcName+"/"+tagName]
	return ok && !r.okAt.IsZero()
}
