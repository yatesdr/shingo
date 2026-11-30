package protocol

import (
	"encoding/json"
	"log"
	"sync/atomic"
	"time"

	"shingo/protocol/clock"
)

// FilterFunc returns true if the message should be processed.
type FilterFunc func(hdr *RawHeader) bool

// Ingestor performs two-phase decode (header gate → full envelope) and
// hands successfully-decoded envelopes to the registered Dispatch
// callback. Composition roots wire Dispatch to a router.Router's
// Dispatch method; the router is the sole dispatcher.
type Ingestor struct {
	filter     FilterFunc
	SigningKey []byte // optional HMAC-SHA256 key; when set, unsigned messages are rejected
	DebugLog   func(string, ...any)

	// Dispatch is invoked once per successfully-decoded envelope.
	// When nil, the envelope is parsed but not dispatched — useful for
	// tests that exercise only the decode / filter / expiry / signing
	// gates. Production composition roots wire it to a protocol/router
	// dispatch call. Field (rather than a router interface) avoids an
	// import cycle between protocol and protocol/router.
	Dispatch func(env *Envelope)

	// OnExpired, when set, is handed every envelope that arrived past its
	// ExpiresAt and passes the filter, fully decoded, after the drop is counted
	// and logged: it is never dispatched. Core sets it to answer an expired
	// ask ("expired — nothing was done", ask.go), so the tile waiting on it
	// ends; nil keeps the plain drop.
	// PIN: TestIngestor_OnExpiredHearsTheLateMessage
	OnExpired func(env *Envelope)
}

// NewIngestor creates an ingestor with the given filter. Wire
// Dispatch (e.g., to a *router.Router.Dispatch) before calling
// HandleRaw on live traffic; a nil Dispatch decodes and drops.
func NewIngestor(filter FilterFunc) *Ingestor {
	return &Ingestor{
		filter: filter,
	}
}

func (ing *Ingestor) dbg(format string, args ...any) {
	if fn := ing.DebugLog; fn != nil {
		fn(format, args...)
	}
}

// HandleRaw is the entry point for raw message bytes from the messaging layer.
func (ing *Ingestor) HandleRaw(data []byte) {
	// rawPreviewBytes, not 1 KB: this fires for each inbound message, and on the
	// Edge the log lands on the Pi's SD card, which several-KB node-list and
	// plant-claims payloads would dominate. A short prefix identifies a message;
	// size= gives its true length.
	ing.dbg("raw: size=%d data=%s", len(data), truncateBytes(data, rawPreviewBytes))

	// Verify signature if signing is enabled
	inner, err := VerifyAndUnwrap(data, ing.SigningKey)
	if err != nil {
		log.Printf("protocol: dropping message with invalid signature")
		ing.dbg("signature verification failed: %v", err)
		return
	}
	data = inner

	// Phase 1: decode routing header only
	var hdr RawHeader
	if err := json.Unmarshal(data, &hdr); err != nil {
		log.Printf("protocol: header decode error: %v", err)
		ing.dbg("header decode error: %v", err)
		return
	}

	// Check expiry
	if IsExpiredHeader(&hdr) {
		expiredDrops.Add(1)
		log.Printf("protocol: dropping expired message %s (type=%s subject=%s expired %s ago)",
			hdr.ID, hdr.Type, subjectOf(data), clock.Now().UTC().Sub(hdr.ExpiresAt).Round(time.Second))
		if ing.OnExpired != nil && (ing.filter == nil || ing.filter(&hdr)) {
			var env Envelope
			if err := json.Unmarshal(data, &env); err == nil {
				ing.OnExpired(&env)
			}
		}
		return
	}

	// Apply filter
	if ing.filter != nil && !ing.filter(&hdr) {
		return
	}

	// After the filter: on a shared topic most messages are for other
	// stations, and a header line for each of them filled the debug ring
	// with traffic this process drops.
	ing.dbg("header: type=%s id=%s dst=%s/%s", hdr.Type, hdr.ID, hdr.Dst.Role, hdr.Dst.Station)

	// Phase 2: full envelope decode
	var env Envelope
	if err := json.Unmarshal(data, &env); err != nil {
		log.Printf("protocol: envelope decode error: %v", err)
		ing.dbg("envelope decode error: %v", err)
		return
	}

	// A nil Dispatch decodes and drops (Ingestor.Dispatch).
	if ing.Dispatch != nil {
		ing.Dispatch(&env)
	}
}

// rawPreviewBytes is how much of an inbound message body HandleRaw previews.
// Deliberately small — see the note at the call site.
const rawPreviewBytes = 160

func truncateBytes(data []byte, maxLen int) string {
	if len(data) == 0 {
		return "<empty>"
	}
	if len(data) <= maxLen {
		return string(data)
	}
	return string(data[:maxLen]) + "...(truncated)"
}

// expiredDrops counts envelopes discarded for expiry, for the lifetime of the
// process. It is package-level because a process runs one ingestor and the
// health strips read it without an accessor chain through the engine. It is a
// total, not a rate: Core windows it (expiredDropsSinceBaseline in
// shingo-core/www/core_health.go), so a long-running Core does not latch a
// green strip red on history. Without it an expiry drop leaves one log line
// and no number on /status.
// PIN: TestIngestor_ExpiredDropIsCounted
var expiredDrops atomic.Int64

// ExpiredDrops reports how many envelopes this process has dropped for expiry.
func ExpiredDrops() int64 { return expiredDrops.Load() }

// ParseHeader decodes the routing header from raw envelope bytes, stripping the
// signature wrapper first exactly as HandleRaw does.
//
// Exported so callers that need to inspect a stored envelope — the edge's
// dead-letter Replay button, which must not offer to replay something Core will
// discard — use the same parse the ingestor does rather than re-implementing
// the unwrap-then-decode order and getting it subtly different.
func ParseHeader(raw []byte, signingKey []byte) (*RawHeader, error) {
	inner, err := VerifyAndUnwrap(raw, signingKey)
	if err != nil {
		return nil, err
	}
	var hdr RawHeader
	if err := json.Unmarshal(inner, &hdr); err != nil {
		return nil, err
	}
	return &hdr, nil
}

// subjectOf digs the data-channel subject out of a raw envelope, "" for a
// non-data envelope or an undecodable payload. The subject says whether a
// dropped message mattered (a lineside snapshot is superseded in 60 s, a lost
// bin_uop_delta is a permanently wrong count), and it lives inside the
// payload, not on RawHeader, which the two-phase decode leaves alone until
// after the expiry and filter checks. So it is a second unmarshal on the drop
// branch, rather than a json.RawMessage on RawHeader for each message.
func subjectOf(raw []byte) string {
	var probe struct {
		P struct {
			Subject string `json:"subject"`
		} `json:"p"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return ""
	}
	return probe.P.Subject
}
