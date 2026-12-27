// Package config is the Edge's configuration: the YAML file loaded over
// Defaults(), the live Config every service reads under its lock or through
// an accessor, and the save path that changes it (Clone, apply, LockSave,
// Adopt).
package config

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"reflect"
	"slices"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"time"

	"gopkg.in/yaml.v3"
	"shingo/protocol/lockcheck"
	"shingoedge/internal/lockorder"
)

// Config is the top-level application configuration.
type Config struct {
	mu lockcheck.RWMutex[lockorder.Config] `yaml:"-"`

	// saveMu is the save path's mutex (LockSave). mu guards each read and
	// write of a field; saveMu guards a whole copy → apply → validate → write
	// → swap sequence, so two writers cannot write each other's old values
	// back. It ranks before mu (lockorder.ConfigSave), so the lock guard fails
	// a take of it while mu is held.
	saveMu lockcheck.Mutex[lockorder.ConfigSave] `yaml:"-"`

	// secretMinted: Web.SessionSecret was drawn here, not read (SecretMinted).
	secretMinted bool

	// StationUID is this edge's identity: opaque, fixed once set, and the
	// value that travels as protocol.Address.Station. Empty on a first start:
	// main.ensureIdentity mints and persists a random uid, and Core holds the
	// station unclaimed until a human names it.
	//
	// Replacement hardware takes the old station's uid, by hand or with the
	// restored backup (the archive carries the config), so the station's
	// history stays attached. Nothing composes a default, and no screen sets
	// it: the Configuration page shows it as text and refuses a save that
	// carries a different one.
	// PIN: TestPinEdgeConfig_StationID
	StationUID string `yaml:"station_uid"`

	DatabasePath string        `yaml:"database_path"` // the SQLite database file
	PollRate     time.Duration `yaml:"poll_rate"`     // the PLC counter loop's poll period; read at boot

	Timezone string `yaml:"timezone"` // IANA timezone for shift/hourly bucketing (e.g. "America/Chicago")

	// SimCoreAPI is Core's address for the sim operator's oracle reads (GET
	// /api/nodes, /api/bins/by-node: engine/sim_core_oracle.go), read by sim
	// builds only. The Edge reaches Core by the ask pair and Core's feeds; it
	// has no HTTP client to Core.
	SimCoreAPI string          `yaml:"core_api"`
	WarLink    WarLinkConfig   `yaml:"warlink"`
	Web        WebConfig       `yaml:"web"`
	Messaging  MessagingConfig `yaml:"messaging"`
	Counter    CounterConfig   `yaml:"counter"`
	Backup     BackupConfig    `yaml:"backup"`
	Sim        SimConfig       `yaml:"sim"`
	Logging    LoggingConfig   `yaml:"logging"`

	Demand DemandConfig `yaml:"demand"`

	PlantClaims PlantClaimsConfig `yaml:"plant_claims"`
}

// PlantClaimsConfig tunes the plant-claims publisher (messaging/
// plant_claims_publisher.go).
type PlantClaimsConfig struct {
	// SnapshotInterval is the safety snapshot's period: the full claims set is
	// republished this often even when no edit triggered a publish, so a Core
	// that missed one converges. It runs only while Core does not quote the
	// digests back on the heartbeat ack; a Core that does is healed per process
	// on the ack instead. <= 0 uses DefaultPlantClaimsSnapshotInterval.
	SnapshotInterval time.Duration `yaml:"snapshot_interval"`
}

// Shipped defaults that a consumer outside this package also falls back to
// when its configured value is <= 0. Exported, and read by both Defaults() and
// those fallbacks, so the two cannot disagree.
const (
	DefaultPollRate                    = time.Second
	DefaultOutboxDrainInterval         = 5 * time.Second
	DefaultBackupScheduleInterval      = time.Hour
	DefaultPlantClaimsSnapshotInterval = 60 * time.Minute
)

// DemandConfig tunes demand-episode detection.
type DemandConfig struct {
	// HysteresisPercent is the recovery margin, as a percentage of the claim's
	// reorder_point: a cell episode opens when remaining UOP falls to or below
	// reorder_point and closes only once it climbs back above reorder_point +
	// margin. Unset is 10% (DefaultHysteresisPercent), floored at
	// MinHysteresisUOP; raise it if a plant reports flapping episodes.
	//
	// Without a margin, a cell at its reorder point mints an episode each time
	// a tick nudges it across. The number is a knob, not derived; a swap
	// refills a node far above it, so it governs only the oscillation case.
	HysteresisPercent *float64 `yaml:"hysteresis_percent"`

	// IdleCancelAfter is how long a line counts no part before the Edge sends
	// back the robots parked at its station waits and switches those
	// positions' auto-reorder off (engine/idle_cancel.go). <= 0 uses
	// DefaultIdleCancelAfter. A sim run shortens it in its own config to watch
	// the rule fire.
	IdleCancelAfter time.Duration `yaml:"idle_cancel_after"`
}

