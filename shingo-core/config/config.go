// Package config is Core's configuration: the YAML file's shape (Config), its
// shipped defaults (Defaults, rendered to defaults.snapshot.txt), and Load,
// which reads the file over the defaults and repairs or refuses what cannot
// run. The first paragraph of each field's doc is that key's description in
// shingo-core/docs/configuration.md's generated table.
package config

import (
	"fmt"
	"log"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	_ "sync" // a lockcheck lock inlines where sync is imported; PIN: TestEveryFileThatDeclaresALockImportsSync
	"time"

	"gopkg.in/yaml.v3"

	"shingo/protocol/lockcheck"
	"shingocore/cms/client"
	"shingocore/cms/poster"
	"shingocore/cms/wire"
	"shingocore/internal/lockorder"
)

// defaultFaultNoticeAfter is the shipped fault-notice threshold, named because
// Defaults() and Load()'s fallback must not be able to disagree.
const defaultFaultNoticeAfter = 60 * time.Second

// defaultStrandedSweepWindow is the shipped age limit on the stranded-bin
// inference, named for the same reason as the constant above: Defaults() and
// Load()'s fallback must not be able to disagree. See
// RDSConfig.StrandedSweepWindow for why the sweep declines older bins.
const defaultStrandedSweepWindow = 2 * time.Hour

// DefaultDemandOrphanGrace and DefaultStagingSweepInterval are shipped
// defaults that a consumer outside this package also falls back to when the
// configured value is <= 0. Exported, and read by both Defaults() and those
// fallbacks, so the two cannot disagree — the same reason as the constants
// above, across a package boundary.
const (
	DefaultDemandOrphanGrace    = 24 * time.Hour
	DefaultStagingSweepInterval = 5 * time.Minute
)

type Config struct {
	mu lockcheck.RWMutex[lockorder.Config] `yaml:"-"`

	Database      DatabaseConfig      `yaml:"database"`
	RDS           RDSConfig           `yaml:"rds"`
	Web           WebConfig           `yaml:"web"`
	Messaging     MessagingConfig     `yaml:"messaging"`
	Staging       StagingConfig       `yaml:"staging"`
	FireAlarm     FireAlarmConfig     `yaml:"fire_alarm"`
	Notifications NotificationsConfig `yaml:"notifications"`
	Sim           SimConfig           `yaml:"sim"`
	Sourceability SourceabilityConfig `yaml:"sourceability"`
	Logging       LoggingConfig       `yaml:"logging"`
	Dispatch      DispatchConfig      `yaml:"dispatch"`
	Demand        DemandConfig        `yaml:"demand"`

	RobotConfidence RobotConfidenceConfig `yaml:"robot_confidence"`

	// CMS is the inventory-ledger integration; CMSConfig says how it is gated.
	CMS CMSConfig `yaml:"cms"`

	// Display holds the analytics pages' numeric constants, each with a
	// provenance record (provenance.go). Read it through DisplayConstants,
	// which resolves the per-field fallback.
	Display DisplayConfig `yaml:"display"`

	// Timezone is the plant's IANA zone for display: plant-local timestamps on
	// every Core page (shared/planttime) and the plant-local date filters. Empty
	// resolves to UTC (planttime.DefaultZone), visibly foreign rather than
	// plausibly local. The PLANT_TIMEZONE environment variable overrides it
	// (planttime.ResolveZone), and Edges are offered the zone Core's screens use
	// (www.OfferedPlantTimezone). Storage and the wire stay UTC. Read once at
	// boot: a change applies after a restart.
	Timezone string `yaml:"timezone"`
}

// DemandConfig tunes Core's demand reconciler: the sweep under the
// notification paths that closes an open demand episode whose precondition no
// longer holds, however it stopped holding, and ages out orphan orders.
// engine/demand_reconciler.go says why a sweep and not notifications alone.
type DemandConfig struct {
	// ReconcileInterval is the sweep's cadence. Zero or less disables the
	// sweep, leaving the notification paths as the only close mechanism, so a
	// plant can take the sweep away while bisecting a problem.
	ReconcileInterval time.Duration `yaml:"reconcile_interval"`

	// ChildlessGrace is how long an episode may stay open with no order against
	// it before the sweep closes it `unattributed`; zero or less means 15
	// minutes. An episode on an Edge Core has not heard from inside
	// stale_edge_threshold is left open (engine reconcileChildlessEpisodes).
	//
	// A real demand that produces no order in 15 minutes is itself the finding.
	// Without the close, a new Core against an older Edge, whose orders carry
	// no origin, would show every episode open and loudest on the demand page.
	ChildlessGrace time.Duration `yaml:"childless_grace"`

	// OrphanGrace is how long an order stamped `orphan` stays in the finding
	// set before the sweep ages it out; zero or less means a day
	// (DefaultDemandOrphanGrace). An aged orphan keeps its origin_class: it
	// stops being asked about (engine reconcileOrphanOrders).
	OrphanGrace time.Duration `yaml:"orphan_grace"`
}

// DispatchConfig tunes planner-side safety nets.
type DispatchConfig struct {
	Futility FutilityConfig `yaml:"futility"`
}

