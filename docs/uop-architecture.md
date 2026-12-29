# UOP Architecture

Verified against: 06dfde0c

UOP (Unit of Production) is one assembly cycle's worth of a part: what one cycle of the assembly that consumes it
takes. **Shingo never stores it.** Every stored count is what is physically there: a bin's, a lineside pile's, a pack,
a reorder point and a threshold are parts for a payload of one manifest line, and kits for a payload of several. UOP
is worked out wherever it is shown: the count divided by the payload's ratio, the whole part, with the parts shown
beside it ([Process semantics](#process-semantics) has the rule; owner, 2026-11-19). The names of the stored counts
still say UOP: [terminology.md](terminology.md#names-that-say-uop-and-hold-the-count) lists them. This document
describes how the count is tracked, mutated, audited, and propagated across `shingo-core` and `shingo-edge`. What a count triggers
(thresholds and cell autoreorder) is [uop-threshold-replenishment.md](uop-threshold-replenishment.md)'s.

## Ownership: Edge-authoritative, Core-aggregating

Bins are the unit of inventory. A bin's UOP count belongs to the physical container — not to the slot it sits in, not
to the order that's moving it, not to any cached projection. Movement does not change the count. Storage→storage
moves, supermarket→line, line→supermarket, complex two-bin orders: none of them touch the count. The count changes
only when parts physically enter or leave the bin.

The Edge is authoritative for the count of any bin physically at one of its nodes: its runtime row,
`process_node_runtime_states.remaining_uop_cached` for the bin bound as `active_bin_id`, is the source of truth for
at-node bins. Core counts it from the draws of the Edge's station log ("Whose parts", below). An Edge below the floor
(`protocol.FloorEdge`), which ships no log, is not counted: Core drops its bin deltas unread (the bin delta, retired,
below). A divergence shows as a `report_divergence` episode from the Edge's 60-s lineside report.

**What Core is authoritative for:** cross-station inventory aggregation, the manifest on a bin, the audit trail.
Edge owns the per-tick count; Core owns the inventory picture across all stations.

## The authoritative rows

Edge's runtime row is authoritative for at-node bins; Core's `bins.uop_remaining` aggregates across stations. Piles
have one writer, the Edge, and a mirror on Core.

| Row | Meaning | Sign | Authoritative for |
|---|---|---|---|
| `process_node_runtime_states.remaining_uop_cached` (Edge SQLite) | Count of parts in the bin currently at this Edge node | Signed; can go negative | At-node bins, this Edge |
| `bins.uop_remaining` (Core Postgres) | Count of parts in a physical bin, counted from the Edge's station log | Signed; can go negative | Bins in transit / at supermarket / cross-station |
| `node_lineside_bucket.qty` (Edge SQLite) | Count of parts on a lineside bench (a pile), per (node, payload, state) | Non-negative | Piles; the Edge is the only writer |
| `lineside_buckets.qty` (Core Postgres) | Core's mirror of the Edge's piles, per (core node, payload, state), set from the Edge's levels | Non-negative | Nothing: a mirror |

Bins can go negative because real-world bins overpack and underpack. A nominal-1000 bin might physically hold 1005;
the next nominal-1000 might hold 995. The system tracks reality, not the nominal. Over time, the discrepancies wash
out at the inventory aggregate level.

Piles stay non-negative because they're counts of parts on a bench — you can't have a negative number of parts in
front of you. A tick drains the active pile first and never below zero; the rest goes to the bin.

A pile is **active** from the pull until its process's next cutover (every active-style flip: the changeover cutover
and the admin style flip). At the cutover every active pile at the process's nodes becomes **stranded**
(`engine/lineside_strand.go`): a permanent record, labelled a count anomaly at cutover, that never drains, never
counts on either side and never revives when the style comes back. Stranded is a state on the row, set by the Edge.
Operators run out what they pull, so a leftover at cutover is most likely the size of a declaration error. The next
pull of that part makes a new active pile.

The plant-wide inventory invariant is approximate:

```
total physical UOP ≈ sum(bins.uop_remaining) + sum(lineside_buckets.qty WHERE state = 'active')
```

The bin-sum term drifts signed in either direction over time as overpack/underpack accumulates and washes out, so
trends matter more than instantaneous values.

## Package structure

UOP state mutations route through dedicated packages on each side. The packages own the chokepoint; everything else
(engine, www, messaging, dispatch) depends on the narrow interfaces.

### `shingo-edge/uop/`

The Edge-side mutator. Holds:

- `Mutator` — the public type carrying the intent verbs, grouped by concern into the sub-interfaces of
  `interfaces.go` (below), composed by `Sink`, which the engine holds.
- `accumulator` (unexported, `accumulator.go`) — per-bin signed-delta accumulation, and per-pile dirty marks: each
  flush sends one level per changed pile row, read from the table at flush. Periodic flush to the outbox; an entry
  is cleared only after its enqueue succeeds. `pending.go` gives the lineside report a snapshot of what is not yet
  flushed (`Sink.WithPending`), so the report states each seat's count as of the carrier's flushed sequence.
- Narrow store interfaces (`store_iface.go`: `runtimeWriter`, `bucketStore`) so the package never imports engine.
  `*store.DB` satisfies both at the composition root.
- `archtest_test.go` — CI tests: no production file outside `uop/` records a delta directly (every emission routes
  through a named verb), and only the known files write `node_lineside_bucket` (the pile store, and the process
  store's process and node deletes, whose levels the node retire sends), so every pile write marks its level.

### `shingo-core/uop/`

The Core-side applier, `InventoryDeltaService` (`applier.go`; `service.InventoryDeltaService` aliases it):

- `CountedTx` runs the effects of each stroke the station's log moves a cart's count by (`stationlog.Page.Effects`):
  a produce stroke's bind, the negative crossing, and the capture clear (below), in the page's transaction. A bin's
  count moves only on the log; Core drops an `inventory.bin_uop_delta` from an Edge at the floor unread (the bin
  delta, retired, below).
- `ApplyLinesideBucketLevel` receives `LinesideBucketLevel` envelopes and sets the `lineside_buckets` mirror row to
  the level under a seq guard (one UPSERT, or a DELETE at 0), writing a `lineside_drain_ledger` row when the level
  carries drains. Core never writes a pile.
- `ManifestClearer` — the narrow interface whose `ClearForReuseAtTx` fires `BinManifestService`'s clear inside the
  page's transaction. Atomicity is load-bearing; a crash between the bin update and the manifest clear would
  leave a bin with `uop_remaining=0` but a stale manifest.

Audit table writes (`bin_uop_ledger`) live in `shingo-core/store/audit/`, shared infrastructure: the applier writes
it, and so does `BinManifestService` (manifest imprint, manifest clear, partial-back sync, release override).

### Intent verbs

Engine and other callers route every UOP state mutation through a named verb on `uop.Mutator` (Edge) or
`uop.InventoryDeltaService` (Core). The Edge surface, by sub-interface (`interfaces.go` is the roster):

| Sub-interface | Covers | Verbs |
|---|---|---|
| **Ticker** | the PLC tick path's pile marks (`tick.go`), called from `wiring_counter_delta.go`; a stroke reaches Core as its draw row in the station log | `Consumed` (marks the active piles' drains), `Produced` (marks nothing: a produce node has no pile), `Fallthrough` (the pile drains, when no active-pull consume node is visible) |
| **SlotWriter** | `process_node_runtime_states` writes, one store statement each | `Land` (bind the carrier Core placed, refusing an older placement: `processes.BindLanding`), `CountFromCore` (a number Core set for a bin, with its generation and the claim; `processes.CountOnto` says where it lands: at the seat holding the bin, that or one still empty as read, or binding it at an empty seat or, for a LOAD, at any), `LeaveSeat` (pointer and count together, only while the seat holds the cart the act read; claim and `active_order_id` left alone; the pickup's also stamps the lift), `SetClaim` (the claim only, never the count) |
| **Capturer** | the release's capture (`capture.go`) | `CaptureToLineside`: add each part's qty to its active pile (never a stranded one) and mark its level; the bin's reduction reaches Core as the release's capture row in the station log, which names the bin the release worked out, whatever the seat binds |
| **Piles** | pile writes made outside the capture and the tick (`piles.go`) | `PilesChanged` (the caller wrote the rows — the cutover's strand, the admin Clear, a node retire and so a process delete), `ResendLevels` (boot: every row's level, unconditionally) |
| **Pickup** | the robot's lift | `OnBinPickedUp` (flush the pile levels before the seat lets the carrier go) |
| **Boundary** | non-UOP orchestration boundaries | `MarkAttributionBoundary` (flush before the A/B active-pull flip, `commitFlip`; engine owns the flip, UOP owns the flush) |

## Wire envelopes

Two envelope types carry inventory-state changes between Edge and Core, plus Core's count announcement. Their
fields are generated in [wire-protocol.md](wire-protocol.md) (`LinesideBucketLevel`, `BinPickedUp`,
`UOPAdjustment`).

### The bin delta — Edge to Core, retired

Subject `inventory.bin_uop_delta`, sent only by an Edge before the station log (an Edge on the log carries its last
nets once, in its cutover row). Protocol no longer declares the subject or its type, `BinUOPDelta`. Core receives it
from an Edge below the floor (v0.23.1 and older) and drops it without a word: its delta applier, which applied each envelope's
running `Net` to the bin under a per-scope `SequenceID`, is deleted, and a bin's count moves only on the log.

### `LinesideBucketLevel` — Edge to Core

Subject `inventory.lineside_bucket_level`. The level, not the change: `Qty` is the sum over every Edge process node
carrying that core node name. Core sets its row to it, so a lost or late message cannot drift the mirror; a seq that
went backward with a later window (a restored Edge) is applied and re-anchors. A pull (bin to bench) and a strand
(a count correction) are not consumption and carry `Drained` 0.

Manual-swap nodes have no PLC and never have piles.

### `BinPickedUp` — Core to Edge

Subject `transit.bin_picked_up`. When a pickup block finishes, Core lifts the bin (`BinService.Lift`): one
transaction moves it to `_TRANSIT` and writes this message, carrying the cart's `Epoch` (a lift ends no generation:
`delta_epoch` is the cart's load), `PickedUpAt` (the lift's time, which no Edge reads), and `PlacedSeq`, the placement
stamp the lift's own UPDATE drew (after the landing it ends, before any landing that brings the carrier back). It goes by place and by
order (`pickupStations`): to each station claiming the seat the bin left (with none, and no order station, the
landing's last arm: every Edge), and to the lifting order's station; off a node that is not a seat, to the order's
station alone. The seat's address rides the lift's UPDATE (`bins.Lift.From`), so the addressing costs no statement.

The Edge's handler (`engine/handler_bin_picked_up.go`) flushes (`OnBinPickedUp`) and leaves the seat
(`LeaveSeat`), remembering the cart and its generation as the one that left. A stroke the Edge counted before the pickup reached it is charged to
the cart the seat still held, and its draw row names that cart; the Edge takes nothing back. Core places a lift's
late draws by the log's verdicts at the seat.

### Dedup

`inventory_delta_dedup` records `last_seq` per `(station, scope_kind, scope_key, epoch)`. A pile level
(`LinesideBucketLevel`) claims its seq there. The bin scopes are the cursors the deleted delta applier left: a count
correction writes `bins.uop_remaining` directly and reaches each station it is addressed to as a `UOPAdjustment`.
The copy to the station whose log the count was declared at names that row (`LogEra`/`LogID`), and the Edge applies
it there, rebased by its seat's rows since (`countAtRow`). A line's count that comes behind a correction of the bin as
of a later row names the last row Core has, and the bin's count as of it (`stationlog.CountToldPast`), since the seat
takes none as of an earlier one. Any other copy is fenced at the net that station's stream
was at (`AsOfNet`/`AsOfSeq`; net 0, seq 0 for a station with no messages applied in the generation, as after a reset,
which bumps `delta_epoch`); an Edge below the floor rebases on it, and a current Edge writes it as stated.

## Whose parts

A station that ships its log (`protocol.LogPage`) has each draw judged at Core against the placements Core holds at
the draw's seat node (`stationlog.whoseParts`), by stamp and log position; no clock decides which cart. The page apply
judges each draw it stores, and each hold carried onto a cart, and stores the verdict once by the row's key in
`station_log_verdicts`, with a capture's parts taken off its cart. The verdicts are the live count: the apply adds
each draw a verdict charges to its cart (`stationlog.CountsSQL`), from the station's cutover row on for an Edge
upgraded from the delta stream, which carries what the stream left Core short of.

A row at fault as it is stored, judged or counted (bad data, a broken constraint, a panic) is set aside: the page is
applied again without it, so every other row counts what it would have, and the row is kept in
`station_log_exceptions` with why (`stationlog.rowSteps`). So is a row that counts parts and whose body Core cannot
read. Its parts are on no bin until the bin is next loaded or counted. A fault no one row owns, a lost connection, and
a cutover row that cannot be stored fail the page: nothing of it is written, and the station's log waits there.

Rows the station itself no longer holds do not stop its log. Its purge takes what Core has applied, so a Core put back
from an older copy, or a new one, asks for rows that are gone. The station sends the next rows it holds and says how
many are gone below them (`LogPage.gone`); Core keeps those as one lost range beside the rows set aside and goes on.
Core Health names it at once, for what the rows counted is on no bin.

For a draw D (id d, told stamp t) and a placement P that left or reached the node (stamp s, applied row a): P is
**before** D when s <= t or P is the upgrade's row; **after** D when d <= a with a in D's era; otherwise
**unordered**. A placement applied in another era than the draw's (an Edge writing in an era below Core's) is never
after it: the verdict cannot say, so it does not say a wrong one. C is the cart at the node after the before-placements in stamp order; E is the seat's cart on the
draw (open or closed); U is the unordered placements, less a reseat of E. A draw **charged a cart** when the rule
charged the seat's cart with parts, and is **no cart** when it logged its parts against the position or the no-cart
stretch (`stationlog.effectOf`). A stroke of a wrong part goes to the ledger: its draw is neither, moves no cart and
stands on none. The rows, in order, the first match ending it:

| Row | When | Verdict |
|---|---|---|
| 0 | the seat has no told stamp | stands, not judged |
| 1 | t is above every placement Core holds at the node and above Core's lowest stamp: Core's record there is older than what it told the seat (a restored Core lost the stamps its catch-up moved past) | stands, on the Edge's word |
| 2 | D is a catch-up that charged a cart, or was no cart with an arrival in U; and a cart word moved the told stamp since the stop (or the Edge kept no told stamp before the stop), or U is not empty | a catch-up: charged to the one cart that arrived in its stretch (the placements stamped above the told stamp before the stop, before D or in U, less the upgrade's row) when that cart carries D's part, a robot landed it (`helpers.RobotLanded`: `bin_placements.source` `arrival`, `observed` or `completion_repair`; a cart made at the seat, or set there by a person or by `BinService.Move`, keeps its count) and it did not leave again in the stretch, the rest: L less what the split took ("The split" below); otherwise unplaced, flagged, keeping the rest as its parts |
| 3 | U is empty and E = C | stands (a catch-up less what its split took, "The split" below); at a consume seat a bin left, charged to that bin ("The gap" below) |
| 4 | U is empty and E differs from C | the seat is corrected to C; D is flagged if it charged a cart or was no cart, stands otherwise |
| 5 | U is one arrival, of a cart carrying D's part; E and C are none; D was no cart | charged to the arriving cart |
| 6 | D charged no cart | stands |
| 7 | C is E, U is the one placement that ends E's stay (its lift, or another cart's arrival), and D charged E | waits for the seat's next cart row (`stationlog.settleWait`) |
| 8 | anything else | unplaced, flagged |

Row 7's wait stands on E when the seat's next cart row (the next told row at the node) carries the lift's stamp,
whatever its word (a pickup, a retire, or the seat repair's `repair` when it heals the lift), and no start row and no
"Core not heard" row lies in the log between the lift's applied row and it; otherwise it is flagged
(`TestWait_ALiftTheSeatRepairHealedStandsOnItsStamp`). A wait that outlasts `stationlog.WaitAcks` heartbeat acks, or meets the seat's deletion, ends
flagged, "no cart word followed".

**The gap** (`stationlog.chargeGap`). The strokes a consume line makes after its bin's pickup and before the next bin's
set-down are parts of the bin that left: the operator had them at hand when it went. Such a draw is row 3 with no cart
on either side, and it is charged to the bin whose stay at the seat ended last, below zero if need be, in that stay, so
the bin's RELEASE comes before it whichever reaches Core first (`TestGap_StrokesAfterThePickupChargeTheBinThatLeft`).
Charging stops, and the strokes go on no bin, once (`TestGap_ChargingStops`, `TestGap_OnePackIsTheMost`):

- the next bin is set down there: the table's other rows decide from then on;
- the bin that left is set down at a claimed position, or a count is declared for it: a load, a clear, or a person's
  count. Its own RELEASE is not one, however late;
- the gap has charged one pack of the part. The stroke that reaches the pack is split.

None is charged to a retired bin, for a part the bin did not hold, for a part with no pack, or at a produce position
(`TestGap_WhatStaysOnNoBin`). A catch-up counts as a gap's when its whole stretch was in it; one whose stop began with
the bin at the seat is the split's. The bin's row is locked first, so a set-down at another station beside the page is
waited for, and that station is told the count the bin then keeps (`TestGap_ASetDownCommittingBesideThePageStopsIt`).
/inventory's Parts with no bin counts only what no bin was charged (`stationlog.NoCartSince`).

**The fold** (`stationlog.Fold`) is a cart's count from its parts: the latest count declared for it plus the parts of
every standing or charged-to verdict after it. Each declaration op (`audit.DeclarationOps`) records its count in
`bin_declarations` with an anchor: an Edge's count at the log row it names (a RELEASE's row, a count's head as it was
asked, a produce RELEASE's ingest at the head after its seat closed); a count made at Core at the applied row of the one station claiming the cart's node, whatever its era (era 0 and row 0, before any row of its log, for a station that has sent no page: `TestDeclaration_ACountAtCoreBeforeAStationsFirstPageCountsItsDraws`); none elsewhere. At the upgrade, Core v213 declared each cart
that had no declaration at its count, anchored as a count made at Core (op `upgrade`, which its down step deletes); a
station's cutover row then declares its carts at that row, the later declaration
(`TestCutover_ADeclarationBeforeTheFirstPageGivesWayToTheCutover`). A bin made since is declared at its creation, op
`created`, anchored as a count made at Core: at 0 by the creates on Core's pages (`store.DB.CreateBinsAt`,
`TestCreate_EveryBinStartsDeclaredAtZero`); a bin the dev seeder makes declares none
(`TestSeedCore_NoBinStartsFromACountDeclaredAtNoStation`). The latest declaration is the one in the cart's latest stay (its placement stamp), then at one station the highest
anchor. A verdict at the declaration's station is after it when its row is above the anchor; at any other, when the
cart's stay there began after the declaration's stamp. A row of an era Core closed counts on both sides of the close:
the rows at or above it are ones the Edge's file lost, which it never sends again, and what they counted stays
counted. The first count of each counter after a close is flagged (m6_row 9) and moves no cart. A draw charged to an arriving cart (row 5, or a catch-up at row 2, of the rest its split leaves) is charged what the
count rule charges with that cart on the seat at its folded count, so a strict pack caps it. It also counts the parts the flagged rows
after the declaration charged the cart on the Edge (`stationlog.Folded`'s `Flagged`; a first count after a close is not
among the rows that count, nor is a catch-up at row 2): /inventory's doubtful list names such a cart, "19 parts not
placed", until a count is declared after them. Parts the station drew at a seat on another cart than the one Core held
there (row 4) are on the line of the cart Core held, in the same words (`stationlog.SeatParts`,
`TestDoubt_ASeatsPartsListOnTheBinCoreHoldsThere`).

**The stored count is the fold.** Core keeps each bin's count twice: the fold, worked out when asked, and the stored
count (`bins.uop_remaining`) every other reader takes. Each writer of the stored count keeps the two one number, and a
new one that does not fails `TestBinCountWriters_EveryStoredCountIsTheFoldsOwn`: the page apply adds a draw where the
bin's latest declaration precedes it; a declared count is written as declared, and at a row of a station's log folded
from there, so a stroke after the row counts once whether the page or the count reaches Core first. That holds for a
bin released empty too: its 0 stands at the RELEASE's row and the strokes made before the robot took it put it below
zero. Opening /inventory folds every bin Core holds but the retired (`stationlog.FoldBins`, in one snapshot with the
stored counts, so a page part-way through is read whole or not at all) and its doubtful list names each whose two
counts differ, with both: "reads 480, but its last count and the parts since come to 500", the stored count first. It
corrects neither. The line leaves at the bin's next count, clear, load or release. A bin with no declared count has no
fold to compare.

**The split.** A catch-up whose draw carries the seat's cart and count when its stop began (`cart_before`,
`count_before`: c) splits its lump of L parts (`stationlog.splitOf`). n is the count of that cart's end: the latest of
its RELEASE rows at the seat and its person's counts there (the count row a Material page release writes,
`stationlog.personsCount`), below the catch-up and above the told row that told the seat its stamp before the stop
(`stationlog.endOf`, `TestSplit_AMaterialPageReleaseIsTheOldBinsEnd`); with none (the cart left with no release), n
is c. What the cart's record lost inside the stretch,
c − n (n − c on a produce seat), clamped to 0 and L, is taken as used from it, and the old cart's count is never
changed. The rest, L less it, is worked out once, whatever the verdict (`stationlog.judgeOne`):
- a catch-up charged at row 2 to the one cart that arrived is charged the rest. Old cart 400 at the stop, released
  empty or under its count, lump 1,000: the new cart takes 600; a lump of 300: nothing, with no fall back to the
  lump; typed 150: 750. Released at the station's own number (c − n is 0), gone with no release, or no cart at the
  stop: L. A release before the stop left the seat's count at n (the Edge's
  `TestRelease_TheSeatReadsTheReleasedCount`), so it takes nothing. Where no robot landed the one arrival (made at
  the seat, or set there by hand), or two carts arrived, the rest goes on no cart: the draw is flagged at row 2, the
  arrival keeps its count and is listed "600 parts read late put on no bin"
  (`TestSplit_ABinNoRobotLandedKeepsItsCountAndTheRestGoesOnNoBin`).
