# Scars

Verified against: 720454d8

The incidents behind a rule in the code that no test pins yet. This is the one record page under `docs/`
([ground rules](ground-rules.md), "Comments and scars"): an incident a test pins is told in that test's doc, and a
design fact no single test holds is on its subsystem's page.

The code keeps the rule, one line of why, and one comment line `Scar: <id>` naming the entry here. An entry is a
`### <id>` heading (lowercase words joined by hyphens, at least two, the package first) and at most six lines under
it: what happened, what the rule forbids, and either `PIN:` and the test's name, or `Owes a test:` and what that test
would assert. When a test comes to pin it, the story moves to that test's doc and the entry goes.

```

### dispatch-lane-lock-race
<what happened, what the rule forbids, and PIN: or Owes a test:, in at most six lines>
```

Guard: repolint `scars`. Every `Scar: <id>` names an entry, every entry is cited and in form.

### domain-demand-episode-stored-rollup
A private incremental UOP tally (the uopCache) drifted from the rows it
summarised until Springfield read 139 against a truth of 31. The rule forbids
persisting a rollup a query can count: DemandEpisode's Children, cost,
duration and ratio are computed at read.
Owes a test: an episode read after a new child order is stamped shows Children up by one, with no write to demand_origins.

### domain-part-catid-follows-the-part
With a part's two names kept on separate tables, cat ids were typed into a
column named part_number for two years: each table's column described what
the other held. The rule forbids a cat id anywhere but the parts row: a
manifest line points at its part (part_id) and reads the part's CATID.
Owes a test: a manifest line saved with a CATID stores it on its part, and payload_manifest has no catid column.

### testdb-docker-down-green-step
The gate's docker step ran green while Docker Desktop was still starting:
every docker test skipped, and `go test` exits 0 when every test skips. The
rule forbids a skip on a docker failure under $SHINGO_TEST_REQUIRE_DOCKER,
which the gate's docker and race steps set: the test fails instead.
Owes a test: with SHINGO_TEST_REQUIRE_DOCKER set and a docker start error, ensureServer fails t rather than skipping it.

### testdb-own-container-contention-hint
A hand-run of the whole module, one container per package, failed a different
five to eight tests on every pass, none reproducible alone, while the gate's
one shared server was clean on the same tree; it read as a code bug and cost
a hunt. A connect failure on the own-container path carries the contention hint.
Owes a test: with SHINGO_TEST_PG unset ownContainerHint names `gate.sh docker`, and with it set it is empty.

### testdb-clone-burst-sasl-timeout
Unbounded template clones on the shared server ran it out of CPU: on a 20-core
host the gate at -p 4 saw 20 to 64 `failed SASL auth: timeout` per run, and
none at -p 2 on the same commit, each reported as a nil or missing row
downstream of a database that never opened. createSlot bounds a process's clones.
Owes a test: a burst of parallel Opens in one process has at most cap(createSlot) CREATE DATABASE ... TEMPLATE in flight.

### testdb-reap-panic-failed-suite
On a Linux runner with no $XDG_RUNTIME_DIR, testcontainers' docker-host
resolution panicked inside the orphan reap, before the container start;
startContainer kept the panic as containerErr, and every test in the binary
failed on a container never tried. The reap recovers its own panic; widening
ensureServer's "docker" skip would skip the tests instead of running them.
Owes a test: a reap whose docker client panics returns, and startContainer goes on to start the container.

### soakstat-balance-made-by-node
A produce tick carries the carrier's payload code only while the carrier is
labelled, and a press ticks into an empty carrier: on one demo run 1080 of the
presses' 1170 produce ticks carried no code. fixtureBalance must not count
made by a tick's own code alone: an unlabelled tick counts for its node's most-named payload.
Owes a test: an unlabelled produce tick at a node whose labelled ticks name P counts toward P's made.

### soakstat-ledger-one-snapshot
Read as six separate statements, a ledger sample saw an order still
pre-dispatch in its orders read and the holds its hand committed a moment
later in its reservations read, and filed a coordinated pair inside its
dispatch as holds-at-rest: four false hits in one certification run. The six
reads must not leave takeLedgerSample's one read-only REPEATABLE READ transaction.
Owes a test: a commit landing between a sample's orders read and its reservations read is not seen by that sample.

### soakstat-pull-units-not-orders
Counted in orders, two healthy packed runs read ALN_006 at 77% of its pull
while it consumed 105% of the baseline's units, and simcalc's per-station
figure missed the sim by 0.3x to 2.5x (it counts swaps; the Edge makes one,
two or a pair of orders of each). measurePull must not read a station's pull,
or its baseline, from orders or from simcalc: both are its own ledger ticks.
Owes a test: stationPulls over seeded ledger ticks and orders reports the ticks' units, whatever the order count.

### soakstat-success-is-confirmed
The first draft of soakstat counted success as status `completed`, which no
order ever has, and every measure read zero against a rig that was plainly
working. The rule forbids a status spelled by hand: orderCounts reads
`confirmed`, from protocol's statuses.
Owes a test: orderCounts over one confirmed order reports completed 1.

