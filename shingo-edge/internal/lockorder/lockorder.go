// Package lockorder is the Edge's lock order, written once. Every Edge lock is
// declared lockcheck.Mutex[R] or lockcheck.RWMutex[R] with one of these as R. A
// goroutine may take a lock only while every lock it already holds has a lower
// rank; a test or sim build fails on a take that breaks this, and on a lock
// taken twice (protocol/lockcheck). Production builds read none of it.
//
// The outer locks, in order (each may be held while taking any below it):
//
//	ConfigSave     a config save                       config/config.go
//	Cutover        the changeover door                  engine/operator_changeover_cutover.go
//	Node           a release act's process nodes, by id   engine/release_act.go
//	Prime          a keep-staged cell, by core node     engine/operator_produce.go
//	CATIDMonitor   the style changeover monitor         engine/plc_catid_monitor.go
//	Count          the counter fence; a count's transaction begins under it (engine/count_tx.go)
//	UOPFlush, UOPBucket           the unit accumulator  uop/accumulator.go
//	PLCManager, ManagedPLC        the PLCs              plc/manager.go
//	LogShipPass    a pass of the station log's shipper  logship/
//	MessagingClient               the wire              messaging/
//	NodeLocks      the release act's node-lock map      engine/release_act.go
package lockorder

// The ranks. Cutover is outer to Node and Prime: the door's delivered-order
// pre-pass confirms orders on its own goroutine, and the completion cascade a
// confirm runs takes a cell's lock (returnUnwantedLanding). Node and Prime are
// keyed: a release act takes its nodes sorted by id and a keep-staged
// changeover its cells sorted by name, so instances of each are held together
// (Nests). Every lock ranked 100 or more should be a leaf, and a transaction
// body should take no Go lock. The statement counters (QueryCount, the sim's
// SimStatements) run inside the database driver, under whatever lock is held
// across a query, so they rank above every other app lock; the protocol
// packages' locks rank above those (protocol/lockcheck/ranks.go).
type (
	ConfigSave      struct{}
	Cutover         struct{}
	Node            struct{}
	Prime           struct{}
	CATIDMonitor    struct{}
	Count           struct{}
	UOPFlush        struct{}
	UOPBucket       struct{}
	PLCManager      struct{}
	ManagedPLC      struct{}
	LogShipPass     struct{}
	MessagingClient struct{}
	NodeLocks       struct{}

	Config          struct{}
	Backup          struct{}
	SpecChange      struct{}
	StationBins     struct{}
	CoreNodes       struct{}
	PayloadBinTypes struct{}
	SceneGraph      struct{}
	SceneGeometry   struct{}
	Feeds           struct{}
	LogShip         struct{}
	Asks            struct{}
	IntentQueue     struct{}
	RobotWatch      struct{}
	StationCurtain  struct{}
	StationTouch    struct{}
	StationView     struct{}
	RobotStream     struct{}
	SSEHub          struct{}
	QueryCount      struct{}

	SimOperator   struct{}
	SimStatements struct{}
	SimPLC        struct{}

	KeeperMarks struct{}
	EngineLoops struct{}
)

func (ConfigSave) Rank() int      { return 5 }
func (Cutover) Rank() int         { return 8 }
func (Node) Rank() int            { return 10 }
func (Prime) Rank() int           { return 20 }
func (CATIDMonitor) Rank() int    { return 30 }
func (Count) Rank() int           { return 35 }
func (UOPFlush) Rank() int        { return 36 }
func (UOPBucket) Rank() int       { return 38 }
func (PLCManager) Rank() int      { return 40 }
func (ManagedPLC) Rank() int      { return 41 }
func (LogShipPass) Rank() int     { return 44 }
func (MessagingClient) Rank() int { return 46 }
func (NodeLocks) Rank() int       { return 50 }

