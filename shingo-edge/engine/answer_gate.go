package engine

import (
	"time"

	"shingo/protocol"
	"shingoedge/corecopy"
)

// answer_gate.go: which of Core's answers are answers to this process. Core
// answers a heartbeat with an ack and a register with a registered reply, each
// a reply whose CorID is the asking envelope's id (shingo-core
// CoreHandler.replyData; PIN: TestCoreHandler_TheAckAndTheRegisteredReplyNameTheirAsk).
// A process restarted on the same station reads what Core sent the last one,
// and may read its own answers late, behind those. So everything that sends
// Core a heartbeat or a register tells the engine its id first (SentToCore),
// and the two handlers take an answer only through TakeCoreAnswer.

// coreAsksKept is how many heartbeats and registers TakeCoreAnswer knows.
// An answer can reach this Edge up to ten minutes after its ask: the ask lives
// five minutes on the wire before Core reads it, the answer five more before
// this Edge does (protocol subjectTTLs). At one heartbeat a minute that is ten
// heartbeats, plus the boot burst's register and heartbeat and two more bursts
// (an operator's reconnect, a burst the broker first refused): 16, about 1 KB. The
// oldest falls out first, and its late answer is ignored like any other.
const coreAsksKept = 16

// coreAnswerRule is what TakeCoreAnswer asks of one kind of answer: the
// subject it answers, and how long ago that ask may have been sent (0: any ask
// still kept).
type coreAnswerRule struct {
	asked  string
	within time.Duration
}

// coreAnswerRules has a row per answer the gate takes. An ack is held to
// corecopy.ActableAckWithin because it moves the last ack, which the doors trust
// for that long from its arrival (corecopy.Actable): one answering an older
// heartbeat would make Core's older word read as current. The registered reply moves nothing a
// door decides from, and its sweeps run nowhere else, so any register still
// kept counts.
var coreAnswerRules = map[string]coreAnswerRule{
	protocol.SubjectEdgeHeartbeatAck: {asked: protocol.SubjectEdgeHeartbeat, within: corecopy.ActableAckWithin},
	protocol.SubjectEdgeRegistered:   {asked: protocol.SubjectEdgeRegister},
}

// coreAsk is one heartbeat or register this process sent: its subject, its
// envelope id, its place in the order they were sent, and the feed clock's
// time at the send.
type coreAsk struct {
	subject, id string
	seq         uint64
	at          time.Time
}

// coreAsks is the gate's memory, under the feed book's lock: the last
// coreAsksKept asks, the newest ask per subject whose answer was taken, and
// the answers ignored since boot.
type coreAsks struct {
	kept    [coreAsksKept]coreAsk
	seq     uint64
	taken   map[string]uint64
	ignored int64
}

// find is the kept ask of subject with id; ok false for "" or one not kept.
func (r *coreAsks) find(subject, id string) (coreAsk, bool) {
	if id == "" {
		return coreAsk{}, false
	}
	for _, a := range r.kept {
		if a.id == id && a.subject == subject {
			return a, true
		}
	}
	return coreAsk{}, false
}

// answered is the kept ask of subject whose answer was taken last; ok false for
// none.
func (r *coreAsks) answered(subject string) (coreAsk, bool) {
	seq := r.taken[subject]
	a := r.kept[seq%coreAsksKept]
	return a, seq != 0 && a.seq == seq
}

// SentToCore records a heartbeat or a register (subject) this process is
// about to send Core, by its envelope id, so TakeCoreAnswer can take Core's
// answer to it. Called before the publish, so the answer cannot arrive first.
// A send that then fails leaves its id kept: no answer names it, and the
// next sends push it out. Other subjects are not recorded.
// PIN: TestHeartbeater_TellsEachRegisterAndHeartbeatBeforeItGoes
func (e *Engine) SentToCore(subject, id string) {
	if subject != protocol.SubjectEdgeHeartbeat && subject != protocol.SubjectEdgeRegister {
		return
	}
	e.feeds.mu.Lock()
	defer e.feeds.mu.Unlock()
	r := &e.feeds.ours
	r.seq++
	r.kept[r.seq%coreAsksKept] = coreAsk{subject: subject, id: id, seq: r.seq, at: e.feeds.clock()}
}

// TakeCoreAnswer reports whether an answer from Core (answer, its subject;
// corID, its CorID) is an answer to this process, and if so takes it. It is
// taken when it names an ask this process sent of the subject it answers,
// still kept; that ask is recent enough (coreAnswerRules); and no answer of
// its kind to a later ask has been taken. A second answer to the same ask
// (Core handling one heartbeat twice) is taken again. Anything else, an empty
// CorID included, is counted (IgnoredCoreAnswers) and the caller does nothing
// with it: no line logged, no state moved.
// PIN: TestTakeCoreAnswer_OnlyThisProcesssRecentAsksInOrder
func (e *Engine) TakeCoreAnswer(answer, corID string) bool {
	rule, ok := coreAnswerRules[answer]
	e.feeds.mu.Lock()
	defer e.feeds.mu.Unlock()
	r := &e.feeds.ours
	a, ours := r.find(rule.asked, corID)
	switch {
	case !ok, !ours, a.seq < r.taken[rule.asked],
		rule.within > 0 && e.feeds.clock().Sub(a.at) > rule.within:
		r.ignored++
		return false
	}
	if r.taken == nil {
		r.taken = map[string]uint64{}
	}
	r.taken[rule.asked] = a.seq
	return true
}

// IgnoredCoreAnswers is how many of Core's acks and registered replies this
// process has ignored as not answering it (TakeCoreAnswer), for the Core-link
// status (www core_link_status.go).
func (e *Engine) IgnoredCoreAnswers() int64 {
	e.feeds.mu.Lock()
	defer e.feeds.mu.Unlock()
	return e.feeds.ours.ignored
}
