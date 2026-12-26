# The changeover rules

Verified against: b3dfbae2

What a changeover does at each line position of a process, for every swap type a line can be set to (1-Robot Swap,
2-Robot Swap, Index Swap, Sequential A/B with a partner and without; a loader's manual swap has no changeover). The
rules keep the owner's numbering. A rule marked **built** is kept by the code named and
pinned by the test named; what is not built is listed at the end. The rules end at START: they say what the plan
orders. What the orders then do (the releases, the cutover, a cancel, a retry, a restart) is the order lifecycle's
([order-lifecycle.md](order-lifecycle.md)), and the table does not cover it.

The code: `shingo-edge/engine/changeover.go` (`DiffStyleClaims`, `PlanPressPositions`: which positions are decided
and how), `changeover_planner.go` (one position's plan), `material_orders.go` (`buildChangeoverSwap`, the swap at a
position both styles use), `changeover_spots.go` (rule 6), `changeover_plan_check.go` (rule 12),
`operator_changeover_start.go` (`refuseUnplannable`, rule 13) and `flow_compose.go` (`planFindings`, the save
preview's pair check).

The standing table, `TestChangeoverRules_Table` (`shingo-edge/engine/changeover_rules_table_test.go`), plans every
pair of swap types through the changeover preview: each type once per number of positions its steady row allows,
both roles, the two styles on the same positions, apart, or one position ahead of or behind the other, each staged
or not, the same or another bin type. Its rows come from the swap-type list, so a new type gets its rows and fails
the table until its answers are checked in (`engine/testdata/changeover-rules-table.golden.txt`). Each row seats the
line (a bin on every leaving position, none elsewhere, or none at all on the empty-seat axis) and seeds Core's bins
record to say the same, as at a plant. Its `check:`
column is rule 12, its `spots:` column the step of rule 6 each spot-holding swap took, its `alt:` column the other
reading of rule 7, its `end:` column whether every position the entering style uses ends with the right kind of
bin (an empty on a produce position, a full of the entering part on a consume one), read from the plan's orders; a
row where two styles set a bin on one staging node reads `known:` (the plant owns that). Two sections follow: the normal swap, each type with itself at REQUEST, with the orders it sends
and what the save says of the claim; and the axes the product does not cross, each only with the types whose rule
reads it (a role change, a source that is one spot or a group by Core's node list, a kept spot, an empty seat,
tool-change marks, equal stagings).

## Built

**1, 2. Position by position.** A changeover is decided at each line position either style uses: the bin stays, is
taken away, one is brought, or the old one is swapped for the new. `DiffStyleClaims` decides at each claim's own
node; `PlanPressPositions` decides an index press's positions, and where the press does not shift (rule 9) each of
its positions by itself, with each style's claim on that position (a Sequential A/B's other position, a 1-Robot
Swap on the press's back), each position once. A press's back that the other style's own claim stands on (the
entering press one position behind the leaving style, a press into a style that starts on its back, a Sequential
pair into a press on its two nodes) is one such position: swapped once, its bin to the leaving style's destination
and the entering style's set down. At a back both presses share across a front that moves, the bin stays only when
it is right for the entering style (an empty the entering part may ride, by the carrier rule under "Reading the
line"); else it is swapped. A press position only
the entering style uses is swapped whatever the Edge's copy says stands there: Core leaves out the lift of a bin that
is not there. Tests:
`TestDiffStyleClaims_Swap`, `_Drop`, `_Add`, `_Unchanged`; `TestChangeoverRules_9_TheIndexShiftsOnlyIntoAnIndexOnItsPositions`,
`TestPressPositions_ANewPositionIsSwappedWhateverTheCopySays`,
`TestChangeoverRules_2_APressBackTheOtherStyleUsesIsSwapped`,
`TestChangeoverRules_2_ASharedBackStaysOnlyWhenTheEnteringPartRidesItsBin`; the table, whose rows rule 12 checks.

**3. The old bin leaves by the leaving style.** It is lifted at its position and taken to the leaving style's
outbound destination, and its order names the leaving style's part. Test:
`TestEveryChangeoverLegThatLiftsAnOldBinCarriesTheFromPayload`.

The leaving part on the evac matters where a pickup is filtered by payload (the Index Swap's Robot 2 lifting an old
tote), and it is the order's part for the containment divert and the `evac_payload_mismatch` audit. A removal pickup
at the order's own line node binds whatever bin is resident, and Core places the carrier by the bin's payload, so
where the old carrier goes is the leaving claim's `OutboundDestination`, not the stamp. The drop (`SituationDrop`)
names the leaving claim's part the same way.

**4. The new bin arrives by the entering style.** It is fetched from the entering style's source, or from its
keep-staged spot, an empty on a produce line, and the fetch names the entering style's part when the parts differ.
Tests: `TestSingleRobotChangeover_TheFetchNamesTheIncomingPart`, `TestEveryChangeoverRefillFetchesAnEmpty`.

**5. Nothing is lifted from a position before the operator's release there.** In every changeover order a lift at a
line position comes after a wait (the Ready release), except at a tool change's marked positions, which clear at
START. Kept as the code stood. No test asserts it for every row; every row of the table keeps it.

**6. Spots belong to the line.** At a swapped position the new bin waits, in this order and no other: at the entering
style's own place (its inbound staging, or its source when it is a 2-Robot Swap set to No staging and the swap has a
robot to wait there: the leaving style's 2-Robot Swap; a one-robot swap goes on to the next step; the source may be
one spot or a group, where Core sends the wait to the member the pickup after it resolves); with
none, at the leaving style's inbound staging; with none, at the node it is fetched from, when that node is one spot
(not a group or a lane, by Core's node list) and not a keep-staged spot; with none, rule 8. A kept spot is never
where the new bin waits for a blank staging: keep-staged needs a staging node, so an entering 1-Robot or 2-Robot
Swap with a kept spot and no inbound staging is refused, naming the entering style's inbound staging (the refusal at
REQUEST is rule 6's own). A normal swap is rule 6 with its claim on both sides
(rule 14), so REQUEST and a changeover give one answer. A one-robot swap parks the old bin at the leaving style's
outbound staging, which every 1-Robot Swap that saves has; a row without one is refused by name (rule 13). A
borrowed spot is never a line position of either style and never a keep-staged spot. Whether a borrowed spot is
free is not checked before START: the set-down on staging reserves its slot, so an occupied spot holds the order at
Core as any staging does ("Waiting for a slot at ‹the staging›"). The 1-Robot and 2-Robot swaps hold a bin at a
spot; the Index and Sequential swaps do not. Tests: `TestChangeoverRules_6_TheEnteringStylesOwnSetupComesFirst`,
`TestChangeoverRules_6_AOneRobotSwapWaitsAtTheLeavingStaging`,
`TestChangeoverRules_6_TheNewBinBorrowsTheLeavingStyleStaging`,
`TestChangeoverRules_6_WithNoStagingTheNewBinWaitsAtItsSource`,
`TestChangeoverRules_6_ABorrowedSpotIsNeverALinePositionOrAKeptSpot`,
`TestChangeoverRules_6_AKeptSpotNeedsAStagingNode`.

**7. A position both styles use is swapped by the leaving style's swap type**, as built: a 1-Robot Swap with one
robot through the spots of rule 6, a 2-Robot Swap with two, an Index Swap with its pair (or, where the press does not
shift, each position with its own trip), a Sequential A/B position with its own trip. The other reading (two robots when either style is a
2-Robot Swap and there is a place to wait) is not built; the table's `alt:` column says, per row, what it would plan
where it differs. Test: `TestChangeoverRules_Table`.

**8. With nowhere to hold the new bin, one robot takes the old bin out, then fetches the new one.** A 1-Robot or
2-Robot Swap reaches it when no step of rule 6 gives a place: neither style has an inbound staging it may use, and
the new bin is fetched from a lane, from no node at all, or from a group by a swap with no robot to wait there. A
1-Robot Swap with No staging (both stagings blank) always reaches it: it has nowhere to park the
old bin. A normal swap reaches it too, from a 1-Robot Swap with No staging or a 2-Robot Swap rule 6 gives no place,
as one order released by the line's Swap (`BuildSwapDispatch`); it needs an outbound destination and an inbound
source, refused by name without them. The line stands bare longer, and the changeover preview, the save and the
Styles screen say so, as a warning, never a refusal. A 2-Robot Swap's Robot 1 may wait at a group (Core sends the
wait to the member the pickup after it resolves, an empty on a produce line: `waitHeldAtPickup` in
`shingo-core/dispatch/plan/complex_steps.go`), so No staging from a group is rule 6's place, not rule 8. Tests:
`TestChangeoverRules_8_NoPlaceIsTheDirectTripAndSaysSo`, Core's
`TestDispatcher_ComplexOrder_AWaitAtAGroupHoldsWhereItsPickupLifts`.

**9. An Index press shifts only into an Index press on the same positions**, and only when the bin it moves forward,
the back's, is right for the entering style: one the entering part may ride (the carrier rule under "Reading the
line"), and an empty on a produce press; on a consume press a full, which is the leaving part's, so a consume press
changing part never shifts. Then the press shifts as its own swap
does (Robot 2 moves the back forward, Robot 1 clears the front and refills the back). In every other case there is
no shift: each press position is planned by itself (rules 1 and 2). Tests:
`TestChangeoverRules_9_TheIndexShiftsIntoAnIndexOnItsPositions`,
`TestChangeoverRules_9_TheIndexShiftsOnlyIntoAnIndexOnItsPositions`,
`TestChangeoverRules_9_AConsumePressChangingPartDoesNotShift`,
`TestChangeoverRules_9_AShiftAsksWhetherTheEnteringPartRidesTheBinStanding`.

**10. A Sequential A/B pair is two positions**, each with its own order and its own release; the plan does not order
them. Kept as the code stood. The operator (or the PLC) releases each; the release of the position the line pulls
from waits until its partner's leg has delivered (`flipTargetReady`). A side of a produce pair that holds an empty the
entering part may ride is not ordered ("What already stands there is left out", below). Tests:
`TestPlanNodeAction_Sequential_IsPerNode`,
`TestBuildSwapChangeoverSteps_Sequential_ParkedSideWaitsAtItsOwnNode`,
`TestSequentialChangeover_ThePullingLegWaitsForThePartnersDelivery`.

**The Sequential pair's special case: its second side is ordered only when the first side's new bin lands.** The side
the line is not pulling from (the first) is ordered as any position is; the side it pulls from (the second) is planned
with it but held, its task left as a swap still to request, and its order is created when the first side's leg
delivers, never when it fails (a retried first leg that delivers creates it then). The plan holds both sides' trips; it
is the ordering of their orders that is special, and no other swap type has it. It exists because Core claims every
pickup bin of an order at dispatch: created at START, the second side's order, parked at its station wait, held the
entering part's bin the first side needed, and neither moved (`changeover_sequential_order.go`). Test:
`TestSequentialChangeover_ThePullingLegWaitsForThePartnersDelivery`.

**12. The whole plan is checked.** No line position is lifted twice or set down on twice; every position the entering
style wants a bin on ends with one (the plan sets one down, a follow-on brings it, or the bin standing there stays,
untouched); nothing is set down on a position of the leaving style whose bin the plan does not lift. A robot's own
set-down and pick-up at one node does not count. A plan that breaks it puts every action handling that position in
error, so START refuses it (rule 13); a position no action handles gets an action of its own in error. The line is
read from the Edge's copy of Core's bins record and the seat: a position counts as bare only when the record says so
and the seat binds no bin; unsure reads a bin. A bin on a position only the entering style uses is Core's
to see (its capacity check for the node), as it always was. Tests: `TestChangeoverRules_12_APlanThatHandlesAPositionTwiceIsRefused`,
`TestChangeoverRules_12_APlanThatLeavesAPositionWrongIsRefused`; the table's `check:` column.

**13. If any position cannot be planned, START places no order** and names the position, the style and the field
(or, under rule 12, the position handled twice). The save preview's pair check asks the same planner, so the Styles
screen reports the same refusal before START. A setup that works but runs slower gets a warning (rule 8), never a
refusal. A setup that cannot be saved is refused by name, never given another trip; and a swap type with no changeover trip
of its own (the retired "simple", a loader's manual swap, anything new) is refused, naming the type. Tests:
`TestChangeoverFlow_AStartThatCannotPlanAPositionPlacesNoOrder`, `TestChangeoverRules_Table` (every refusal in the
table names its style and field, or the position rule 12 refuses), `TestPreviewFlow_TheReadinessCheckAsksThePlanner`,
`TestChangeoverRules_13_ASetupThatCannotBeSavedIsRefusedByName`,
`TestChangeoverRules_13_ATypeWithNoTripOfItsOwnIsRefusedByName`. An entering style
stored with no inbound source, before the save asked for one, still starts: a position whose orders would fetch from
it makes none, and its task says why beside Retry
(`TestABlankSource_TheChangeoverGoesOnWithoutTheOrder`). Where the trip itself waits at the source, the direct trip
and a tool change that holds its new bin there, START refuses it like any blank its trip needs.

**14. A normal swap is these same rules with one style on both sides.** One builder per swap type takes the leaving
and the entering claim (`swap` in `material_orders.go`: `singleRobot`, `twoRobot`, `pressIndex`, and `out` and `in`
for a Sequential position), and a normal swap passes its claim as both (`normalSwap`). The two differ in three
places, none inside a builder: the wait's release (Swap, or a changeover's Ready); where the new bin waits, which is
rule 6 for both, a normal swap asking it with its claim on both sides (`normalWaitsAt`), with Core's node kinds as the
Edge holds them (`Engine.CoreNodeKinds`); and how the orders are packaged (a normal swap's receipt is `confirmPolicy`'s, a
changeover's is the cutover, `assignSwap`). A Sequential position's normal swap is its out and its in as two
orders, the in made at the out's release; a changeover chains them in one order, and at the parked side of a produce
pair plans the lift as the on-deck empty's (Core lifts what stands there, `protocol.TakesOld`). Tests:
`TestParkVectors_AreTheBuildersShapes`, `TestSwapWireGolden`, `TestChangeoverRules_Table`.

**A tool change** is not a swap type: it is a fact on a position, the leaving claim's mark, and the planner reads it
before it asks the swap type (`planNodeActionIn`). A position the tool change clears and refills gets the tool
change's one trip, built once (`planClearingAction`): take the old cart out to the leaving claim's outbound
destination, lifted at START, then fetch the new cart, hold it for Tooling done and set it down (`toolChangeTrip`,
its two parts `takeOut` and `bringAndHold`). At the parked side of a produce Sequential pair the take-out is
planned as the on-deck empty's and the order names no part, as the swap's trip there. Its swap type's trip is never
built, so a marked position never needs that trip's fields; a carried-over part makes its round trip instead. The trip
is refused for its own fields, naming the tool change: the leaving style's outbound destination, and the entering
style's source where no staging or kept spot holds the new cart. A marked position the entering style leaves is a drop of the take-out alone, lifted at
START. A position the entering style adds, or one a press torn down beside it holds, is planned by its situation and
held as it is planned. Tests: `TestChangeoverRules_ToolChange_AMarkedPositionPlansWhereItsTripBorrows`,
`TestChangeoverRules_ToolChange_AMarkedPositionNeedsOnlyItsTripsFields`,
`TestChangeoverRules_ToolChange_ItsTripIsRefusedForItsOwnFields`, `TestToolChange_TheFullActionAtStart`,
`TestPlanNodeAction_Sequential_AMarkedParkedProduceLiftsAnEmpty`.

Where its incoming carrier waits for Tooling done is one answer (`toolChangeHoldAt`, the owner's fifth answers):
the staging spot picked for the position (the press's own node at its inbound staging, as before; a position an
incoming claim stands on at that claim's inbound staging; an Index Swap's paired position at the spot picked for it
on the Tool change setting, `changeover_paired_staging`, Edge v63), else its source, where the robot waits under the
bin and lifts it on the release. A position the entering style adds holds the same way, at the spot its claim picks
for it, else its source. Nothing picked is not refused: the save takes a claim with marks and no staging, and START
plans it (owner, fifth answers, rule 2). Tests: `TestToolChange_ThePairedPositionWaitsAtItsPick`,
`TestToolChange_NothingPickedWaitsAtTheSource`, `TestValidateNodeClaim_AToolChangeWithNoPickSaves`. A kept spot a position
holds at is cleared by that leg first (`protocol.TakesClear`), whatever START knows of it. Core reads the spot as it
sends the robot: the bin the leg's own fetch takes there stays and is that fetch (the fetch names the spot), any other
goes home as `spare.keep` sends it (`KeepSpot`, `TakeHome`), one that cannot be moved holds the leg with the same words,
and on a bare spot the lift is left out. From the moment that robot is sent until Tooling done releases it, the spot is
its: Core sends no refill or other bin there, and refuses a person's move onto it (`domain.SpotUse`,
`TestHold_TheRobotAndARefillTakeTurnsAtTheSpot`). A person's stop of keep-staged leaves the bin where it stands. START
orders no return for it; the keeper orders the next spare once the leg has moved the held one to the line. Tests:
`TestToolChange_ItsLegClearsTheSpotItHoldsOn`, and Core's `TestFitToFloor_AToolChangeGoesOnEveryFloor`,
`TestClearingLift_WhatStandsOnTheSpotIsSeenTo`. The
table's end column (`rulesHeldAtOnce`) counts the Tooling done holds and kept spares standing on each staging node at
that release and finds at most one. No row of the table is a carry-over, whose set-down at staging Core does not check:
on a two-position press it sets both positions' carts down at one staging node
(`TestHold_TwoTripsThatHoldAtOneSpotBothGo`).

## Reading the line

**START orders nothing until Core has answered its act, or the act has lapsed.** Every changing position is put in as
`waiting`, and START asks Core to end the orders working there (`changeover.act`). Core's yes, or no answer in time,
orders each position once no old order works its line (`clearTasks`). Core's no takes the START back, as long as every
position still waits: the changeover ends cancelled, nothing is ordered, and START's sentence stands on the tiles for
ten minutes (`takeStartBack`, `startRefusedAt`). A no to the act asked again changes nothing: the first one may have
been acted on. Tests: `TestChangeoverStart_OrdersNothingUntilItsActIsAnswered`,
`TestChangeoverStart_ARefusedActTakesTheStartBack`, `TestChangeoverStart_ARefusalThatTakesNothingBack`.

**An old order the changeover is still clearing is not released from the station.** Old means: it works the line at a
changing position, is not the changeover's own, and Core's act could still end it; at a position that has gone over,
only one made before START for a part the new style does not run there (`oldOrdersOf`). RELEASE is refused at every
door and offered nowhere, and the act asked again names the position, by that one answer. A robot already past its last
lift and set-down at the line needs no RELEASE (`TestRelease_NoWaitFollowsTheLastWorkAtTheLine`). Tests:
`TestOldOrders_WhatAChangeoverStillClears`, `TestForcedCutover_TheOldRobotsLeftThereAreNotReleased`.

START sends every changing position its whole trip, full or empty. Core fits each trip to what stands on the floor as
it sends the robots (`fitToFloor`, `plan.Fit`), so a position that is empty by then is only brought its bin, and one
that was filled since START is cleared first. The line is read once, under the lines' locks, when a position's orders
are made (`readLine`), and each changing node's state once in it (`nodeStateAt`), for the questions below, a
Sequential pair's running side and rule 12.

**An index press is one swap whatever stands at it.** A bare front or back does not split it: the lift at the back asks
for the entering style's bin and names its source (`ComplexOrderStep.ElseFrom`), at a normal swap and at a changeover
alike, so Core waits for a bin on its way there, takes a wrong one home, and otherwise fetches one for the line. Tests:
`TestChangeoverPress_IsOneSwapWhateverStandsAtIt`, `TestPressIndex_TheLiftAtTheBackNamesWhereToFetch`, and Core's
`TestElseFrom_ABareBackIsFetchedForOnEveryFloor`.

**The carrier rule.** Whether a bin the plan leaves for the entering style is one its part may ride is Core's rule,
`protocol.MayRide`, asked on the Edge over the catalog Core sends with the node list (`ridesStanding`, beside
`partPermitsCarrier`): a part with carriers listed rides only those, and may list several; a part with none listed
rides anything. Core's fence and the Edge run the same cases (`shared/carriervectors`). The bin is
the one standing there, of the type Core's bins record names (`nodeStateAt`); where the record names none, it is one
the leaving part could ride, so the entering part must ride every carrier the leaving part may. Rules 1, 2 and 9 and a
Sequential side holding an empty ask it (`ridesBinAt`). Before Core's catalog arrives an Index changeover is refused
and both Sequential sides are swapped.

**A carried-over position makes its round trip whatever stands there.** A tool change takes a carried-over part's bin
out and brings the same bin back. The lift that brings it back names its part and the claim's source
(`ComplexOrderStep.ElseFrom`), so where the position holds no bin Core sends the robot to that source on Tooling done,
or to the spare on the claim's kept spot. Tests: `TestCarryover_TheTripBackNamesWhereToFetch`, and Core's
`TestFit_IsTheEdgesPlanOrADifferenceWrittenDown`.

**What already stands there is left out.** A changing position where what the entering style wants already stands gets
no order. It still changes part, so START's act names it, and it waits with the rest; when the orders are made its
task is finished instead (`unchanged`), and the cutover does not wait on it. Two positions qualify, each narrowly,
and anything unsure sends the swap:

- **A side of a produce Sequential pair holding an empty**, on produce at both styles, once Core's catalog has arrived:
  a bin bound at the seat, no parts in it by the station's count (a wired counter), the same bin in Core's bins
  record, and one the entering part may ride. Which side the line pulls from is not asked: a RELEASE moves the line
  off a side that still holds its full. A consume pair changes both sides.
- **A one-position consume node that already holds the new part**, so a changeover planned again after a cancel does
  not swap again a node the first attempt finished: consume on both sides (a consume carrier is labelled with its part
  on delivery; a produce empty belongs to no style), there (a seat naming the part where Core's record reads none is a
  carrier moved off by hand), known and not drained (an unknown carrier plans the swap, and a drained consume carrier
  is a starved line).

**The cutover looks again at a side left out on an empty.** The line runs the leaving style until the cutover, so it can
put that style's parts into the empty. A cutover asked for while such a side's bin holds parts, by the station's count,
is refused and names the bin; the side goes back to waiting, and its swap is ordered as any waiting position's is, after
its partner's bin where the line pulls from it. A forced cutover goes past it, and the changeover's row says so. The list
of what the cutover waits on does not show such a side beforehand: until a cutover is asked for, nothing orders its swap.
Tests: `TestCutover_ASideLeftOutThatHoldsPartsIsSwappedFirst`,
`TestCutover_ForcedPastASideLeftOutThatHoldsPartsSaysSo`,
`TestCutover_ASideLeftOutThatThePairStillRunsOnWaitsForItsPartner`,
`TestCutover_AFlipLeftUnfinishedIsNotHeldByPartsMadeSince`.

Tests: `TestSequentialChangeover_ASideIsLeftOutOnlyHoldingAnEmpty`,
`TestSequentialReuseSkip_OnlyASideHoldingAnEmptyIsLeftOut`,
`TestSequentialReuseSkip_ASideStaysWhenTheEnteringPartRidesItsEmpty`, `TestSequentialReuseSkip_NoCatalogNoSkip`,
`TestApplyAlreadyDone`, `TestChangeoverRestart_DoesNotSwapANodeAlreadyHoldingTheNewPart`.

## Not built

- **7, the other reading:** two robots when either style swaps with two and there is a place to wait.
- **11, a tool change's own rules:** the tool change keeps its own hold rule (`toolChangeHoldAt`), not rule 6's.
- **A robot waiting in a lane**, or at a group whose slots are in lanes: Core holds a wait at a group by its
  pickup's slot, but its send refuses a wait at a slot inside a lane, and the Edge cannot tell a laned group from
  the plant-wide node list.
