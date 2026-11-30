# Node Naming

Every location a robot can visit is a **node**. The names are set in the
fleet management software (RDS), not in Shingo - Shingo consumes whatever
name the map carries. The convention below is what makes a name readable in
a log, an order record, or a screen at a glance.

## Physical nodes

The format is `{TYPE_CODE}_{SEQUENCE}` - three letters, an underscore, a
zero-padded number: `SMN_034`, `PLN_001`. Underscores, never hyphens (a
hyphen reads as a minus in SQL and export pipelines).

| Code | Name | What it is |
| --- | --- | --- |
| `PLN` | Press Line Node | a position at a press line, fed by an operator or a press-side robot |
| `ALN` | Assembly Line Node | the same idea at an assembly station; the distinction exists for routing, reporting, and CMS zones |
| `SLN` | Staging Lane Node | a staging lane for hot-swapping material without stopping the line - the changeover's in/out staging spots |
| `SMN` | Supermarket Node | storage - the central supermarket and the line-side markets; usually children of a node group, retrieved FIFO with reshuffle logic |
| `DZN` | Drop Zone Node | a buffer between processes; a handoff point |
| `QIN` | Quality Inspect Node | an inspection station - material waits here for QC sign-off |
| `QHN` | Quality Hold Node | quarantine for failed or undispositioned material - a hold location, not an inspection station |
| `RWN` | Rework Node | where non-conforming parts go for correction |
| `FGN` | Finished Goods Node | the last delivery point before product leaves the Shingo floor |
| `SCN` | Scrap Node | end-of-life material |
| `BMN` | Bin Maintenance Node | the AMR and bin maintenance zone |
| `UTN` | Utility Node | the catch-all: overflow, bank builds, temporary zones |
| `PLK` | Pick Location Node | part picks: supermarket decant, repack, and the like |

## Synthetic nodes

Synthetic nodes exist only inside Shingo - no fleet waypoint, no coordinates.
They group physical nodes and define dispatch behavior. They are named in
full words with the `SYN_` prefix: `SYN_Supermarket_1`, `SYN_Lineside_A`.

The hierarchy is two levels:

- **NGRP (node group)** - the top level. It accepts orders and distributes
  them to its children by its resolver algorithm (FIFO, COST, FAVL, LKND,
  DPTH).
- **Physical children** - the floor nodes under it, addressable individually.

A group's children can be spread across the plant; the group is how Shingo
says "any one of these will do."

## Node types in Shingo

The name's prefix is for humans; Shingo's own type lives in `node_types`:

| Type | Meaning |
| --- | --- |
| `STATION` | a physical place a robot interacts with |
| `NGRP` | a synthetic node group |
| `LANE` | a lane of depth-ordered slots |
| `STOR` | a storage position |

## Related

- [[Reference/Glossary]]
- [[Core/Nodes and Loaders]]
