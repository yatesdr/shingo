# Recovery - Stuck Orders

An order that sits in `queued` with the same reason for too long is stuck.
The system does not hide them: the Orders board shows the reason on the row,
and the reconciliation sweep surfaces the population on the Overview page.

## The first minute

1. Read the row's **queue reason**. It is a sentence: "Step 0: Waiting for
   an empty bin", "waiting for a slot", a station wait. The reason names the
   next thing to look at.
2. Open the **demand episode** from the order's origin. The episode shows
   the demand's whole family - if sibling orders are moving, the demand is
   healthy and this order is the tail; if nothing moves, the demand is the
   problem.
3. Check the **source**. A "waiting for an empty bin" order is waiting on a
   specific kind of carrier at a specific place - the bins page shows what
   is actually there. The most common story: the carrier is there but the
   wrong type, or it sits on a position the search may not take it from.

## The repair door

Core's recovery actions (the diagnostics page) operate on stuck orders
directly:

- **cancel_stuck_order** - cancels the order and its coordinated partner.
  The demand behind it re-fires when its condition is met again, so
  cancelling is not losing the work; it is clearing the wedged attempt.
- The recovery list names what each action does before you run it. Read it.

## The stories worth knowing

- **The wrong carrier type** - the position holds empties, the payload wants
  a different bin type, nothing moves. The fix is the payload's carrier
  list or the position's stock, not the order.
- **The pair stranded by a cancel** - one leg of a swap was cancelled by
  hand; the system cancels the partner automatically so no robot holds a bin
  with nowhere to put it. If a cart ends up somewhere odd, the bin's history
  tells the story.
- **The group with no free child** - every child of the named group is
  occupied or blocked; the order waits under `ngrp-resolve`. The group's
  children and their occupants are on the Nodes page.

## When not to act

A queued order whose demand is open and whose siblings move is the system
working. Cancelling it because it looks slow restarts the work at the back
of the line. The reason is the truth - read it, verify it, and only then
act.

## Related

- [[Core/The Orders Board]]
- [[Core/Demand Episodes]]
- [[Runbook/When Things Stall]]
