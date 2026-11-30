# Demand Episodes

A demand episode is the record of a place needing material: from the moment
the need opens to the moment it closes, every order it caused, and what
closed it. The page (`/demand-episodes`) is the why behind every order.

## The anatomy of an episode

- **The key** - what the demand is for: the mechanism, the place, the
  payload. `thr | SMN_034 | 63125-6TA0A.06` is a threshold demand for that
  payload at that node; `cell | SNF3 | 767A5-6SA0A.95 | produce` is a cell's
  produce cycle for that part.
- **The kind** - **threshold** (the level fell below the position's
  threshold) or **cell** (a line's cycle: the produce/consume pair a claim
  runs). The level at open and the threshold are on the record - a threshold
  demand shows exactly how far under it the position fell.
- **The trigger** - what opened it: the binding (the automatic keeper) or an
  operator. Discretionary marks the asks that did not have to happen.
- **The orders** - every order the demand caused, oldest first, with their
  routes, robots, and outcomes.

## Why this page answers "why did the robot do that"

Orders do not happen on their own. An order's origin id is the demand that
fathered it, and the episode shows the demand's whole family: the breach
that opened it, the orders it caused, how long each took, and whether the
work matched the ask (the expected-versus-caused ratio).

## Closing

An episode closes by mechanism, and the page shows the day's mix:

- **Swept** - the demand's condition went away before it was served (the
  stock recovered, the ask became stale) and the sweeper closed it
- **Notified** - served and confirmed through the normal path
- The close reason and who closed it are on the record; an episode closed
  with no orders at all is a measured zero - the place asked and the ask
  resolved itself

## Related

- [[Core/The Orders Board]] - every order points back here
- [[Reference/Glossary]] - keeper, threshold
