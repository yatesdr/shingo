# Scars

Verified against: abdf61a9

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
