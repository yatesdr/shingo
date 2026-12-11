# Inventory and Counts

The Bins page (`/bins`) is every carrier in the plant: what it is, what it
holds, where it stands, and what it is promised to.

## Reading a bin

- **Label** - the carrier's identity (`CARRIER-0041`)
- **Type** - the cart or bin type; the bare types are the carts with no bin
- **Payload and count** - the part and its UoP; `stocked` and `partial` say
  whether the count is a real load and whether it is below capacity
- **Position** - the node it stands on
- **Status** - `available` (free to be sourced), `staged` (set down for a
  known next step), or in transit with an order

A bin's detail page is its biography: every move, load, count, and claim in
order, with the actor. When the floor asks "how did this cart get here,"
the answer is on that page.

## Counts and cycle counts

Counts are in UoP at the part's ratio - the screens show the UoP and the
piece count together. A count is the system's belief; the cycle count is how
the belief gets corrected:

- A **cycle count** compares the declared count against the physical pieces
- A discrepancy writes a note on the bin ("expected 132, actual 116") and
  corrects the count to the physical
- The count-history ledger (Inventory → Count history) lists every
  correction, who made it, and when - a bin whose counts are corrected every
  week is telling you something about its part's counting, not about the
  cart

## Moves

A bin can be moved by hand (the Bins page's move) - the robot does not have
to be the mover for Shingo to know about it, but Shingo only knows what it
is told: a cart carried across the room without a move or a count is a cart
the system misplaces.

## Related

- [[Reference/Glossary]] - UoP, carrier, bare
- [[Edge/Loader Boards]]