// DefaultIdleCancelAfter is the idle hour (DemandConfig.IdleCancelAfter).
const DefaultIdleCancelAfter = time.Hour

// IdleCancelAfter is the configured idle hour, or DefaultIdleCancelAfter.
func (c *Config) IdleCancelAfter() time.Duration {
	c.mu.RLock()
	d := c.Demand.IdleCancelAfter
	c.mu.RUnlock()
	if d <= 0 {
		return DefaultIdleCancelAfter
	}
	return d
}

// DefaultHysteresisPercent is the recovery margin as a fraction of
// reorder_point when nothing is configured. See DemandConfig.
const DefaultHysteresisPercent = 10.0

// MinHysteresisUOP is the floor on the computed margin. A reorder point of 5
// would otherwise get a margin of 0 and no hysteresis at all — which is the
// case that needs it most, since a small reorder point is crossed by ordinary
// tick noise.
const MinHysteresisUOP = 1

// HysteresisMargin returns the UOP a claim must recover ABOVE its reorder point
// before its episode closes.
func (c *Config) HysteresisMargin(reorderPoint int) int {
	c.mu.RLock()
	pct := c.Demand.HysteresisPercent
	c.mu.RUnlock()

	p := DefaultHysteresisPercent
	if pct != nil {
		p = *pct
	}
	if p < 0 || reorderPoint <= 0 {
		return MinHysteresisUOP
	}
	margin := int(float64(reorderPoint) * p / 100.0)
	if margin < MinHysteresisUOP {
		return MinHysteresisUOP
	}
	return margin
}

// WarLinkConfig defines the WarLink connection.
type WarLinkConfig struct {
	Host     string        `yaml:"host"        json:"host"`      // the WarLink service's host
	Port     int           `yaml:"port"        json:"port"`      // the WarLink service's HTTP port
	PollRate time.Duration `yaml:"poll_rate"   json:"poll_rate"` // the WarLink poll period (<= 0: 2s)
	Enabled  bool          `yaml:"enabled"     json:"enabled"`   // false: the WarLink poller does not run
	Mode     string        `yaml:"mode"        json:"mode"`      // "sse" (default) or "poll"
}

// WebConfig defines the web server settings.
type WebConfig struct {
	Host string `yaml:"host"` // web server listen address
	Port int    `yaml:"port"` // web server port
	// SessionSecret signs the login session cookie. An unset one is generated
	// at random (Defaults, Load), and the next Config.Save writes it down.
	//
	// snapshot:"secret" keeps this out of the defaults rendering. It is
	// GENERATED per Defaults() call, so rendering it would both leak a
	// credential into git and make the snapshot differ from itself every run.
	SessionSecret string `yaml:"session_secret" snapshot:"secret"`

	// AutoConfirm makes the orders this station mints confirm their own
	// delivery: OR'ed with each claim's own auto_confirm wherever the Edge
	// mints an order.
	AutoConfirm bool `yaml:"auto_confirm"`
}

// MessagingConfig defines the messaging backend.
type MessagingConfig struct {
	Kafka               KafkaConfig   `yaml:"kafka"`
	DispatchTopic       string        `yaml:"dispatch_topic"`        // the topic Core publishes to edges on
	OrdersTopic         string        `yaml:"orders_topic"`          // the topic this edge publishes to Core on
	EphemeralTopic      string        `yaml:"ephemeral_topic"`       // the live robot feed's short-lived topic (protocol/ephemeral.go): used only while Core names this same topic; empty turns the feed off on this edge
	OutboxDrainInterval time.Duration `yaml:"outbox_drain_interval"` // how often the outbox drainer publishes pending messages
	SigningKey          string        `yaml:"signing_key"`           // optional HMAC-SHA256 shared secret for envelope signing
}

