//go:build sim

// Package simrig is the Edge's fault rigs. A rig armed through POST
// /api/sim/rig (www/sim_routes.go) acts on the next words from Core it
// matches, after the ingestor decoded them and before the router hands them on
// (cmd/shingoedge/sim_enabled.go simInboundHook), or kills the next counted
// poll between two of its statements (poll.go); the wire and Core's outbox
// stay real. Every firing logs a "sim rig:" line, and Status and Disarm show a
// rig that never met its word. Every file here is //go:build sim.
// PIN: TestProductionBuild_NoRigIsCompiledIn, TestProductionBuild_TheInboundHookIsTheRouter
package simrig

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
)

// Action is what a rig does to the word it matches.
type Action string

const (
	// ActionDrop never hands the word to its handler: the word is lost at the
	// Edge, as if the handler had not run.
	ActionDrop Action = "drop"
	// ActionDelay hands the word to its handler after Spec.Delay on the sim
	// clock. The Edge reads its topic one word at a time, so every word behind
	// it waits too: the order Core sent them in holds, as it does for an Edge
	// whose reader lags.
	ActionDelay Action = "delay"
	// ActionKill exits the process before the word is handled, with no
	// deferred call, no flush and no commit: the word is lost, and whatever
	// the Edge held in memory with it.
	ActionKill Action = "kill"
	// ActionKillMidPoll exits the process between statement Spec.Statement
	// and the next of the next counted poll that reaches it (poll.go), its
	// transaction uncommitted. It acts on no word from Core.
	ActionKillMidPoll Action = "kill-mid-poll"
)

// KindCountedPoll is a kill-mid-poll rig's kind: it matches a counted poll,
// never a word.
const KindCountedPoll = "counted_poll"

// KillExitCode is the exit status of a process a kill rig ended, so the
// container's exit code tells the rig from a crash (1 is log.Fatal, 2 a panic).
const KillExitCode = 3

// LogPrefix starts every line a rig logs.
const LogPrefix = "sim rig:"

// Spec is one rig: what it does, and the words it acts on. Kind is required;
// Node, Bin, Order and Ask narrow it, each only when set.
type Spec struct {
	Action Action `json:"action"`
	// Kind is the envelope's type (order.delivered), or a data word's
	// subject (transit.bin_landed).
	Kind string `json:"kind"`
	// Node is the word body's core_node_name, location or node, the first
	// of them it carries (transit.bin_landed names core_node_name,
	// transit.bin_picked_up location).
	Node string `json:"node,omitempty"`
	// Bin is the word body's bin_id.
	Bin int64 `json:"bin,omitempty"`
	// Order is the word body's order_uuid.
	Order string `json:"order,omitempty"`
	// Ask narrows an edge.answer rig to the answers of one ask kind, the
	// answer body's kind (changeover.act): an Edge hears several answers a
	// second, and a rig on the kind alone takes whichever comes first.
	Ask string `json:"ask,omitempty"`
	// Count is how many matching words the rig acts on; 0 is 1. A kill acts
	// on one.
	Count int `json:"count,omitempty"`
	// Delay is how late a delay rig hands its word on, on the sim clock.
	Delay time.Duration `json:"-"`
	// Statement is the statement of a counted poll a kill-mid-poll rig kills
	// after: the poll's statements 1 to Statement are sent, and the process
	// exits before the next (the poll's COMMIT included).
	Statement int `json:"statement,omitempty"`
}

// Status is a rig as it stands: its spec, how many words it has acted on,
// and whether it is done (Fired == Count). A rig with Fired 0 has not met a
// word it matches.
type Status struct {
	ID      int       `json:"id"`
	Spec    Spec      `json:"spec"`
	DelayMS int64     `json:"delay_ms,omitempty"`
	Fired   int       `json:"fired"`
	Done    bool      `json:"done"`
	ArmedAt time.Time `json:"armed_at"`
	// Short counts the counted polls a kill-mid-poll rig saw end before
	// statement Statement+1: a rig whose polls are all short is armed past
	// them.
	Short int `json:"short,omitempty"`
}

// Rig holds the armed rigs. Its zero value is not usable; use New.
type Rig struct {
	mu     sync.Mutex
	rigs   []*Status
	nextID int
	// live counts the armed word rigs not yet done: the one load an unarmed
	// Edge pays per word. pollLive is the same for kill-mid-poll rigs, per
	// statement, and poll is the counted poll one of them is counting.
	live     atomic.Int32
	pollLive atomic.Int32
	poll     *pollRun

	logf  func(string, ...any)
	exit  func(int)
	after func(time.Duration) <-chan time.Time
	now   func() time.Time
}

