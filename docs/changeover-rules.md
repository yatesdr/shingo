# The changeover rules

Verified against: 3aa05909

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
record to say the same, so it plans as at a plant, where the one answer to "is there a bin on this node" reads Core's
record. Its `check:`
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
the entering style uses is brought its bin (a plain delivery), or swapped when the one answer to "is there a bin on
this node" (`binOnNode`, from Core's bins record) reads a bin there; where the Edge's copy of Core's record cannot
answer, it is swapped only when the Edge's seat binds a bin there, as before: no lift first at a node the Edge cannot
see. Tests:
`TestDiffStyleClaims_Swap`, `_Drop`, `_Add`, `_Unchanged`; `TestChangeoverRules_9_TheIndexShiftsOnlyIntoAnIndexOnItsPositions`,
`TestPressPositions_ANewPositionReadsCoresRecord`, `TestPressPositions_ANewBackPositionIsDeliveredToUnlessABinIsBound`,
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
from waits until its partner's leg has delivered (`flipTargetReady`). A produce pair's parked side, once Core's catalog
has arrived, keeps its empty when the entering part may ride it (the carrier rule under "Reading the line"), and is
not ordered. Tests: `TestPlanNodeAction_Sequential_IsPerNode`,
`TestBuildSwapChangeoverSteps_Sequential_ParkedSideWaitsAtItsOwnNode`,
`TestSequentialChangeover_ThePullingLegWaitsForThePartnersDelivery`,
`TestSequentialReuseSkip_TheParkedSideStaysWhenTheEnteringPartRidesItsEmpty`, `TestSequentialReuseSkip_NoCatalogNoSkip`.

**The Sequential pair's special case: its second side is ordered only when the first side's new bin lands.** START
orders the side the line is not pulling from (the first); the side it pulls from (the second) is planned with it but
held, its task left as a swap still to request, and its order is created when the first side's leg delivers, never
when it fails (a retried first leg that delivers creates it then). The plan holds both sides' trips; it is the
ordering of their orders that is special, and no other swap type has it. It exists because Core claims every pickup
bin of an order at dispatch: created at START, the second side's order, parked at its station wait, held the
entering part's bin the first side needed, and neither moved (`changeover_sequential_order.go`). Test:
`TestSequentialChangeover_ThePullingLegWaitsForThePartnersDelivery`.

**12. The whole plan is checked.** No line position is lifted twice or set down on twice; every position the entering
style wants a bin on ends with one (the plan sets one down, a follow-on brings it, or the bin standing there stays,
untouched); nothing is set down on a position of the leaving style whose bin the plan does not lift. A robot's own
set-down and pick-up at one node does not count. A plan that breaks it puts every action handling that position in
error, so START refuses it (rule 13); a position no action handles gets an action of its own in error. The line is
read by the one answer to "is there a bin on this node" (`binOnNode`: Core's bins record and this Edge's landing just
now; unsure reads a bin), REQUEST's, never the seat alone. A bin on a position only the entering style uses is Core's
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
`TestChangeoverRules_13_ATypeWithNoTripOfItsOwnIsRefusedByName`. One setup saves and still cannot be planned: an
entering style that names no inbound source (the save allows one on a staged 1-Robot or 2-Robot Swap and on any
Index Swap) where its trip fetches from the source.