// FutilityConfig tunes the rate-per-tuple futility detector
// (dispatch.FutilityDetector), which records, as one log line and one
// audit_log row, a tuple whose orders end without reaching a robot faster than
// normal operation ends them. It does not brake and has no enabled key;
// shingo-core/docs/configuration.md, "dispatch.futility", says why.
// PIN: TestFutility_CascadeFires
type FutilityConfig struct {
	// Threshold is how many futile terminals on one (station, process node,
	// payload) tuple inside Window trigger a record. Zero or less is malformed
	// and installs no detector (dispatch.NewFutilityDetector); it is not a
	// supported off switch.
	Threshold int `yaml:"threshold"`
	// Window is the rolling window the count is taken over. Zero or less is
	// malformed, as for Threshold.
	Window time.Duration `yaml:"window"`
	// AlertThrottle is how long repeat records for one tuple are suppressed,
	// because the condition persists; zero records every trigger.
	AlertThrottle time.Duration `yaml:"alert_throttle"`
}

// LoggingConfig gates which debuglog subsystems are mirrored to stderr, under
// systemd the journal: the journal-volume knob. The ring buffer and the
// browser log UI are not gated, so a muted subsystem is still readable there
// (shingo-core/docs/configuration.md, "logging").
// PIN: TestStderrSubsystems_AbsentUsesDefaults
type LoggingConfig struct {
	// StderrSubsystems is the allow-list of debuglog subsystems mirrored to
	// stderr (under systemd, the journal). An allow-list, not a mute-list: a
	// subsystem added later stays out of the journal until someone opts it in,
	// and Core logs the effective list at boot.
	//
	// The four YAML shapes (absent, [all], [] or null, a list) and what each
	// mirrors are in shingo-core/docs/configuration.md, "logging".
	// PIN: TestStderrSubsystems_EmptyAndNullMuteTheMirror
	StderrSubsystems []string `yaml:"stderr_subsystems"`
}

// DefaultStderrSubsystems is the allow-list applied when the logging key is
// absent: every Core subsystem but rds, whose poll loop traces every poll, and
// inbox_dedup. A muted subsystem still runs, and its lines still reach the
// ring buffer and the browser log UI.
func DefaultStderrSubsystems() []string {
	return []string{"dispatch", "engine", "core_handler", "kafka", "outbox", "protocol"}
}

// ResolveStderrSubsystems maps the YAML into debuglog.SetStderrSubsystems'
// argument: nil for "no restriction", otherwise the explicit allow-list.
func (l LoggingConfig) ResolveStderrSubsystems() []string {
	if slices.Contains(l.StderrSubsystems, "all") {
		return nil
	}
	if l.StderrSubsystems == nil {
		// After Load, nil is an explicit `stderr_subsystems:` or `null` in the
		// YAML (Defaults prefills the field). It reads as none.
		return []string{}
	}
	return l.StderrSubsystems
}

type FireAlarmConfig struct {
	Enabled           bool `yaml:"enabled"`             // feature gate; false = hidden from UI
	AutoResumeDefault bool `yaml:"auto_resume_default"` // default checkbox state for auto-resume on clear
}

// NotificationsConfig is the e-mail alert sender (notify.Notifier). It sends
// only when enabled AND smtp_host, from_address and at least one recipient are
// set.
type NotificationsConfig struct {
	Enabled      bool     `yaml:"enabled"`       // master switch for e-mail alerts
	SMTPHost     string   `yaml:"smtp_host"`     // SMTP server hostname or IP
	SMTPPort     int      `yaml:"smtp_port"`     // SMTP server port
	SMTPTLS      bool     `yaml:"smtp_tls"`      // send over TLS (notify.TLSSend) rather than plain SMTP
	SMTPUser     string   `yaml:"smtp_user"`     // SMTP login user
	SMTPPassword string   `yaml:"smtp_password"` // SMTP login password
	FromAddress  string   `yaml:"from_address"`  // the From: address alerts are sent as
	Recipients   []string `yaml:"recipients"`    // addresses every alert goes to
	// ThrottleMinutes is saved and shown by the config page; no sender reads
	// it.
	ThrottleMinutes int `yaml:"throttle_minutes"`
}

// SimConfig configures the local-dev fleet simulator (core side). Sim code is
// behind //go:build sim AND requires SHINGO_ALLOW_SIM=1 at runtime; this struct
// only carries the knobs. See docs/dev-env/sim.md.
type SimConfig struct {
	Enabled     bool          `yaml:"enabled"`      // the sim switch; needs a sim build and SHINGO_ALLOW_SIM=1
	Seed        int64         `yaml:"seed"`         // PRNG seed; 0 = derive from time and log it
	Speed       float64       `yaml:"speed"`        // time multiplier: 2.0 = twice as fast; <=0 (the shipped 0) runs at 1.0
	MaxSpeed    float64       `yaml:"max_speed"`    // effective-speed cap; <=0 → default (clock.DefaultSimMaxSpeed, 10×). The integration sim can only process the real choreography so fast; past this the clock would outrun it and wedge, so requests are clamped here (honest readout shows asked-vs-running). Set very high to effectively uncap.
	Epoch       time.Time     `yaml:"epoch"`        // sim clock start (fast-forward origin). Zero = wall-now
	AnchorWall  time.Time     `yaml:"anchor_wall"`  // SHARED wall anchor for fast-forward sync: sim-now = epoch + speed×(wallNow−anchor). Set IDENTICALLY in core+edge to the run-start wall time so the two clocks stay in lockstep (no cross-process drift). Zero = per-process boot anchor (drifts — only safe single-process).
	TransitTime time.Duration `yaml:"transit_time"` // base per-block transit; default 5s
	JitterPct   float64       `yaml:"jitter_pct"`   // ± fraction applied to transit; default 0.2
	FailRate    float64       `yaml:"fail_rate"`    // 0.0–1.0 per-transition fault probability; default 0

	// Finite-fleet model. With none of these set the sim fleet is infinite:
	// one synthetic robot per active order, flat transit.
	FleetSize  int           `yaml:"fleet_size"`  // 0 = infinite fleet (default); >0 = finite robot pool, orders queue for a free robot
	TransitMin time.Duration `yaml:"transit_min"` // min per-move transit; 0 falls back to transit_time ± jitter
	TransitMax time.Duration `yaml:"transit_max"` // max per-move transit (uniform draw with transit_min); must exceed transit_min to take effect
}