// New builds a Rig that logs through logf, exits through exit and waits
// through after.
func New(logf func(string, ...any), exit func(int), after func(time.Duration) <-chan time.Time) *Rig {
	return &Rig{logf: logf, exit: exit, after: after, now: time.Now}
}

// Default is the process's rig: the sim build's inbound hook passes words
// through it, and the sim routes arm it. It waits on clock.Default(), read at
// each wait, so it takes the sim clock sim startup installs.
var Default = New(log.Printf, os.Exit, func(d time.Duration) <-chan time.Time { return clock.Default().After(d) })

// Arm validates spec and adds it, returning its status.
func (r *Rig) Arm(spec Spec) (Status, error) {
	spec.Kind = strings.TrimSpace(spec.Kind)
	spec.Node = strings.TrimSpace(spec.Node)
	spec.Order = strings.TrimSpace(spec.Order)
	spec.Ask = strings.TrimSpace(spec.Ask)
	if spec.Ask != "" && spec.Kind != protocol.SubjectEdgeAnswer {
		return Status{}, fmt.Errorf("ask %q narrows an %s rig, not kind %q", spec.Ask, protocol.SubjectEdgeAnswer, spec.Kind)
	}
	if spec.Action == ActionKillMidPoll {
		if err := pollSpec(&spec); err != nil {
			return Status{}, err
		}
	} else if spec.Statement != 0 {
		return Status{}, fmt.Errorf("only a kill-mid-poll rig takes a statement")
	}
	if spec.Kind == "" {
		return Status{}, fmt.Errorf("a rig needs a kind (a message type or a data subject)")
	}
	if spec.Count < 0 {
		return Status{}, fmt.Errorf("count %d: want 1 or more", spec.Count)
	}
	if spec.Count == 0 {
		spec.Count = 1
	}
	switch spec.Action {
	case ActionDrop:
	case ActionDelay:
		if spec.Delay <= 0 {
			return Status{}, fmt.Errorf("a delay rig needs a delay above zero")
		}
	case ActionKill, ActionKillMidPoll:
		if spec.Count != 1 {
			return Status{}, fmt.Errorf("a %s rig acts once; count %d", spec.Action, spec.Count)
		}
	default:
		return Status{}, fmt.Errorf("action %q: want drop, delay, kill or kill-mid-poll", spec.Action)
	}
	if spec.Action != ActionDelay && spec.Delay != 0 {
		return Status{}, fmt.Errorf("only a delay rig takes a delay")
	}
	r.mu.Lock()
	r.nextID++
	st := &Status{ID: r.nextID, Spec: spec, DelayMS: spec.Delay.Milliseconds(), ArmedAt: r.now().UTC()}
	r.rigs = append(r.rigs, st)
	if spec.Action == ActionKillMidPoll {
		r.pollLive.Add(1)
	} else {
		r.live.Add(1)
	}
	out := *st
	r.mu.Unlock()
	r.logf("%s armed #%d %s", LogPrefix, out.ID, describeSpec(out.Spec))
	return out, nil
}

// Status lists every rig armed since the last Disarm, in arm order.
func (r *Rig) Status() []Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Status, len(r.rigs))
	for i, st := range r.rigs {
		out[i] = *st
	}
	return out
}

// Disarm removes every rig and returns them as they stood, logging each one
// that had not acted on all its words: an armed rig that never met its word
// is a run that did not have the input it was for.
func (r *Rig) Disarm() []Status {
	r.mu.Lock()
	out := make([]Status, len(r.rigs))
	for i, st := range r.rigs {
		out[i] = *st
	}
	r.rigs = nil
	r.live.Store(0)
	r.pollLive.Store(0)
	r.poll = nil
	r.mu.Unlock()
	for _, st := range out {
		if !st.Done {
			r.logf("%s disarmed #%d %s having fired %d of %d: it did not meet the words it was armed for",
				LogPrefix, st.ID, describeSpec(st.Spec), st.Fired, st.Spec.Count)
		}
	}
	return out
}

