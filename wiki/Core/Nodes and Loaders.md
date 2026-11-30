# Nodes and Loaders

The Nodes page (`/nodes`) is the map of the plant as Shingo sees it: every
position, grouped, with the loaders and their windows.

## The nodes page

- **Tiles, groups, sections** - a physical position is a tile; node groups
  (the supermarkets, the lineside markets) draw as groups of tiles; sections
  organize the page by area.
- A tile's badge shows what stands there: the part and its count, an empty
  of a type, or nothing. The badge is Core's count as of the last update.
- Node groups show their algorithm (FIFO, COST, FAVL, LKND, DPTH) - the rule
  the resolver uses to pick a child when an order aims at the group.

## Loaders

A loader is a configured set of windows with a role:

- **produce** - the process pulls its stock from the loader's windows
- **consume** - the loader receives fulls and unloads them

The layout is either **shared window** (any window takes anything the loader
carries) or **dedicated positions** (each window is a home for one part,
with its own threshold). A loader's homes and buffers are its positions;
the threshold on a home is the level the keeper keeps it above.

## The + Station flow

The Nodes page's **+ Station** button creates loaders and their screens:

- **Empties bins → Two stations** creates a two-stage unloader: stage 1
  (consume, takes the bin off) and stage 2 (produce, puts one on), paired.
  See [[Reference/Two-Stage Unloaders]].
- The loader's windows are added as its positions; a window's bin types and
  its part are set from the loader's panel.

## Editing

The loader's panel edits its role, layout, replenishment, flow endpoints
(what feeds it, where it pushes), and its partials/drains behavior. The
display name on a node or a loader is cosmetic - the node's own name is the
fleet's identity and never changes.

## Related

- [[Reference/Node Naming]]
- [[Reference/Two-Stage Unloaders]]
- [[Edge/Loader Boards]]