// Scaled divides a duration by the speed multiplier. Zero or negative
// speed is treated as 1.0 (no scaling).
func (s SimConfig) Scaled(d time.Duration) time.Duration {
	if s.Speed <= 0 {
		return d
	}
	return time.Duration(float64(d) / s.Speed)
}

// SourceabilityConfig tunes the plant-wide sourceability computation — the
// always-on read that tells every process which styles it can change over to.
type SourceabilityConfig struct {
	// EnableAtRisk lets a satisfiable-but-projected-empty style report YELLOW.
	// Off, the plant sees green and red only. The at-risk tier is always
	// COMPUTED; this only controls whether it surfaces as a status.
	//
	// It ships false: the consumption-rate window is not yet validated on plant
	// data.
	EnableAtRisk bool `yaml:"enable_at_risk"`
	// RateWindow is the look-back for the per-payload consumption rate that feeds
	// time-to-empty. Default 30m.
	RateWindow time.Duration `yaml:"rate_window"`
	// Horizon: a line projecting empty within this window is at risk. Default 30m.
	Horizon time.Duration `yaml:"horizon"`
}

type StagingConfig struct {
	// TTL is RETIRED. Staged bins never expire; they are released only by the
	// next claim or by a person (engine resolveNodeStaging). The key is still
	// read so an existing config file loads; a non-zero value is ignored, and
	// Core logs that once at startup.
	TTL time.Duration `yaml:"ttl"` // retired: ignored

	// SweepInterval is the reconciliation sweep's tick.
	SweepInterval time.Duration `yaml:"sweep_interval"` // default 5m
	// AutoConfirmDelivered is how long an order may sit at delivered with no
	// receipt before the sweep confirms it; an order sent with
	// SkipAutoConfirm is never confirmed this way.
	AutoConfirmDelivered time.Duration `yaml:"auto_confirm_delivered"` // 0 = disabled
	// AbandonStuck and AbandonStuckOperatorGated are retired. Core
	// cancels no waiting order on a timer: the Edge sends back the robots parked
	// at a line that has counted no part for its idle hour (shingo-edge
	// engine/idle_cancel.go), and a dead Edge's robots wait for it or for a
	// person. The keys are still read so an existing config file loads; a value
	// set is ignored, and Core logs that once at startup (sayRetiredAbandonKeys).
	AbandonStuck              time.Duration `yaml:"abandon_stuck"`                // retired: ignored
	AbandonStuckOperatorGated time.Duration `yaml:"abandon_stuck_operator_gated"` // retired: ignored
}

type DatabaseConfig struct {
	Postgres PostgresConfig `yaml:"postgres"`
}

type PostgresConfig struct {
	Host     string `yaml:"host"`     // PostgreSQL server hostname or IP
	Port     int    `yaml:"port"`     // PostgreSQL server port
	Database string `yaml:"database"` // database name
	User     string `yaml:"user"`     // database user
	Password string `yaml:"password"` // database password
	SSLMode  string `yaml:"sslmode"`  // disable, require, verify-ca or verify-full

	// The connection-pool limits store.OpenWithoutMigrate applies. Zero (the
	// shipped value) means its own fallback: 25 open, 10 idle, a 5m lifetime.
	MaxOpenConns    int           `yaml:"max_open_conns"`
	MaxIdleConns    int           `yaml:"max_idle_conns"`
	ConnMaxLifetime time.Duration `yaml:"conn_max_lifetime"`
}

// TrimWords drops the whitespace around the host, database, user, password and
// SSL mode; what is inside one stays. Load and the Config page's database
// section call it, so neither the live config nor the file a save writes holds
// any. The six characters are the ones a bare value of a connection string
// ends at: strings.TrimSpace would take a no-break space too, which can be a
// password's last character.
// PIN: TestPgxConnConfig_ALoadedWordLosesItsOuterWhitespace (store)
// PIN: TestConfigSave_ALoadedPasswordLosesItsOuterSpace (www)
func (c *PostgresConfig) TrimWords() {
	for _, w := range []*string{&c.Host, &c.Database, &c.User, &c.Password, &c.SSLMode} {
		*w = strings.Trim(*w, " \t\n\v\f\r")
	}
}

