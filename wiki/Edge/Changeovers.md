# Changeovers

A changeover switches a line from one style to the next. On Edge, the
process's Changeover page runs it - and the line does not have to stop for
it.

## The pieces

- **Styles and claims** - a style is the part a line runs; the claim binds
  the line's positions to the style. A changeover moves the claims from the
  outgoing style to the incoming one.
- **CATIDs** - the press's part-identity readings. A style owns a set of
  CATIDs; the strip on the page shows what the PLC says it is making right
  now and whether the identity is readable at all. An unreadable identity
  shows as an amber "Part identity unreadable" - charging falls back to the
  running style until it is fixed.
- **The gates** - the changeover runs through gates: the conditions each
  step must meet before the next opens. The gate status names what is
  blocking.

## Running one

1. **Start** - the changeover opens; the outgoing part runs out.
2. **The run-out** - the line finishes the outgoing cart; the strokes it
   makes across the changeover prepay the incoming cart.
3. **The cutover** - the incoming part takes over. A counted incoming part
   completes the changeover past its gate; the operator can also complete it
   by hand when the floor knows better than the counters.
4. **After** - the strip offers Changeover, Update CATID, or Dismiss once
   the press catches up; the post-changeover state clears itself or by tap.

## The holds

Strokes that arrive with no place for their part hold in the holds ledger
instead of charging a wrong cart. Each hold names its part, its count, and
when it started. **Charge** puts it on a cart of its part; **write off**
declares it gone. A hold is a question the floor answers - not a system
guess.

## The one-tap re-point

The counter edit re-points a position's count by tag in one click - when the
PLC counts the part on a different slot than configured, the edit moves the
count to the right slot and seeds it from what the watcher kept, so nothing
double-counts.

## Related

- [[Edge/Station Screens]]
- [[Runbook/Changeover Runbook]]