// Wrap returns next with the rigs in front of it: a word no live rig matches
// goes straight to next.
func (r *Rig) Wrap(next func(*protocol.Envelope)) func(*protocol.Envelope) {
	return func(env *protocol.Envelope) {
		if r.live.Load() == 0 {
			next(env)
			return
		}
		w := readWord(env)
		st, ok := r.take(w)
		if !ok {
			next(env)
			return
		}
		switch st.Spec.Action {
		case ActionDrop:
			r.logf("%s drop #%d fired (%d of %d): %s was not handled", LogPrefix, st.ID, st.Fired, st.Spec.Count, w)
		case ActionDelay:
			r.logf("%s delay #%d fired (%d of %d): %s held %s on the sim clock; every word behind it waits",
				LogPrefix, st.ID, st.Fired, st.Spec.Count, w, st.Spec.Delay)
			<-r.after(st.Spec.Delay)
			r.logf("%s delay #%d applied %s", LogPrefix, st.ID, w)
			next(env)
		case ActionKill:
			r.logf("%s kill #%d fired: %s read and not handled; the Edge exits %d", LogPrefix, st.ID, w, KillExitCode)
			r.exit(KillExitCode)
		}
	}
}

// take finds the first live rig matching w, counts the firing on it and
// returns it as it stands after.
func (r *Rig) take(w word) (Status, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, st := range r.rigs {
		if st.Done || st.Spec.Action == ActionKillMidPoll || !matches(st.Spec, w) {
			continue
		}
		st.Fired++
		if st.Fired >= st.Spec.Count {
			st.Done = true
			r.live.Add(-1)
		}
		return *st, true
	}
	return Status{}, false
}

// word is what a rig matches a word on.
type word struct {
	kind, id, node, order, ask string
	bin                        int64
}

func (w word) String() string {
	s := "kind=" + w.kind + " id=" + w.id
	if w.node != "" {
		s += " node=" + w.node
	}
	if w.bin != 0 {
		s += fmt.Sprintf(" bin=%d", w.bin)
	}
	if w.order != "" {
		s += " order=" + w.order
	}
	if w.ask != "" {
		s += " ask=" + w.ask
	}
	return s
}

// readWord reads env's kind (a data word's subject, else its type) and the
// body fields a rig narrows on. A body of another shape, or a field of
// another type, leaves that field empty, so the word matches on what it has.
func readWord(env *protocol.Envelope) word {
	w := word{kind: env.Type, id: env.ID}
	body := env.Payload
	if env.Type == protocol.TypeData {
		var d protocol.Data
		if json.Unmarshal(env.Payload, &d) == nil {
			w.kind, body = d.Subject, d.Body
		}
	}
	var f struct {
		CoreNodeName string `json:"core_node_name"`
		Location     string `json:"location"`
		Node         string `json:"node"`
		DeliveryNode string `json:"delivery_node"`
		BinID        int64  `json:"bin_id"`
		OrderUUID    string `json:"order_uuid"`
		Kind         string `json:"kind"`
	}
	_ = json.Unmarshal(body, &f)
	for _, n := range []string{f.CoreNodeName, f.Location, f.Node, f.DeliveryNode} {
		if n != "" {
			w.node = n
			break
		}
	}
	w.bin, w.order = f.BinID, f.OrderUUID
	if w.kind == protocol.SubjectEdgeAnswer {
		w.ask = f.Kind
	}
	return w
}

func matches(s Spec, w word) bool {
	return s.Kind == w.kind &&
		(s.Node == "" || s.Node == w.node) &&
		(s.Bin == 0 || s.Bin == w.bin) &&
		(s.Order == "" || s.Order == w.order) &&
		(s.Ask == "" || s.Ask == w.ask)
}

func describeSpec(s Spec) string {
	d := fmt.Sprintf("%s kind=%s", s.Action, s.Kind)
	if s.Node != "" {
		d += " node=" + s.Node
	}
	if s.Bin != 0 {
		d += fmt.Sprintf(" bin=%d", s.Bin)
	}
	if s.Order != "" {
		d += " order=" + s.Order
	}
	if s.Ask != "" {
		d += " ask=" + s.Ask
	}
	if s.Delay > 0 {
		d += " delay=" + s.Delay.String()
	}
	if s.Action == ActionKillMidPoll {
		d += fmt.Sprintf(" statement=%d", s.Statement)
	}
	return d + fmt.Sprintf(" count=%d", s.Count)
}