type RDSConfig struct {
	BaseURL      string        `yaml:"base_url"`      // the fleet backend's (Seer RDS) API base URL
	PollInterval time.Duration `yaml:"poll_interval"` // how often the poller reads RDS for order status changes
	Timeout      time.Duration `yaml:"timeout"`       // HTTP timeout on each RDS API call
	// FaultGrace is how long an order sits in `faulted` after RDS reports
	// FAILED before Core fails it; a robot that recovers inside the window
	// (FAILED->RUNNING) clears the deadline and the order carries on. It is the
	// outer bound of the fault policy (shingo-core/docs/configuration.md, "rds
	// fault window").
	FaultGrace time.Duration `yaml:"fault_grace"`
	// FaultNoticeAfter is how long an order must have been faulted before the
	// floor is told the word "fault": below it the order reads REPLANNING, at or
	// above it FAULT with the fleet's reason. It must be greater than zero and
	// less than FaultGrace (RDSConfig.Validate).
	//
	// It is the one number that changes what an operator is told, hence config;
	// why its shipped value is a minute is in configuration.md, "rds fault
	// window".
	FaultNoticeAfter time.Duration `yaml:"fault_notice_after"`
	// StrandedSweepWindow is how recently a `_TRANSIT` bin's order must have
	// ended for the reconciliation sweep to infer where that bin was set down.
	//
	// It bounds three intervals (engine.terminalWithin, engine.pickupAt,
	// engine.freezeDrop), each "telemetry stops describing a bin this long after
	// the fact": the inference reads the robot's current telemetry, so a bin
	// older than the window is left as an anomaly for an operator rather than
	// placed where the robot now stands (shingo-core/docs/configuration.md,
	// "rds.stranded_sweep_window").
	StrandedSweepWindow time.Duration `yaml:"stranded_sweep_window"`
}

// Validate reports a fault-window configuration that cannot do its job.
//
// Reported, not fatal: the caller (Load) falls back to the shipped default for
// the offending field rather than refusing to boot, since a number that decides
// what wording an operator sees should not stop a core from starting (as with
// DisplayConfig.Validate, and the fault_grace form field's zero guard in
// www/config_sections.go).
func (r RDSConfig) Validate() error {
	if r.FaultNoticeAfter <= 0 {
		return fmt.Errorf("rds: fault_notice_after (%s) must be greater than zero — "+
			"at zero every replan is announced as a fault", r.FaultNoticeAfter)
	}
	if r.FaultGrace > 0 && r.FaultNoticeAfter >= r.FaultGrace {
		return fmt.Errorf("rds: fault_notice_after (%s) must be strictly less than fault_grace (%s) — "+
			"at or above it the notice could never fire, because the order is failed by then",
			r.FaultNoticeAfter, r.FaultGrace)
	}
	return nil
}

type WebConfig struct {
	Host string `yaml:"host"` // web server listen address
	Port int    `yaml:"port"` // web server port
	// SessionSecret signs the login session cookie. Nothing generates it: the
	// shipped value is a fixed placeholder literal, and an empty value falls
	// back to a second literal in www (newSessionStore). Set it on every
	// deployment.
	SessionSecret string `yaml:"session_secret"`
}

type MessagingConfig struct {
	Kafka               KafkaConfig   `yaml:"kafka"`
	OrdersTopic         string        `yaml:"orders_topic"`          // the topic edges publish to Core on
	DispatchTopic       string        `yaml:"dispatch_topic"`        // the topic Core publishes to edges on
	EphemeralTopic      string        `yaml:"ephemeral_topic"`       // the short-lived, lossy topic the live robot feed rides (protocol/ephemeral.go): Core creates it with 60 s retention and verifies it before naming it to edges; empty turns the feed off
	OutboxDrainInterval time.Duration `yaml:"outbox_drain_interval"` // how often the outbox drainer publishes pending messages
	StationID           string        `yaml:"station_id"`            // this Core's station identity on the wire
	SigningKey          string        `yaml:"signing_key"`           // optional HMAC-SHA256 shared secret for envelope signing
	// StaleEdgeThreshold is how long an edge can go without a heartbeat
	// before core marks it stale and announces it. It is also the horizon
	// the demand reconciler reads to decide whether a station's silence is
	// evidence about anything — one number for one question.
	// Zero falls back to the 15 minute default. Tune down for faster
	// reaction to edge failures at the cost of more false positives on
	// flaky links; tune up if edges routinely pause longer than 15 min.
	StaleEdgeThreshold time.Duration `yaml:"stale_edge_threshold"`
}

type KafkaConfig struct {
	Brokers []string `yaml:"brokers"`  // Kafka broker addresses, host:port
	GroupID string   `yaml:"group_id"` // Kafka consumer group Core joins
	// DialTimeout bounds the per-broker reachability probe in Connect.
	// Zero means the 5s production default. A config that names unreachable
	// brokers pays this per broker, serially — which is why it is a knob at
	// all: the config-save handler reconfigures messaging inline, and a test
	// (or a plant) saving broker names that don't resolve would hold the
	// handler for 5s × brokers.
	DialTimeout time.Duration `yaml:"dial_timeout"`
}

// DialTimeoutOr returns the effective broker-probe timeout: the configured
// value, or the 5s production default when zero.
func (k KafkaConfig) DialTimeoutOr() time.Duration {
	if k.DialTimeout > 0 {
		return k.DialTimeout
	}
	return 5 * time.Second
}