- a catch-up standing at row 3 on the cart itself (released in the stretch, no swap yet) takes only the rest: the
  release took those parts off already. No count goes onto a cart a person cleared: released at 0 with parts past
  what it held, the draw is flagged at row 2, "a catch-up that counted past what its seat's cart held when a person
  cleared it", keeping the rest, and the cart stays at 0.
- with no next cart (the old cart released and lifted, nothing come since), the rest stands on no cart, nothing is
  flagged and the released cart is not listed: the line ran on with no bin. The Lines table's parts with no bin at
  the seat read the rest (`stationlog.NoCartSince`); with the cleared cart still at the seat the draw is flagged as
  above, and the Lines table reads nothing there, the node holding a cart
  (`TestSplit_ABinReleasedEmptyWithNoNextBinLogsTheRestOnNoBin`).

A catch-up's verdict that moves no cart (flagged, or standing on none) keeps the rest as its parts.

What the split took is recorded on the old cart's ledger once, on every verdict, whenever it took parts
(`stationlog.Page.Absorbed`, which the log page handler sets to `service.RecordCatchUpAbsorbedTx`;
`TestCatchUp_TheOldBinsEndIsRecordedOnceOnEveryArm`): an observation row, op `catch_up_absorbed`, at the cart's count,
which it does not change, its metadata naming the catch-up's row, the row of the end whose count the split read
(`release_row`: its RELEASE or a person's count), the parts, the cart charged the rest (0 for none) and the rest
(`TestCatchUp_TheNewBinIsChargedTheLumpLessWhatTheOldBinLost`,
`TestCatchUp_AReleaseInsideTheStretchIsNotTakenOffTwice`; on real rows, from an Edge's read-failed stop to Core, with
Core's words reaching the Edge before the read and after it, produce and consume:
`TestScenario_CatchUp_ASplitLumpEndsTheSameWhicheverArrivesFirst`). The parts it took as used are not also missing:
the discrepancy list (`audit.ListBinUOPDiscrepancies`, `GET /api/audit/discrepancies`, its one reader) takes them off
the parts of the release declared at that row that left uncounted; with no next cart, the released cart's parts are
not called missing (`TestSplit_ABinReleasedEmptyAndLiftedWithNothingArrivedIsNotMissing`). Old cart 400 released under its count, a lump of 300: 100 missing (the row
reads 100 to 0, `catch_up_used` 300 in its metadata); a lump of 1,000: none, and the release is not listed
(`TestApiAuditDiscrepancies_ThePartsASplitTookAsUsedAreNotMissing`). The FIFO-date rule reads past the row, as past
any row about parts alone (`audit.RecentCarrierRows`).

A catch-up at row 2 is listed by its row, not by the fold (`stationlog.CatchUpBins`): the cart it was charged to,
with the parts charged of the rest, "1,024 parts read late put on this bin"; the cart at the seat when its stretch
began, which left in it, with the lump, "left before 1,024 parts were read late"; for a catch-up charged to no cart,
every cart at the seat across its stretch, with the rest its verdict kept, "1,024 parts read late put on no bin". A
cart named with no parts is not listed. Each stays listed until its own next declaration after the catch-up's row, by the fold's
test (`Declaration.precedes`). A cart other than the one charged is not listed where a person confirmed its count
after the told row that began the stretch: a release at 0 (empty, or under its count), a count made at Core or at
the station's count door, or a release at a count the person typed in place of the station's own, which Core tells by
the override row it writes when the release's `Count` differs from its `CountSuggested`
(`BinManifestService.AuditReleaseOverride`). A release at the station's own number confirms nothing
(`TestDoubt_ACatchUpListsItsBinsUntilEachIsCountedOrConfirmed`). The cart a split charged is not listed either where
a person confirmed the count of the old cart's end the split read (a confirmed declaration anchored at that row):
neither cart is listed, though the split is not exact (parts read between the person's count and the cart's lift are
in the rest, on the cart charged). Released at the station's own number, gone with no
release, or with no `count_before` on the draw, the split took nothing it is sure of, and both stay listed
(`TestDoubt_ASplitAPersonConfirmedListsNeitherBin`, which also holds a release whose message reaches Core after the
page: the charged cart is listed with its charge until Core takes the release).

**Corrections** (`station_log_corrections`) are what Core tells a station of its seats: sent after the page that
writes them commits and on the station's heartbeat (`messaging.NewLogCorrectionSender`). A correction says only which cart is at the seat (row 4: Core's cart, none included) or that cart's
count as of a row of the station's log: the folded count of a cart a re-placed draw moved (the arriving cart of row 5 or row 2; the Edge's cart
of a flagged draw; the cart a split catch-up stood on at row 3), as of the page's last row, and only while that cart is still the one at the seat
(`helpers.WriteCorrectionTx`; the latest placement at the node) and has a declaration: every bin should have one
from its creation (op `created`) or from v213 (`TestCorrection_ABinMadeSinceTheUpgradeIsCorrectedWhenASplitChargesIt`),
and a cart with none folds from no count Core knows, so it gets no count correction, its seat keeps its own count
until a person counts it, and Core logs the cart (`TestCorrection_ACartWithNoDeclarationGetsNoCount`); and a count made
at Core at the node of the one station claiming it, as of its anchor (before any row, for a station that has sent no
page). The station adds its own rows after that row to it. Where the station has more than one seat on the node
(several of its processes claim it), a correction is listed, never to be sent: Core cannot say which seat it is about.