### soakstat-phantom-entrant-source-end
Counting every executing order in a lane with no occupancy row reported five
phantom entrants that were mostly orders driving out after the exit release,
by design; a destination-end version flagged eight rows, seven of them a
pre-wait-only occupancy, also by design. checkPhantomEntrants must judge only
the source end, and only while the bin is still in the lane.
Owes a test: an order whose bin has left its source lane with no occupancy row is not reported; one whose bin is still there is.

### soakstat-pending-dig-leg-is-a-wait
A dig leg born `pending` behind its sibling waited on a demo run with no cause
on its row, and checkQueuedWithoutCause, reading the waiting statuses only,
could not see it. The rule forbids reading `pending` as never a wait: a
compound leg waiting `pending` is read beside the waiting statuses.
Owes a test: a compound leg pending five minutes with no cause is reported by checkQueuedWithoutCause.

### soakstat-stall-progress-watch
A run soakstat called clean (0 failures, 0 violations) left four orders on the
live board that had stopped moving, found by eye: every check watched an
invariant and none watched progress. checkStalledOrders must report an order
past its kind's budget with its cause, whether or not an invariant broke.
Owes a test: an order parked past its kind's budget with no broken invariant is reported STALLED with its cause.

### edge-engine-sim-consume-disposition-unshared
The sim's consume disposition sat inside releaseAsPair, reached only for
two-robot modes, so every single-robot and sequential consume node released
with a blank form; on the demo plant the carriers ended a run labelled and a
press waited for an empty that could not exist. Both release paths declare it.
Owes a test: a single_robot consume release on the per-leg path sends consumeDisposition's mode.

### edge-engine-sim-core-owned-loader-invisible
The sim operator classified nodes with the package-level loadActiveNode, which
returns no claim for a Core-owned loader window, so on the lane-stress rig a
shared loader's two windows were never LOADed and a whole part lost its supply.
It calls the Engine method, which synthesizes the claim.
Owes a test: the sim operator classifies a Core-owned loader window with no stored claim as a load.

### edge-engine-cancelled-l1-filed-its-l2
The completion chain ran its success-path handlers on every terminal status, so
at a plant a cancelled L1 retrieve_empty filed the L2 side-cycle move and evicted
the empty already parked at the loader. A cancel or a fail skips the
success-path handlers (handleNodeOrderCompleted).
Owes a test: a cancelled L1 at a loader window files no L2 and leaves the seat bound.

### edge-engine-dead-order-pointer-badge
A skipped order fell through the non-success branch with no cleanup and a
cancelled one cleared only the bin pointer, so at Springfield two nodes showed
"Order in progress" with no live order anywhere until a restart. Every
non-success terminal clears the node's order refs (ClearProcessNodeRuntimeOrderRefs).
Owes a test: a skipped and a cancelled order each leave no runtime order ref.

### edge-engine-changeover-pair-unlinked
The changeover applier once created a two-robot swap's legs without the
sibling link, so the supply bin guard could not tell the supply; at Springfield
a per-order release wiped a changeover supply's full count. The applier links
the pair (LinkOrderSiblings), log-and-continue.
Owes a test: a changeover's two-robot pair is linked by SiblingOrderID both ways.

### edge-engine-evac-to-nowhere
At Springfield a 2-Robot Swap claim had no outbound destination; its evac went
out with a dropoff to no node and never got a Core row, while its supply leg was
left unpaired and the Edge's sibling pointer said the pair was intact. A swap
with a blank outbound destination is refused at REQUEST (requireOutboundDestination).
Owes a test: REQUEST at a 2-Robot Swap claim with no outbound destination creates no order.

### edge-engine-reporting-zone-box-fallback
An unset timezone fell back to the box's own zone while the display fell back
to UTC; at Hopkinsville the box sat on Indianapolis time at a Central plant,
and three months of hourly counts were mislabelled without ever looking wrong.
An unset or invalid zone resolves to UTC, as www.resolvePlantLocation does.
Owes a test: ReportingLocation("") and ReportingLocation("Not/AZone") both return time.UTC.

### edge-engine-wiring-delivered-complex-dest
At Hopkinsville the delivered handler judged a press-index R1 leg by its
process node, the press, while the leg's bin was staged at the paired index
node, and bound an empty tote to the press. A complex order's destination is
its steps' final dropoff (deliveredAtNode), not its DeliveryNode.
Owes a test: a complex order whose DeliveryNode is the seat and whose final dropoff is elsewhere raises no delivered-not-bound alarm at the seat.

### edge-engine-outbound-stale-claim
A loader's outbound edited in Core, or a loader retired and recreated, left
the old outbound on stored claims, and with two L2 doors reading different
sources one bin's move went to the old destination and the next's to the new.
Core's loader outbound wins over the claim's (outboundDest).
Owes a test: a claim whose outbound differs from its Core loader's files the L2 and the U2 to the loader's (TestPinOutbound_RoutesToTheLoadersOutbound_AtAllThreeSites runs on the loader's own SynthClaim, so it cannot tell).

### edge-engine-l2-guard-sibling-row
The L1 confirm once looked up by the process node tapped at and missed a
shared loader's order tracked at a sibling row (told in
TestPinConfirmL1_OldestDeliveredAtTheCoreNode_WithTheSeatedCount). The L2
guard keys on the core node for the same reason: an L2 filed at a sibling row
is the slot's bin leaving (outboundMoveInFlight).
Owes a test: an outbound move tracked at a sibling process row of the same core node reads as in flight.

