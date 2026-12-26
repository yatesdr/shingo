package www

import (
	"net/http"
	"time"

	"shingoedge/logship"
)

// statusResponse is the JSON shape of GET /status, the on-call surface: the
// first-pass answer about a stuck order. kafka_connected and
// subscribers_wired show an Edge running deaf after a failed Kafka connect,
// which it retries instead of crashing. Read outbox_depth and dead_letters
// together: depth counts only rows under the retry cap, so during an outage
// it falls back to zero as rows exhaust, which reads like recovery.
// PIN: TestStatus_ReportsDeadLettersAndLastPublish
type statusResponse struct {
	UptimeSeconds    int64     `json:"uptime_seconds"`
	ProcessStartTime time.Time `json:"process_start_time"`
	// KafkaConnected reports that a Kafka WRITER EXISTS — NOT that the broker
	// is reachable. Connect() does no I/O, so on Edge this is true from the
	// first connect until shutdown regardless of the network. Use
	// kafka_last_publish_ok for reachability. The field keeps its name and
	// value because renaming a key on an on-call JSON surface breaks whatever
	// is already parsing it.
	KafkaConnected   bool   `json:"kafka_connected"`
	SubscribersWired bool   `json:"subscribers_wired"`
	OutboxDepth      int    `json:"outbox_depth"`
	OutboxDepthError string `json:"outbox_depth_error,omitempty"`
	// DeadLetters are un-sent messages past the retry cap. They will never be
	// sent: the drainer's pending query filters on retries < MaxRetries, so an
	// exhausted row falls out of every later pass. Non-zero means data loss
	// has already happened, not that it might.
	DeadLetters      int    `json:"dead_letters"`
	DeadLettersError string `json:"dead_letters_error,omitempty"`
	// KafkaLastPublishOK is the outcome of the most recent publish attempt,
	// the actual reachability signal. Until something has been published it
	// is false and kafka_last_publish_at is absent: a false with no timestamp
	// is no attempt yet, not a failure. PIN: TestStatus_NoPublishYetOmitsTimestamp
	KafkaLastPublishOK bool       `json:"kafka_last_publish_ok"`
	KafkaLastPublishAt *time.Time `json:"kafka_last_publish_at,omitempty"`
	StationID          string     `json:"station_id"`
	// ProductionTicksPending / ProductionTicksOldestUnsentAgeMS are the
	// counted reads not yet at Core (logship.Shipper.Lag): the station log's
	// point readings the old tick shipper would have sent, past the log
	// shipper's send cursor, and the age of the oldest in ms. Zero and zero is
	// caught up. Before Core's first answer this run the error says so. A
	// shipper is a goroutine that can stall with nothing else saying so, and
	// this page is where it shows.
	ProductionTicksPending           int64  `json:"production_ticks_pending"`
	ProductionTicksOldestUnsentAgeMS int64  `json:"production_ticks_oldest_unsent_age_ms"`
	ProductionTicksError             string `json:"production_ticks_error,omitempty"`
	// The Core link: last ack, clock offset, expired drops, feed ages and
	// flags (core_link_status.go). Inlined into the top-level object.
	coreLinkStatus

	// Frozen names each loop the freeze alarm reports (a loop inside one turn
	// past 30 s): the Edge is up but has stopped working. Empty when none.
	Frozen []string `json:"frozen,omitempty"`
	// StationLog is the station log's shipper (logship.Status): its state and
	// words, the Edge's era and head, Core's applied row and how far behind.
	// "counts are not reaching Core" opens the words of every state that sends
	// nothing. Absent with no shipper.
	// PIN: TestStatus_SaysWhetherCountsReachCore
	StationLog *logship.Status `json:"station_log,omitempty"`
}

// statusEngine is the narrow interface the /status handler needs.
// Defined here rather than in router.go so the handler stays
// loosely coupled to the engine concrete type.
type statusEngine interface {
	Uptime() int64
	StartedAt() time.Time
	KafkaConnected() bool
	SubscribersWired() bool
	CountPendingOutbox() (int, error)
	CountDeadLetterOutbox() (int, error)
	KafkaLastPublish() (bool, time.Time, bool)
	ProductionTickLag() (pending, oldestAgeMS int64, err error)
	StationID() string
	// The Core link (engine/feeds.go). Read-only, and read here rather than
	// through the page interface, which keeps that interface's width.
	LastCoreAck() (local, server time.Time)
	FeedTimes(key string) (receivedAt, confirmedAt time.Time, restored bool)
	FeedFlags() []string
	IgnoredCoreAnswers() int64
}

// frozenReporter is the freeze alarm's read, asked of the engine apart from
// statusEngine so a status fake need not carry it.
type frozenReporter interface {
	Frozen() []string
}

// stationLogReporter is the station log shipper's read, asked apart from
// statusEngine as frozenReporter is.
type stationLogReporter interface {
	StationLogStatus() (logship.Status, bool)
}

func (h *Handlers) apiStatus(w http.ResponseWriter, r *http.Request) {
	eng, ok := h.orchestration.(statusEngine)
	if !ok {
		http.Error(w, "status not available", http.StatusServiceUnavailable)
		return
	}

	resp := statusResponse{
		UptimeSeconds:    eng.Uptime(),
		ProcessStartTime: eng.StartedAt().UTC(),
		KafkaConnected:   eng.KafkaConnected(),
		SubscribersWired: eng.SubscribersWired(),
		StationID:        eng.StationID(),
		coreLinkStatus:   readCoreLink(eng, time.Now()),
	}
	if f, ok := h.orchestration.(frozenReporter); ok {
		resp.Frozen = f.Frozen()
	}
	if l, ok := h.orchestration.(stationLogReporter); ok {
		if st, ok := l.StationLogStatus(); ok {
			resp.StationLog = &st
		}
	}
	if depth, err := eng.CountPendingOutbox(); err != nil {
		resp.OutboxDepthError = err.Error()
	} else {
		resp.OutboxDepth = depth
	}
	if dead, err := eng.CountDeadLetterOutbox(); err != nil {
		resp.DeadLettersError = err.Error()
	} else {
		resp.DeadLetters = dead
	}
	if ok, at, ever := eng.KafkaLastPublish(); ever {
		resp.KafkaLastPublishOK = ok
		utc := at.UTC()
		resp.KafkaLastPublishAt = &utc
	}
	if pending, age, err := eng.ProductionTickLag(); err != nil {
		resp.ProductionTicksError = err.Error()
	} else {
		resp.ProductionTicksPending, resp.ProductionTicksOldestUnsentAgeMS = pending, age
	}
	writeJSON(w, resp)
}