func (Config) Rank() int          { return 100 }
func (Backup) Rank() int          { return 101 }
func (SpecChange) Rank() int      { return 102 }
func (StationBins) Rank() int     { return 105 }
func (CoreNodes) Rank() int       { return 110 }
func (PayloadBinTypes) Rank() int { return 111 }
func (SceneGraph) Rank() int      { return 112 }
func (SceneGeometry) Rank() int   { return 113 }
func (Feeds) Rank() int           { return 120 }
func (LogShip) Rank() int         { return 121 }
func (Asks) Rank() int            { return 122 }
func (IntentQueue) Rank() int     { return 122 }
func (RobotWatch) Rank() int      { return 125 }
func (StationCurtain) Rank() int  { return 131 }
func (StationTouch) Rank() int    { return 132 }
func (StationView) Rank() int     { return 133 }
func (RobotStream) Rank() int     { return 134 }
func (SSEHub) Rank() int          { return 140 }
func (QueryCount) Rank() int      { return 990 }

func (SimOperator) Rank() int   { return 180 }
func (SimStatements) Rank() int { return 991 }
func (SimPLC) Rank() int        { return 184 }

// Rank places the keep-staged keeper's marks lock (keeperQueue), held to add,
// take or drop marks. markKeeper takes it inside a trigger's own section, and
// the keeper's worker and a changeover's let-go under a cell's lock, so it
// should rank above every lock such a caller holds.
func (KeeperMarks) Rank() int { return 186 }

// Rank places the engine's goroutine group lock (protocol/gogroup), held
// across an Add and, in Spawn, the go statement. It should rank above every
// lock a caller of spawn holds: the sim's are the highest such; QueryCount and
// SimStatements are taken inside the database driver.
func (EngineLoops) Rank() int { return 190 }

func (Node) Nests() bool  { return true }
func (Prime) Nests() bool { return true }

func (ConfigSave) Name() string      { return "config.Config.saveMu" }
func (Cutover) Name() string         { return "engine.cutoverMu" }
func (Node) Name() string            { return "engine.nodeLock(node)" }
func (Prime) Name() string           { return "engine.primeNodeLock(cell)" }
func (CATIDMonitor) Name() string    { return "engine.catidMonitor.mu" }
func (Count) Name() string           { return "engine.countMu" }
func (UOPFlush) Name() string        { return "uop.Accumulator.flushMu" }
func (UOPBucket) Name() string       { return "uop.bucketLevelEntry.mu" }
func (PLCManager) Name() string      { return "plc.Manager.mu" }
func (ManagedPLC) Name() string      { return "plc.ManagedPLC.mu" }
func (LogShipPass) Name() string     { return "logship.Shipper.passMu" }
func (MessagingClient) Name() string { return "messaging.Client.mu" }
func (NodeLocks) Name() string       { return "engine.nodeLocks.mu" }

func (Config) Name() string          { return "config.Config.mu" }
func (Backup) Name() string          { return "backup.Service.mu" }
func (SpecChange) Name() string      { return "www.specChangeMu" }
func (StationBins) Name() string     { return "service.binNodesMu" }
func (CoreNodes) Name() string       { return "engine.coreNodesMu" }
func (PayloadBinTypes) Name() string { return "engine.payloadBinTypesMu" }
func (SceneGraph) Name() string      { return "engine.sceneGraphMu" }
func (SceneGeometry) Name() string   { return "engine.sceneGeometryMu" }
func (Feeds) Name() string           { return "engine.feedBook.mu" }
func (LogShip) Name() string         { return "logship.Shipper.mu" }
func (Asks) Name() string            { return "engine.askBook.mu" }
func (IntentQueue) Name() string     { return "engine.intentQueue.mu" }
func (RobotWatch) Name() string      { return "engine.robotWatch.mu" }
func (StationCurtain) Name() string  { return "service.curtainMu" }
func (StationTouch) Name() string    { return "service.touchMu" }
func (StationView) Name() string     { return "www.stationViewGroup.mu" }
func (RobotStream) Name() string     { return "www.robotStream.mu" }
func (SSEHub) Name() string          { return "www.EventHub.mu" }
func (QueryCount) Name() string      { return "store.queryCount.mu" }

func (SimOperator) Name() string   { return "engine.simOperator.mu" }
func (SimStatements) Name() string { return "main.stmtObserver.mu" }
func (SimPLC) Name() string        { return "simwarlink.FakeClient.mu" }

func (KeeperMarks) Name() string { return "engine.keeperQueue.mu" }

func (EngineLoops) Name() string { return "engine.Engine.loops.mu" }