// KafkaConfig defines Kafka broker settings.
type KafkaConfig struct {
	Brokers []string `yaml:"brokers"` // Kafka broker addresses, host:port

	// GroupID is the consumer group this edge joins, set at boot from
	// KafkaGroupID and runtime-only: `yaml:"-"` keeps a save from writing it
	// and a file from loading one, so nothing overrides the derivation. A
	// group_id key a file still carries is read by nothing.
	// PIN: TestKafkaGroupID_IsDerivedAndNeverSaved
	GroupID string `yaml:"-"`

	// SessionTimeout is how long the broker keeps this edge in its group
	// after its heartbeats stop: what a restart after a crash waits out
	// before Core's replies are read (about 30 s at kafka-go's default).
	// 0 is DefaultSessionTimeout, as kafka-go reads 0 as its own; Load refuses
	// any other value outside MinSessionTimeout to MaxSessionTimeout. No page
	// sets it, so a save writes back the value loaded.
	// PIN: TestLoad_TheSessionTimeoutIsInTheBrokersBand
	SessionTimeout time.Duration `yaml:"session_timeout"`
}

// DefaultSessionTimeout is KafkaConfig.SessionTimeout when the yaml names
// none. MinSessionTimeout and MaxSessionTimeout are the band a Kafka broker
// at its defaults accepts (group.min.session.timeout.ms 6000 and
// group.max.session.timeout.ms 1800000, read off the dev stack's 3.8.0
// broker): outside it the broker refuses the join, and kafka-go panics in
// NewReader on a negative value or one past MaxInt32 milliseconds.
const (
	DefaultSessionTimeout = 10 * time.Second
	MinSessionTimeout     = 6 * time.Second
	MaxSessionTimeout     = 30 * time.Minute
)

// checkSessionTimeout says, in words a person editing the yaml can act on,
// why d cannot be the session timeout; nil when it can. 0 can: it is the
// default, so a config saved from one built in code (zero) still loads.
func checkSessionTimeout(d time.Duration) error {
	if d != 0 && (d < MinSessionTimeout || d > MaxSessionTimeout) {
		return fmt.Errorf("messaging.kafka.session_timeout %s is outside %s to %s, what a Kafka broker accepts "+
			"at its defaults (group.min.session.timeout.ms, group.max.session.timeout.ms); leave it out for %s",
			d, MinSessionTimeout, MaxSessionTimeout, DefaultSessionTimeout)
	}
	return nil
}

// SessionTimeoutOr is the session timeout the group reader is built with:
// SessionTimeout when it is in the band, else DefaultSessionTimeout. Load
// refuses a value outside it but 0, so only 0 or a config built in code (a
// test's) reaches the default; it keeps such a value from panicking kafka-go
// on the read loop's rebuild, which runs outside any recover.
func (k KafkaConfig) SessionTimeoutOr() time.Duration {
	if k.SessionTimeout == 0 || checkSessionTimeout(k.SessionTimeout) != nil {
		return DefaultSessionTimeout
	}
	return k.SessionTimeout
}

// CounterConfig defines counter anomaly thresholds.
type CounterConfig struct {
	// JumpThreshold is read by plc.CalculateDelta twice: a delta above it is
	// labelled "jump", and a backward read is taken as a 16/32-bit rollover
	// only when the wrap delta is at or under it (otherwise it is a "reset").
	// The labels describe how the counter moved; every delta is counted.
	JumpThreshold int64 `yaml:"jump_threshold"`
}

// BackupConfig defines edge backup behavior and storage.
type BackupConfig struct {
	Enabled          bool          `yaml:"enabled" json:"enabled"`                     // automatic backups on the schedule below
	ScheduleInterval time.Duration `yaml:"schedule_interval" json:"schedule_interval"` // the automatic backup period

	// Retention: how many backups are kept per time bucket
	// (shingo-edge/docs/backup-restore.md, Retention).
	KeepHourly  int `yaml:"keep_hourly" json:"keep_hourly"`
	KeepDaily   int `yaml:"keep_daily" json:"keep_daily"`
	KeepWeekly  int `yaml:"keep_weekly" json:"keep_weekly"`
	KeepMonthly int `yaml:"keep_monthly" json:"keep_monthly"`

	S3 BackupS3Config `yaml:"s3" json:"s3"`
}

// BackupS3Config defines an S3-compatible storage target.
type BackupS3Config struct {
	Endpoint              string `yaml:"endpoint" json:"endpoint"`                                 // the S3-compatible endpoint URL
	Bucket                string `yaml:"bucket" json:"bucket"`                                     // the bucket archives go to
	Region                string `yaml:"region" json:"region"`                                     // the bucket's region
	AccessKey             string `yaml:"access_key" json:"access_key"`                             // S3 access key
	SecretKey             string `yaml:"secret_key" json:"secret_key"`                             // S3 secret key
	UsePathStyle          bool   `yaml:"use_path_style" json:"use_path_style"`                     // path-style bucket addressing rather than virtual-hosted
	InsecureSkipTLSVerify bool   `yaml:"insecure_skip_tls_verify" json:"insecure_skip_tls_verify"` // skip the endpoint's certificate check
}