### engine-carrier-retire-fk-fallback
The bulk retire of empty carrier nodes is one DELETE, and one node a foreign key
pins (a cms_transactions row) failed all of it; the error was logged at debug, so
stale carrier nodes sat on the node list with nothing said. The rule: on a bulk
failure, retire node by node (retireEmptyCarrierNodes) and log the error.
Owes a test: an empty carrier node pinned by a cms_transactions row beside a second empty one; the second is retired and the error logged.

### engine-eviction-audits-the-victim
An eviction left no trace on the bin it displaced: EvictStaleGhostBinsTx moves the
row with a raw UPDATE and emitted nothing, so the evicted bin's journal ended at
an order from the night before and two reconstructions of that night were misled.
The rule: every evicted bin gets an "evicted" audit row (noteEvictedGhosts).
Owes a test: an arrival that evicts a stale bin writes an "evicted" audit row on the evicted bin's own history.

### www-wait-clock-not-updated-at
The orders board's wait clock starts at the history row of the order's current status, never orders.updated_at.
updated_at means touched: the dispatch retry loop touches an order that re-parks every tick, so its clock restarts
each pass (reconciliation's stuck detector showed one order sixteen minutes "active" while nothing happened, and
moved to the history row). Owes a test: TestOrdersPage_AWaitCarriesItsOwnClock asserting data-since is the
backdated episode row, not now.

### www-modal-ended-wait-reason
The order modal must not print a queue_reason whose wait has ended. Before the store cleared it on a move, SPR order
6903 read "Waiting for partner robot" for half an hour after its release, mid-unload. apiGetOrderEnriched blanks
QueueReason unless orderIsWaiting. Owes a test: an in_transit order carrying a reason reads back from
/api/orders/enriched with no queue_reason.

### www-manual-batch-count
A batch manual order answers with the orders that exist and are not terminal, never the number asked for. The
count once echoed the request, so a batch where every envelope failed answered 200 "20 orders created".
Owes a test: a batch whose every request intake refuses answers non-2xx, and a partial batch reports what exists.

### www-manual-order-read-back
A manual order's 2xx means an order exists and is on its way. The read-back once answered both outcomes, so a
rejected order came back 200 with {"status":"failed"} and the screen printed "Order #14 created (failed)".
Owes a test: a manual order intake ends synchronously answers non-2xx with its error detail.

### www-stations-no-composed-ids
/api/stations offers each registered Edge's station id and never a composed station.line id. It once emitted
e.StationID + "." + line id, which at Springfield produced 'plant-a.line-1.line-1': a picker option no order's
requester can match, so choosing it scoped a board to nothing. Owes a test: a registered Edge with a line id yields
exactly its station id in /api/stations.

### www-cancel-from-predicates
Whether a cancel control renders is derived from dispatch.IsPostDelivery and protocol.IsTerminal, never a
hand-listed status set. The hand lists drifted from the engine: the list view missed "skipped" (a dead Cancel button
on every skipped row) and the detail view left Terminate up for delivered and confirmed. Owes a test:
canCancelStatus is false for every status in protocol.AllStatuses that is terminal or post-delivery, true otherwise.

### www-load-explicit-zero
The load door's uop_override is a pointer so an explicit zero survives: absent means the template's capacity,
present (zero included) is the operator's declared count. An int with zero as "absent" once forced every
"labeled but empty" load at Hopkinsville to full capacity. Owes a test: a load with uop_override 0 leaves the bin's
uop_remaining at 0.

### www-sourceability-history-persisted
The sourceability monitor's verdict changes are persisted (apiSourceabilityEvents reads them), not only computed.
The monitor computed the diff every two minutes and wrote nothing down, so a zero-stock condition at a plant was
known continuously and recorded nowhere. Owes a test: a verdict that flips and recovers leaves two events
readable through SourceabilityEvents.

### www-delete-forms-unconfirmed
Each Core page once registered confirmDeleteForm itself and most did not, so the payload and bin-type delete forms
submitted with no confirmation. The rule forbids a page-by-page registration: app.js registers the submit gates on
document.body for every admin page. Owes a test: a page that loads app.js and registers no handler of its own asks to
confirm before a data-action-submit="confirmDeleteForm" form submits.

### www-board-pointer-capture
The robots page's localization board captured the pointer on its SVG to pan, so every pointerup targeted the SVG and
a click on a lane selected nothing. The rule forbids setPointerCapture on the board: it pans on mousedown and window
mousemove/mouseup, as dashboard-map.js does. Owes a test: a click on a lane after a pan selects it (createBoard over
a recording SVG, as localization-board.test.js mounts it).

