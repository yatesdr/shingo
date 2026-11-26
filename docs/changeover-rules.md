# The changeover rules

Verified against: f26517d2

What a changeover does at each line position of a process, and which of the rules the code keeps. The rules are
numbered as in the owner's draft (design round 12). A rule marked **built** is kept by the code named and pinned by
the test named. The rest are listed at the end as **not built**.

The code: `shingo-edge/engine/changeover_planner.go` (one position's plan), `material_orders.go`
(`buildChangeoverTrade`, the trade at a position both styles use), `changeover_spots.go` (rule 6),
`changeover_plan_check.go` (rule 12), `operator_changeover_start.go` (`refuseUnplannable`, rule 13) and
`flow_compose.go` (`planFindings`, the save preview's pair check).

The standing table, `TestChangeoverRules_Table` (`shingo-edge/engine/changeover_rules_table_test.go`), plans every
pair of swap types through the changeover preview, both roles, one node or two, each style staged or not, the same
or another bin type. Its rows come from the swap-type list, so a new swap type gets its rows and fails the table
until its answers are checked in (`engine/testdata/changeover-rules-table.golden.txt`).

## Built

**1, 2. Position by position.** A changeover is decided at each line position either style uses: the bin stays,
is taken away, one is brought, or the old one is traded for the new. The planner's diff decides which
(`DiffStyleClaims`; `TestDiffStyleClaims_Swap`, `_Drop`, `_Add`, `_Unchanged`). Kept as the code stood.

**3. The old bin leaves by the leaving style.** It is lifted at its position and taken to the leaving style's
outbound destination, and its order names the leaving style's part. Test:
`TestEveryChangeoverLegThatLiftsAnOldBinCarriesTheFromPayload`.

**4. The new bin arrives by the entering style.** It is fetched from the entering style's source, or from its
keep-staged spot, an empty on a produce line, and the fetch names the entering style's part when the parts differ.
Tests: `TestSingleRobotChangeover_TheFetchNamesTheIncomingPart`, `TestEveryChangeoverRefillFetchesAnEmpty`.

**5. Nothing is lifted from a position before the operator's release there.** In every changeover order, a lift at
a line position comes after a wait (the Ready release), except at a tool change's marked positions, which clear at
START. Kept as the code stood. No test asserts it; every row of the table keeps it (1,124 lifts at a line position,
each after a wait, read off the golden on 2026-11-26).

**6. Spots belong to the line.** At a traded position the new bin waits, in this order and no other: at the
entering style's own place (its inbound staging, or its source when it is a 2-Robot Swap set to No staging); with
none, at the leaving style's inbound staging; with none, at the node it is fetched from, when that node is one spot
(not a group or a lane, by Core's node list); with none, rule 8. A one-robot trade parks the old bin at the leaving
style's outbound staging, which every 1-Robot Swap that saves has; a row without one is refused by name (rule 13). A
borrowed spot is never a line position of either style and never a keep-staged spot. Whether a borrowed spot is
free is not checked before START: the set-down on staging reserves its slot, so an occupied spot holds the order at
Core as any staging does ("Waiting for a slot at ‹the staging›"). Tests:
`TestChangeoverRules_6_TheEnteringStylesOwnSetupComesFirst`,
`TestChangeoverRules_6_TheNewBinBorrowsTheLeavingStyleStaging`,
`TestChangeoverRules_6_WithNoStagingTheNewBinWaitsAtItsSource`,
`TestChangeoverRules_6_ABorrowedSpotIsNeverALinePositionOrAKeptSpot`.

**7. A trade is the leaving style's own swap**, as built: a 1-Robot Swap trades with one robot through the spots
of rule 6, a 2-Robot Swap with two, an Index Swap with its pair (or position by position when the bin type
changes), a Sequential A/B position with its own trip. The other reading (two robots when either style is a
2-Robot Swap and there is a place to wait) is not built; the table's `alt:` column says, per row, what it would
plan where it differs. Test: `TestChangeoverRules_Table`.

**8. With nowhere to hold the new bin, one robot takes the old bin out, then fetches the new one.** A 1-Robot or
2-Robot Swap trade reaches it only when neither style has an inbound staging it may use and the new bin is fetched
from a group (or a lane). The line stands bare longer, and the changeover preview and the Styles screen say so
before START, as a warning, never a refusal. The bin is fetched from the group after the release; no robot waits at
a group. Rule 8 goes when a robot can wait at a group (Core would have to give the wait and the pickup after it the
same slot, and look for an empty there on a produce line). Test:
`TestChangeoverRules_8_NoPlaceIsTheDirectTripAndSaysSo`.

**10. An A/B pair is two positions**, each with its own release and its own order. Kept as the code stood. Tests:
`TestPlanNodeAction_Sequential_IsPerNode`, `TestBuildSwapChangeoverSteps_Sequential_ParkedSideWaitsAtItsOwnNode`.

**12. The whole plan is checked: no line position is lifted twice or set down on twice.** A robot's own set-down
and pick-up at one node does not count. Built as a count, not enforced: `wholePlanDoubles` runs over every row of
the table (its `check:` column). It flags an Index Swap leaving into a style on the same node with the same bin
type, whose index pair refills the back position while another action handles that position again; those rows
keep their own ruling. Test: `TestChangeoverRules_Table`.

**13. If any position cannot be planned, START places no order** and names the position, the style and the field.
The save preview's pair check asks the same planner, so the Styles screen reports the same refusal before START. A
setup that works but runs slower gets a warning (rule 8), never a refusal. Tests:
`TestChangeoverFlow_AStartThatCannotPlanAPositionPlacesNoOrder`,
`TestChangeoverRules_Table` (every refusal in the table names its style and field),
`TestPreviewFlow_TheReadinessCheckAsksThePlanner`, `TestChangeoverRules_13_ASetupThatCannotBeSavedIsRefusedByName`.
A swap type with no trade of its own (the retired "simple", a loader's manual_swap, anything new) is refused, naming
the type; it is never planned as another type's trip
(`TestChangeoverRules_13_ATypeWithNoTripOfItsOwnIsRefusedByName`).
One setup saves and still cannot be planned: an entering style that names no inbound source (the save allows one on
a staged 1-Robot or 2-Robot Swap and on any Index Swap) where its trip fetches from the source.

## Not built

- **7, the other reading:** two robots when either style swaps with two and there is a place to wait.
- **9. A press moves bins forward only when both styles run the same press positions and every bin it moves is
  right for the new style.** The Index Swap's own planning stands as it was.
- **11. A tool change clears its marked positions at START; the new bins wait at staging until Tooling done.** The
  tool change keeps its own rule for its staging (`toolChangeStaging`), not rule 6's.
- **12, enforced:** START does not refuse on rule 12.
- **14. A normal swap is these same rules with one style on both sides.** The steady builders and the changeover
  builders are still twins.
- **A robot waiting at a group.** Core gives a wait at a group one slot and the pickup after it may get another, so
  a group is no place to wait (rule 6).