// RobotConfidenceConfig tunes the localization-confidence collector, which
// samples SEER's rbk_report.confidence off Core's existing 2-second robot poll
// and adds no load on RDS. Nothing else keeps a history of the figure (no
// column in the RDS database, no history endpoint), so a day not collected is
// lost; the table's shape is its migration's, and these knobs decide how much
// is kept. Retention is the reversible dial (daily partitions: a config edit
// and the next drop run). If volume forces a cut, cut days, not samples:
// down-sampling the healthy readings breaks p05 and the location baseline,
// where fewer days gives correct numbers over a shorter period.
type RobotConfidenceConfig struct {
	// Enabled false skips the write path ENTIRELY rather than writing and
	// discarding — the kill switch if a plant sees any load surprise.
	Enabled bool `yaml:"enabled"`

	// RawRetentionDays is how long full-resolution samples are kept. Two
	// weeks is the shortest window that can answer "is this new?" from raw
	// data; seven days gives one week and nothing to compare it against.
	RawRetentionDays int `yaml:"raw_retention_days"`

	// LowConfidenceThreshold is both the double-write cut for the forensic
	// trail and clause 3 of the write rule.
	LowConfidenceThreshold float64 `yaml:"low_confidence_threshold"`

	// LowConfidenceRetentionDays keeps the low trail far longer than raw:
	// the row count is tiny and it is what an incident review reads.
	LowConfidenceRetentionDays int `yaml:"low_confidence_retention_days"`

	// DeadBandMetres and DeadBandConfidence are clauses 1 and 2 of the write
	// rule — how far a robot must move, or how much the number must change,
	// since the last STORED sample.
	DeadBandMetres     float64 `yaml:"dead_band_metres"`
	DeadBandConfidence float64 `yaml:"dead_band_confidence"`

	// The three rate limits on the clauses that fire while a robot is
	// stationary. Without them a robot sitting in a bad state would store a
	// row every poll.
	LowInterval    time.Duration `yaml:"low_interval"`    // clause 3
	StuckInterval  time.Duration `yaml:"stuck_interval"`  // clause 4
	FailedInterval time.Duration `yaml:"failed_interval"` // clause 5

	// SnapToleranceMetres is how far a sample may sit from a path segment and
	// still be attributed to it by the nightly roll-up. A curved segment is
	// measured along its curve, from the handles scene_edges stores
	// (robotconfidence.LoadSegments). Read-time only: changing it re-bins
	// future roll-ups and never touches a stored sample.
	SnapToleranceMetres float64 `yaml:"snap_tolerance_metres"`

	// BaselineDays is the trailing window the per-segment fleet median is
	// computed over. It must not be same-day: against a same-day baseline a
	// plant-wide degradation moves the median with it and the event vanishes.
	BaselineDays int `yaml:"baseline_days"`
}

func Defaults() *Config {
	return &Config{
		Database: DatabaseConfig{
			Postgres: PostgresConfig{
				Host:     "localhost",
				Port:     5432,
				Database: "shingocore",
				User:     "shingocore",
				Password: "",
				SSLMode:  "disable",
			},
		},
		RDS: RDSConfig{
			BaseURL:             "http://192.168.1.100:8088",
			PollInterval:        5 * time.Second,
			Timeout:             10 * time.Second,
			FaultGrace:          45 * time.Minute,
			FaultNoticeAfter:    defaultFaultNoticeAfter,
			StrandedSweepWindow: defaultStrandedSweepWindow,
		},
		Web: WebConfig{
			Host:          "0.0.0.0",
			Port:          8083,
			SessionSecret: "change-me-in-production",
		},
		Staging: StagingConfig{
			TTL:                  0, // retired: staging never expires
			SweepInterval:        DefaultStagingSweepInterval,
			AutoConfirmDelivered: 5 * time.Minute, // auto-confirm delivered orders after 5 minutes if no receipt from Edge
		},
		Sourceability: SourceabilityConfig{
			EnableAtRisk: false, // green and red only
			RateWindow:   30 * time.Minute,
			Horizon:      30 * time.Minute,
		},
		Logging: LoggingConfig{
			StderrSubsystems: DefaultStderrSubsystems(),
		},
		Dispatch: DispatchConfig{
			Futility: FutilityConfig{
				Threshold:     20,
				Window:        60 * time.Minute,
				AlertThrottle: 15 * time.Minute,
			},
		},
		Demand: DemandConfig{
			// On by default: it only ends episodes that have already ended, and
			// shipped off, the correctness floor would be absent from every plant
			// that never edits a YAML.
			ReconcileInterval: 60 * time.Second,
			ChildlessGrace:    15 * time.Minute,
			OrphanGrace:       DefaultDemandOrphanGrace,
		},
		Messaging: MessagingConfig{
			Kafka: KafkaConfig{
				Brokers: []string{"localhost:9092"},
				GroupID: "shingocore",
			},
			OrdersTopic:         "shingo.orders",
			DispatchTopic:       "shingo.dispatch",
			EphemeralTopic:      "shingo.ephemeral",
			OutboxDrainInterval: 5 * time.Second,
			StationID:           "core",
			StaleEdgeThreshold:  15 * time.Minute,
		},
		Notifications: NotificationsConfig{
			Enabled:         false,
			SMTPHost:        "localhost",
			SMTPPort:        587,
			SMTPTLS:         true,
			ThrottleMinutes: 15,
		},
		Sim: SimConfig{
			// Enabled false by default; Seed 0 = derive+log. Sane sim timings so a
			// dev YAML can flip enabled:true without specifying every knob.
			TransitTime: 5 * time.Second,
			JitterPct:   0.2,
		},
		// ON by default. The collector taps a poll Core already makes, so it
		// adds no vendor load, and the data it gathers cannot be recovered
		// later — shipping it opt-out would mean the plants that never edit a
		// YAML are exactly the ones with no history when someone finally asks
		// why a robot keeps stranding in one aisle.
		RobotConfidence: RobotConfidenceConfig{
			Enabled:                    true,
			RawRetentionDays:           14,
			LowConfidenceThreshold:     0.50,
			LowConfidenceRetentionDays: 90,
			DeadBandMetres:             0.25,
			DeadBandConfidence:         0.02,
			LowInterval:                10 * time.Second,
			StuckInterval:              30 * time.Second,
			FailedInterval:             10 * time.Second,
			SnapToleranceMetres:        2.0,
			BaselineDays:               14,
		},
		// Values and the reasoning behind each of them live in provenance.go,
		// together, so that neither can be edited without the other in view.
		Display: DisplayDefaults(),
		CMS:     CMSDefaults(),

		// Empty, not "America/Chicago": the www layer owns the default and
		// logs which source resolved, so a plant running on the default is
		// told so in the journal rather than the value hiding here.
		Timezone: "",
	}
}

