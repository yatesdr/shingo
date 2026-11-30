// demand_origin.go — the row shape for a demand episode (migration 59).
//
// The queries live in store/demand_origins.go, which explains the state-transfer
// design and the revision guard. The type is here so www handlers can name it
// without importing the store — the same reason sourceability_event.go is here.

package domain

import (
	"time"

	"shingo/protocol"
)

// DemandOrigin is one demand episode: a continuous period during which a
// specific place needed material. It carries only what Edge authors: Core's own
// signal_count is absent, and store.UpsertDemandOrigin does not write it (PIN:
// TestUpsertDemandOrigin_DoesNotZeroCoreOwnedFields).
//
// No column holds a partial-delivery signal: nothing counts the UOP delivered
// to an episode, and the expected UOP would be ExpectedOrders (nullable, below)
// times payloads.uop_capacity, which is NOT NULL DEFAULT 0 and reads an
// unrecorded capacity as zero. A numerator would need a writer that tells
// "never accumulated" from a measured zero, so a partial-delivery ratio should
// render as no data for every row.
type DemandOrigin struct {
	OriginID   string
	Revision   int64
	EpisodeKey string
	Kind       string
	// Direction holds the cell's role, produce or consume, the claim's own two
	// values, typed so a reader cannot compare it against another vocabulary.
	// Empty for the kinds with no cell behind them. The column is named
	// direction.
	Direction  protocol.ClaimRole
	Trigger    string
	TriggerRef string
	StationUID string

	// ProcessID is the Edge process name ("SNF2"), the value
	// process_styles.process_id and style_claims.process_id carry, which makes
	// those tables joinable with this one (protocol.CellEpisodeKey).
	ProcessID    string
	CoreNodeName string
	PayloadCode  string

	OpenedAt time.Time

	OpenedTotal int
	Threshold   int

	// ExpectedOrders is nullable by design, and the nil is load-bearing. The
	// sizing divides by the catalog's UOPCapacity and refuses capacity <= 0
	// (dispatch.BinsToReachThreshold), so an unknowable denominator happens,
	// and it is a different state from 0 or 1, both of which render as a real
	// ratio. The pointer carries that difference to the renderer; an int
	// would lose it at the scan.
	ExpectedOrders        *int
	ExpectedUnknownReason string

	RerequestCount int
	Discretionary  bool

	ClosedAt    *time.Time
	CloseReason string

	// ClosedBy is "" when the column is NULL, which is a THIRD state beside the
	// two named mechanisms: the sender did not say — an older Edge, or a row
	// written before the column existed. The column has no default precisely so
	// that state survives, and a reader that folds it into either named path
	// defeats the reason it has none.
	ClosedBy string
}

// Close reasons Core assigns on its own. Edge's live in protocol.
const (
	// CloseReasonSuperseded — a NEW episode opened for a place this one still
	// held open, which is proof this one ended: Edge enforces one open episode
	// per episode_key with a PRIMARY KEY, so it could not have minted the new
	// one while this was still open there.
	//
	// It is a PLACEHOLDER, not a verdict. The real close is still in flight or
	// was dead-lettered; if it lands, its higher revision overwrites this with
	// the true reason. And if it never lands, "superseded" still says more than
	// "unattributed" — it says we know this ended because something else started
	// here, we just never heard how.
	CloseReasonSuperseded = "superseded"
)

// DemandEpisode is an episode joined to its child-order count — the read model
// the demand browser renders from.
//
// Children is counted, not stored: cost is COUNT(children), duration is a
// subtraction, ratio is a division. Nothing computed is persisted, because a
// stored rollup drifts from what it summarises.
// Scar: domain-demand-episode-stored-rollup
type DemandEpisode struct {
	DemandOrigin

	// Children is the number of orders stamped with this origin_id. A real
	// measured count, and ZERO IS ITS WORST VALUE, not its mildest — zero orders
	// against a real demand is the thing this surface exists to show.
	Children int
}

// Close reasons only the forecaster writes (engine's forecaster_close.go), on
// a forecast that will not open. Core-only: they never cross the wire. A forecast that
// opens is not closed at all; it changes tense and goes on to settle.
const (
	// CloseReasonExpired: the place's projected need passed, plus grace, and it
	// never opened. A miss.
	CloseReasonExpired = "expired"
	// CloseReasonRecoveredUnattributed: the place's stock rose with no demand
	// open, so its projected need moved later past the band. A hit by another
	// hand.
	CloseReasonRecoveredUnattributed = "recovered_unattributed"
	// CloseReasonWithdrawn: the place left the population (claim retired, style
	// changed, binding removed or zeroed). Neither hit nor miss.
	CloseReasonWithdrawn = "withdrawn"
)

// ForecastRecord is an unsettled threshold or cell record as the forecaster
// reads it: forecast or open, with its plan and projection.
type ForecastRecord struct {
	OriginID        string
	EpisodeKey      string
	Kind            string
	Open            bool
	Plan            *PlannedPick
	PlanVerdict     string
	NeedAt          *time.Time
	PredictedNeedAt *time.Time
}

// ForecastBirth is a place's first forecast record.
type ForecastBirth struct {
	OriginID     string
	EpisodeKey   string
	Kind         string
	Direction    protocol.ClaimRole
	StationUID   string
	ProcessID    string
	CoreNodeName string
	PayloadCode  string
	Threshold    int
	Plan         *PlannedPick
	PlanVerdict  string
	NeedAt       *time.Time
}

// ForecastView is one forecast as the ahead view shows it: the place, the bin
// the firing door would take (nil when none), why not when none, and when the
// place will need it.
type ForecastView struct {
	EpisodeKey      string
	Kind            string
	StationID       string
	CoreNodeName    string
	PayloadCode     string
	Plan            *PlannedPick
	PlanVerdict     string
	NeedAt          *time.Time
	PredictedNeedAt *time.Time
}

// ForecastScore is the forecasts' record since a moment: opened (a hit;
// OpenedProjected of them carried a projection, MedianLateness is opened −
// predicted over those, positive = opened after the forecast said), expired
// (a miss), recovered by another hand, and withdrawn (neither).
//
// Born is every record ever born a forecast and Forecasting those still
// forecasts now; neither is limited by the moment.
type ForecastScore struct {
	Born, Forecasting                                      int
	Opened, OpenedProjected, Expired, Recovered, Withdrawn int
	MedianLateness                                         *time.Duration
}
