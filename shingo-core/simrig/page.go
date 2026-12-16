//go:build sim

// Package simrig holds Core's sim-only fault rigs. The page rig fails one
// station's log page in the page's own transaction, through messaging's
// LogPageFault seam, so the page rolls back as it would on a database fault
// and the Edge should send it again. Armed over POST /api/sim/rig/log-page;
// every line it logs starts LogPrefix.
// PIN: TestProductionBuild_NoPageRigIsCompiledIn, TestProductionBuild_NoPageFaultIsInstalled
package simrig

import (
	"fmt"
	"log"
	"sync"
	"time"
)

// LogPrefix starts every line a rig logs, as the Edge's rigs do.
const LogPrefix = "sim rig:"

// PageSpec names the pages a rig fails: the station's Nth page to reach its
// commit from arming (Nth, 1 when neither is set), or its page whose first
// row id is First; Count is how many it fails (1 when unset).
type PageSpec struct {
	Station string `json:"station"`
	Nth     int    `json:"nth,omitempty"`
	First   int64  `json:"first,omitempty"`
	Count   int    `json:"count,omitempty"`
}

// PageStatus is one rig: its pages seen (the station's pages that reached
// their commit while it was armed), the ones it failed, and whether it is done.
type PageStatus struct {
	ID      int       `json:"id"`
	Spec    PageSpec  `json:"spec"`
	Seen    int       `json:"seen"`
	Fired   int       `json:"fired"`
	Done    bool      `json:"done"`
	ArmedAt time.Time `json:"armed_at"`
}

// PageRig holds the armed page rigs. Fault is its LogPageFault.
type PageRig struct {
	mu     sync.Mutex
	rigs   []*PageStatus
	nextID int
	logf   func(string, ...any)
	now    func() time.Time
}

// NewPageRig is a rig set logging through logf.
func NewPageRig(logf func(string, ...any)) *PageRig {
	return &PageRig{logf: logf, now: time.Now}
}

// Pages is the process's page rig set, the one the sim build installs on the
// data service and the sim routes arm.
var Pages = NewPageRig(log.Printf)

// Arm adds a rig. A rig with no station, a negative field, or both Nth and
// First is refused: it could not fail the page it names.
func (r *PageRig) Arm(s PageSpec) (PageStatus, error) {
	switch {
	case s.Station == "":
		return PageStatus{}, fmt.Errorf("a page rig names its station")
	case s.Nth < 0 || s.First < 0 || s.Count < 0:
		return PageStatus{}, fmt.Errorf("nth, first and count are not negative")
	case s.Nth > 0 && s.First > 0:
		return PageStatus{}, fmt.Errorf("a page rig names its page by nth or by first, not both")
	}
	if s.First == 0 && s.Nth == 0 {
		s.Nth = 1
	}
	if s.Count == 0 {
		s.Count = 1
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextID++
	st := &PageStatus{ID: r.nextID, Spec: s, ArmedAt: r.now().UTC()}
	r.rigs = append(r.rigs, st)
	r.logf("%s armed page fault #%d %s", LogPrefix, st.ID, describePage(s))
	return *st, nil
}

// Status is every rig armed since the last Disarm.
func (r *PageRig) Status() []PageStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]PageStatus, 0, len(r.rigs))
	for _, st := range r.rigs {
		out = append(out, *st)
	}
	return out
}

// Disarm removes every rig and returns them as they stood; one that failed
// fewer pages than it was armed for is logged as such, so a run that never
// met its page says so.
func (r *PageRig) Disarm() []PageStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]PageStatus, 0, len(r.rigs))
	for _, st := range r.rigs {
		if !st.Done {
			r.logf("%s disarmed page fault #%d %s having fired %d of %d: it did not meet the pages it was armed for",
				LogPrefix, st.ID, describePage(st.Spec), st.Fired, st.Spec.Count)
		}
		out = append(out, *st)
	}
	r.rigs = nil
	return out
}

// Fault is the data service's LogPageFault: it runs last in each page's
// transaction, counts the page on every live rig of its station, and fails it
// for the first rig the page is due to (an error rolls the page back). A page
// sent again after a failure is a page again. With no rig due it returns nil.
func (r *PageRig) Fault(station string, era, first int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var due *PageStatus
	for _, st := range r.rigs {
		if st.Done || st.Spec.Station != station {
			continue
		}
		st.Seen++
		hit := st.Spec.First == first
		if st.Spec.First == 0 {
			hit = st.Seen >= st.Spec.Nth
		}
		if hit && due == nil {
			due = st
		}
	}
	if due == nil {
		return nil
	}
	due.Fired++
	due.Done = due.Fired >= due.Spec.Count
	r.logf("%s page fault #%d fired (%d of %d): station=%s era=%d first=%d; the page rolls back",
		LogPrefix, due.ID, due.Fired, due.Spec.Count, station, era, first)
	return fmt.Errorf("%s page fault #%d failed this page", LogPrefix, due.ID)
}

func describePage(s PageSpec) string {
	if s.First > 0 {
		return fmt.Sprintf("station=%s first=%d count=%d", s.Station, s.First, s.Count)
	}
	return fmt.Sprintf("station=%s nth=%d count=%d", s.Station, s.Nth, s.Count)
}