A seat correction is one row per **disagreement** (`helpers.WriteSeatCorrectionTx`): a seat (station, node, seat)
holding one cart where Core holds another, the two carts recorded (`seat_cart`, `cart`). It opens at its first row-4
draw. A later row-4 draw at the seat with the same two carts moves the row's last row (`as_of`) in place. It closes when
a draw at the seat stands on row 3, or a person's count is made there (a count row, or a bind by count, whose actor is
not Core's lifecycle); a row-4 draw after that, or with other carts, opens a new row. Each draw keeps its own verdict,
so the verdicts, not the corrections, say how many draws a seat flagged. A count correction comes of a page that
re-places a cart's draws, or of a count made at Core; while unsent it moves in place to Core's later count of the cart,
and once sent the later count is a row of its own, at the same row too (`helpers.WriteCorrectionTx`; the table's key
holds one unsent correction at a row). The corrections due to send (`stationlog.DueCorrections`) are the held ones not marked sent
(`stationlog.MarkCorrectionsSent`, `sent_at`) whose row counts (`stationlog.CountsSQL`); moving a row in place never
unmarks it, so a disagreement is sent once.

**Retention.** Core's daily pass, after the station log's 90-day purge, purges the verdicts decided and corrections
made or last moved over 90 days ago, but keeps every verdict a cart's fold may count however old: all of a cart never declared,
and each one after a declaration of the cart's latest stay (`stationlog.PurgeOldVerdicts`); and purges the
declarations made over 90 days ago, but keeps every declaration of a cart's latest stay however old, the stay its
fold starts from (`audit.PurgeOldDeclarations`). No cart folds differently after the purge.

