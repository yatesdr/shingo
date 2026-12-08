# Order Statuses

Every order wears exactly one status. The statuses read top-down as the
order's life: it is asked for, it finds its material, it is dispatched, and
it finishes one way or another.

## Before dispatch

| Status | Meaning |
| --- | --- |
| `pending` | created, not yet worked |
| `sourcing` | looking for the bin or the empty it needs |
| `queued` | waiting on something, and the reason is on the row - "Step 0: Waiting for an empty bin" is a queued order |

A queued order always names what it waits for. The common causes:
`waiting_for_material` (no eligible bin), `ngrp-resolve` (a node group had no
free child), a station wait, or a slot held by another order.

## In flight

| Status | Meaning |
| --- | --- |
| `submitted` | sent to the fleet |
| `acknowledged` | the fleet accepted it |
| `dispatched` | a robot has the job |
| `in_transit` | the robot is moving with it |
| `staged` | the bin is set down where the next step picks it up |
| `reshuffling` | the order is running a dig - moving blocking bins aside to reach a buried one; it wears this status while the dig runs |

## How orders end

| Status | Meaning |
| --- | --- |
| `confirmed` | delivered and verified - the good ending |
| `cancelled` | stopped by a person or by a system rule (the row says which: "cancelled by admin", "abandoned: line idle", a coordinated partner's cancellation) |
| `failed` | the task failed and was not recovered - the row carries the fleet's error |
| `skipped` | bypassed - the demand it served no longer wanted it |

## Reading a stuck order

A stuck order is a queued order whose reason has not changed in too long.
The row's `queue_reason` is the sentence, the `queue_cause` is the
machine-readable cause, and the demand-episodes page shows the demand behind
it. Start there - see [[Core/Recovery - Stuck Orders]].

## Related

- [[Reference/Glossary]]
- [[Runbook/When Things Stall]]
