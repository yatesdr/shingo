# Running a Line Screen

A line screen is the press or assembly line's own view: every tile is a window the line draws from, the big number is what stands there, and the STYLE chip in the header starts a changeover.

## Reading a tile

- **The big number** is the count, in UoP — what the window holds right now.
- **The line under it** names the part the window carries.
- **The color** is the state: green is healthy, amber is part-way or changing, red wants your attention. A red tile that pulses is an empty window the line is waiting on.

## Starting a changeover

1. Tap the **STYLE** chip in the header. The changeover picker opens.
2. Pick the style the line is moving to.
3. Work the steps top to bottom — each step's button says what it does.

A cart parked mid-change holds its place until the change finishes: leave it alone, the changeover puts it back where it belongs. Full details: **Changeover**.

## Clearing a window

1. Tap the card. The CLEAR panel opens.
2. Choose the carrier type if the card asks for one.
3. Tap CLEAR. The window empties and the state line changes.

> A cart that says CLEARED · ROBOT COMING is already on its way — you do not need to do anything to it.

## The alarm chips

A tile can wear chips above its count:

- **REORDER AT n** — the window's part is below its reorder point; replenishment already knows.
- **NO BIN: STROKES LOGGED** — the line counted strokes with no carrier there; the count is running on the line, not on a cart.
- **A held partial's line name** — the window holds an unfinished cart for that line; UNLOAD clears it, not CLEAR.

## When a job isn't set up

If the part you need is not on the screen, you can create the job right at the line — see **Operator HMI Screen Creator**.

## When the AMR needs a person

Open **Robots** → the Maintenance tab and call it over — the words: **Calling a Robot Over**.
