# The Production Page

Edge's home page (`/` on the Edge) is the line's live view: the stations it
serves, their tiles, and the feed of what is happening.

## What is on it

- **The line's tiles** - the stations the Edge claims, each with its state:
  what stands there, its count, and what it waits for. The tiles are the
  same model the loader boards draw - one model, so the words mean the same
  thing everywhere (see [[Edge/Station Screens]]).
- **The order feed** - the orders touching this station, live: what arrived,
  what left, what is coming.
- **The banner** - the line-level sentence: a fault, a waiting supply, a
  changeover's state. The banner is scoped to the stations it names - a
  transit banner only shows for trips touching this line's own nodes.

## Reading the tiles

A tile's three lines are the whole story: the spot's name and state word,
what is on it (the part and the count, the type for an empty, the cart for a
bare), and the instruction. The colours are the urgency - green is arrived
and ready, red with NOW is a stopped line waiting on that exact cart.

## The live updates

The page updates itself - the Edge streams the changes from Core. A number
that has not moved while the line runs is either the line's truth or the
counting block's complaint; the process page's strip says which.

## The partial views

`/production/partial` and the per-tile fragments are the same data for
kiosks and wall displays - the screens that show one thing all day render
the one thing.

## Related

- [[Edge/Loader Boards]]
- [[Edge/Station Screens]]
- [[Runbook/Morning Checks]]