// Load reads the YAML file at path over Defaults(), so a key the file omits
// keeps its shipped value, and a missing file is the defaults. It trims the
// database words (PostgresConfig.TrimWords), repairs a fault window that cannot
// work, with a log line, and a stranded-sweep window at or below zero, and
// refuses a CMS block that cannot post (CMSConfig.Validate).
func Load(path string) (*Config, error) {
	cfg := Defaults()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return nil, err
	}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, err
	}
	cfg.Database.Postgres.TrimWords()
	// A bad fault window degrades to a working one rather than killing the boot.
	// See RDSConfig.Validate for why this is reported and not fatal.
	if err := cfg.RDS.Validate(); err != nil {
		fallback := defaultFaultNoticeAfter
		if cfg.RDS.FaultGrace > 0 && fallback >= cfg.RDS.FaultGrace {
			// A grace window shorter than the default notice. The notice still
			// has to fit inside it or it can never fire, so it takes half the
			// window — the replan/fault distinction survives at any grace.
			fallback = cfg.RDS.FaultGrace / 2
		}
		log.Printf("config: %v — using fault_notice_after=%s", err, fallback)
		cfg.RDS.FaultNoticeAfter = fallback
	}
	// A window written as 0 would read as "sweep nothing", silently turning the
	// backstop off, so it takes the shipped window. Not in RDSConfig.Validate:
	// that reports one error, which the fallback above repairs as the fault
	// window.
	if cfg.RDS.StrandedSweepWindow <= 0 {
		cfg.RDS.StrandedSweepWindow = defaultStrandedSweepWindow
	}
	// Fatal, unlike the RDS validation above (CMSConfig.Validate says why).
	if err := cfg.CMS.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) Save(path string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	data, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}

// Clone returns a deep copy of the config, taken under the read lock. It is
// written in Go, field by field, and NOT as a yaml round-trip: a field tagged
// `yaml:"-"` would not survive one. Every top-level field is listed here
// (ReplaceFrom walks the struct by reflection and has no list);
// TestConfigCloneAndReplaceCoverEveryField sets every field by reflection and
// fails if either drops one, so a field added later cannot be silently lost by
// the config page's save.
//
// The copy has its own zero mutex; the source's is never copied.
func (c *Config) Clone() *Config {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := &Config{
		Database:        c.Database,
		RDS:             c.RDS,
		Web:             c.Web,
		Messaging:       c.Messaging,
		Staging:         c.Staging,
		FireAlarm:       c.FireAlarm,
		Notifications:   c.Notifications,
		Sim:             c.Sim,
		Sourceability:   c.Sourceability,
		Logging:         c.Logging,
		Dispatch:        c.Dispatch,
		Demand:          c.Demand,
		RobotConfidence: c.RobotConfidence,
		CMS:             c.CMS,
		Display:         c.Display,
		Timezone:        c.Timezone,
	}
	// The three slices are the only reference fields: copy their backing
	// arrays so an edit to the clone never reaches the original.
	out.Logging.StderrSubsystems = cloneStrings(c.Logging.StderrSubsystems)
	out.Messaging.Kafka.Brokers = cloneStrings(c.Messaging.Kafka.Brokers)
	out.Notifications.Recipients = cloneStrings(c.Notifications.Recipients)
	return out
}

// ReplaceFrom assigns every field of src into c under c's write lock: how a
// saved draft becomes the live config. Not `*c = *src` (it would overwrite c's
// mutex) and not a new pointer (subsystems hold pointers into the live struct,
// the messaging client &cfg.Messaging). src must not be in use elsewhere: its
// slices are taken, not copied.
//
// Only a leaf that differs is written: background loops read the live config
// without the lock (the claim sweep reads Staging, the demand reconciler
// Demand), and a save that rewrote every field would race them on values it
// did not change. It walks the struct by reflection, so no field is left out.
// PIN: TestConfigCloneAndReplaceCoverEveryField
func (c *Config) ReplaceFrom(src *Config) {
	c.mu.Lock()
	defer c.mu.Unlock()
	assignChanged(reflect.ValueOf(c).Elem(), reflect.ValueOf(src).Elem())
}

