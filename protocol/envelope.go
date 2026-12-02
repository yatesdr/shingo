// Package protocol is the wire contract between Shingo Core and its Edges: the
// Envelope every message travels in, the message types (the Type constants)
// and data-channel subjects with their payloads, the order status machine, and
// the vocabulary both modules compare (step actions, node classes, wait kinds,
// carrier states). Both modules import it, so each value has one spelling on
// both sides of the broker. docs/wire-protocol.md is the spec; its registries,
// field tables and status table are generated from this package
// (shared/scripts/docgen). The oldest peers a build supports are FloorCore and
// FloorEdge.
package protocol

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"shingo/protocol/clock"
)

// Address identifies a message source or destination.
type Address struct {
	// Role is the sender or receiver class: RoleEdge or RoleCore.
	Role string `json:"role"`
	// Station is the station identity. For an edge, its station UID, which
	// the edge mints at first start and keeps in its config. For Core, its
	// configured station id. On a
	// dispatch to every edge, StationBroadcast ("*"). Empty is valid on a
	// message to Core, which is a singleton.
	Station string `json:"station"`
}

// Envelope is the universal message wrapper for all ShinGo communication.
type Envelope struct {
	// Version is the protocol version (Version). No consumer checks it: a
	// change of shape is additive instead, field by field.
	Version int `json:"v"`
	// Type is the message type (a Type constant); it selects the schema of
	// Payload.
	Type string `json:"type"`
	// ID is the message's unique id: a UUID v4, lowercase hex with hyphens.
	ID string `json:"id"`
	// Src is the sender.
	Src Address `json:"src"`
	// Dst is the intended recipient.
	Dst Address `json:"dst"`
	// Timestamp is when the message was created, RFC 3339 in UTC.
	Timestamp time.Time `json:"ts"`
	// ExpiresAt is the absolute time after which a receiver drops the message
	// unprocessed, RFC 3339 in UTC. The zero time ("0001-01-01T00:00:00Z") is
	// no expiry (NoExpiry), never "expired".
	ExpiresAt time.Time `json:"exp"`
	// CorID links a reply to the message it answers, by that message's ID
	// (an order.ack's cor is its order.request's id). Omitted when empty.
	CorID string `json:"cor,omitempty"`
	// Payload is the type's body, always a JSON object. It stays raw bytes
	// through the header decode and is decoded only once routing has chosen a
	// handler.
	Payload json.RawMessage `json:"p"`
}

// RawHeader is the minimal decode for routing decisions before full payload
// decode: the envelope without its timestamp, correlation id and payload.
type RawHeader struct {
	Version   int       `json:"v"`    // as Envelope.Version
	Type      string    `json:"type"` // as Envelope.Type
	ID        string    `json:"id"`   // as Envelope.ID
	Src       Address   `json:"src"`  // as Envelope.Src
	Dst       Address   `json:"dst"`  // as Envelope.Dst
	ExpiresAt time.Time `json:"exp"`  // as Envelope.ExpiresAt; checked before any payload byte is read
}

// NewEnvelope creates an outbound envelope with default TTL.
func NewEnvelope(msgType string, src, dst Address, payload any) (*Envelope, error) {
	p, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	now := clock.Now().UTC()
	// The TTL is scaled into the stamping clock domain (clock.ScaleTTL, a
	// no-op at 1×), so the window is a constant real-time budget under
	// fast-forward and lifecycle messages do not expire in the pipeline. A
	// zero TTL is NoExpiry, which zeroOrDeadline keeps from meaning "now".
	exp := zeroOrDeadline(now, clock.ScaleTTL(DefaultTTLFor(msgType)))

	return &Envelope{
		Version:   Version,
		Type:      msgType,
		ID:        uuid.New().String(),
		Src:       src,
		Dst:       dst,
		Timestamp: now,
		ExpiresAt: exp,
		Payload:   p,
	}, nil
}

// zeroOrDeadline returns a zero time for a NoExpiry TTL and now+ttl otherwise.
//
// One function so both stamping sites cannot drift: the trap is that the
// natural expression, now.Add(ttl), turns "no expiry" into "already expired".
func zeroOrDeadline(now time.Time, ttl time.Duration) time.Time {
	if ttl <= 0 {
		return time.Time{}
	}
	return now.Add(ttl)
}

// NewReply creates a reply envelope, setting CorID to the original message ID.
func NewReply(msgType string, src, dst Address, correlationID string, payload any) (*Envelope, error) {
	env, err := NewEnvelope(msgType, src, dst, payload)
	if err != nil {
		return nil, err
	}
	env.CorID = correlationID
	return env, nil
}

// NewDataEnvelope creates a data-channel envelope with subject-specific TTL.
func NewDataEnvelope(subject string, src, dst Address, body any) (*Envelope, error) {
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	p, err := json.Marshal(&Data{Subject: subject, Body: bodyBytes})
	if err != nil {
		return nil, err
	}

	now := clock.Now().UTC()
	// Scaled as in NewEnvelope. A count subject carries NoExpiry, not a
	// scaled budget: an expired delta is a lost count (DataTTLFor).
	exp := zeroOrDeadline(now, clock.ScaleTTL(DataTTLFor(subject)))

	return &Envelope{
		Version:   Version,
		Type:      TypeData,
		ID:        uuid.New().String(),
		Src:       src,
		Dst:       dst,
		Timestamp: now,
		ExpiresAt: exp,
		Payload:   p,
	}, nil
}

// NewDataReply creates a data-channel reply envelope with correlation ID.
func NewDataReply(subject string, src, dst Address, correlationID string, body any) (*Envelope, error) {
	env, err := NewDataEnvelope(subject, src, dst, body)
	if err != nil {
		return nil, err
	}
	env.CorID = correlationID
	return env, nil
}

// Encode marshals the envelope to JSON.
func (e *Envelope) Encode() ([]byte, error) {
	return json.Marshal(e)
}

// DecodePayload unmarshals the raw payload into the given target.
func (e *Envelope) DecodePayload(target any) error {
	return json.Unmarshal(e.Payload, target)
}