## Presses in the station's log

A station writes a person's press (a LOAD, a CLEAR, a PUSH, a count) as a row of its log, kind `act`
([wire-protocol.md](wire-protocol.md), `LogPage`), while Core's heartbeat ack names its kind. The row stands among the
strokes round it, so Core knows which came before the press. Core keeps one row a press in `station_acts`, by station
and uuid; the request is the log row's body, and no copy of it is kept.

| Step | Where | What |
|---|---|---|
| open | the page's transaction (`stationlog.openActs`) | the press is kept at its row. One Core cannot read is set aside alone, as any row is |
| list | after the page commits, and on each heartbeat whose log Core answered (`stationlog.TakeActs`) | the station names the presses that wait. Only a press a list has named since its row came is run. One the station no longer names is closed and never run |
| run | a goroutine of the station's own (`acts.Runner`), started by the list | one at a time, through the door of its kind, the lowest row that may run first (`stationlog.NextAct`). A page or a heartbeat waits for none, and one station's press for no other's |
| close | the door's own transaction (`stationlog.CloseAct`) | once, at the row it was run at, with its answer on the outbox beside it: Core may stop anywhere, and the press is done and answered or neither |
| answer again | a heartbeat that still names it 55 seconds or more after the close; never a page | a closed press is answered as it was, with no door run. So a station that stopped before the answer reached it has it after its next start: it names every press of its log with no answer, one whose row it cannot read whole too (`engine.adoptActs`) |

**A press waits for the earlier ones at its window, on its bin, and the one it was pressed behind, and for no other.** So
a press that Core cannot do holds up its own window, and the rest of the station's presses are done meanwhile. A request
that names no bin waits at its window; one for a whole loader names no window either, and waits only for the one it was
pressed behind. Pinned by `TestNextAct_WaitsForItsWindowItsBinAndTheOneItWasPressedBehind`.

A refusal closes the press at once. A press Core could not do is tried three times, 55 seconds apart or more, on the
station's next lists, and the third try closes it: the health strip counts it, beside the rows set aside. A try that
the database connection failed is given back, fifteen times at the most (`stationlog.ActGivenBack`), about a quarter of
an hour of lists, and then the press is closed and counted the same way. While Core or its database is away nothing is
tried and nothing is closed.