// assignChanged writes src's exported leaves into dst where they differ,
// recursing into plain structs (a struct with unexported fields, such as
// time.Time, is a leaf).
func assignChanged(dst, src reflect.Value) {
	t := dst.Type()
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		d, s := dst.Field(i), src.Field(i)
		if f.Type.Kind() == reflect.Struct && allExported(f.Type) {
			assignChanged(d, s)
			continue
		}
		if !reflect.DeepEqual(d.Interface(), s.Interface()) {
			d.Set(s)
		}
	}
}

func allExported(t reflect.Type) bool {
	for field := range t.Fields() {
		if !field.IsExported() {
			return false
		}
	}
	return true
}

func cloneStrings(s []string) []string {
	if s == nil {
		return nil
	}
	return append([]string(nil), s...)
}

func (c *Config) Lock()   { c.mu.Lock() }
func (c *Config) Unlock() { c.mu.Unlock() }

// TryLock attempts to acquire the write lock without blocking, reporting
// whether it succeeded. Companion to Lock/Unlock; lets callers assert the lock
// is free without risking a hang on a deadlock.
func (c *Config) TryLock() bool { return c.mu.TryLock() }

// CMSConfig is the middleware inventory-ledger integration.
//
// Configuration is the gate: an empty BaseURL means the subsystem does not
// run. There is no separate enable flag, since a flag and an endpoint can
// disagree and then two things have to be right for one behaviour.
type CMSConfig struct {
	// BaseURL is the middleware's inventory_transactions endpoint. Empty
	// disables the whole subsystem.
	BaseURL string `yaml:"base_url"`
	// AccessKey and SecretKey go in the site-local yaml, never the repo.
	// They are never logged, never in an error, and String() renders them as
	// <set>/<empty>.
	AccessKey string `yaml:"access_key"`
	SecretKey string `yaml:"secret_key"`

	Timeout      time.Duration `yaml:"timeout"`       // HTTP timeout on each call to the middleware
	PollInterval time.Duration `yaml:"poll_interval"` // the poster's backstop tick, and the base of its retry backoff
	MaxAttempts  int           `yaml:"max_attempts"`  // retryable send failures before a posting is failed
	// SettleWindow is how long an inflight posting is left alone before the
	// reconciler asks the middleware about it. A POST that succeeded may not
	// be queryable for a moment afterwards, and asking too early gets "no such
	// transaction" about something that is about to exist — an answer that
	// would requeue a posting that already landed.
	SettleWindow time.Duration `yaml:"settle_window"`
	// MaxRequeues bounds how many times the reconciler may return one posting
	// to the send queue before giving up on it.
	//
	// It is separate from MaxAttempts because it counts a different event: an
	// attempt is a send that failed; a requeue is the middleware saying it does
	// not hold a transaction we thought it might, which puts the row back with
	// its attempt budget intact. That is right for one bad round trip, and
	// without this ceiling a loop if the same 5xx repeats.
	MaxRequeues int `yaml:"max_requeues"`
	// HealthWindow is how far back a REJECTED or FAILED posting still counts
	// toward the diagnostics verdict.
	//
	// Those two statuses are permanent marks on a row, so without a window one
	// refusal would hold the verdict at "attention" for good, and a health
	// surface that cannot return to green stops being read. Rows outside the
	// window are still counted on the page and named in the healthy sentence;
	// they stop being the verdict.
	HealthWindow time.Duration `yaml:"health_window"`

	// The vocabulary CMS expects on every posted row, department and operation
	// included, each a config edit rather than a code change. The shipped values
	// are placeholders.
	ReasonCode    string `yaml:"reason_code"`
	IncreaseType  string `yaml:"increase_type"`
	DecreaseType  string `yaml:"decrease_type"`
	UnitOfMeasure string `yaml:"unit_of_measure"`
	UserID        string `yaml:"user_id"`
	// Blank in the vendor's sample. Declared so a value is a yaml edit.
	Department string `yaml:"department"`
	Operation  string `yaml:"operation"`

	// Bin is the CMS bin code this site's rows carry — master data CMS owns,
	// not anything shingo can derive. See wire.Config.Bin. Empty ships an empty
	// Bin, which the middleware refuses.
	Bin string `yaml:"bin"`

	// InsecureSkipVerify disables TLS certificate verification on the calls to
	// the middleware: false by default, opt-in per site in the site-local yaml,
	// for a middleware whose certificate an internal CA issued that a Linux core
	// box does not trust.
	//
	// It costs the one proof that the host answering is the middleware, while
	// every request carries access_key and secret_key in its headers; adding the
	// CA's root to the box's trust store (update-ca-certificates) keeps
	// verification. It is per site so that a site that never sets it verifies.
	InsecureSkipVerify bool `yaml:"insecure_skip_verify"`
}

// DefaultCMSHealthWindow lives here rather than in a subsystem because no
// subsystem owns it: the window is a property of the diagnostics verdict, which
// is assembled in service/ from config. See CMSConfig.HealthWindow.
const DefaultCMSHealthWindow = 24 * time.Hour

// CMSDefaults returns the shipped CMS configuration: disabled, with the
// vocabulary and timings pre-filled so a site turns the integration on by
// supplying a URL and two keys.
func CMSDefaults() CMSConfig {
	return CMSConfig{
		BaseURL:       "",
		Timeout:       client.DefaultTimeout,
		PollInterval:  poster.DefaultPollInterval,
		MaxAttempts:   poster.DefaultMaxAttempts,
		SettleWindow:  poster.DefaultSettleWindow,
		MaxRequeues:   poster.DefaultMaxRequeues,
		HealthWindow:  DefaultCMSHealthWindow,
		ReasonCode:    "TEST-AMR",
		IncreaseType:  "I",
		DecreaseType:  "D",
		UnitOfMeasure: "EA",
		UserID:        "SHINGO",
	}
}

