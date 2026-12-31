package eventbus

import (
	"log"
	"time"
)

// Payload is the sealed interface every typed event payload satisfies. Its
// method is unexported, so a type outside this package implements it by
// embedding PayloadBase. The seal is deliberate friction: SubscribeTyped and
// EmitTyped refuse, at compile time, a struct that never declared itself a
// payload, which the constraint `P any` would let through.
type Payload interface {
	isPayload()
}

// PayloadBase is the embeddable marker that satisfies Payload. Event
// structs that participate in the typed event API embed it as a zero-cost
// (zero-size) marker:
//
//	type OrderDispatchedEvent struct {
//		eventbus.PayloadBase
//		OrderID int64
//		// ...
//	}
type PayloadBase struct{}

func (PayloadBase) isPayload() {}

// TypedEvent is the strongly-typed event envelope. Payload is the concrete
// generic P (a Payload) rather than the `any` field on Event.
type TypedEvent[T comparable, P Payload] struct {
	Type      T
	Timestamp time.Time
	Payload   P
}

// TypedSubscriberFunc is a callback that receives TypedEvents.
type TypedSubscriberFunc[T comparable, P Payload] func(TypedEvent[T, P])

// SubscribeTyped registers fn for the given event types, all carrying payload
// type P. An event whose payload is not a P skips fn and logs the mismatch:
// Bus.Emit takes any payload, so the seal does not cover it. A function, not a
// method, from before Go 1.27 let a method take type parameters of its own.
// PIN: TestSubscribeTyped_PayloadTypeMismatchSkippedAndLogged
func SubscribeTyped[T comparable, P Payload](
	bus *Bus[T],
	fn TypedSubscriberFunc[T, P],
	types ...T,
) SubscriberID {
	var zero P
	return bus.SubscribeTypes(func(evt Event[T]) {
		p, ok := evt.Payload.(P)
		if !ok {
			log.Printf("eventbus: SubscribeTyped payload mismatch on event type %v: got %T, want %T (subscriber skipped)", evt.Type, evt.Payload, zero)
			return
		}
		fn(TypedEvent[T, P]{
			Type:      evt.Type,
			Timestamp: evt.Timestamp,
			Payload:   p,
		})
	}, types...)
}

// EmitTyped builds an Event from a typed payload and dispatches it through
// the underlying Bus[T].Emit. The payload satisfies Payload via the type
// constraint, so callers can't accidentally pass a non-payload value.
func EmitTyped[T comparable, P Payload](bus *Bus[T], typ T, payload P) {
	bus.Emit(Event[T]{
		Type:    typ,
		Payload: payload,
	})
}