**A press behind another is judged on what that one left.** The station names the press that still waited at the place
(`behind`). Where Core took that one, the later press stands on the load it left; where Core did not, the later press is
refused with it, since the person pressed it on what the first was to leave. Two are looked past, for nothing rests on
them: a COUNT, and a press of the later one's own kind, which says the same again (an UNLOAD behind a CLEAR: both are
`bin.clear`). The later press is then judged on what the press before *that* one left, and so on down, and with none
left on the load it names itself. So a CLEAR is done behind a COUNT that a person's count at Core overtook, and a PUSH
behind a refused LOAD and a COUNT is refused, for the bin was never loaded. A press behind one that Core does not know
is refused. Pinned by `TestRunner_ALaterActIsHandedTheOneItWasPressedBehind` and
`TestActs_ThePressesOfAPageUnderTheRunner`.

While Core still reads what waited for it after a stop, no press runs,
since the list that ends one may be among it (`Engine.caughtUp` starts them).

**A bin's trip out of a loader's window waits for a press that names the bin** (`stationlog.HoldsTrip`; the order's
cause is `press-waits`), because the robot would take away parts Core has not been told of. A LOAD holds the trip
however long the station is silent, and one Core gave up holds it until the bin is loaded or cleared, or a later press
on it is answered. Any other press lets the trip go after three heartbeats of silence, which the Stations page says.

## Process semantics

The rules the counting code is held to, each with its guard.

**A count is what is in the carrier.** A bin whose payload has one manifest line counts the parts in it; a bin of a
kit (several lines) counts kits. One whole number, stored on the Edge seat (`remaining_uop_cached`) and on Core
(`bins.uop_remaining`). The pack (`payloads.uop_capacity`), reorder points, loader and refill thresholds, the hold
limit and the lineside pile are in the same unit, so no comparison converts. A press that packs 800 fills a bin of 800
parts. A person types parts too (kits, for a kit): a LOAD, a count, a release, a pile, a pack, a threshold.

**UOP is shown, never stored.** A payload's ratio is its one line's `parts_per_cycle`, at least 1, and 1 for a kit
(`protocol.UOPRatio`). A count reads as count ÷ ratio, the whole part, toward zero, with the parts beside it: never a
fraction, never a lost part (`protocol.SplitUOP`; the browser's twin is `shared/count.js`, and both are pinned to
`protocol/testdata/count-examples.json` by `TestCountExamples` and `TestCountJS`). At 8 a cycle a pack of 800 parts
reads 100 UOP, a bin pulled at 404 reads 50 UOP with its 404 parts beside it, and a typed 803 reads 100 UOP and 3
parts. At a ratio of 1 the count is the UOP and nothing extra is shown. Changing a ratio rewrites no stored number:
800 parts read 200 UOP at 4. The example runs through a real Edge and Core, each hop checked in both books and at
CMS, in `TestUOP_OwnersExample_StoresPartsReadsUOP` (integration).

**The ratio is an assembly consume setting.** `payload_manifest.parts_per_cycle` (the catalog line's
`PartsPerCycle`) is how many of the part one cycle of an assembly that consumes it uses, set by an engineer on the
part in Core. An assembly's consume spot draws its counter step times it (`handleConsumeTick`,
`handleABFallthrough`), resolved onto the claim when the Edge reads it from its catalog copy: one manifest line gives
its ratio, several lines or no catalog row give 1. An assembly that uses 8 a cycle runs 100 cycles from that bin of
800. A draw bigger than what is left takes the count below zero; nothing carries to the next cart. A press never
reads the number: a produce spot adds its step as parts. Guards: `TestClaimPiecesPerCycle_ResolvesFromTheCatalogManifest`,
`TestConsume_DrawsPiecesPerCycleAtEveryConsumePath` (the cell counter, the A/B fall-through and a station counter), and
`TestTickWalk_GoldenOverEveryClaimShape`, which holds every cell at pieces per cycle 1 to what it counted before.

**A stroke no cart took is its draw row.** Since K12 (D27 (1)) the Edge keeps no ledger of held, off-plan or "no cart"
strokes and releases none: the draw row records the strokes (`StrokeOutcome.Ledger`, a wrong part's) or the pieces
the cart did not give (`StrokeOutcome.Logged`, no cart of the part), and Core's verdicts place them
(`TestPinNoCart_AStrokeAtAnEmptySeatIsLoggedTheNextCartLandsFull`).

**A kit counts kits.** A payload of several manifest lines counts whole kits: a cycle takes one, so its ratio is 1
and its UOP is its count, and a line's pieces are the count times the line's parts per cycle (`protocol.LinePieces`).
A 60/60/120 kit cart reads 60 UOP. One integer cannot be pieces of two parts, nor a kit with parts pulled off it.

**Every reader that turns a count into pieces follows the same rule,** through `protocol/count.go` or
`shared/count.js`: CMS postings (`material.BuildMovementTransactions`; `TestBuildMovement_OnePartPostsTheBinsCount`,
and for a kit `TestBuildMovement_MultiPartTemplateProducesTwoRowsPerPart`), Core's inventory list and its export
(`TestListInventory_QtyFollowsUOPNotTheManifest`; its SQL is held to `LinePieces` by
`TestListInventory_AgreesWithTheCountExamples`), the Bins page and the payload form's readout, and the Edge's LOAD
screens and the line counts a LOAD sends (`Engine.loadManifest`; `TestLoadBin_BuildsTheManifestFromTheCatalog`). The
claim read's ratio is SQL, held to `UOPRatio` by `TestClaimPiecesPerCycle_AgreesWithTheCountExamples`.

**Produce spots of one part share a step.** The produce spots of a style that run the same part on one counter share
its step: a spot alone takes it all, and an A/B pair is one spot. A step that does not divide gives each spot the
floor share and the remainder to the first spots in node order. Spots running different parts are not grouped: when
a die makes LH and RH halves into different bins, each receiving bin takes the whole step — one physical cycle,
several bin-level increments. Per-part details live in the manifest. Guards: `TestShareStep_SumsToTheStepFloorFirst`,
`TestProduce_TwoSpotsOfOnePartShareTheStep`, `TestProduce_AnABPairIsOneSpot`.

**The PLC is the truth for a tick.** The Edge computes each delta from the last-seen counter value
(`plc.CalculateDelta`). A 16- or 32-bit rollover below the jump threshold counts as the wrap; a backward count is a
counter reset, whose delta is the new count; a jump past the threshold is counted whole. The anomaly label
(`reset`, `jump`) is a record only: every consumer counts the delta.

**Bin transition for tick attribution is the bin physically leaving the slot, not the operator's release click.**
On the consume side the boundary is the lift: every tick charged before it is the carrier's, and the window after
it is not (`BinPickedUp`, above). The release commits the bin's final-state intent — its declared count, or a
capture to lineside — but does not stop tick attribution: cells routinely finish in-flight cycles between the
release and the physical pickup, and those ticks belong to the released bin. If the operator pulled parts to a
lineside container, those parts are captured into the node's active pile by the release, and subsequent ticks
decrement the pile first before touching any bin's count. The pile is location-bound (it lives at the slot, not the
bin), so it continues to drain across the bin transition, and through a changeover window, until the process's
cutover strands it. On the produce/manual_swap loader side, the operator's LOAD is the boundary — there is no
release/pickup gap there, because the loader physically loads the bin at that moment. For A/B cycling pairs, the
boundary is the active-pull flip, preceded by `MarkAttributionBoundary` to ship pending deltas under the outgoing
attribution context.

**Manual swap nodes have no PLC.** All state changes on manual-swap nodes (loaders, unloaders) are operator-driven
asks to Core (`bin.load`, `bin.clear`), audited by Core in the same transaction. They have no lineside piles. This is
the legitimate exception to "deltas are the only mutation path": operator declarations are not PLC events.

