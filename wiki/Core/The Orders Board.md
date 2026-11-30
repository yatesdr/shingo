# The Orders Board

`/orders` on Core is every order the system has run, newest first. It is the
first place to look when the floor asks "why did the robot do that?"

## Reading a row

Each row carries the whole story:

- **Route** - source → delivery, with the robot's name once one has it
- **Status** - see [[Reference/Order Statuses]]
- **Payload** - the part the order serves
- **Queue reason** - for a waiting order, the sentence: what it waits for
- **Origin** - what caused the order. Every order traces to the demand that
  fathered it; the origin id opens the demand-episodes page showing the
  threshold breach or the operator action that started it, every sibling
  order the demand caused, and the timing of each.

## The detail page

Tap a row for the order's full record: its steps (wait → pickup → dropoff,
with the waits the system inserted), the carts it moved, the status history
(every transition with its time and reason), and the sibling order for a
coordinated pair (a swap's two robots).

## Cancelling

A queued or dispatched order can be cancelled from its row - the button is
gated to the statuses where a cancel is safe. Cancelling one half of a
coordinated pair cancels the partner, because a swap with one robot holding
a bin and no partner is a stranded bin.

## What the board is for

- "Why is the robot there?" - the order's route and steps
- "Why is nothing happening?" - the queue reason, then the demand episode
- "What did the system do at 3 AM?" - the status history, one transition per
  row

## Related

- [[Core/Recovery - Stuck Orders]]
- [[Core/Demand Episodes]]
- [[Reference/Order Statuses]]
