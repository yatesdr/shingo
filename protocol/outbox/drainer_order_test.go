package outbox

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"shingo/protocol"
)

// drainer_order_test.go — the order the broker takes the outbox's rows in when
// it refuses one of them.

// budgetStore is ackingStore with the retries kept on the row, and a row out of
// them no longer listed: the filter both sides' ListPending has.
type budgetStore struct{ ackingStore }

func newBudgetStore(msgs ...Message) *budgetStore {
	return &budgetStore{ackingStore{mockStore{pending: msgs}}}
}

func (s *budgetStore) ListPendingOutbox(limit int) ([]Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Message
	for _, m := range s.pending {
		if m.Retries < MaxRetries && len(out) < limit {
			out = append(out, m)
		}
	}
	return out, nil
}

func (s *budgetStore) setRetries(id int64, set func(int) int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.pending {
		if s.pending[i].ID == id {
			s.pending[i].Retries = set(s.pending[i].Retries)
		}
	}
}

func (s *budgetStore) IncrementOutboxRetries(id int64) error {
	s.setRetries(id, func(n int) int { return n + 1 })
	return nil
}

func (s *budgetStore) MarkOutboxExhausted(id int64, _ string) error {
	s.setRetries(id, func(int) int { return MaxRetries })
	return nil
}

// taken is the payloads the broker took, in order; offers counts one payload's
// attempts, taken or not.
func (p *scriptedPublisher) taken() []string {
	var out []string
	for _, a := range p.attempts {
		if a.ok {
			out = append(out, a.payload)
		}
	}
	return out
}

func (p *scriptedPublisher) offers(payload string) int {
	n := 0
	for _, a := range p.attempts {
		if a.payload == payload {
			n++
		}
	}
	return n
}

const always = 1 << 20 // refusals no test runs out of

// orderedKinds are the two budgets a row can have: one that dead-letters, and
// a must-arrive one that does not.
var orderedKinds = []struct{ name, msgType string }{
	{"an ordinary row", protocol.TypeOrderWaybill},
	{"a must-arrive row", protocol.TypeOrderCancel},
}

// TestDrainer_ARefusedRowSendsNothingBehindIt: a pass ends at the row the
// broker refuses, and the next begins with it, so the broker takes the rows in
// the order they were written.
func TestDrainer_ARefusedRowSendsNothingBehindIt(t *testing.T) {
	t.Parallel()
	for _, k := range orderedKinds {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			store := newBudgetStore(
				Message{ID: 1, Payload: []byte("1"), MsgType: k.msgType},
				Message{ID: 2, Payload: []byte("2"), MsgType: "test"},
				Message{ID: 3, Payload: []byte("3"), MsgType: "test"},
			)
			pub := &scriptedPublisher{failures: map[string]int{"1": 1}}
			d := NewDrainer(store, pub, "orders", time.Hour, 50)

			if !d.drain() {
				t.Error("the pass reported no failure: muting the wake arm depends on it")
			}
			if got := pub.taken(); len(got) != 0 {
				t.Errorf("behind the refused row the pass sent %v, want nothing", got)
			}
			if d.drain() {
				t.Error("the second pass reported a failure, want every row taken")
			}
			if got, want := pub.taken(), []string{"1", "2", "3"}; !slices.Equal(got, want) {
				t.Errorf("the broker took %v, want %v", got, want)
			}
		})
	}
}

// TestDrainer_ARowTheBrokerNeverTakesIsSteppedPast: a row refused MaxRetries
// times holds back the rows behind it no longer. An ordinary one is
// dead-lettered; a must-arrive one is offered on every pass still, first, and
// goes once the broker takes it. The rows behind keep their own order.
func TestDrainer_ARowTheBrokerNeverTakesIsSteppedPast(t *testing.T) {
	t.Parallel()
	for _, k := range orderedKinds {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			store := newBudgetStore(
				Message{ID: 1, Payload: []byte("poison"), MsgType: k.msgType},
				Message{ID: 2, Payload: []byte("2"), MsgType: "test"},
				Message{ID: 3, Payload: []byte("3"), MsgType: "test"},
				Message{ID: 4, Payload: []byte("4"), MsgType: "test"},
			)
			pub := &scriptedPublisher{failures: map[string]int{"poison": always, "3": 1}}
			d := NewDrainer(store, pub, "orders", time.Hour, 50)

			for range MaxRetries - 1 {
				d.drain()
			}
			if got := pub.taken(); len(got) != 0 {
				t.Errorf("inside its %d tries the refused row let %v past, want nothing", MaxRetries, got)
			}
			// 3 is refused once and holds 4 for a pass.
			for range 3 {
				d.drain()
			}
			if got, want := pub.taken(), []string{"2", "3", "4"}; !slices.Equal(got, want) {
				t.Errorf("behind the row the broker never takes it took %v, want %v", got, want)
			}

			offered := pub.offers("poison")
			delete(pub.failures, "poison")
			d.drain()
			mustArrive := k.msgType == protocol.TypeOrderCancel
			wantOffers, wantTaken := MaxRetries, 3
			if mustArrive {
				wantOffers, wantTaken = MaxRetries+2, 4
			}
			if offered != wantOffers {
				t.Errorf("the refused row was offered %d times over %d passes, want %d", offered, MaxRetries+2, wantOffers)
			}
			if got := len(pub.taken()); got != wantTaken {
				t.Errorf("once the broker takes it, it has taken %v, want %d rows", pub.taken(), wantTaken)
			}
		})
	}
}

