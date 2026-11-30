# When Things Stall

The triage order for "the line is stopped and Shingo is why" - or the
believed-to-be. Work top to bottom; each step either fixes it or hands it to
the next.

## 1. The tiles say NOW

A red tile with **NOW** is a stopped line waiting on that exact cart. The
tile names the cart and the send-back or change it wants. Do that thing. If
the cart it wants does not exist, that is step 3.

## 2. The order is waiting

The Orders board's waiting row names its reason:

- **Waiting for an empty bin** - the bins page shows what is at the source.
  Wrong type? The payload's carrier list or the position's stock is the fix.
- **Waiting for a slot** - the destination is occupied; the occupant's tile
  says who is dealing with it.
- **A station wait** - the order waits for the floor to act at the station.
  The station screen says what.

If the reason is unchanged for a long time, see
[[Core/Recovery - Stuck Orders]] for the repair door.

## 3. The demand never fired

If no order exists for the need: the demand-episodes page shows whether the
need was ever opened. No episode = the keeper did not fire - check the
position's threshold and the auto-reorder switch on the board (a line's
auto-reorder switched off at any position stops the asks until it is
switched back).

## 4. The robot did not go

The order is dispatched but nothing moves: the Robots page - the robot's
state, its battery, its alarms. A robot in error goes to maintenance; a
stuck order behind a dead robot recovers when the robot does, or by the
recovery door.

## 5. The counts stopped

The line runs, the counter does not: the process page's strip names the
counter and the problem - a tag WarLink does not list, a read that errors, a
counter that stopped while a sibling moved. The one-tap re-point fixes the
mis-pointed counter; the unreadable tag is a wiring call.

## The habit that prevents all of this

[[Runbook/Morning Checks]] - five minutes before the line starts catches the
empty, the stopped counter, and the stuck order while they are still cheap.

## Related

- [[Core/The Orders Board]]
- [[Core/Recovery - Stuck Orders]]
- [[Edge/Changeovers]]
