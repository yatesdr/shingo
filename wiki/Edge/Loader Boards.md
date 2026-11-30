# Loader Boards

The loader board is the operator's home screen: one tile per window of a
loader, each tile a live picture of what stands there and what it wants.

## The tiles

Each tile reads in three lines:

1. **The spot** - the window's name, and its state word: `holds a full bin`,
   `holds a partial`, `holds an empty <type>`, `cart here`, `no bin`
2. **What is on it** - the part and its count for a full, the type for an
   empty, the cart type for a bare cart
3. **The instruction** - what to do, in the words the floor agreed on

A tile's colour is the instruction's urgency: green means arrived and ready,
red with **NOW** means a stopped line is waiting on this exact cart, plain
means nothing is owed.

## The two-stage unloader

A two-stage unloader has two boards. **Stage 1 takes a bin off, stage 2 puts
one on.** The stage-1 window's CLEAR is one tap - *Full off* - and leaves the
cart bare. The stage-2 window then offers **EMPTY ON** or **PARTIAL ON**: put
a bin on the cart.

A bare cart at stage 2 reads `<type> · cart, no bin` - for example
`32x30x34 · cart, no bin`. An empty stage-2 window reads **TAP TO LOAD** and
opens the load panel directly.

## The counts

Counts are in UoP (units of production) at the part's ratio, with the piece
count in brackets: `PART-A · 1,027 (404 parts)`. The count is Core's as of
the last update - a count that has not moved while the line runs is the
counting block telling you something (see [[Edge/Station Screens]]).

## When a tile refuses

A tile's refusal names its reason in one sentence: the bin type does not
match the position's, the group is short of nothing, or the cart is held for
its line. A held partial reads its line and how long it has waited - the
refill calls partials back oldest first.

## Related

- [[Edge/Station Screens]] - every word on the glass
- [[Runbook/Morning Checks]]