// Enabled reports whether the CMS subsystem should run.
func (c CMSConfig) Enabled() bool { return c.BaseURL != "" }

// Client maps this block onto the client's config; Poster and Wire, below, map
// the other two structs the subsystem takes. The mapping lives beside the
// fields it maps, so a field added here and not mapped fails a test rather than
// running on a zero value nobody chose.
// PIN: TestCMSConfig_MappersCarryEveryField
func (c CMSConfig) Client() client.Config {
	return client.Config{
		BaseURL:            c.BaseURL,
		AccessKey:          c.AccessKey,
		SecretKey:          c.SecretKey,
		Timeout:            c.Timeout,
		InsecureSkipVerify: c.InsecureSkipVerify,
	}
}

func (c CMSConfig) Poster() poster.Config {
	return poster.Config{
		PollInterval: c.PollInterval,
		MaxAttempts:  c.MaxAttempts,
		SettleWindow: c.SettleWindow,
		MaxRequeues:  c.MaxRequeues,
		Wire:         c.Wire(),
	}
}

func (c CMSConfig) Wire() wire.Config {
	return wire.Config{
		ReasonCode:    c.ReasonCode,
		IncreaseType:  c.IncreaseType,
		DecreaseType:  c.DecreaseType,
		UnitOfMeasure: c.UnitOfMeasure,
		UserID:        c.UserID,
		Department:    c.Department,
		Operation:     c.Operation,
		Bin:           c.Bin,
	}
}

// Validate refuses a configuration that would start the integration without
// the credentials to use it or with a base_url lacking a scheme and host, and
// fills zero durations from the defaults. An empty BaseURL is not an error: it
// is how a site says it does not use CMS.
//
// It is fatal, unlike RDSConfig.Validate: this decides whether an inventory
// ledger hears about the plant's stock, and a core started with a URL and no
// keys would post nothing, record the failures unwatched and look healthy.
func (c *CMSConfig) Validate() error {
	// Every fallback here reads the SAME constant CMSDefaults does, and the
	// subsystems' own zero-value fallbacks read it too. A default spelled in
	// more than one place is a value somebody retunes in one of them.
	if c.Timeout <= 0 {
		c.Timeout = client.DefaultTimeout
	}
	if c.PollInterval <= 0 {
		c.PollInterval = poster.DefaultPollInterval
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = poster.DefaultMaxAttempts
	}
	if c.SettleWindow <= 0 {
		c.SettleWindow = poster.DefaultSettleWindow
	}
	if c.MaxRequeues <= 0 {
		c.MaxRequeues = poster.DefaultMaxRequeues
	}
	if c.HealthWindow <= 0 {
		c.HealthWindow = DefaultCMSHealthWindow
	}
	if !c.Enabled() {
		return nil
	}
	// Parsed here, where the failure is cheap: a base_url that will not parse
	// would boot and fail inside every POST. A scheme and a host are required
	// because url.Parse accepts almost anything: "middleware.example.com" with
	// the https:// forgotten parses as a relative path.
	// PIN: TestCMSConfig_Validate_RejectsAnUnusableBaseURL
	u, err := url.Parse(c.BaseURL)
	if err != nil {
		return fmt.Errorf("cms: base_url %q does not parse: %w", c.BaseURL, err)
	}
	if u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("cms: base_url %q needs a scheme and a host (e.g. "+
			"https://middleware.example.com/api/inventory_transactions)", c.BaseURL)
	}
	if c.AccessKey == "" || c.SecretKey == "" {
		return fmt.Errorf("cms: base_url is set (%s) but access_key or secret_key is empty — "+
			"the integration would accept every movement and post none of them", c.BaseURL)
	}
	return nil
}

// String renders the config with the keys redacted.
//
// It exists so that a `%v` or `%+v` of a Config — a debug print, a panic dump,
// a log line written in a hurry — cannot spill the credentials. Go picks this
// up for both verbs because it satisfies fmt.Stringer.
func (c CMSConfig) String() string {
	return fmt.Sprintf("CMSConfig{base_url:%s access_key:%s secret_key:%s timeout:%s "+
		"poll_interval:%s max_attempts:%d settle_window:%s max_requeues:%d health_window:%s "+
		"reason_code:%s increase_type:%s decrease_type:%s unit_of_measure:%s user_id:%s "+
		"department:%s operation:%s bin:%s insecure_skip_verify:%t}",
		c.BaseURL, redacted(c.AccessKey), redacted(c.SecretKey), c.Timeout,
		c.PollInterval, c.MaxAttempts, c.SettleWindow, c.MaxRequeues, c.HealthWindow,
		c.ReasonCode, c.IncreaseType, c.DecreaseType, c.UnitOfMeasure, c.UserID,
		c.Department, c.Operation, c.Bin, c.InsecureSkipVerify)
}

// redacted reports whether a secret is present without saying what it is. It
// says <set> rather than a length or a prefix: both leak, and a prefix leaks
// the part an attacker would guess from.
func redacted(s string) string {
	if s == "" {
		return "<empty>"
	}
	return "<set>"
}