**14. A normal swap is these same rules with one style on both sides.** One builder per swap type takes the leaving
and the entering claim (`swap` in `material_orders.go`: `singleRobot`, `twoRobot`, `pressIndex`, and `out` and `in`
for a Sequential position), and a normal swap passes its claim as both (`normalSwap`). The two differ in three
places, none inside a builder: the wait's release (Swap, or a changeover's Ready); where the new bin waits, which is
rule 6 for both, a normal swap asking it with its claim on both sides (`normalWaitsAt`), with Core's node kinds as the
request holds them (`Deck.Kinds`); and how the orders are packaged (a normal swap's receipt is `confirmPolicy`'s, a
changeover's is the cutover, `assignSwap`). A Sequential position's normal swap is its out and its in as two
orders, the in made at the out's release; a changeover chains them in one order, and at the parked side of a produce
pair lifts the on-deck empty. Tests: `TestParkVectors_AreTheBuildersShapes`, `TestSwapWireGolden`,
`TestChangeoverRules_Table`.

**A tool change** is not a swap type: it is a fact on a position, the leaving claim's mark, and the planner reads it
before it asks the swap type (`planNodeActionIn`). A position the tool change clears and refills gets the tool
change's one trip, built once (`planClearingAction`): take the old cart out to the leaving claim's outbound
destination, lifted at START, then fetch the new cart, hold it for Tooling done and set it down (`toolChangeTrip`,
its two parts `takeOut` and `bringAndHold`). At the parked side of a produce Sequential pair the take-out lifts the
on-deck empty and the order names no part, as the swap's trip there does. Its swap type's trip is never built, so a
marked position never needs that trip's fields; a carried-over part makes its round trip instead. The trip is refused for its own fields, naming
the tool change: the leaving style's outbound destination, and the entering style's source where no staging or kept
spot holds the new cart. A marked position the entering style leaves is a drop of the take-out alone, lifted at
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
`TestToolChange_NothingPickedWaitsAtTheSource`, `TestValidateNodeClaim_AToolChangeWithNoPickSaves`. A kept spare on the node a position
holds on: the entering style's is its incoming bin, lifted and held there (decided as every leg decides a spare,
`withSpots`); a leaving style's that the changeover sends back is carried out by that leg before its hold, and START
orders no return for it; the keeper orders the next spare once the leg has moved the held one to the line. The
table's end column (`rulesHeldAtOnce`) counts the Tooling done holds and kept spares standing on each staging node at
that release and finds at most one. It does not count a carry-over's carts: on a two-position press a carry-over sets
both positions' carts down at one staging node today.

## Reading the line

A plan reads what stands on each changing node once (`ApplyNodeState`, over `nodeStateAt`), after the press positions
are decided, so each position is judged by its own seat.

**The carrier rule.** Whether a bin the plan leaves for the entering style is one its part may ride is Core's rule,
`protocol.MayRide`, asked on the Edge over the catalog Core sends with the node list (`ridesStanding`, beside
`partPermitsCarrier`): a part with carriers listed rides only those, and may list several; a part with none listed
rides anything. Core's fence and the Edge run the same cases (`shared/carriervectors`). The bin is
the one standing there, of the type Core's bins record names (`nodeStateAt`); where the record names none, it is one
the leaving part could ride, so the entering part must ride every carrier the leaving part may. Rules 1, 2, 9 and 10's
parked side ask it (`ridesBinAt`). Before Core's catalog arrives an Index changeover is refused and a Sequential
parked side is swapped.

**Empty is add.** A Swap whose seat says its carrier has gone becomes an Add: a swap's legs lift before they set
down, and a lift at an empty node holds its reserve at Core with no limit. One press position's tooling Evacuate is
treated the same, and the tool change holds the Add's carrier at staging until the tooling is done
(`toolingAt.holdIncoming`).

**Already the new part is done.** A Swap or Add whose node already holds the entering style's part is planned
Unchanged and AlreadyDone, so a changeover planned again after a cancel does not swap again a node the first attempt
finished. The rule is narrow: consume on both sides (a consume carrier is labelled with its part on delivery; a
produce empty belongs to no style), one position (a paired claim is decided for the cell), there (the one answer,
`binOnNode`, reads a bin; a seat naming the part where Core reads none is a carrier moved off by hand), and known and
not drained (an unknown carrier plans the swap, and a drained consume carrier is a starved line). Tests:
`TestApplyNodeState`, `TestApplyNodeState_EmptyIsAdd_ThreeAnswers`.

## Not built

- **7, the other reading:** two robots when either style swaps with two and there is a place to wait.
- **11, a tool change's own rules:** the tool change keeps its own hold rule (`toolChangeHoldAt`), not rule 6's.
- **A robot waiting in a lane**, or at a group whose slots are in lanes: Core holds a wait at a group by its
  pickup's slot, but its send refuses a wait at a slot inside a lane, and the Edge cannot tell a laned group from
  the plant-wide node list.