// SimConfig configures the local-dev production/operator simulation (edge
// side). Sim code is behind //go:build sim and needs SHINGO_ALLOW_SIM=1 at
// runtime (cmd/shingoedge's simGuard); this struct carries the knobs.
type SimConfig struct {
	Enabled    bool               `yaml:"enabled"`     // the sim switch; needs a sim build and SHINGO_ALLOW_SIM=1
	Seed       int64              `yaml:"seed"`        // PRNG seed; 0 = derive from time and log it
	Speed      float64            `yaml:"speed"`       // time multiplier: 2.0 = twice as fast. Default 1.0
	MaxSpeed   float64            `yaml:"max_speed"`   // effective-speed cap; <=0 → default (clock.DefaultSimMaxSpeed, 10×). Past this the clock outruns the real choreography and the loop wedges, so requests are clamped. Must match core. Set very high to effectively uncap.
	Epoch      time.Time          `yaml:"epoch"`       // sim clock start (fast-forward origin). Zero = wall-now
	AnchorWall time.Time          `yaml:"anchor_wall"` // SHARED wall anchor for fast-forward sync: sim-now = epoch + speed×(wallNow−anchor). Set IDENTICALLY in core+edge to the run-start wall time so the two clocks stay in lockstep (no cross-process drift). Zero = per-process boot anchor (drifts).
	Calendar   SimCalendarConfig  `yaml:"calendar"`
	Processes  []SimProcessConfig `yaml:"processes"` // the fake PLC counters the fake WarLink advances
	Operators  SimOperatorsConfig `yaml:"operators"`
}

// SimCalendarConfig defines the production calendar for the sim. When enabled,
// the readiness gate also checks shift boundaries: cells do not cycle during
// breaks, between shifts, or on weekends.
type SimCalendarConfig struct {
	Enabled bool             `yaml:"enabled"` // default false (backward-compatible)
	Shifts  []SimShiftConfig `yaml:"shifts"`  // ordered by start time; default 3×8h
	Weekend []time.Weekday   `yaml:"weekend"` // days with no production; default [Saturday, Sunday]
}

// SimShiftConfig defines one shift in the production calendar.
type SimShiftConfig struct {
	Start string           `yaml:"start"`  // "HH:MM" 24h, e.g. "06:00"
	End   string           `yaml:"end"`    // "HH:MM" 24h, e.g. "14:00"
	Break []SimBreakConfig `yaml:"breaks"` // breaks within this shift
}

// SimBreakConfig defines a break within a shift.
type SimBreakConfig struct {
	Start string `yaml:"start"` // "HH:MM" 24h
	End   string `yaml:"end"`   // "HH:MM" 24h
}

// Scaled divides a duration by the speed multiplier. Zero or negative speed is
// treated as 1.0 (no scaling). Used to scale tick intervals, operator delays,
// transit times, etc. consistently across the sim.
func (s SimConfig) Scaled(d time.Duration) time.Duration {
	if s.Speed <= 0 {
		return d
	}
	return time.Duration(float64(d) / s.Speed)
}

// SimProcessConfig describes one fake PLC counter the fake WarLink advances.
// PLCName/TagName must exactly match a process's production counter.
//
// The line (simwarlink.Line): each tick is one load, which clicks StationTag
// (a counter on the same PLC, published beside TagName for the Edge's station
// counter to poll) and is counted on TagName LineDepth loads later. No station
// tag and depth 0 is a counter that ticks on every load. IdentityTag is the
// process's part-identity tag (the one the Edge's process reads); it is
// published from boot and is the tag a program change writes, so a process
// without one cannot take a program change.
type SimProcessConfig struct {
	PLCName      string        `yaml:"plc_name"`      // the PLC the counter is on
	TagName      string        `yaml:"tag_name"`      // the counter tag the Edge's process counts
	TickInterval time.Duration `yaml:"tick_interval"` // default 3s (applied at consumption)
	UOPPerTick   int64         `yaml:"uop_per_tick"`  // default 1 (applied at consumption)
	StationTag   string        `yaml:"station_tag"`   // "" = no station counter
	LineDepth    int           `yaml:"line_depth"`    // loads between station and counter; 0 = none
	IdentityTag  string        `yaml:"identity_tag"`  // "" = no program change
}