**A count correction is a declaration.** A person corrects a count on Core's Bins page or at the line (the
`bin.count` ask, `Engine.RecordBinCount`). Core writes the new value to `bins.uop_remaining` directly, records it in
the audit trail, and announces it to the counting station as a `UOPAdjustment` naming the row of the station's log
it was declared at (`BinService.RecordCount`), which the seat applies there. No dedup sequence is touched.

**The last count wins, by when it was made.** A count made at Core stands at the row of the station's log Core had
applied, or at the row of a count of the station's Core has taken ahead of its rows, and is the later of the two.
While the station does not hear Core that row is behind the line, so when the station's rows arrive
(`stationlog.placeCounts`) the count moves up to the last stroke made before it: the strokes before it are inside it
and only the ones after come off it. A count pressed at the station before a person counted the bin at Core
(`LogAct.At`) is refused, and the refusal names Core's count and its time (`standsLast`). The
seat holds each count of Core's at the row it was made as of, one that names no row at the row the seat wrote for it,
and keeps the latest (`stationlog.countSupersedes`).
Core reads the station's clock by the offset the station measured on the last heartbeat Core answered within two seconds
(`EdgeHeartbeat.ClockOffsetMS`), so it is out by a second at most, and strokes made within that of the count can fall on
the wrong side of it. A heartbeat that waited moves nothing. A station's clock set during the cut does: the offset is
from before it. With the link up no clock is read for a count made at Core. A cut too short for the station to log
(150 s, `corecopy.FeedAsOfAfter`) leaves the count at Core's row.
Pinned by `TestScenario_LastCount_WinsByWhenItWasMade`, `TestScenario_LastCount_CoresCountIsLaterThanTheLinesItHolds`,
`TestScenario_LastCount_AHeartbeatTriedAcrossTheReconnect`, `TestUnheard_WithTheLinkUpNoClockMovesACount` and
`TestUnheard_AClockOffByMoreThanTheStrokesApartMisplacesThem`.