// TestDrainer_ARowThatPanicsThePublisherHoldsNothing: it is stood down at its
// first try, so the pass goes on past it.
func TestDrainer_ARowThatPanicsThePublisherHoldsNothing(t *testing.T) {
	t.Parallel()
	store := newBudgetStore(
		Message{ID: 1, Payload: []byte("poison"), MsgType: protocol.TypeOrderCancel},
		Message{ID: 2, Payload: []byte("2"), MsgType: "test"},
	)
	pub := &scriptedPublisher{panicOn: "poison"}
	NewDrainer(store, pub, "orders", time.Hour, 50).drain()
	if got, want := pub.taken(), []string{"2"}; !slices.Equal(got, want) {
		t.Errorf("the broker took %v, want %v", got, want)
	}
}

// TestDrainer_ABatchBoundaryDoesNotReorder: more rows are pending than a pass
// lists, and each row in turn is refused once: at the front of a batch, inside
// it, at its end, and in the batch after.
func TestDrainer_ABatchBoundaryDoesNotReorder(t *testing.T) {
	t.Parallel()
	const limit, rows = 3, 7
	for refused := 1; refused <= rows; refused++ {
		t.Run(fmt.Sprintf("row %d refused", refused), func(t *testing.T) {
			t.Parallel()
			var msgs []Message
			var want []string
			for id := 1; id <= rows; id++ {
				want = append(want, fmt.Sprint(id))
				msgs = append(msgs, Message{ID: int64(id), Payload: []byte(fmt.Sprint(id)), MsgType: "test"})
			}
			pub := &scriptedPublisher{failures: map[string]int{fmt.Sprint(refused): 1}}
			d := NewDrainer(newBudgetStore(msgs...), pub, "orders", time.Hour, limit)
			for range rows {
				d.drain()
			}
			if got := pub.taken(); !slices.Equal(got, want) {
				t.Errorf("the broker took %v, want %v", got, want)
			}
		})
	}
}

// topicPublisher refuses every publish to one topic and records the rest as
// topic/payload.
type topicPublisher struct {
	dead string
	took []string
}

func (p *topicPublisher) Publish(topic string, payload []byte) error {
	if topic == p.dead {
		return fmt.Errorf("%s: unknown topic", topic)
	}
	p.took = append(p.took, topic+"/"+string(payload))
	return nil
}

func (p *topicPublisher) IsConnected() bool { return true }

// TestDrainer_ARefusedRowHoldsOnlyItsOwnTopic: the order kept is a topic's. A
// topic the broker refuses holds its own rows and no other topic's; a row that
// names no topic is of the drainer's own.
func TestDrainer_ARefusedRowHoldsOnlyItsOwnTopic(t *testing.T) {
	t.Parallel()
	store := newBudgetStore(
		Message{ID: 1, Topic: "dead", Payload: []byte("1"), MsgType: protocol.TypeOrderCancel},
		Message{ID: 2, Payload: []byte("2"), MsgType: "test"},
		Message{ID: 3, Topic: "dead", Payload: []byte("3"), MsgType: "test"},
		Message{ID: 4, Topic: "own", Payload: []byte("4"), MsgType: "test"},
	)
	pub := &topicPublisher{dead: "dead"}
	d := NewDrainer(store, pub, "own", time.Hour, 50)
	d.drain()
	if want := []string{"own/2", "own/4"}; !slices.Equal(pub.took, want) {
		t.Errorf("beside a topic the broker refuses it took %v, want %v", pub.took, want)
	}
	pub.dead = ""
	d.drain()
	if want := []string{"own/2", "own/4", "dead/1", "dead/3"}; !slices.Equal(pub.took, want) {
		t.Errorf("once that topic is back the broker took %v, want %v", pub.took, want)
	}
}

// TestDrainer_AnOutageLetsAtMostOneRowPast: the broker refuses every row for a
// while, however long, and comes back between any two of the drainer's
// attempts. The rows arrive in order, or, where one had been refused MaxRetries
// times, with the single row behind it ahead of it.
func TestDrainer_AnOutageLetsAtMostOneRowPast(t *testing.T) {
	t.Parallel()
	const rows = 5
	passed := 0
	for lost := range 5 * MaxRetries { // attempts the outage eats
		var msgs []Message
		var inOrder []string
		for id := 1; id <= rows; id++ {
			inOrder = append(inOrder, fmt.Sprint(id))
			msgs = append(msgs, Message{ID: int64(id), Payload: []byte(fmt.Sprint(id)), MsgType: protocol.TypeOrderCancel})
		}
		pub := &outagePublisher{lost: lost}
		d := NewDrainer(newBudgetStore(msgs...), pub, "orders", time.Hour, 50)
		for range lost + 2 {
			d.drain()
		}
		onePast := []string{"2", "1", "3", "4", "5"}
		switch {
		case slices.Equal(pub.took, inOrder):
		case slices.Equal(pub.took, onePast) && lost >= MaxRetries:
			passed++
		default:
			t.Errorf("an outage of %d attempts: the broker took %v, want %v, or past %d refusals %v",
				lost, pub.took, inOrder, MaxRetries, onePast)
		}
	}
	if passed == 0 {
		t.Error("no outage ended between a stepped-past row and the one behind it: the sweep missed the case")
	}
}

// outagePublisher refuses its first lost attempts and takes every one after.
type outagePublisher struct {
	lost int
	took []string
}

func (p *outagePublisher) Publish(_ string, payload []byte) error {
	if p.lost > 0 {
		p.lost--
		return fmt.Errorf("broker unreachable")
	}
	p.took = append(p.took, string(payload))
	return nil
}

func (p *outagePublisher) IsConnected() bool { return true }