// SimOperatorsConfig configures the auto-operator (loader auto-LOAD, unloader
// auto-CLEAR, swap release, the scheduled changeovers), globally, not per
// node. Every field should have a reader, in simOperator: loader_auto_load in
// loaderDelay, unloader_auto_clear in unloaderDelay, swap_release in
// swapReleaseDelay, lineside_pull_percent in consumeDisposition, pair_release
// in release, release_once in pressedAtThisWait, changeovers in
// driveChangeovers, unloader_taps in unloaderTapAt. A new key names its reader
// here.
// Scar: config-sim-operator-key-without-reader
type SimOperatorsConfig struct {
	Enabled           bool          `yaml:"enabled"`             // the sim operator's switch
	LoaderAutoLoad    time.Duration `yaml:"loader_auto_load"`    // default 5s
	UnloaderAutoClear time.Duration `yaml:"unloader_auto_clear"` // default 8s
	// SwapRelease is the simulated reaction time between a swap reaching its
	// wait (status "staged") and the operator pushing Release; default 3s.
	//
	// It is a knob because the default closes the window a scenario watching
	// a held release has (docs/dev-env/sim.md, "The sim operator releases
	// everything on a timer").
	SwapRelease time.Duration `yaml:"swap_release"`
	// LinesidePullPercent is how much of a pack the consume operator pulls into
	// the lineside bucket to release a bin empty: at a release with the tracked
	// count at or under this percent of the pack (rounded up), the remainder is
	// captured to the pile and the bin goes empty; above it, a count release.
	// 0 = never (a count release always). Read by simOperator.consumeDisposition.
	//
	// The floor practice it imitates: operators pull the last few parts
	// lineside so the weld runs through the exchange.
	LinesidePullPercent int `yaml:"lineside_pull_percent"`
	// PairRelease routes a staged swap through ReleaseStagedOrders, the
	// operator's RELEASE button, instead of releasing each leg on its own
	// (ReleaseOrderWithLineside, the API door). Off by default.
	//
	// The button releases the pair, so what the pair path owns (the produce
	// paperwork's order, the deferred-sibling re-fire, the disposition split
	// across the legs) runs in the sim only with it on. It replaces the
	// per-leg release: run both and the per-leg release wins the race,
	// leaving the pair path nothing to release.
	PairRelease bool `yaml:"pair_release"`
	// ReleaseOnce stops the operator pressing RELEASE a second time for a leg
	// at a station wait it has already pressed it for. Off, the zero value,
	// the operator presses whatever the screen offers on every reconcile
	// sweep, so a release Core rolls back (invalid_state) is pressed again;
	// on, it is pressed once and left to whatever re-asks for it. Read by
	// simOperator.pressedAtThisWait.
	//
	// PIN: TestSimOperator_ReleaseOncePressesARolledBackReleaseOnce
	ReleaseOnce bool `yaml:"release_once"`
	// Changeovers are the changeovers the sim operator runs as a person at the
	// station does: when the sim clock reaches At after the operator started,
	// it presses START for Process to ToStyle, then each RELEASE the screen
	// offers, and CUTOVER once the changeover's own gate says can_complete with
	// no blockers. Read by simOperator.driveChangeovers. Empty: none.
	Changeovers []SimChangeover `yaml:"changeovers"`
	// UnloaderTaps says what the operator taps at an unloader's windows, per
	// operator station. A station not listed keeps the plain CLEAR, and leaves an
	// empty cart standing.
	//
	//	lit    the panel's lit choice (a CLEAR or PUSH AS of the assigned type);
	//	       with nothing lit, PUSH EMPTY for an empty and a plain CLEAR for a full.
	//	empty  PUSH EMPTY whatever is lit, after a plain CLEAR for a full.
	//
	// A setting here rather than a column on Core's loader row because it is
	// about the simulated person, and a production table has no business carrying
	// that. Read by simOperator.unloaderTapAt.
	UnloaderTaps []SimUnloaderTap `yaml:"unloader_taps"`
}

// SimUnloaderTap is one station's entry in SimOperatorsConfig.UnloaderTaps.
type SimUnloaderTap struct {
	Station string `yaml:"station"` // an operator station's code
	Tap     string `yaml:"tap"`     // SimTapLit or SimTapEmpty
}

// The values of SimUnloaderTap.Tap.
const (
	SimTapLit   = "lit"
	SimTapEmpty = "empty"
)