### www-bin-label-node-collision
At Hopkinsville a batch of 94 carriers was created with a prefix typed from the node list (ALN_017...), labels that
looked like a carrier fleet on the form and like node names everywhere else. The rule forbids a carrier label that is
an existing node's name: bins.js confirmBinCreate refuses the batch on the page, which is the one place that checks.
Owes a test: confirmBinCreate with a generated label equal to a PAGE_NODES name does not submit the form.

### www-node-station-picker-registry-id
The node pop-up's station picker fed raw edge rows into a list that speaks {id, label}, so it saved each Edge's
numeric registry id into node_stations, which stores station_uid strings. The rule forbids a raw row in the
pickers: nodes-detail.js pageList normalises each list at the source (an edge's id is its station_uid). Owes a test:
the node pop-up, saving a station pick, posts the Edge's station_uid.

### store-occupied-lane-leaves-the-parking-pool
In a closing sim run the four-slot lane LS_C4 came out X X . X: the release-time resolver offered
a slot in a lane a robot was driving into, was refused (lane-occupied), and walked on to the next
slot shallower in the same lane, burying the one it skipped. The dig's parking walk drops occupied
lanes (store.LanesOccupiedInGroup) and moves to a different lane.
Owes a test: a dispatch docker test whose only free slots are in a lane with a presence row; the
walk should park in another lane or wait, not shallower in the occupied one.

### store-burial-set-reachable-only
The first dig-side burial set protected any claimed bin, so a lane whose own dig was running (its
target claimed and still buried) lost every slot in front of the target. SlotsBlockedByHardClaims
protects only a reachable bin (helpers.ReachableSQL); the cross-flow race test that caught it now
refuses that lane by right of way first, so dropping the term leaves every suite green.
Owes a test: a store docker test of SlotsBlockedByHardClaims over a lane with a claimed buried
target; the slots in front of it should stay out of the set.

### store-burial-shadow-one-clock
The burial shadow compared a reservation's database-default (wall) stamp with app-clock columns:
demo.yaml sim runs filed BYPASS=10 and BYPASS=7 false guard bypasses, and held_for printed 7355h
for an eight-second hold, then 0s on every hard-claim line. SpokenForBin.HeldSince and HeldFor read
app-clock stamps against the caller's now.
Owes a test: SpokenForBinsBehind under a clock far from wall time should report held_for within
the hold's real age, for both the reservation arm and the claim arm.

### dispatch-held-bin-asks-reachability
A held-bin order reuses a bin claimed on an earlier tick and never calls the finder, so a store could bury it in
between and nothing looked; refusing then had no releaser, so the skip stayed blanket. skipsForEntry must not give
EntryHeldBin the fresh-bin caller's reachability skip.
Owes a test: skipsForEntry(EntryHeldBin).reachability is false while skipsForEntry(EntryFreshBin)'s is true.

### dispatch-swap-partner-finished
A swap survivor stood `staged` under a bare station-wait for the rest of a run while its partner had confirmed a
minute earlier, holding its robot, and investigation looked for a fence that was refusing it. The rule: a station
wait whose swap partner has completed carries swap-partner-finished (lane_floor.go), not station-wait.
Owes a test: a station-wait dweller whose partner is terminal-complete is recorded under swap-partner-finished.

### dispatch-gate-release-failed-blank-row
On the lane-stress rig two gate dwellers sat 13 to 16 minutes with a blank queue_cause: the classifier admitted them,
the release failed, and the arm wrote nothing after clearing the cause on entry. The rule: an admitted dweller whose
release fails carries gate-release-failed.
Owes a test: a gate release that fails after admission leaves gate-release-failed on the row.

### dispatch-demand-holds-parking
A source hold on a sibling lane made DigParkingHeldError say "lane LS_SIB is held by dig 2", naming an excavation
that did not exist. The rule: a dig refused parking by an ordinary demand's source hold carries
demand-holds-parking, not dig-holds-parking.
Owes a test: right of way refused by a demand's source hold records demand-holds-parking.

### dispatch-finder-carrier-refused
A loader window holding its part on a carrier the part may not ride had its move out wait "for material" for good,
filed as finder-node-empty. The rule: a named source holding the part only on refused carriers carries
finder-carrier-refused.
Owes a test: a named source whose only carriers fail payload_bin_types parks under finder-carrier-refused.

### dispatch-station-wait-blank-row
Robots dwelling at station waits carried a blank queue_cause for a soak, indistinguishable from orders nobody had
evaluated, and the investigation looked for a fence refusing them. The rule: a dweller at a station-owned wait
carries station-wait.
Owes a test: an order dwelling at a station wait has station-wait on its row (lane_floor.go).

### dispatch-reserve-holding-partial
A complex reserve that held nothing and was blocked on every need rendered as "holding part of the set". The rule:
QueueParams.Partial tells the two apart and the sentence follows it.
Owes a test: a reserve-holding park with no need held renders without the partial wording.

### dispatch-parking-asks-the-claim-door
The parking walk once asked capacity (bins and orders bringing a bin) instead of the claim door's own test: a slot
reserved by an order waiting for material read free, so every dweller in a group was offered it and lost it on
every ask; in a scripted sim nine dwellers stood 8 to 12 minutes with eighteen slots free. Earlier, an empty-only
test let two digs unbury onto one slot three seconds apart. The rule: the walk asks nodes.SlotTakeableSQL.
Owes a test: a slot held by a stranger's slot reservation is not offered as parking.

### dispatch-parking-skips-occupied-lanes
Refused at admission for a lane a robot was inside, the dwell excluded that slot and took the next one shallower
in the same lane; two digs taking turns left a four-slot empty lane as X X . X. The rule: a lane a robot is inside
leaves the parking pool at the source, and its shortfall names the robot, not a full group.
Owes a test: with a robot inside a lane, the parking walk offers no slot of that lane.

### dispatch-cancel-parent-first
Cancelling a compound's children first fired EventOrderCancelled per child, and the lane-clearing redrive advanced
the compound being torn down: it admitted the next leg, hit a reachability refusal, dissolved the dig, and raced the
parent's cancel to a `failed` finish. An operator asked for cancelled and got failed. The rule: the parent is
cancelled before its children (CancelOrderWithCascade).
Owes a test: cancelling a reshuffling parent with pending legs ends it cancelled, never failed.

### dispatch-intake-bin-type-blind-spot
At intake the order has no id, so the resolver's order-id carrier lookup found nothing, reported "unknown", and the
fence read that as "do not narrow": an operator's CLEAR at an unloader sent a 45x48 carrier into a group position
that accepts only a tote. The rule: binTypeAtIntake names the carrier from the origin's episode, the door's bin, or
a source holding exactly one carrier.
Owes a test: an unloader CLEAR whose source holds one carrier resolves its store typed by that carrier.

### dispatch-single-advance-after-create
On a production reshuffle two advances stacked within milliseconds dispatched a second child before the first had
left the dock, three robots ending up in one corridor. The rule: createCompound dispatches the first child, and no
caller advances the compound again after it returns (planBuriedReshuffle, PlanBuriedReshuffle).
Owes a test: planning a buried retrieve's reshuffle dispatches exactly one child.

### dispatch-resume-tells-the-station
Core walked a parent that left `reshuffling` on to `staged` while its Edge still showed `reshuffling`; the mirror
refused every later push as an illegal jump, the board never offered Release, and three robots stood still for a
whole soak. The rule: Restart's own write tells the station the parent left `reshuffling` before the acquire runs.
Owes a test: a parent restarted out of `reshuffling` tells its station `pending` before any later status.

### dispatch-fenced-need-does-not-widen
At Hopkinsville a scoped need that widened to the plant-wide scan pulled from the wrong supermarket. The rule: a need
that names a strict kanban it is not supported at parks under finder-group-fenced and does not fall through to the
plant-wide scan; CauseFinderSourceMissing follows the same rule for a named source that does not exist.
Owes a test: a need naming a fenced group with carriers elsewhere in the plant parks fenced and binds nothing.

### dispatch-digs-park-into-each-other
On the lane-stress rig two digs parked into each other's lanes and stood 2 h 15 min, two loaded robots each refused
lane-dig-active, 28 orders confirmed against a baseline of 113. Under famine refusing is not free: three digs froze
with the group's only free space the mouth slots they had emptied, so affordability is asked at plan time
(plan.DigFits) and a blocker never returns to a dug lane. The pin's doc tells another incident, so this one is here.
PIN: TestDig_NeverParksIntoALaneAnotherDigIsHolding

### service-occupied-refusal-names-the-bin
A refusal read "destination node 27 already has 1 bin(s)", and Springfield could not match it to the
floor: the cart at the slot had been recorded there by a robot half an hour before, and nothing named it.
The rule: refuseOccupied's sentence names the node and every bin recorded on it, and keeps "already has"
for httpStatusForCreate. It forbids a refusal that names an id or a count instead of the labels.
Owes a test: a hand Move onto an occupied physical node returns an error naming the occupant's label.

### service-move-off-transit-clears-the-anomaly
A bin put back at its correct home by hand sat there for months still carrying an anomaly stamp and a
park-point note, because the hand Move off `_TRANSIT` never cleared them (RecoverToNode did). The rule:
BinService.Move clears anomaly_at and anomaly_note when the source is `_TRANSIT` or a deck and the
destination is physical, and only then. It forbids clearing a count-refusal stamp on a slot-to-slot move.
Owes a test: a Move off `_TRANSIT` clears the stamp; a slot-to-slot Move of a stamped bin keeps it.

### service-undeclared-carrier-leaves-the-loop
A loader's in-loop total counted parts in carriers stamped undeclared_carrier_at, which no sourcing
reader will fetch, so the total held the loader at its reorder threshold while the part left the plant.
The rule: SystemUOPForPayload leaves a stamped carrier out of the bin sum; /material-flags still counts it.
It forbids counting stock toward a reorder level that no order can fetch.
Owes a test: a stamped carrier of the part is absent from SystemUOPForPayload's total.

### service-restamp-keeps-old-part
A line cart at Hopkinsville was restamped at an admin door from one part to another, and the station kept tagging its
counts with the part it last knew; Core refused every one as a payload mismatch for the rest of the carrier's stay. A
person's reset names the payload it declares. The pin's doc tells another incident, so this one is here.
PIN: TestExecuteBinAction_LoadPayload_AnnouncesOnceAsAPerson

### protocol-replenishment-one-counter
Core once sent the Edge a below-threshold signal and the Edge sized the ask;
at Springfield the two halves counted different things and over-ordered.
Core creates threshold replenishment orders itself, and no subject may carry
a threshold ask for the Edge to size.
Owes a test: a census that no subject in AllSubjects carries a threshold sizing body to the Edge.

### edge-www-material-refusal-logged
At Springfield a line that never got material left no record of why: a
refused operator REQUEST lived only in the HTTP response. The rule:
writeMaterialRequestError logs every refusal of an operator REQUEST, consume
and produce; the auto-reorder sweep logs its own.
Owes a test: a refused REQUEST through apiRequestNodeMaterial writes one log line naming the node and the refusal.

### edge-www-shots-light-theme
flow-picture.css shipped literal colours equal to --text-strong's dark value,
so on a light Processes page a position's name drew near-white on a white card;
every desktop shot ran in headless Chrome's default dark theme and could not
show it. The rule: desktop shots choose their theme, and one is shot light.
Owes a test: flow-picture.css text colours resolve through theme tokens, with no literal colour, on both themes.

### edge-www-desktop-tab-scroll
Reported from the floor as "there's no scroll on the edge process desktop
page": a Processes tab taller than the shell (body.pd-body is 100vh, overflow
hidden) was clipped and its foot unreachable. The rule: every tab scrolls
inside the shell, and the shell does not grow.
PIN: TestComposerShots (scrollDriver over every tab; hand-run, `shots` tag)