**A CLEAR or a PUSH behind a count that waits takes its number.** Both are presses of the station's log, and Core does
them in the order they were made: the count first, at its own row, then the CLEAR or the PUSH, so the bin is cleared, or
sent on, at the count less what was used since. The CMS departure, the ledger's `clear_for_reuse` row and the answer all
say that number. A count Core refuses, since a person counted the bin there after it, is looked past
([presses in the station's log](#presses-in-the-stations-log)), and the bin goes at that person's number. Pinned by
`TestScenario_CarriedCount_ThePressAfterItTakesItsNumber`.

**A press that ends a load stands at the row it was made at.** A line may draw from the bin on a loader's window. A LOAD,
a CLEAR and a home's clear are rows of the station's log like the strokes, so the strokes before the press stay inside
the load it ended, the cleared bin reads 0, and what the press books out is the bin as it stood. A PUSH ends no load: the
bin takes its strokes along. Pinned by `TestScenario_CarriedCount_StrokesBeforeAPressMoveNothingAfterIt`.

**The seat takes a press's number at that row too.** Core's answer to a LOAD, a CLEAR, a home's clear or a COUNT, and
its announcement of the same act, set the seat to the number and what the seat's own rows after the row have moved the
bin by (`countAtRow`), so the tile counts the strokes made while the press waited, as Core does. The second of the two
sets no number: the first stands as the later count, and an answer that comes second still gives the seat its claim, the
bin's new load and part, and its trip out. The answer to a press that is a row of the log (`protocol.LogAct`) names the
row its number is as of, the press's own or a later one (`protocol.ActAnswer`), and the seat takes it there with the row
that ends the press (`answerAct`), or neither. A press that names no row (an older station's) is written as Core stated it. Pinned by
`TestPressCount_TheSeatTakesItAtThePressesRow`, `TestHandleUOPAdjustment_ACountThatBindsIsAtItsRowToo` and
`TestScenario_CarriedCount_StrokesAfterAPressAreInTheSeatsCount`.

**Behind a LOAD that waits, the line draws what was loaded.** A seat that knows its bin is empty charges no stroke to it:
nothing there is drawn. A LOAD that is a row of the log fills the bin as it is pressed, and Core may answer much later,
so from its press the seat's strokes go to that bin as they would once it is answered: of the part loaded, at that
part's ratio (`askBook.loading`, read from memory). The bin goes below zero until Core's number lands at the LOAD's row
less those strokes. Where Core refuses the LOAD, they stay on the bin as it was. Pinned by
`TestActs_ALoadThatWaitsTakesTheStrokes`.

**Operator-trusted measurements.** A release's declared count is ground truth — it overrides the runtime cache.
Produce-ingest count uses the operator-measured runtime value at finalize time, not the template's `UOPCapacity`.

**Hold-and-replay gap handling.** The Edge runtime row carries a single bin pointer, `active_bin_id`. The release
finalizes the *outgoing* bin per its disposition and does **not** pre-load or stamp the incoming supply bin — the
new bin binds when Core reports it landed (`Land`). Between physical pickup of the old bin and delivery of the new
one, no bin is bound, and the two sides part. A consume tick drains the node's active pile first (the bench pile,
location-bound at the slot, so it covers the parts the operator runs during the gap); what the pile does not take is
logged against the position and the part, and nothing holds it: the next cart lands at its full count
(`Engine.chargeOrLog`, `TestPinNoCart_AStrokeAtAnEmptySeatIsLoggedTheNextCartLandsFull`). A produce stroke is held
(while a carrier is coming or the seat is between bins: below), accumulated into `pending_uop_delta` (a durable
column, with its part in `pending_uop_payload`) rather than charged to a departed bin or lost. When the next bin of
that part binds, the first tick applies `current + pending` and resets the hold to zero. A produce seat never sets
aside more than one pack (the claim's `UOPCapacity`), whether a carrier is coming or not: the stroke that would pass
it throws the seat's whole hold away (a `hold_dropped` `hold_cap` row) and the seat sets
nothing aside until another cart binds there or a person enters a count (Core's own lifecycle messages never lift
that stop); those strokes reach Core as one `no_bin` row per no-cart stretch (SPR
ALN_011, 2026-11-12). The hold replays only onto a cart delivered by an order the Edge holds that places a bin at the
node; any other bind (a cart placed or recorded by hand, a hand load, a set-down naming an order the Edge does not
have) drops the standing hold in the bind's own transaction with one `no_carrier` row, and ends the no-cart stretch.
A count a person enters (the bins page, the line's Record Count) writes the count and clears the seat's hold in the
same write, at any count, and lifts the stop; on a seat with no cart bound it binds the counted cart, its pile dropped
in the bind's write. One made as of a row of the station's log (a press that waited, a count at Core) clears what was set
aside by that row; the parts set aside after it stay for the next stroke (`stationlog.HeldSince`,
`TestActs_ThePileKeepsWhatWasMadeSinceThePress`). Core's lifecycle announcements never touch the hold or the stop, and
never bind an empty seat.

**A produce hold has a part, and waits only for a coming carrier.** A hold records the part of the ticks it holds
(`pending_uop_payload`) and replays only onto a bound bin of that part; a bound bin of another part takes the tick
alone and the hold is kept. With nothing chargeable, a produce tick first asks whether a live order is placing a
carrier at the node (`Engine.carrierComing`). If one is, the tick is held when the hold is empty or of its part;
beside another part's hold it is neither held nor charged, logged once per episode (`noteUnheldTick`). If none is, the
tick is logged and not held, a standing pile is dropped with a `hold_dropped` row, and the stretch's strokes go as one
`no_bin` row when it ends. A seat between bins (its last carrier departed through Shingo, `betweenBins`) holds with
none coming; the stranded monitor's produce arm (`sweepProduceHold`) drops any other such pile between ticks and at
boot. A carrier coming does not lift the one-pack cap (`TestThrowAway_ACarrierComingNoLongerGrowsThePile`,
`TestHoldCap_EverySiteStopsAtTheSameNumber`). A strict seat (`NodeClaim.StrictPackApplies`) stops at the pack: the bin
takes what fits and the rest waits for the next bin of the part (`chargeStrict`, `splitStrict`); nothing is written
down, and what fits nowhere is dropped with a `hold_dropped` row. A sequential flip carries the released position's
hold to its partner by the same arms (`carryFlipBucket`): the partner's bin takes what fits; a carry that would take
the partner's pile past one pack throws that pile and the carried parts away as one `hold_cap` row naming the flip and
its order, and stops the partner; a stopped partner sets nothing aside, so the rest joins its no-cart stretch; beside
another part's hold the rest is dropped (`flip_carry_overflow`)
(`TestFlipCarry_PastOnePackThePileIsThrownAwayAndThePartnerStops`, `TestFlipCarry_AStoppedPartnerHoldsNothing`).

**A produce stroke into an empty of another part records it as the claim's part.** A bound bin the seat records by
name as a part the claim does not take, counting 0 or below (`RuntimeState.EmptyOfAnotherPart`), is filled with the
claim's part: the charge that first puts parts into it, plain, strict, at a throw-away or a flip's carry, records it
as that part, known, from the stroke (`lineside_source` `stroke`, `Engine.chargeNaming`), in the charge's write. Its
count is then the claim's part's, so the keeper fills it to the level and the release ships it as that part, as Core
already binds it at its first produce stroke (`uop.bindProduced`) and keeps that part at the ingest. A bin of another
part with parts in it keeps its record: it is swapped away at once (`HoldsAnotherPartsParts`). A consume stroke never
draws another part's bin (`TestProduceStroke_AnEmptyBinOfAnotherPartTakesTheClaimsPart`,
`TestProduceStroke_ABinItDoesNotRenameKeepsItsRecord`, `TestConsumeStroke_AnotherPartsCartKeepsItsRecord`).

## Release dispositions

The operator's release and its count, capture and finalize are one commit, `engine/release_commit.go`: the
operator station offers one release (or RELEASE SHORT where a strict claim ships short, which asks: RELEASE PARTIAL
ships the count, RELEASE FULL (`declare_full`, `NodeClaim.ReleaseFullAt`) declares the claim's pack, which Core stamps
as `release_declared_full` with the counted number on the row; an order the changeover changes the position with ships
its count, declared by no one, `TestStrictPack_TheStampIsAStationsAlone`), and the
release carries the declared count to Core (`OrderRelease.RemainingUOP`, applied by `BinManifestService.SyncOrClearForReleased`)
or, for a capture, the capture row `CaptureToLineside` writes on the station log: Core takes its parts off the bin the
row names (the seat's, on a row that names none).

A changeover release pulls no parts (release gate G9, `release.PlanLeg`): a release that books parts to the bench is
refused on every leg an active changeover's task names (any situation but unchanged), under either pointer, on every
swap type and at every door, whatever that release lifts, because a bench pile drains only until the cutover, which
strands what is left of it then, counted by nothing after (`lineside.Drain`). A press that sends a leg no disposition
of its own (the pair's supply, the changeover act's legs that carry no count) is asked with the press's pull, so the
pull is refused rather than dropped in silence. The refusal is one sentence wherever a pull is refused,
`release.ErrPullsNoParts`: "this release pulls no parts: release without PULL PARTS". Pinned by the G9 cells of
`TestReleaseMatrix` and by `TestPlanGolden`.

G9 asks the release's offer (`release.OfferFor`), the one decision of what a release offers. The door and the station
view decide it from the same facts (`service.SeatOfferFacts`); the view ships it per button
(`StationNodeView.ReleaseOffers`, and a changeover RELEASE's `ReleasePurpose.Offer`, from `service.ReleaseOffers`), and
the operator station, the Edge's Orders page and the sim operator render or press what it offers without deciding it
again (`TestReleaseOffers_TheViewOffersWhatTheDoorDecides`). A produce release offers no pull, so G9 refuses one sent
to it too, with the same sentence (no page sends one). The same offer says whether the release takes the operator's count. A count sent on a
release that takes none (a changeover's release that lifts no cart off the line) goes without it, and the order's
history records it (`count not applied: ...`, `LegPlan.CountNotApplied`); so does a press whose count no going leg took
(`pressCountsNotApplied`). A produce release's count stays the produce arm's: its ingest is the bin's count.

## Manifest-clearing trigger

When a bin's `uop_remaining` reaches zero, the manifest may need to clear so the bin can be reassigned. The trigger is
conservative: it fires on an operator's declaration, never on PLC deltas alone.

| Path to zero | Manifest auto-clears? |
|---|---|
| A release declaring 0 (`SyncOrClearForReleased`) | Yes |
| A capture that drives the count to 0 or below (`reason=capture_reduction`) | Yes |
| A count correction to 0 | No (a correction to 0, then an explicit clear) |
| Admin clears the bin from the Bins page | Yes (explicit operator action) |
| A PLC consume tick drives the count to 0 (`reason=consume_tick`) | No (an overpacked bin can still hold parts) |
| A release declaring a count above 0 | No (the operator says there are still parts) |

The capture trigger lives in `CountedTx` (`clearCaptured`): when a capture counted from the station's log leaves
`uop_remaining` at or below zero, it calls `ClearForReuseAtTx` (through `ManifestClearer`) in the page's transaction —
the `<= 0` boundary covers an operator who pulled more than the tracked count showed. Atomic, idempotent; a repeated
page counts nothing, so a replay does not re-fire it.

The `*sql.Tx` in `ManifestClearer`'s signature is load-bearing: the manifest write must share the same database
transaction as the bin row update, so a crash between them rolls both back. An implementation that opened a
separate connection would silently break this invariant.

The conservative behavior protects the overpack scenario. A bin nominal 100, physical 105: 100 ticks fire, count
reaches 0, but the bin still has 5 parts. If the trigger fired on consume-tick zero, the manifest would clear and the
operator's partial release of those 5 parts would land on a manifest-less bin — orphan state. Restricting the trigger
to operator-declared paths means the manifest stays until the operator confirms intent.

## Audit log

Every mutation of `bins.uop_remaining` but a stroke counted from a station's log (a row of the log itself) writes a
row to `bin_uop_ledger`
([baseline.sql](../shingo-core/store/schema/baseline.sql) has the columns; retention and the two permanent tables beside it
are [data-model.md](data-model.md#bin)'s). Notes the schema does not say:

- `source` is the writer's file and function; `actor` is the station, operator or system.
- `before_uop` is the plain prior value on an ordinary row (`audit.AppendBinUOP`). On an operator override row
  (`AppendBinUOPOverride`) it carries the system's **suggested** value and `after_uop` the operator's entry; there
  is no column of its own for the suggestion. The `op` tag is what tells the two apart, and what separates
  operator-driven mutations from automated ones for forensics ("stations where the system is consistently wrong").
- `metadata` carries per-part diff context for a multi-part capture, written by the override path
  (`BinManifestService.AuditReleaseOverride`); `detail` is the context the ordinary append path writes.

The writers are `CountedTx`'s effects (a bind, a crossing, a capture's clear; a stroke itself is a row of the
station's log, not of the ledger), `shingo-core/service/bin_manifest.go` (manifest-imprint, manifest-clear,
partial-back UOP sync, release override), and a bin's creation (`store.DB.CreateBinsAt`:
op `created`, before NULL, the count the bin starts from), each calling `audit.AppendBinUOP` inside its own
transaction. The ledger's
`bin_uop_delta` rows are the deleted delta applier's history.

### Binding boundaries

A binding is the span in which Core believes one carrier holds one payload. `audit.EpochBumpOps` are the ops that
end one binding and start the next: each write but two bumps the bin's `delta_epoch`. The two that bump nothing are
`lifted`, which every lift off a seat writes (a lift ends no generation, `bins.LiftToTransitTx`), and a claim at a
station's log row. Every bump but the residuals below writes one of them in the same transaction, so
`bins.CarrierBindings` reads bindings off `bin_uop_ledger` alone. `TestEpochBumpOpsCoversEveryBumpSite` counts the
`s.bumpEpoch` sites in `service/bin_manifest.go`, and `TestEveryBumpIsBumpEpochRaws` holds every bump statement to
`bumpEpochRaw`, so a new one cannot arrive unseen.

Out of the set, each for a checked reason (`TestEpochBumpOpsIsASupersetOfTheReleaseFamily` names these and the
other non-boundary ops):

- `cycle_count`: `BinService.RecordCount` corrects the count inside the binding and does not bump. As a boundary it
  would cut one long binding in two.
- `manifest_confirmed`: a confirmation of the manifest just written.
- the two drop ops and the two payload-bind ops: observation rows (before equals after) that the applier writes
  without a bump (`shingo-core/uop/applier.go`).
- `operator_override_release_partial` and `operator_override_pull_parts`: `AuditReleaseOverride` writes them with
  no bump, beside the release's own row; they record that the operator's number differed, not a new binding.
- the release declarations (`audit.ReleaseDeclarationOps`): a release at its log row declares the count with no
  bump; the binding ends at the lift (`lifted`).
- `created`: the count a bin starts from, declared at its creation; there is no binding before it to end.

`edge_rollback` is in although the payload does not change: the station adopts Core's number under the new
generation and its stream restarts at seq 1. `released_capture_empty` and `clear_for_reuse` reach the clear site,
which bumps.

Residuals:

- A release with no fence and no RELEASE row (from an Edge before the log), or with a fence for another generation,
  still bumps at the release and writes no boundary row; its binding is cut at the lift instead, until the unfenced arm in
  `syncOrClearForReleased` is removed.
- Ledger history from before releases stopped bumping has release rows that did bump: a carrier released then and
  not lifted, loaded or claimed since reads its binding from the load before.
- A capture clear of a bin below zero is labelled `released_overpack`. Its boundary row on the exceptions ledger is
  written (`BinUOPContext.Boundary`), but a reader of `EpochBumpOps` over the raw ledger reads that carrier's binding
  on to its next boundary.

## Operational characteristics

**Negative bin values are normal.** Overpack means a bin reads negative briefly until the operator catches it with a
release declaring the actual count. Underpack means the bin reads positive briefly and the operator releases it
declaring 0 when it is actually empty. Either way, the inventory tracks physical reality. An unbounded growth of
negative bins would indicate systematic miscalibration of nominal capacity.

**No reconciler.** Edge's runtime cache is durable across restarts (SQLite-backed) and Core counts each bin from the
station's log ("Whose parts", above). A disagreement that persists shows as a `report_divergence` episode from the
Edge's 60-s lineside report, compared against Core's replica on every ingest. Nothing writes a count from it.
Consumer lag (Core) and the report episodes are the signals for the counting pipeline's health.

## Known integrity gap

**A LOAD's follow-up runs in the process that asked.** A LOAD is an ask (`bin.load`); Core commits the imprint and
answers, and the Edge seats Core's count on the node when the answer comes (`afterLoad`). An Edge restart between
Core's commit and the answer's arrival leaves the seat without Core's count. The window is one ask round-trip. The
bin's move out is not in it: Core orders that with the imprint.

## What is not in scope

- **Feature toggles** for the architecture itself. The architecture ships unconditionally.
- **Shadow stores or shadow columns.** One authoritative row per concept.
- **Scrap accounting as an invariant problem.** Scrap is zeroed through shingo before physical scrap; the explicit
  zero preserves the invariant. There is no automated scrap event.
- **Backup-restore handling.** If Core is restored from a backup, behaviour is undefined relative to
  lost-since-backup state. Operational concern: stop Edge processes before restoring Core if needed. One piece is
  handled: each Edge's heartbeat names the highest placement stamp its seats were told by a landing, a lift or a
  Released (`placed_seq_high`), and a Core whose `bin_placement_seq` is behind it moves the sequence up to it and
  logs the move, so its landings are not refused as older than what the seats hold.
- **Reverse reconciliation of counts.** No count is healed from Core to Edge on a divergence alone: Core's count
  corrections ("Whose parts", above) come only of a page that re-places a cart's draws, or of a count made at Core.
  A count divergence manifests as a `report_divergence` episode or an operator-reported anomaly and requires manual
  investigation. Which cart a seat
  holds is repaired: a seat holding another cart than Core's bins copy names at its node, or told a lower stamp than
  the copy's there (a cart move Core made that the seat never applied), asks Core (the seat repair,
  `shingo-edge/engine/seat_repair.go`), and binds the cart Core has there, at Core's count, only over what it held
  when it asked.

## Quick reference

### Files

| Path | Purpose |
|---|---|
| `shingo-edge/uop/mutator.go` | Public `Mutator` type + verb methods (slot-lifecycle, pickup, boundary) |
| `shingo-edge/uop/interfaces.go` | Segregated sub-interfaces (Ticker / SlotWriter / Capturer / Piles / Pickup / Boundary) + `Sink` umbrella |
| `shingo-edge/uop/accumulator.go` | Per-bin signed-delta accumulator and per-pile level marks + outbox flush (internal) |
| `shingo-edge/uop/pending.go` | The unflushed snapshot the lineside report subtracts |
| `shingo-edge/uop/tick.go` | Consumed / Produced / Fallthrough verb implementations + TickEvent |
| `shingo-edge/uop/capture.go` | CaptureToLineside verb (pile gains + bin reduction) + CaptureEvent |
| `shingo-edge/uop/piles.go` | PilesChanged / ResendLevels: pile writes outside the capture and the tick, and the boot resend |
| `shingo-edge/uop/release.go` | ReleaseDisposition + ComputeReleaseRemainingUOP + BuildProtocolDisposition (pure functions) |
| `shingo-edge/uop/store_iface.go` | Narrow store interfaces (runtimeWriter / bucketStore) |
| `shingo-edge/uop/archtest_test.go` | CI invariants: no direct delta recording outside uop/; only known files write node_lineside_bucket |
| `shingo-edge/engine/wiring_counter_delta.go` | PLC tick path; resolves context + calls Consumed/Produced/Fallthrough |
| `shingo-edge/engine/release_commit.go` | The release commit: dispositions, the A/B flip (`commitFlip`, which calls MarkAttributionBoundary before the active-pull swap), the outgoing bin's count and finalize, CaptureToLineside with its ledger row (does not pre-load the incoming bin) |
| `shingo-edge/engine/lineside_strand.go` | The cutover's strand: every active pile at the process's nodes becomes stranded; called from completeCutover and SetProcessActiveStyle |
| `shingo-edge/engine/handler_bin_picked_up.go` | Edge handler for BinPickedUp: OnBinPickedUp, the seat's leave |
| `shingo-core/uop/applier.go` | InventoryDeltaService — apply pile levels and the effects of a station log's count (CountedTx); manifest-clearing trigger |
| `shingo-core/store/audit/bin_uop.go` | Audit insert helpers (shared with manifest service) |
| `shingo-core/engine/wiring_block_completed.go` | Pickup block completed → `BinService.Lift` → BinPickedUp |
| `protocol/payloads.go` | Wire envelope definitions |

### Subject constants

```go
const (
    SubjectLinesideBucketLevel = "inventory.lineside_bucket_level"
    SubjectBinPickedUp         = "transit.bin_picked_up"
    SubjectLogPage             = "log.page"
)
```

### Config

None. The flush cadence is the constant `protocol.InventoryDeltaFlushWindow` (5s), shared by both modules; there is
no YAML key for it.

### HTTP endpoints

| Side | Method | Path | Purpose |
|---|---|---|---|
| Core | GET | `/api/audit/bin/{id}` | Per-bin audit timeline |
| Core | GET | `/api/audit/discrepancies` | Discrepancy report |

Routes: `shingo-core/www/router.go`. The Edge has no pile backfill endpoint: it re-sends every pile's level at boot,
and Core's seq guard makes that idempotent.