// SimChangeover is one scheduled changeover (SimOperatorsConfig.Changeovers):
// the process and the style to change it to, by name, and the sim time after
// the sim operator starts at which the operator presses START.
type SimChangeover struct {
	Process string        `yaml:"process"`  // the process, by name
	ToStyle string        `yaml:"to_style"` // the style to change it to, by name
	At      time.Duration `yaml:"at"`       // sim time after the sim operator starts
}

// LoggingConfig gates what debuglog mirrors to stderr (under systemd, the
// journal), with the key and semantics of Core's (shingo-core/config's
// LoggingConfig). The ring buffer, the browser log UI and the --log-debug file
// are not gated: a muted subsystem is still readable there; only the journal
// is quieter.
type LoggingConfig struct {
	// StderrSubsystems is the allow-list of debuglog subsystems mirrored to
	// stderr (under systemd, the journal).
	//
	// Semantics:
	//
	//   absent          — the DefaultStderrSubsystems() list below
	//   ["all"]         — mirror everything (the incident escape hatch:
	//                     restore the full firehose without a rebuild)
	//   []  or  null    — mirror nothing; ring buffer, UI and file only
	//   ["a","b"]       — mirror exactly those
	//
	// An allow-list, as on Core: a subsystem added later stays out of the
	// journal until someone opts it in, and the Edge logs the effective list
	// at boot so its absence is visible.
	StderrSubsystems []string `yaml:"stderr_subsystems"`
}

// DefaultStderrSubsystems is the allow-list applied when logging config is
// absent: every Edge subsystem except those that log per tick, per flush or
// per page (outbox, inventory_delta, kafka, station_log), which stay in the
// ring buffer, the UI and the debug file.
// PIN: TestStderrSubsystems_AbsentUsesDefaults
func DefaultStderrSubsystems() []string {
	return []string{"edge_handler", "engine", "heartbeat", "orders", "plant_claims",
		"plc", "protocol", "release"}
}

// ResolveStderrSubsystems maps the YAML into debuglog.SetStderrSubsystems'
// argument: nil for "no restriction", otherwise the explicit allow-list.
func (l LoggingConfig) ResolveStderrSubsystems() []string {
	if slices.Contains(l.StderrSubsystems, "all") {
		return nil
	}
	if l.StderrSubsystems == nil {
		// Only reachable via an explicit `stderr_subsystems:` / `null` in the
		// YAML, since Defaults() prefills the field. Reads as "none".
		return []string{}
	}
	return l.StderrSubsystems
}

// Defaults returns a Config with the shipped defaults: what Load starts from
// before any yaml is read.
func Defaults() *Config {
	return &Config{
		secretMinted: true,
		// No identity default: StationUID starts empty and main.ensureIdentity
		// mints one at first start.
		// PIN: TestLoad_TheRetiredStationIDIsNoIdentity
		DatabasePath: "shingoedge.db",
		PollRate:     DefaultPollRate,
		WarLink: WarLinkConfig{
			Host:     "localhost",
			Port:     8080,
			PollRate: 2 * time.Second,
			Enabled:  true,
			Mode:     "sse",
		},
		Web: WebConfig{
			Host:          "0.0.0.0",
			Port:          8081,
			SessionSecret: generateSecret(),
		},
		Messaging: MessagingConfig{
			DispatchTopic:       "shingo.dispatch",
			OrdersTopic:         "shingo.orders",
			EphemeralTopic:      "shingo.ephemeral",
			OutboxDrainInterval: DefaultOutboxDrainInterval,
			Kafka: KafkaConfig{
				Brokers:        []string{},
				SessionTimeout: DefaultSessionTimeout,
			},
		},
		Counter: CounterConfig{
			JumpThreshold: 1000,
		},
		Backup: BackupConfig{
			Enabled:          false,
			ScheduleInterval: DefaultBackupScheduleInterval,
			KeepHourly:       48,
			KeepDaily:        14,
			KeepWeekly:       8,
			KeepMonthly:      12,
			S3: BackupS3Config{
				Region:       "us-east-1",
				UsePathStyle: true,
			},
		},
		Sim: SimConfig{
			// Enabled false by default. Sim operator timings default here so a dev
			// YAML can enable sim without spelling out every knob; per-process
			// TickInterval/UOPPerTick default at consumption (fake WarLink).
			Operators: SimOperatorsConfig{
				LoaderAutoLoad:    5 * time.Second,
				UnloaderAutoClear: 8 * time.Second,
				SwapRelease:       3 * time.Second,
			},
		},
		Logging:     LoggingConfig{StderrSubsystems: DefaultStderrSubsystems()},
		Demand:      DemandConfig{IdleCancelAfter: DefaultIdleCancelAfter},
		PlantClaims: PlantClaimsConfig{SnapshotInterval: DefaultPlantClaimsSnapshotInterval},
	}
}

