# Glossary

The words Shingo uses, one line each. When a screen and this page disagree,
the screen is wrong - tell someone.

- **AMR** - the autonomous mobile robots; the fleet that does every move.
- **Bin** - the container that holds parts. A bin has a type (its dimensions)
  and a payload (the part it carries).
- **Carrier / cart** - the thing the robot's jack lifts. A carrier may have a
  bin on it or be **bare** (the cart alone, no bin). A cart is never called a
  bin.
- **Bare cart** - a carrier with no bin on it; between the stages of a
  two-stage unloader. Bare types are their own bin types (the `-BARE`
  variants), linked to their parent type.
- **UoP (unit of production)** - the count unit. Every part has a UoP ratio:
  a bin "at 2,400" may be 404 physical parts, and the screens show both.
- **Payload** - a part number Shingo tracks (`767A5-6SA0A.95`). Payloads
  declare their carrier (bin) types and their UoP capacity.
- **Node** - a location a robot can visit (`SMN_034`). See
  [[Reference/Node Naming]].
- **Node group (NGRP)** - a synthetic group of nodes; an order aimed at the
  group lands on whichever child can take it.
- **Window** - one spot on a loader board; what stands at it is a carrier,
  and on the carrier a bin.
- **Loader** - a configured set of windows with a role: **produce** (its
  stock is pulled away by the process) or **consume** (it receives and
  unloads). A two-stage unloader is one consume loader (stage 1) paired with
  one produce loader (stage 2).
- **Home / buffer** - a loader window's two kinds: a **home** is a position
  with a part assigned, a **buffer** is extra room.
- **Threshold** - the UoP level a position is kept above; below it, the
  system demands a refill automatically.
- **Demand / demand episode** - the record of a place needing material, from
  the moment the need opens to its close. Every order traces to the demand
  that caused it.
- **Keeper** - the machinery that watches levels and opens demands.
- **Style** - the part a line is set up to run right now; a process runs one
  style at a time.
- **Claim** - the binding between a line's positions and the style running
  them. Changeovers move the claims.
- **Changeover / cutover** - switching a line from one style to the next.
  The **cutover** is the moment the new part takes over.
- **CATID** - the press's part-identity reading; which part the PLC says it
  is making.
- **Stroke** - one counted press stroke. The counting block charges strokes
  to the cart that is filling.
- **Draw** - the UoP a stroke charges against a bin.
- **Hold** - a stroke that could not be charged (no place for its part)
  waits in the holds ledger until someone charges or writes it off.
- **Manifest** - the declared contents of a bin; confirmed by the operator
  on load.
- **Reshuffle / dig** - moving blocking bins aside to reach a buried one.
  The order doing it wears the `reshuffling` status while it runs.
- **Quality containment** - the divert-and-hold flow that keeps suspect
  material off the line; a held bin carries its marker until its move
  happens.

## Related

- [[Reference/Node Naming]]
- [[Reference/Order Statuses]]
