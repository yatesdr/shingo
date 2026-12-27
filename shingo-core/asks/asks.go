// Package asks is Core's half of the ask pair (protocol/ask.go): it takes an
// Edge's edge.ask, routes it by kind to the door body that answers it (www.Doors,
// registered by cmd/shingocore; a census there fences the list against
// protocol.AskKinds), and sends the answer back on Core's outbox as a reply.
// A door answers taken (200), refused (400, 404, 409: what stands there or what
// was asked says no) or could not (CouldNot, 500: Core failed, a read included).
//
// Three things an ask needs that a door does not:
//   - an expired ask is answered, not dropped (AnswerExpired): the ingestor
//     hands it here (protocol.Ingestor.OnExpired) and the tile waiting on it
//     ends with "nothing was done";
//   - a kind whose repeat must not act twice (Replay) is answered, on a
//     repeat of the same envelope, by re-sending the first answer: the ask's
//     inbox row records its answer's outbox row (store.RecordInboundReply). A
//     repeat with no answer recorded or kept is acted on again (replayed);
//   - a "no" at a node, and a home clear's answer, carry Core's current bins
//     rows for it (Result.Rows), which the Edge writes into its table first.
package asks

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"sync"

	"shingo/protocol"

	"shingocore/internal/fault"
)

// Result is a door's answer, in the door's own terms: its status (the HTTP
// status the door answers with), the sentence a person reads when it is not
// OK, its response body, and the rows it brings for the nodes it names.
type Result struct {
	Status   int
	Sentence string
	Body     any
	Rows     []protocol.NodeBinsRow
	// Err is what failed, on a CouldNot; nil on a yes and on a refusal. It goes
	// to the log (Handle) and whoever runs the door, never on the wire.
	// PIN: TestHandle_ACouldNotSaysWhatAndLogsWhy
	Err error
}

// CouldNot is the answer of a door Core failed in, a read or a write of its own:
// what Core could not do, and that a person may press again. Nothing is known to
// have been done, and err is not in the sentence.
func CouldNot(what string, err error) Result {
	return Result{Status: protocol.AnswerFailed, Sentence: "Core could not " + what + ". Press again.", Err: err}
}

// Answer is res as the wire carries it, to an ask or an act of kind. An error is
// its body's, which the answer is then without.
func (res Result) Answer(kind string) (*protocol.EdgeAnswer, error) {
	a := &protocol.EdgeAnswer{Kind: kind, Status: res.Status, Sentence: res.Sentence, Rows: res.Rows}
	if res.Body == nil {
		return a, nil
	}
	b, err := json.Marshal(res.Body)
	if err != nil {
		return a, fmt.Errorf("encode the answer to %s: %w", kind, err)
	}
	a.Body = b
	return a, nil
}

// Door answers one kind. station is the asking Edge's (the envelope's source,
// which the transport carried); body is the kind's request, encoded.
type Door func(station string, body json.RawMessage) Result

// Store is what the replay needs of Core's database.
type Store interface {
	RecordInboundMessage(msgID, msgType string) (bool, error)
	RecordInboundReply(msgID string, outboxID int64) error
	InboundReply(msgID string) (int64, bool, error)
	ReplayOutbox(id int64) (bool, error)
}

// Reply sends an answer to the ask in env and returns its outbox row's id.
type Reply func(env *protocol.Envelope, answer *protocol.EdgeAnswer) (int64, error)

// Server routes asks by kind.
type Server struct {
	mu     sync.RWMutex
	doors  map[string]Door
	replay map[string]bool
	db     Store
	reply  Reply
}

// New returns a server answering through reply, with db for the replay.
func New(db Store, reply Reply) *Server {
	return &Server{doors: map[string]Door{}, replay: map[string]bool{}, db: db, reply: reply}
}

// Register makes door the answer to kind. replay marks a kind whose repeat
// must be answered by re-sending its first answer rather than acting again.
func (s *Server) Register(kind string, door Door, replay bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.doors[kind] = door
	if replay {
		s.replay[kind] = true
	}
}