// Load reads a YAML config file. If the file doesn't exist, defaults are used.
func Load(path string) (*Config, error) {
	cfg := Defaults()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return nil, err
	}
	minted := cfg.Web.SessionSecret
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, err
	}
	// A file that names no session secret keeps the one Defaults drew, and so
	// does one that names it blank.
	if cfg.Web.SessionSecret == "" {
		cfg.Web.SessionSecret = minted
	}
	cfg.secretMinted = cfg.Web.SessionSecret == minted
	// Refused here, at boot, so no reader is ever built with it: kafka-go
	// panics on some values, on the read loop's rebuild too.
	if err := checkSessionTimeout(cfg.Messaging.Kafka.SessionTimeout); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Save writes the config to a YAML file.
func (c *Config) Save(path string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	data, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}

// SecretMinted reports whether the file this config was loaded from named no
// session secret, so Load drew one: until a Save, every login signed with it
// ends when this run does (main.saveSessionSecret).
func (c *Config) SecretMinted() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.secretMinted
}

// stationID returns the station identity without locking (for internal use):
// the uid and nothing else, "" for an edge without one. At boot
// main.ensureIdentity mints and persists a uid before anything reads this,
// and refuses to start when it cannot mint one.
func (c *Config) stationID() string {
	return c.StationUID
}

// StationID returns this edge's identity as it appears on the wire —
// protocol.Address.Station. Its value is the station uid.
func (c *Config) StationID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.stationID()
}

// AutoConfirm reports the station's auto-confirm setting under the read lock.
// The engine's loops, its event subscribers and the HTTP handlers read it on
// their own goroutines while a save may rewrite it (applyStation → Adopt), so
// they read it here, not as c.Web.AutoConfirm.
func (c *Config) AutoConfirm() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.Web.AutoConfirm
}

// WarLinkSettings returns the WarLink link's settings by value under the read
// lock. Callers hold a copy: nothing they do to it reaches the live config,
// and a save replacing it cannot race them.
func (c *Config) WarLinkSettings() WarLinkConfig {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.WarLink
}

// MessagingSettings returns the messaging settings by value under the read
// lock, for a service that wants them and must not hold a pointer into the
// live config (the Kafka client reads brokers on its reader goroutine while a
// save may replace them).
func (c *Config) MessagingSettings() MessagingConfig {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.Messaging
}

// KafkaGroupID returns this edge's Kafka consumer group, always derived from
// the station uid; nothing configured overrides it. Topics have one
// partition and a group gives it to one member, so two edges in one group
// leave one receiving no dispatch traffic while it heartbeats, registers and
// publishes with no error. A minted uid is 64 random bits (NewStationUID), so
// the group collides only when a uid is copied (a cloned SD card, a restored
// or hand-edited config).
// PIN: TestKafkaGroupID_IsDerivedAndNeverSaved
func (c *Config) KafkaGroupID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return "shingo-edge-" + c.stationID()
}

// Lock acquires the config mutex for multi-step mutations.
func (c *Config) Lock() { c.mu.Lock() }

// Unlock releases the config mutex.
func (c *Config) Unlock() { c.mu.Unlock() }

// RLock acquires the config read lock.
func (c *Config) RLock() { c.mu.RLock() }

// RUnlock releases the config read lock.
func (c *Config) RUnlock() { c.mu.RUnlock() }

// LockSave takes the save mutex. Every code path that changes the config AND
// writes it to disk holds it across the whole sequence: the config page's
// save door and adoptPlantTimezone (cmd/shingoedge). Without it a page save
// running beside an adopted timezone writes the old zone back. Take it before
// Lock/RLock, never while holding either.
func (c *Config) LockSave() { c.saveMu.Lock() }

// UnlockSave releases the save mutex.
func (c *Config) UnlockSave() { c.saveMu.Unlock() }

