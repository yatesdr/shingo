# Ground rules

Verified against: b3dfbae2

The rules every change to shingo is held to, each with the guard that holds it. A rule here without a guard is a
hypothesis; a test listed as **predicted red** is committed in `testdb.VerifyRed`'s form (green while the named
violations stand, red the day they are gone, so it is replaced by the plain assertion in the commit that fixes
them). Go comments that cite a rule cite this file.

## Where things go

**`docs/` = anything naming both Core and Edge or a wire contract; `<module>/docs/` = operator/dev material for that
binary alone (setup, config, UI, deploy, backup); design records, briefs, round syntheses and incident logs live
outside the repo. Docs cite symbols and tests, never line numbers. A doc states the rule and names its guard; it
does not carry the measurement that justified it. A stream is done when `## Unreleased` carries its lines in operator
language, `scripts/docs-touched.sh` is clean against its diff, `make docs-verify` has restamped the docs it touched,
and its hand-back carries a claims list for the functions the diff changed.**

- A claims list: for every function the diff changed, its doc comment and body comments read against the new code;
  each false or stale sentence listed with file, symbol, what it said, what the code does, and whether it was fixed
  or deleted. "None found in N functions" is a valid answer, and N is given.
- `docs/` is reference, not record: present tense, no plan tense, no round or brief names, no tombstones for deleted
  mechanisms, no pointers into anyone's workspace. A design record that must be mentioned is "(design record,
  outside the repo)". The one record page is [scars.md](scars.md): the incidents behind a rule in the code that no
  test pins yet ("Comments and scars", rule 8).
- One home per fact; the other docs link to it.
- No plant data in a committed file or a commit message: no addresses, hostnames or customer part numbers (synthetic
  `SYN` codes and TEST-NET addresses instead). Plant names and shingo's own node names are fine. Guard: repolint's
  `plant-addresses` and `synthetic-part-numbers` rules.

## Docs

- **What a doc cites must still be there.** Every test it names exists and every `go test -run` alternative matches
  one; every code-shaped identifier resolves; no `file:line`; every cited path and relative link is tracked. Guard:
  `scripts/check-doc-citations.sh`, in every gate (`testcite -docs`, `deadident -docs`, `repolint -docs`,
  `docstamp -check`). The scope is defined once, in `shared/scripts/internal/docindex`; `CHANGELOG.md` and
  `docs/testing/population-ledger.md` are exempt (they are history by design).
- **A table the code already states is generated, not typed.** It sits between `<!-- generated: <source> -->` and
  `<!-- /generated -->`; `make docs-gen` rewrites every block from its source of truth (`shared/scripts/docgen`).
  Guard: `TestGeneratedBlocksAreCurrent` fails on a stale block and on a generator that feeds none.
- **Every doc says what it was last verified against:** `Verified against: <sha>` under its title. The gate only
  checks that the line exists and the sha is an ancestor of HEAD. At the end of a stream, after `make docs-gen`,
  `make docs-verify` restamps every doc the readers pass to HEAD, and the restamp is committed with the stream.
  `scripts/docs-touched.sh BASE` lists the docs that cite a path or a symbol the diff since BASE changed; each of
  them is read against the change, or changed with it.
- A change to a schema, a loop, a route, a wire field or a status names the docs it touches, or says none.

## Comments and scars

These are the rules the codebase's comments are held to, and the rules they cite. Every author and reviewer reads a
comment as the spec, so a false comment is a defect. No guard can tell whether a sentence is true; the review question
for each one is which test fails if it becomes false.

**The comment standard.** Each rule, why, and an instance from the tree:

1. **A doc comment follows Go's form, says what a caller observes, and sits on its own declaration.** It opens with
   the name and says what the declaration returns or does, its special cases, its zero value and its concurrency.
   Why: godoc, gopls and staticcheck attach a comment to the declaration below it, so a doc that runs into the next
   function documents the wrong one and leaves its own bare. Instance: `admitPlan`'s doc sits on `admitPlan`, not
   above `Dispatcher.planNodes` (`shingo-core/dispatch/admission.go`). Guards: repolint `doc-placement`; staticcheck
   ST1000 and ST1020 to ST1022 (`.golangci.yml`).