### edge-www-apply-modal-scrim-clicks
The apply modal draws on #pd-scrim, outside #pd-root, and the page's click
handler was bound to #pd-root alone: every control in the modal rendered and
did nothing, found only when the harness's hash door gave way to real clicks.
The rule: the modal's acts are handled on the scrim (onScrimClick).
PIN: TestProcessSetupPagePins (p0-page.js applyTick clicks papply-pick and papply-part on the scrim)

### edge-www-pin-group-burst
TestProcessSetupPagePins once ran one node group per GOMAXPROCS core: 24 node
processes, each loading the page script, burst inside the gate's unit step, and
four timing-sensitive tests in other packages each failed once in ten tier runs
(none in the base; each passed 20 of 20 alone). The rule: pinGroupSlots caps it.
Owes a test: a tier run of the pins beside those timing-sensitive tests, ten times, red with the cap at GOMAXPROCS.

### edge-www-plant-zone-atomic
plantZone was a plain var held off by a comment rule ("a test that builds a
router is not parallel") until four parallel tests broke the rule and the www
race run failed: NewRouter writes the zone while a parallel test renders. The
rule: plantZone is an atomic pointer, whatever the tests' parallelism.
Owes a test: a -race run of a parallel router build beside a parallel render, red with a plain var.

### store-footprint-unloads-are-the-release-family
The overview's unloaded series counted three hardcoded release ops while live
unloads also wrote released_capture_empty and released_underpack, so it
undercounted every day. footprint writes no op list: store.DB.GetFootprint
passes audit.ReleaseFamilyOps, so a new release op is counted with no edit.
Owes a test: GetFootprint over a ledger holding one released_capture_empty row counts it as unloaded.

### store-orders-created-at-on-the-process-clock
created_at and updated_at took the column default NOW(), the database's clock,
while every duration is measured on clock.Now(): under the sim's fast-forward
clock an order was born hours after its own transitions and most rows' order
durations came out non-positive. orders.Create binds both from clock.Now().
Owes a test: orders.Create under a set clock.Default stores created_at at that clock's now.

### core-fulfillment-door-pair-leader-unasked
A door's one acquire reached only the leg it birthed, and a pair's other leg
defers to its leader, so a pair waited for the next periodic pass (up to a
minute) with no cause on its rows. The door's acquire asks the pair's leader
under the same scan lock (Scanner.acquireLocked).
Owes a test: a door acquiring a pair's non-leading leg dispatches or parks both legs before it returns.

### core-fulfillment-unread-dest-parked-as-contended
Both plain dispatch sites once derived the destination's wait cause
themselves, so a failed database read parked as "the destination slot is
contended", sending an operator to a probably empty slot. A refusal parks under
the reserve verdict's own cause (dispatch.StorageDropoff).
PIN: TestScanner_RequeuePaths_SetQueueCode

### core-fulfillment-gated-pickup-read-birth-source
A gated retrieve's classifier resolved its pickup from order.SourceNode while
the struct still carried the birth source (blank, or a group), not the found
bin's slot: it errored and left sim orders staged with no cause for the floor
to free. The acquire sets order.SourceNode on the struct it hands on.
Owes a test: a gated retrieve born on a group hands the found bin's slot to the gated create.

### core-fulfillment-fleet-refusal-deleted-paper
A fleet refusal once released through a primitive that deleted the
reservations and order_bins rows but left orders.bin_id stamped; the order
re-entered through dispatchHeldBin, which holds by id and does not re-acquire,
and parked under claim-failed for good. Every fleet refusal goes through
DemoteAfterFleetRefusal, which demotes the paper and keeps the pointer.
PIN: TestScanner_RequeuePaths_SetQueueCode

### core-fulfillment-held-arm-blank-cause
dispatchHeldBin's early arms once returned with no cause written, and every
order holding its bin re-enters there each pass, so orders sat queued for
hours with no cause on the row. Each arm writes its cause before it returns.
Owes a test: each early arm of dispatchHeldBin (no one held cart, source or destination unread) writes a queue code.

### plantspec-dedicated-home-forced-outbound
Validate once required every manual_swap loader to name an outbound
destination, so a dedicated produce home whose line swaps against it was given
one, and the loader shuffled its carriers back off the homes (ping-ponging
inside its own pool, or draining to a market) while the homes stood empty.
Owes a test: a dedicated produce home with no outbound_destination validates, and an unloader without one is refused.

### plantspec-declared-station-never-built
A sim station named only in operator_stations was declared and never created,
so every node bound to it kept a NULL operator station and nothing rendered
there, unnoticed by any run. Validate refuses a declared station that neither
a cell_config nor a claim's operator_station builds.
Owes a test: a spec naming an operator station no cell_config or claim builds is refused, naming the station.

### plantspec-direct-unloader-not-a-consumer
Payload parity once counted only consume claims naming an inbound source, so an
unloader receiving direct from its cell (blank inbound_source, outbound to a
group) read as no consumer, and a plant spec was refused for a shape a plant
runs. A window or a home counts as consuming.
Owes a test: an unloader window with no inbound_source satisfies parity for its payload.

### robotconfidence-load-segments-handles
LoadSegments did not select scene_edges' control handles, so the roll-up's
index snapped every curved lane as its chord, and at Springfield one sample in
five went to a different segment. Every per-lane figure rested on that
attribution. LoadSegments selects the four handle columns beside the names.
Owes a test: a RollUp docker test whose one lane is a curved scene_edges row attributes a sample on its bow, off the chord, to that lane.

### service-buildview-orphan-builds
BuildView took no context, so a browser abort freed only the browser: each
timed-out poll added an orphan build holding the Edge's one connection, and
Springfield's bin-loader board wound from 3.1 s to 116 s over a day. A build
checks ctx before it starts and per tile (StationService.BuildView).
Owes a test: a BuildView whose ctx is cancelled after its first tile returns ctx.Err and builds no second tile.

### service-loader-tile-shows-sourced-orders
A loader's orders are made at the line node and only source from the loader,
so at a plant test the loader's tile went silent on line-initiated swaps once
the orders tracked at the loader's own node stopped. A tile lists the live
orders sourcing from its core node too (StationService.buildNodeTile).
Owes a test: BuildView on a loader window lists a line's live order whose source_node is the window.

### service-supplier-not-its-own-customer
The customer's refusal chip once matched wherever the payload did, so at
Springfield the loader window that had just refused a part matched its own
refusal and its operator was asked to wait or change over. A tile skips a
refusal whose loader node is its own (StationService.buildNodeTile).
Owes a test: a window that refused a part, with a live order for it, carries no SupplyRefusedForMe.

### repolint-js-undeclared-defaults-saved
The node pop-up read openNodeModal's opts inside loadNodeDetail, which was never
passed them: the ReferenceError stopped the pop-up before any stored setting
reached the form, so every Save on a group wrote the defaults back, at both
plants, for a month, with nothing on screen. The js-undeclared rule forbids a
page script reading a name nothing declares.
PIN: TestRules (its js-undeclared cases)

### repolint-js-imports-dead-import
Deleting the station's showToast with one unused import of it left in
operator-modal.js would have blanked every station with every gate green: one
import of a name its module does not export fails the whole module graph at
link time. The js-imports rule forbids an import its module does not export.
PIN: TestRules (its js-imports cases)

### repolint-text-files-nul-in-gate
gate.sh once carried literal CR and NUL bytes inside a `tr -d` argument, in on
an editor round-trip. Git indexed it -text and ripgrep skipped the whole file,
so every search over scripts/ missed gate.sh until someone saw grep fail on a
string visibly in it. The text-files rule forbids a text-attributed file
indexed -text.
PIN: TestRules (its text-files cases)

### repolint-conflict-marker-in-changelog
A stray diff3 marker line rode 71 commits of one rebase in CHANGELOG.md before
anyone saw it: Go fails to build on one, Markdown carries it silently. The
conflict-markers rule forbids a marker line in any tracked text file.
PIN: TestRules (its conflict-markers cases)

### repolint-part-numbers-in-fixtures
The anonymiser once invented part codes in the real ones' shape, and hundreds
sat in committed fixtures, test literals and shots reading like a customer's
drawing numbers; a second family, not invented at all, had come off a plant.
A later scrub found codes disguised by a dropped dot or a prefix. The
synthetic-part-numbers rule forbids every shape it lists.
PIN: TestRules (its synthetic-part-numbers cases)

### schemadump-vintage-past-rebuild
A table rebuild migration reads the live table's shape and returns early on a
database already past it, so a column it adds on the way reaches only the
databases that take the rebuilt path. Both vintages the convergence test built
predated the v33 style_node_claims rebuild, and it passed while six columns
reached fresh installs only. The rule forbids a vintage list with none past the newest rebuild.
Owes a test: the newest table-rebuild migration in edgeMigrations is older than some entry of schemadump.Vintages.

### config-sim-operator-key-without-reader
Two sim operator keys had no reader: changeover_auto_cutover, defaulted true
and set in both dev yamls, and cutover_delay, which a dev config set under a
comment promising a cutover. Two agents in two days waited on the cutover the
pair described. The rule forbids a SimOperatorsConfig key nothing reads.
Owes a test: every SimOperatorsConfig field is read by the engine's sim operator (a source census over engine/sim_operator*.go).

### messaging-writer-batch-timeout
With kafka-go's one-second default batch timeout and the outbox drainer
publishing one message at a time, a Hopkinsville Edge's wire ran near one
message a second against 0.7-0.9 a second of telemetry: order.complex_request
sat a 252 s mean (446 s worst) in the outbox, orders wedged in "submitted".
The rule forbids leaving the writer's BatchTimeout at kafka-go's default.
Owes a test: a Publish through the Client's writer to a broker that answers at once returns well inside a second.

### messaging-core-status-refusal-invisible
A refused Core status push was logged to the process log only, which lands
in journald, not the debug log people grep: at Springfield it fired ten
times in one day, each a refused move to queued, and stayed invisible until
journald was read. The rule forbids a refused push missing the debug log.
Owes a test: HandleOrderUpdate with a status push the Edge refuses writes a debug-log line naming the order.

### messaging-heartbeat-loop-exit-on-panic
The heartbeat loop once recovered a panic and exited: the process ran on
with no heartbeats, Core's deadman tripped about 30 s later, and the Edge was
marked stale over and over. The rule forbids the loop ending on a panic: it
restarts after 5 s, with a warning each time.
Owes a test: a Heartbeater whose heartbeat send panics once sends a heartbeat again after the backoff.

### seeddev-lane-mark-survives-reseed
seedCore wrote a lane's gate point only when the spec named one, so a spec that
dropped a mark left the old property standing. A rig moved from per-lane marks
to group wait points came up still lane-gated (the lane's own key wins
Dispatcher.laneWaitPoints) and measured the old behaviour under a green run. A
re-seed deletes a mark the spec no longer names.
Owes a test: re-seed a plant with a lane's gate point removed and assert the lane holds no lane_gate_point.

### seeddev-manifest-names-the-part
buildManifest marshalled a local struct (part_number) while domain.ManifestEntry
reads catid, so every seeded bin parsed to one nameless part; handed the payload
code, every sim bin then counted to zero against payload_manifest. It marshals
domain.Manifest and names seedPartNumber's part, which ensurePayloadTemplate seeds.
Owes a test: a seeded bin's manifest decodes to its payload's part number, not the code, and that part has its payload_manifest line.

### integration-cart-check-reads-pinned-part-rows
cartsAgainstLine skipped any position that held a logged row, and in one W6
run that hid the position whose outgoing cart was counted twice (17 logged
rows there; the double count is TestIntentWorker_AStoppedEngineReleasesNothing's
story). Only a row with no part, which share gives the standing cart, stops it.
Owes a test: a W6 cell with a pinned-part row logged where a cart is charged twice fails cartsAgainstLine.

### edge-www-station-view-build-pileup
The station board cleared its refresh timer before it awaited the view build, so
every event during a build armed another; on the Edge's one SQLite connection they
queued, and a 22-home loader board at Springfield went from 3.1 s a build to
25-116 s after a day up. The rule forbids a second concurrent view build (loadView).
Owes a test: events fired while a slow view GET is out see one GET in flight at a time (operator-refresh.test.js's fake clock).

### edge-www-modal-repaint-under-a-finger
renderModal replaced every button on each changed view, and at Springfield the view
changed about 30 times a minute for an hour, so repaints landed between pointerdown
and click and RELEASE taps were lost. The rule forbids a node-modal repaint during a
press (held to its end, or PRESS_MAX_MS).
Owes a test: a view change between pointerdown and pointerup keeps the pressed button, and its click posts.

### edge-www-orders-release-assumed-empty
The Orders page's release posted capture_lineside with empty captures whatever the
bin held, and operators used it as an HMI workaround: at a plant a partial bin of
3600 parts reached the supermarket recorded empty. The rule forbids a release there
that does not ask the remaining count (empty or 0 clears; N sends the partial back).
Owes a test: the Orders page's release with a typed count posts send_partial_back with that count.

### picker-dropdown-clipped-by-modal
A picker's dropdown list hung under its box with position: absolute was
clipped by any scrolling box it sat in: in the Bins pop-up at Hopkinsville a
payload field near the pop-up's foot showed one row of its list. The rule
forbids placing the list against its container: it is fixed to the window.
Owes a test: a dropdown in a scrolling modal opens position: fixed, above its box when there is more room there, no taller than the window.