// Clone returns a deep copy of the config, made in Go and not through a yaml
// round trip: KafkaConfig.GroupID is `yaml:"-"`, set once at boot, and a yaml
// clone would carry it as blank into the next ReconnectKafka. Slices and
// pointers are copied, so nothing in the clone aliases the original. The
// clone has its own (zero) mutexes. Takes the read lock. A field added later
// is copied too, or a save would lose it.
// PIN: TestConfig_CloneAndAdoptCoverEveryField
func (c *Config) Clone() *Config {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := &Config{}
	out.assignFrom(c)
	out.Messaging.Kafka.Brokers = cloneSlice(c.Messaging.Kafka.Brokers)
	out.Sim.Calendar.Weekend = cloneSlice(c.Sim.Calendar.Weekend)
	if c.Sim.Calendar.Shifts != nil {
		out.Sim.Calendar.Shifts = make([]SimShiftConfig, len(c.Sim.Calendar.Shifts))
		for i, s := range c.Sim.Calendar.Shifts {
			s.Break = cloneSlice(s.Break)
			out.Sim.Calendar.Shifts[i] = s
		}
	}
	out.Sim.Processes = cloneSlice(c.Sim.Processes)
	out.Sim.Operators.Changeovers = cloneSlice(c.Sim.Operators.Changeovers)
	out.Sim.Operators.UnloaderTaps = cloneSlice(c.Sim.Operators.UnloaderTaps)
	out.Logging.StderrSubsystems = cloneSlice(c.Logging.StderrSubsystems)
	if c.Demand.HysteresisPercent != nil {
		v := *c.Demand.HysteresisPercent
		out.Demand.HysteresisPercent = &v
	}
	return out
}

// Adopt swaps a saved copy into this (the live) config, under the write lock:
// not `*c = *from` (that would overwrite the mutexes) and not a new pointer
// (the backup service holds one into the live config). from must not be used
// after; its slices and pointers are taken, not copied. It walks the struct
// by reflection, as Core's ReplaceFrom does, and writes only a leaf that
// differs, so a save's writes stay inside the fields its sections own. That
// bounds the blast radius; the safety is that every reader of a leaf a save
// can change takes c.mu through an accessor (StationID, AutoConfirm,
// WarLinkSettings, MessagingSettings) or holds a value a save handed it.
// PIN: TestConfig_CloneAndAdoptCoverEveryField, TestRace_AdoptLeavesUnchangedFieldsAlone
func (c *Config) Adopt(from *Config) {
	c.mu.Lock()
	defer c.mu.Unlock()
	assignChanged(reflect.ValueOf(c).Elem(), reflect.ValueOf(from).Elem())
}

// assignChanged writes src's exported leaves into dst where they differ,
// recursing into plain structs (a struct with unexported fields, such as
// time.Time, is a leaf, and so is every slice, map and pointer).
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
	for i := 0; i < t.NumField(); i++ {
		if !t.Field(i).IsExported() {
			return false
		}
	}
	return true
}

// assignFrom copies every exported field of from into c, for Clone (a fresh
// struct nobody else holds). A field added later is added here.
// PIN: TestConfig_CloneAndAdoptCoverEveryField
func (c *Config) assignFrom(from *Config) {
	c.StationUID = from.StationUID
	c.DatabasePath = from.DatabasePath
	c.PollRate = from.PollRate
	c.Timezone = from.Timezone
	c.SimCoreAPI = from.SimCoreAPI
	c.WarLink = from.WarLink
	c.Web = from.Web
	c.Messaging = from.Messaging
	c.Counter = from.Counter
	c.Backup = from.Backup
	c.Sim = from.Sim
	c.Logging = from.Logging
	c.Demand = from.Demand
	c.PlantClaims = from.PlantClaims
}

func cloneSlice[T any](s []T) []T {
	if s == nil {
		return nil
	}
	return append(make([]T, 0, len(s)), s...)
}

// NewInstanceID returns a random id for one run of this process: not
// persisted and derived from nothing about the box, so it separates two Pis
// flashed from one SD image, which share a hostname and a station_uid. It
// should be drawn once per run, in the composition root: a second draw
// within a run would read to Core as a lease move where nothing moved. A
// failed rand.Read yields "", which Core reads as "cannot judge" (as it does
// an empty hostname), never a constant every failing edge would share.
func NewInstanceID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}

// generateSecret returns a random 32-byte hex-encoded string for session signing.
func generateSecret() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "shingo-edge-fallback-secret"
	}
	return hex.EncodeToString(b)
}

// NewStationUID mints this edge's own identity when nobody has given it one:
// 'stn-' + 16 hex, the shape of Core's minter, so a log line, a consumer group
// or a yaml file reads the same whichever side minted it; whether a human has
// named the station lives on Core as claimed_at. 64 random bits is not
// birthday-proof and need not be: what matters is that two unconfigured edges
// should not draw the same value, and Core's unique index makes that certain.
func NewStationUID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return "stn-" + hex.EncodeToString(b)
}