2. **A comment fits in 10 lines outside a function body and 5 inside.** Not counted: indented lines (a table,
   formula, code block or list as gofmt sets it), a line holding `PIN:` and the rest of its paragraph, a
   "Deprecated:" paragraph, directives, and one `Scar:` paragraph of at most 6 lines in a test's doc. Why: past that,
   a block is restatement and history, which go stale first and hide the sentence that matters. Instance: a wire
   field's contract in `protocol/payloads.go` (what an older Core or Edge does with it, the deploy order, absence
   against zero) is said in ten lines; a table that earns more is indented. The one way past is a line in
   `shared/scripts/repolint/comment-long.txt` (file, symbol, reason). Guard: repolint `comment-length`.
3. **Present tense.** History goes in the commit message. When code and a comment disagree, the code is fact:
   correct the comment in the same edit that changes the behaviour. A gravestone ("`TestX` was deleted", "renamed
   from …") is one line, kept only while the name could come back, and the readers exempt it by the words touching
   the name. Why: a story of what used to be is read as what is. Instance: `RetiredChain`'s doc says what the chain
   is now, and the release that retired it is a commit.
4. **No dates. No brief, round, ruling, docket, section-sign or working-document reference. No commit sha.** State
   the rule the ruling made. Why: none of them is anything a reader of the repo can open, and a date says when a
   thing was said, not whether it still holds. Instance: the order layer's rule 3 below is a rule ("a person takes a
   stranger's pending hold out loud"), not the ruling that made it. Guards: repolint `comment-dates`,
   `comment-outside-refs`.
5. **Cite a symbol or a tracked file, never a line.** Why: line numbers drift with every edit above them, and a
   cite that still lands inside its file passes for a true one. Instance: `dispatch.LifecycleService`, not its file
   and a line number. Guards: repolint `comment-references`, `deadident` (a code-shaped name nothing declares),
   `testcite` (a test name that does not exist).
6. **"Always", "never", "only" and "pinned" name a test after `PIN:`, or the sentence says "should".** Why: a
   claim nothing checks is a hypothesis, and it reads as fact. Instance: `protocol/peer_floor.go` names its
   pins after `PIN:`. `Pin:` and `pin:` are not read. Guards: repolint `pin-claims`; `testcite` resolves every
   `PIN:` test.
7. **Plant names are fine; part numbers, hosts and credentials are not; a plant's setup is never a premise.** Why:
   the repo is public, and a plant's lane setup changes with no commit. Instance: the code names the setting it
   reads, never "both plants run every lane ungated". Guards: repolint `plant-addresses`,
   `synthetic-part-numbers`; the premise is review's.
8. **A scar lives in one of three homes.** An incident a test pins: that test's doc, one `Scar:` paragraph of at
   most 6 lines, while the code keeps the rule, one line of why and `PIN:` the test. An incident no test pins: an
   entry in [scars.md](scars.md), the one record page under `docs/`, cited from the code by one line `Scar: <id>`
   and marked as owing a test. A design fact no single test holds: the subsystem's page in `docs/`, named from the
   code in one line. Why: a story in the code is reread on every pass and checked by nothing; at the test it sits
   beside the assertion that fails if it comes back. Instance: the count rule (a UOP is one assembly cycle's worth)
   is on [uop-architecture.md](uop-architecture.md), named from `protocol/count.go` in one line. Guard: repolint
   `scars`.
9. **Say it once.** A fact a table, a test or another comment already holds is cited, not restated. Why: two copies
   drift, and the reader cannot tell which is current. Instance: a Go comment that leans on a rule here cites this
   file. Guard: review.
10. **A test's doc says what it pins and why its fixture has its shape,** plus at most one `Scar:` paragraph. Why:
    the fixture's shape is the one thing its reader cannot recover from the assertions. Instance:
    `TestRule5_EveryStepKindAgainstEveryCarrierState` says why its part states no carrier rule: the carrier-rule
    arm is then out of play. Guards: repolint `comment-length`, `scars`.
11. **Exempt:** generated files, test data, directives, `CHANGELOG.md`, the test ledger and the scars page. Why:
    each is written by a tool, or is history by design. Instance: a file whose header says `Code generated ... DO
    NOT EDIT.` is not read.
12. **A change to a function re-reads its comments.** Whoever changes what a declaration does reads its doc comment
    and every comment in its body against the new code, and fixes or deletes what no longer holds, in the same
    commit. Why: a sentence goes false when the code under it changes, and no guard sees it. Instance: the change
    that moved the Edge store's delete into `DB.DeleteDemandOrigin` left `DB.CloseDemandOrigin`'s doc saying it
    deletes the row, until a read against the code found it. Guard: review, and the hand-back's claims list ("Where
    things go").

**How the standard holds.** The base is the merge base of HEAD and origin/main (`REPOLINT_BASE` names another).
- A file the base does not have is held to every rule, wherever it is.
- `shared/scripts/repolint/comment-scope.txt` lists the directories held to every rule. A directory joins when its
  comments are rewritten to this standard, and never leaves.
- Every other file is held to its count at the base of dates and outside references, which only falls. Line cites
  are `comment-references`'s, everywhere.
- `shared/scripts/repolint/comment-backlog.txt` holds a file the rules hold, or one whose dates or outside
  references rose since the base, to exactly what it carried when the rules came in. It only falls, against the
  base's copy or, while the base has none, its first commit's; `go run ./scripts/repolint -root .. -backlog` (from
  `shared/`) rewrites it to what the files hold now.
- staticcheck's doc-comment checks run everywhere but the directories that failed them when they came on, one
  exclusion each in `.golangci.yml`, which goes when the directory joins the scope.
- The lists `serial-tests.txt`, `test-only-doors.txt` and `test-costs.txt` are held to their earlier copy the same
  way, so a line they say only goes cannot arrive.

- **Expiry by symbol, never by date:** `EXPIRY: when <symbol> is gone`. Guard: repolint `expiry` fails the change
  that deletes the symbol, so the comment retires in the same edit.
- **Pair every notification path with a sweep that checks the condition directly.** A hook fires once and can be
  missed; the sweep asks the world, so the notification is a latency optimisation and the sweep is the guarantee.
  The sweeps are listed in [sweeps-and-monitors.md](sweeps-and-monitors.md).
- **A check must know whether it had the input to check.** A killed run, a skipped test and a pattern that matched
  nothing must not read as a pass. Guards: for the repo-wide text rules, `TestEveryRuleHasACaseThatFires`; for a
  skipped test, every test step of the gate, over the skips `scripts/gate-skips.txt` does not list as by design
  (`scripts/check-gate-logs.sh`).
- **A top-level test that does not call `t.Parallel()` says why,** with `// serial: <what it shares>` on the line
  directly above its func. Guard: repolint `serial-tests`, over the packages `shared/scripts/repolint/serial-tests.txt`
  names. The serial tests there that predate the rule are listed in that file as unaudited, and the list only
  shrinks.
- **A new or rewritten test over 10 s run alone says why,** with `// cost: <what needs the time, and what a cheaper
  tier cannot assert>` in its doc comment (owner, 2026-11-24). Its cost is the larger of its wall and its leaves'
  seconds summed, run by itself (`-run '^Name$'`, its own process). Guards: `scripts/check-test-cost.sh` times
  each test new since the base that gives no reason, alone, and fails one over the line twice, the second time on a
  quiet host (it runs in `gate.sh scripts` and CI's guards job, never beside a gate's own steps); the repolint's
  `test-costs` reads where a reason stands. The tests over the line when the rule came in are listed with their
  reasons in `shared/scripts/repolint/test-costs.txt`, and the list only shrinks: an existing test owes nothing until
  it is rewritten, and then its reason moves to the test.
- **The schema has one home: the generated baseline, and a migration above it.** A new database is born on
  `shingo-core/store/schema/baseline.sql`, generated (`make schema-baseline`) and never edited; every change is a
  numbered migration above the retired chain (v184) with its down entry (`shingocore migrate down N`), after which
  the baseline is regenerated. Guards: `TestBaselineIsCurrent`, `TestBaseline_CreatesEveryShippedTable`,
  `TestSchemaConvergesAcrossVintages`, `TestV185_EveryOpHasItsInverse`.
- **The Edge's schema has the same one home, and the same way back.** A new Edge database is born on
  `shingo-edge/store/schema/baseline.sql`, generated (`make schema-baseline` in `shingo-edge`; no Docker)
  and never edited; every change is a numbered migration in `edgeMigrations`
  above the retired chain (v59) with its down entry (`shingoedge migrate down N`, the shared runner's rule), and a
  claim column it adds is added to the quarantine mirror too. A start refuses a file without v1–v59, or newer
  than its build, and changes nothing; a missing table or column fails the start. So a rollback is the down
  step, then the previous binary, as install-edge.sh prints it; v60 alone has no down step (it deleted columns),
  and the way back across it is the installer's backup. Guards: `TestBaselineIsCurrent`,
  `TestBoot_TheFilesAStartTakes`, `TestTheRefusalsRemedy`, `TestClaimQuarantine_MirrorsEveryClaimColumn`,
  `TestEdgeMigrations_Shape`, `TestV61_DownLeavesWhatMainsV60Runs`.

## The gate

`bash scripts/gate.sh` is what CI enforces, run locally, in three tiers:

| Tier | Command | When |
|---|---|---|
| dev | `bash scripts/gate.sh` | every change |
| push | `bash scripts/gate.sh full` | before a push |
| cert | `bash scripts/gate.sh full --unscoped` | certifying a tip; `make release` runs it |

CI's guards job runs `bash scripts/gate.sh scripts`, the same `scripts/check-*.sh` set. `scripts/gate.sh`'s header
says what each tier runs and why; run it from Windows (Git Bash), not WSL.

A tier that skipped a test it is meant to run is red (owner, 2026-11-28): every test step runs `go test -v` and
fails over each skip `scripts/gate-skips.txt` does not list as by design, naming the test, its message and what to
install. A skip that is by design gets a line there saying why no tier runs it.

## Releases

One version for Core and Edge: `v0.MINOR.PATCH`. **MINOR** means a migration was added, `protocol/`'s source
changed or a config key was added or removed: migrate first, and ship both binaries together. **PATCH** means install
and restart.

A stream writes its lines under `## Unreleased` in `CHANGELOG.md`: a `Deploy:` line naming every migration it adds
(per module, `Core v176`, `Edge v45–v46`) or saying `no migration`, then one bullet per change in operator language;
`scripts/check-changelog.sh` fails the gate without them. The merge to `main` cuts the release:
`.github/workflows/auto-release.yml` computes the number from the changes since the last tag, runs the gates on that
commit, commits `release: vX.Y.Z` with its tag and publishes the binaries, with that section as the notes. A plant
installs a release when the owner says: `sudo bash install-core.sh` on the Core server and
`sudo bash install-edge.sh` on each Edge install the newest (`--tag vX.Y.Z` names one), in the order the `Deploy:`
lines they print give, and both Logs pages (`/diagnostics`) then show `vX.Y.Z · <commit>`.

## The order layer

The rules every door, finder and reader of an order is held to, each with the test that holds it.

1. **An order is issued holding exactly what its door declares,** softly: the cart it is for (a pending bin row;
   the cart's `order_bins` row and `named_bin_id` written with the INSERT) and the position it is bound to when that
   position is one carrier's at a time (a pending slot row), position before cart, in the issue's transaction or
   nothing. What the door does not know is the acquirer's. A hard claim is written only at a hand. The issue, door by
   door: [order-builder-dispatch.md](order-builder-dispatch.md).
   Tests: `TestCensus_Issuers`, `TestIssueCensus_AtCommit` (dispatch and engine, one table:
   `testdb.IssueDoors`), `TestRule1_NoHardClaimWhileSourcing_Sweep`.

2. **A hold the issue cannot take refuses the issue:** nothing is written, no log, no park of a row that does not
   exist. A pull's loop goes to its next candidate; a person is told.
   Test: the census's take column (`TestIssueCensus_AtCommit`, a stranger's pending hold on each door's cart).

3. **A take is a person's act, decided by who asked** (`dispatch.Need.By`). A person takes a stranger's pending hold
   out loud, on the cart or on the position the order declares: the holder un-pointed and told (a cart's holder that
   is itself an order for the cart ended by name; a position's holder told `slot-taken`, as a dig's ranked take tells
   it). Core's own errand takes nothing; nobody takes a confirmed hold, and a person refused by one is told whose it is.
   Tests: the census's take column; `TestTakeSoftHolds_*`; `TestNamedMove_TakesAPendingHoldOnItsDropOutLoud`,
   `TestNamedMove_IsRefusedByAConfirmedHoldOnItsDropNamingItsHolder`.

4. **A want is a `Height` value on the demand,** stated at intake and stored. No order type, intent or step flag
   carries a height or a carrier state. A step says what it lifts.
   The want rides the wire as `protocol.OrderRequest.Want` and Core's row as `orders.want`; a find reads it into
   `plan.Need.Height`.
   Test: `TestRule4_NoOrderTypeOrIntentCarriesAHeight` (the two deleted names absent from every module, the plain
   family three types), and forbidigo's tombstone on the two names (`.golangci.yml`).

5. **A pickup takes a carrier that answers what its step names:** a lift, whatever stands at its node; an empty, a
   part-less carrier the set-down height admits (and, where the step names the part it is for, one that part may
   ride); stock of a part, a carrier loaded with it, confirmed and counted above 0. The same rule for produce and
   consume.
   Tests: `TestRule5_EveryStepKindAgainstEveryCarrierState` (the bind, `binresolver.StockOnly` for stock);
   the Edge's steps say what they lift: `TestPressIndexChangeoverR2_OnDeckPickupsSayWhatTheyLift`,
   `TestKeepStagedNode_OnlyTheFetchNamesTheSpot`.

6. **Every availability reader composes the one fragment or its Go twin,** held by one agreement table over one
   fixture set; a reader that omits an arm names it in the table, with the reason.
   Test: `TestRule6_OneAvailabilityTable`, all assertions (a group's slot children ask the part's carrier rule,
   `binresolver.Store.LoadBinTypeRule`, read at the scan's first flat child holding bins).

7. **A count is a claim.** "Counted to nothing" has one spelling each side (`domain.Bin.Stocked`,
   `helpers.StockSQL`; the Edge reads the bins feed's `Stocked`), and so has "a tote type"
   (`protocol.IsToteType`, SQL `IS NOT NULL`); "empty" is written only by a person's act or by the release of the
   leg that lifted the line's cart.
   Tests: `TestRule7_CountedToNothingHasOneSpelling`, `TestRule7_ToteTypeHasOneSpelling`.

8. **"A carrier is coming to X" is `protocol.OrderPlacesBinAt` over live rows,** pinned by the shared vectors
   (`shared/comingvectors`); every reader composes it or is run over them.
   The loader pulls' free windows compose it (`orders.CarrierComingTo`); the window choice is run over the vectors and
   reads the delivery node, by ruling: an ask asks where nothing of its own intent is asked (2026-08-05).
   Tests: `TestComingVectors_CoreAgreesOverStoredRows` (Core), `TestComingVectors_TheEdgesReadersAgree` (the Edge's
   three readers), `TestComingVectors_TheWindowReadersAgree` (the pulls' free windows and the window choice).

9. **The census's unit is a caller.** Every function that reaches the issue is named, with what its door's order
   holds at commit. A comment that claims "every X" or "the one Y" names the test that proves it.
   Test: `TestCensus_Issuers` (the walk up from the one INSERT; a new caller anywhere on it fails).

10. **A brief may STOP a mechanism, never fence a builder out of the shared door.** "If the rule must go beside the
    shared read, STOP" means stop and redesign, not build beside it. (The orchestrator's rule, for the orchestrator.)

11. **One press sends one message for each order it makes, and what the press does to a bin goes in the message with
    the order that bin is owed.** Whoever writes the one writes the other, in the same transaction. An order that
    cannot go yet is written and waits, and says why; it is not left for the station to ask again. When a job moves
    to Core, the station's old way of doing it goes in the same change. Nothing is read from a blank: a field a
    person or a program left out is refused, not guessed at. A blank from an older station or an older row is the
    one exception, and the comment that allows it says when it ends (`EXPIRY:`). Why: sent as two, the second can be
    lost, and the bin stands changed with nothing coming for it.
    Tests: `TestPress_IsOneMessage` and `TestPress_EveryDoorHasARow` (every door of the station's pages; a door that
    sends a bin's change and an order apart says why in its row), `TestCensus_NoPressOfTheStationTakesABinOffAWindow`,
    `TestCensus_TripsForAnEndedOrdersBin`, `TestNodeTaskReadersAreCensused`.

## Go idiom

- Extract only where a second caller exists.
- No bool that selects behaviour; a value, not a flag.
- No interface with one implementation.
- No export without a reader outside the package.
