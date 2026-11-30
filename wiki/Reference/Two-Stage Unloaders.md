# Two-Stage Unloaders

A two-stage unloader is one unloader built from two paired loaders:

**Stage 1 takes a bin off. Stage 2 puts one on.**

- **Stage 1** is the consume half: full carts arrive, the operator taps
  **Full off**, and the cart leaves bare.
- **Stage 2** is the produce half: the bare carts wait here, and the operator
  puts a bin on - **EMPTY ON** or **PARTIAL ON**.

The pair is configured as one unit (the Nodes page's + Station flow, the
two-stations choice): stage 1's outbound feeds stage 2, and stage 2's windows
belong to the process that pulls from them - the carts are **pulled directly
by the process**, not ordered out one at a time.

## The bare cart

After a stage-1 clear, the cart is bare: the carrier with no bin on it. Bare
is a real state with its own bin type - the `-BARE` variant of the cart's
type, linked back to its parent. On the stage-2 screen a bare cart names
itself:

```
32x30x34 · cart, no bin
```

It never reads as "no bin" - an occupied window and an empty one must never
look alike. Tapping the bare cart offers **EMPTY ON** or **PARTIAL ON**.

An empty stage-2 window reads **TAP TO LOAD**: the only thing an empty
stage-2 window is for is receiving a carrier.

## The group

Stage 2's windows stand in a node group (the group the configuration creates).
Empties aimed at the group land on whichever window can take them, and the
process pulls finished carts straight off the windows - a finished cart on a
stage-2 window belongs to the line that will take it, so the empty finders
treat the group's windows as the line's own empties.

## Related

- [[Edge/Loader Boards]] - the tiles and their words
- [[Edge/Station Screens]] - the glossary of the glass
- [[Reference/Glossary]]