// Kinds is every kind this Core answers, sorted: what its heartbeat ack
// advertises, so an Edge asks only what it will be answered.
func (s *Server) Kinds() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.doors))
	for k := range s.doors {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Handle answers one ask.
func (s *Server) Handle(env *protocol.Envelope, ask *protocol.EdgeAsk) {
	if env == nil || ask == nil {
		return
	}
	s.mu.RLock()
	door, known := s.doors[ask.Kind]
	replay := s.replay[ask.Kind]
	s.mu.RUnlock()
	if !known {
		s.send(env, ask.Kind, &protocol.EdgeAnswer{Kind: ask.Kind, Status: protocol.AnswerUnknownKind,
			Sentence: fmt.Sprintf("Core does not answer %q — nothing was done", ask.Kind)})
		return
	}
	if replay {
		if done := s.replayed(env); done {
			return
		}
	}
	res := Run(func() Result { return door(env.Src.Station, ask.Body) })
	if res.Err != nil {
		log.Printf("asks: %s ask %s from %s: %s: %v", ask.Kind, env.ID, env.Src.Station, res.Sentence, res.Err)
		if p := (*fault.Panic)(nil); errors.As(res.Err, &p) {
			log.Printf("asks: %s", p.Stack)
		}
	}
	answer, err := res.Answer(ask.Kind)
	if err != nil {
		log.Printf("asks: for %s: %v", env.Src.Station, err)
	}
	id, ok := s.send(env, ask.Kind, answer)
	if ok && replay {
		if err := s.db.RecordInboundReply(env.ID, id); err != nil {
			log.Printf("asks: record the answer to %s ask %s: %v — a repeat will be acted on again (the door refuses a repeat it can tell)", ask.Kind, env.ID, err)
		}
	}
}

// Run is a door's answer, door being its call. A door that panics could not
// finish: the station is told, where the message reader's own recover would
// leave it waiting. The door's transaction, if it had one, rolls back as the
// panic passes.
// PIN: TestHandle_ADoorThatPanicsIsAnswered
func Run(door func() Result) (res Result) {
	defer func() {
		if p := fault.Recovered(recover()); p != nil {
			res = CouldNot("finish this", p)
		}
	}()
	return door()
}

// replayed takes a replay kind's inbox row. true when this envelope was seen
// before and its first answer was sent again; a repeat whose first answer was
// never recorded (Core stopped between the act and the answer) is acted on
// again, and the door's own checks refuse what it can tell was done.
func (s *Server) replayed(env *protocol.Envelope) bool {
	inserted, err := s.db.RecordInboundMessage(env.ID, protocol.SubjectEdgeAsk)
	if err != nil {
		log.Printf("asks: record ask %s from %s: %v — answering it", env.ID, env.Src.Station, err)
		return false
	}
	if inserted {
		return false
	}
	id, ok, err := s.db.InboundReply(env.ID)
	if err != nil || !ok {
		return false
	}
	sent, err := s.db.ReplayOutbox(id)
	if err != nil || !sent {
		log.Printf("asks: replay answer %d to ask %s: sent=%v err=%v — answering it again", id, env.ID, sent, err)
		return false
	}
	log.Printf("asks: ask %s from %s seen before — its answer (outbox %d) sent again, nothing acted on", env.ID, env.Src.Station, id)
	return true
}

// AnswerExpired answers an ask that reached Core after its ExpiresAt: nothing
// was done. Every other expired message is left to the ingestor's drop.
func (s *Server) AnswerExpired(env *protocol.Envelope) {
	if env == nil || env.Type != protocol.TypeData {
		return
	}
	var data protocol.Data
	if err := json.Unmarshal(env.Payload, &data); err != nil || data.Subject != protocol.SubjectEdgeAsk {
		return
	}
	var ask protocol.EdgeAsk
	if err := json.Unmarshal(data.Body, &ask); err != nil {
		return
	}
	// A late repeat of a replay kind whose first copy was acted on is answered
	// with that first answer: "nothing was done" would be false.
	s.mu.RLock()
	replay := s.replay[ask.Kind]
	s.mu.RUnlock()
	if replay && s.db != nil {
		if id, ok, err := s.db.InboundReply(env.ID); err == nil && ok {
			if sent, rerr := s.db.ReplayOutbox(id); rerr == nil && sent {
				return
			}
		}
	}
	s.send(env, ask.Kind, &protocol.EdgeAnswer{Kind: ask.Kind, Status: protocol.AnswerExpired,
		Sentence: "the request reached Core too late — nothing was done"})
}

func (s *Server) send(env *protocol.Envelope, kind string, answer *protocol.EdgeAnswer) (int64, bool) {
	if s.reply == nil {
		return 0, false
	}
	id, err := s.reply(env, answer)
	if err != nil {
		log.Printf("asks: answer %s ask %s from %s: %v", kind, env.ID, env.Src.Station, err)
		return 0, false
	}
	return id, true
}
