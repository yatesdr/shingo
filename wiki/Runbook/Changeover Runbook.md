# Changeover Runbook

The operator's steps for switching a line to a new part. The system's side
runs on the Edge's Changeover page; the floor's side is here.

## Before you start

- The incoming cart is staged: the right part, in the right carrier, at the
  line's staging spot (the SLN). The changeover's hot-swap exists so the
  line never waits on a cart that is not there.
- The outgoing cart's count is where you want it - the run-out charges what
  the line actually makes.

## The switch

1. **Open the process's Changeover page.** The gate status names what the
   changeover waits for. If a gate is red, the page says which condition.
2. **Start the changeover.** The outgoing style keeps running; the holds
   ledger catches any stroke that has nowhere to go.
3. **Let the outgoing cart run out.** The strokes across the changeover
   prepay the incoming cart - the line's counting does not pause because the
   style did.
4. **Swap the staging spots** - the full outgoing cart goes out through the
   staging lane, the incoming cart takes its place. The line keeps running
   through the swap.
5. **Cut over.** The counted incoming part completes the cutover past its
   gate. If the floor knows the press switched before the counter says so,
   complete it by hand - the gate is a check, not a cage.
6. **Read the strip.** The post-changeover banner offers Changeover, Update
   CATID, or Dismiss; the CATID the press reports should match the incoming
   part. If it does not, update the CATID - the counters follow it.

## After

- The holds ledger: any strokes held during the switch need a charge to the
  incoming cart or a write-off. A hold left waiting is a count that never
  happened.
- The incoming cart's count starts from its manifest - confirm it on the
  station screen so the run-out and the new part both read true.

## When the identity is unreadable

The strip's amber "Part identity unreadable" means the press's CATID tag
cannot be read - the counters keep charging to the running style, but the
changeover's evidence is blind. Finish the changeover by hand and flag the
tag; it is a wiring fix, not a floor one.

## Related

- [[Edge/Changeovers]] - the system side
- [[Edge/Station Screens]]
