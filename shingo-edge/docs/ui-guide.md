# UI Guide

Verified against: b3dfbae2

Shingo Edge serves its browser interface at `http://<host>:8081` (`web.port`). The navigation bar names the
station after the brand: its name as Core sends it, with the uid beside it (the uid alone until Core has answered a
heartbeat with a name; the name is set on Core's Stations page). It carries
**Production**, an **Operations** menu (Orders, Changeover, Processes, Quality Containment) and,
once logged in, an **Admin** menu (Kafka Direct, Config, Logs). Every page but the operator station display has
a light/dark theme toggle in the bar; the station display is a fixed dark kiosk screen.

## Operator Pages

These pages need no login.

<!-- generated: shingo-edge/www/router.go pages public -->

| Path | Template (in `shingo-edge/www/templates/`) | Title | Auth |
|---|---|---|---|
| `/` | `production.html` | Production | public |
| `/changeover` | `changeover.html` | Changeover | public |
| `/containment` | `containment.html` | Quality Containment | public |
| `/login` | `login.html` | Login | public |
| `/operator/station/{id}` | `operator-display.html` |  | public |
| `/orders` | `orders.html` | Orders | public |
| `/production` | `production.html` | Production | public |

<!-- /generated -->

### Production

**Route:** `/` and `/production`

The station's working view, filtered by process (or all processes). The header names the current style and,
during a changeover, the target style.

- **One card per operator station**, each a table of its nodes: payload, remaining UOP, the orders working the
  node, and the actions its role allows: **Request** and **Release** (the release asks how many parts remain:
  0 or blank releases the bin empty, a number releases it partial with that count), **Request Swap** at a
  produce node, **Request Empty**, **Load Bin** / **Clear Bin** / **View** at a loader, and **Clear** for stuck
  order references.
- **Manual Order**: the same form as the Manual Order page.
- **Lineside Buckets**: parts pulled to lineside at each node. A row marked "count anomaly at cutover" is a
  stranded pile: it neither drains nor counts. **Clear** deletes a row and tells Core the pile is gone.
- **Shift Production**: today's hourly counts as bars across the configured shifts, for one process or all.
  With no shifts configured (on `/config`) the chart says so.

### Orders

**Route:** `/orders`

This station's transport orders, filtered by status (All, Active, Faulted, Failed, Queued, In Transit,
Confirmed) and process, with a text filter. Each row shows the order type, payload, process, target node (and
staging node), status with its reason line (what a queued order waits for and for how long, a fault, why an
ended order ended), creation time and ETA. An order Core created rather than this station is tagged `core`
with its demand class.

Operator actions, by status:

- **Confirm** (`delivered`): confirm receipt with the order's quantity as the final count.
- **Release** (`staged`): release a staged order. It asks how many parts remain in the bin: 0 or blank releases
  it empty (manifest cleared), a number releases it partial with that count. Parts pulled to lineside are
  recorded at the operator station, not here. A countdown shows when the staging hold expires.
- **Submit** (`pending`): send an order that has not gone to Core.
- **Cancel**: cancel an order whose cart is not yet set down, after a confirm: any status but `delivered` and the
  ended ones (`confirmed`, `cancelled`, `failed`, `skipped`). A delivered order offers only its Confirm, and a
  cancel pressed on a page drawn before the delivery is refused with the reason.

Statuses and transitions are in [order-lifecycle.md](../../docs/order-lifecycle.md).

### Changeover

**Route:** `/changeover`

Manages the production line changeover workflow when switching from one job style to another.

**Starting a changeover:**
1. Select the target job style (the new product to produce). A style whose material cannot be sourced is rendered disabled, with the sourcing status and note beside its name.
2. Click "Preview" to see the orders that would be created, or "Start Changeover" to begin.

**The changeover itself has four states, not a step sequence** (`domain.ChangeoverState`). The `process_changeovers` row is `active` from the moment it is created (`(*ChangeoverService).Create`). The cutover door, `(*Engine).completeCutover`, writes `completed`. "Cancel Changeover" (`(*Engine).CancelChangeover`), or a START Core refused, writes `cancelling`, and the row is `cancelled` once none of the changeover's own orders works the line; a cancel Core refuses puts it back to `active`. `completed` and `cancelled` are terminal (`ChangeoverState.IsTerminal`). The state appears on the page as a plain badge next to `From Style → To Style`; there is no "Advance" button anywhere on this page.

The work is **per node**, not per changeover. START puts every changing node in as `waiting`, and a node's robots are ordered once Core has answered, or the ask has lapsed, and no old robot works it (`(*Engine).planClearPositions`). The page shows one table per operator station (plus a table of central nodes), each row a node with its From payload, its To payload, and a Progress column that says in words where the node's orders stand. Where a person decides, a row offers **Skip**, which marks the node handled by hand (switch-node), and in some states **Retry**, which plans that one node again the way START does (`(*Engine).ReplanChangeoverNode`). The state is that node's `changeover_node_tasks` state (`domain.NodeTaskState`); the rendering is `shingo-edge/www/templates/partials/node-actions.html`:

| Node task state | What the operator sees |
|-----------------|------------------------|
| `waiting` | "Ordered once Core has answered and the robots already in process here are clear", the reason if it could not be planned, **Skip** |
| `swap_required` | "Not ordered yet", the reason if there is one, **Retry**, **Skip**. A Sequential A/B side waiting for its partner reads "Ordered once *partner* has its new bin", with **Skip** alone |
| `staging_requested` | "Robots ordered: in progress" |
| `empty_requested` | "Old bin being taken away" (a drop marked for a tool change) |
| `line_cleared` | a drop: "Line cleared"; otherwise "Line cleared: new bin to come", **Skip** |
| `released` / `switched` | "Complete" |
| `unchanged` | "No change needed" |
| `error` | the reason START gave (the task's note), **Retry**, **Skip**. Retry is refused, saying why, while one of the node's orders is still live. A Sequential A/B side waiting for its partner reads "Retry once *partner* has its new bin" in its place |
| `capacity_blocked` | the reason, "Waiting for downstream capacity", **Retry**, **Skip** |
| `abandoned` | "Supply abandoned" |
| `cancelled` | "Cancelled" |

**Setup Done — Release Material** releases every leg of the changeover that is holding at inbound staging, in one click, instead of one release per order from the Orders page.

**Complete Cutover** is the operator's control for ending the changeover. It stays disabled until every node task is terminal; while it is disabled, a panel above the tables reads "Cutover is waiting on *N* items" and names each blocker, with the node and order id. Both conditions are checked by `(*Engine).canCompleteChangeover`: every node task terminal, and every order those tasks reference terminal. The button has no override, so the panel's job is visibility, not permission. Only the admin's **Mark as running** on the Processes page's Styles tab (`(*Engine).SetProcessActiveStyle`) completes past the gate, writing what it overrode on the row.

Every completion goes through one door, `completeCutover`. A terminal-state event does not complete a changeover by itself: it pokes the CATID monitor, which cuts over through the same gate once the PLC reports the incoming part. The button is the operator's path to the same check, not a separate one.

Each station card also carries a **Complete Station** button and its own badge, derived from its positions' tasks by the cutover gate's rule (`stationBadge`): how many of the station's positions are done, "1 of 2 positions done", a released or unchanged one counted, or "no positions". It never says "waiting", a task's state in the rows below it. Nothing stores it.

Cutover also flips the line's active style and clears the process's target style. **Cancel Changeover** — offered only while the row is `active` — clears the target style the same way, but leaves the active style where it was, and asks Core's act on the changeover's nodes as START does (`(*Engine).CancelChangeover`). A changeover to a different style is a new START after the cancel; it opens a fresh row, not a continuation of this one.

While a changeover is active the process's `target_style_id` differs from its `active_style_id`. The screens derive their state words from those two pointers ("Changing over", "Running `<style>`", "No part running"); no state column is stored.

Below the active changeover, **Changeover History** lists past changeovers with their state, times, who started them and what completed them.

### Quality Containment

**Route:** `/containment`

Bins of a contained payload divert to a containment location instead of the finished-goods drop. The page has
three parts:

- **Contained payloads**: each payload under containment, since when, by whom and why. Containment is set on
  Core's Payloads screen. **Recall landed bins** moves that payload's bins still standing at a claim's FG
  outbound into the claim's containment destination.
- **Containment locations**: every node a claim names as its containment destination (set in a process's
  Settings, Quality hold), with the bins standing there and where a release goes. **Verify Good — release to
  FG** sends a checked bin to the claim's outbound.
- **Held bins**: bins marked held and still waiting for their containment move. **Unhold** clears a stale or
  mistaken hold and returns the bin to the ordinary flow.

### Operator station display

**Route:** `/operator/station/{id}`

The touch screen at an operator station (one per screen configured under a process's Settings, Screens and
positions). It
needs no login, has no theme toggle and lays itself out at a fixed 1024 px width so a small kiosk screen scales
it whole.

- **Header**: the station name, the process and its state ("Running `<style>`", "Changing over `<from>` →
  `<to>`", "No part running"), a staleness sign for the station's data, and the **STYLE** chip, which opens a
  read-only picture of the running style's flow. The header's buttons are **CHANGEOVER** (pick a style to change
  to), or **CUTOVER** and **CANCEL** while a changeover is active, or **FULL BIN OFF HOME** at a station beside
  a dedicated home loader; **REFRESH** is always there.
- **Tiles**: one per node the station claims, showing its payload, how full it is, and the orders coming to it.
  A tap opens the node's panel with the verbs its role and state allow: requesting material, a swap or an
  empty; **RELEASE** (with a keypad for the parts that remain, releasing empty or partial; at a produce node
  whose cart counts short of its pack it reads **RELEASE SHORT** and asks **RELEASE PARTIAL**, which sends the
  count, or **RELEASE FULL**, which books the pack and keeps the count beside it); **SEND BACK**;
  **SEND TO QUALITY HOLD** at a produce node whose claim has a containment route; loading or clearing a bin at a
  loader or unloader; and, during a changeover, the node's changeover steps.
- **Loader board**: a station whose every node is a loader's window draws a board of loader cards in place of
  the tiles and the header buttons.

The display does not poll: it rebuilds its view when the event stream says something it draws changed, on
every reconnect, when the screen becomes visible and after each tap. It reloads itself when the Edge restarts.

## Administration Pages

These pages require login.

<!-- generated: shingo-edge/www/router.go pages login -->

| Path | Template (in `shingo-edge/www/templates/`) | Title | Auth |
|---|---|---|---|
| `/config` | `config.html` | Configuration | login |
| `/diagnostics` | `diagnostics.html` | Logs | login |
| `/manual-message` | `manual-message.html` | Kafka Direct | login |
| `/manual-order` | `manual-order.html` | Manual Order | login |
| `/processes` | `processes.html` | Processes | login |

<!-- /generated -->

### Configuration

**Route:** `/config`

The station's settings, in sections:

- **Station**: the station's name, as Core sends it (it is set on Core's Stations page; shown once Core has
  answered a heartbeat), the Station UID, shown as text (it is set on the box, not on this page: see the
  [README](../README.md)), plant timezone (blank takes the plant's zone from Core), and whether deliveries
  confirm themselves.
- **Core connection**: the link's state, and **Refresh nodes** / **Refresh catalog** to pull Core's node list
  and payload catalog now (both refresh on their own about every two minutes).
- **PLC link**: WarLink on or off, its address, whether tag values are pushed or polled, and the PLCs WarLink
  sees.
- **Messaging**: the Kafka brokers, with **Test brokers**.
- **Shifts**: up to three shifts, name, start and end in plant time. Shifts bucket the Production page's chart.
- **Backups** and **Restore from a backup**: see [backup-restore.md](backup-restore.md).
- **Account**: **Change password…** for the logged-in admin.

The page has one save bar (**Save** / **Discard**). Settings kept in `shingoedge.yaml` save in one
`PUT /api/config`; shifts live in the database and save with the same click. A setting marked "applies after a
restart" (the timezone) takes effect at the next start. The keys themselves are in the
[README](../README.md).

### Processes

**Route:** `/processes`

Where an engineer sets up the station's processes. The list groups processes by process group and shows, per
process, what it is running, its styles, whether operators may set up styles at the HMI, its production
counter, its curtain nodes, its operator screens and its state. A part-identity health strip above the list
flags each process whose PLC reports a part the Edge cannot place, with the verb that resolves it.

**Add process** is one sheet: the name, the group, the operator screen (blank: named after the process), the
set pick (one list in four coloured boxes: Positions, Inbound, Staging, Outbound) and the parts. Only the name
is needed; Create makes the process and its screen, with the positions on it, and opens the process on Setup.
Opening a process gives two tabs, Styles and Settings, with Setup before them until the line is set up:

- **Setup**: a short path to a first line, in three steps — **Nodes and part** (the Add process sheet; Change…
  opens it again, filled in), **First style** (one position at a time: its part, consume or produce, its swap
  and the routing names it reads, filled from the routing set, and on Index Swap and Sequential A/B its Paired
  core node, from the Styles table's list; beside it, the position's robot work lists;
  saved through the Styles tab's save), and **Run it** (open the operator screen; start the first changeover or make the first call). Beside
  them, the line so far and what can wait for Settings. It is finished when the line can run and its screen
  has been opened, then says so and goes. **Skip setup, use Settings** hides it in this browser; **Show setup**
  brings it back while the process cannot run.
- **Styles**: a rail of the recipes and styles, and each style's flow, as the same picture and model the
  operator station uses, with its positions table and one dashed **+ Add a position** row closing it. Each row
  ends with **Advanced** (**Advanced · N set** where it sets something), which opens that position's settings in a
  sheet, each with its value control, saved with the style. A row clicked opens its **robot work lists** under it: each robot, and the steps
  it is sent, as the Edge's own builders make them for the draft (the preview's `?steps=1`). The list is the
  swap as configured and as a request sends it: what Core leaves out or changes as it sends the robots (an empty line,
  a keep-staged spot with no spare) and a held partial are not drawn. A swap not complete (a field its swap
  requires is blank) draws no robot, even where the builders would make a step to no node, and says what it needs. Changes are saved with **Save style**; **+ New style**
  puts parts on a recipe. A style row's menu holds rename, expected CATID, clone, delete and **Mark as
  running**, the admin's style switch for when the plant changed parts without shingo. A position's reorder
  point and auto-reorder are set from its reorder cell on the flow; Clear the point sets it to 0, which never
  orders.
- **Settings**: one page with one Save, the full width, its sections down the left (a dot on one that needs
  attention), each a card, grouped by what it is about. Health first, while it has items. **The line**: Line
  (name, description, group), Parts, Positions and routing (each screen first, as an **Operator screen** row:
  its name with **Rename** (its name and note) and **Open the screen** beside it and a chip for each position
  it holds; then the positions on no screen with Put them on <screen> for each screen; then the same set pick
  as Add process, and its loader windows; it says in one line that
  operators are offered these names, never the plant). A name in Inbound, Staging or Outbound is a place this
  process may route material through; there is nothing to switch on, since a name in the list is set up. A recipe
  follows the one name in a role; with several, it keeps the one it was saved with. Taking one out warns what it
  leaves behind. Whether operators may change flows at all is under Operator setup. **Counting and part
  identity**: Production counter (the counter's PLC and tag, MES slots and station counters; outlined amber
  until it is wired), Part identity (CATID) (where it is read from, and *When the part changes*: the
  changeover auto-arm), Counted somewhere else (positions whose strokes count at a station counter). **At the
  station**: Operator setup (HMI setup and the recipes: saved flow presets, and the flows found in this
  process's styles, to apply across styles), Auto-reorder (the line's switch, saved with the page, and who last
  switched it; whether the station shows it), Quality hold (the containment destination), Light curtain
  (positions where a release waits for the curtain). **Danger**: delete the process. On/off settings are switches with what they mean beside them. A line has one screen: **+ Add a
  screen** shows only on a line with none, and takes its positions. A loader's or unloader's process, whose
  board Core runs, has Settings only: Line, Screens and positions, a pointer to Core, and Danger. Each screen is
  the same **Operator screen** row a line draws (**Rename**, **Open the screen**, its positions as chips). Its screens' positions and
  any on no screen are listed, not picked; positions on no screen go onto a screen with **Put them on <screen>**, or with
  **+ Add a screen** when it has none. Its board draws the screen's positions, not the loader's windows. The Edge keeps
  them itself, by the Edge Core names for the loader under Loaders: one line per loader says **Core's pick: this Edge**,
  **Core moved <loader> to <Edge>**, or **No Edge picked: set on Core, under Loaders**. Named here, the Edge makes the
  loader's process and screen and puts on and takes off what Core adds and removes; named elsewhere, it offers nothing
  and the screen loses the loader's windows but stays; with none picked, a window Core adds goes onto the one screen
  already holding the loader's others, and one it removes comes off. What it could not take is one line each:
  **Core added <window>** with **Put it on <screen>**, and **Core removed <window>** with **Take it off <screen>**, or, while
  an order runs there, "comes off by itself when its order ends". The one Save writes the screen. A screen with a
  position no loader holds is never written by the Edge. A dedicated loader's buffer spots are drawn from the loader
  itself and never need a line.

A process's production counter is its reporting point: the Edge keeps the reporting point that binds that tag
to the active style in step whenever the process is saved or changes over, and PLC polling reads it from there.

### Manual Order

**Route:** `/manual-order`

Create a transport order by hand. Order types:

- **Move**: from a source node to a delivery node.
- **Retrieve**: material to a delivery node, optionally through a staging node, optionally for a process node.
- **Complex (Dwell)**: to a staging node, wait there for release, then on to the production node.

Node lists come from Core; **Sync Nodes** re-fetches them. The Production page carries the same form.

### Logs

**Route:** `/diagnostics`

- **The debug log**: the newest lines of the Edge's in-memory log, filterable by subsystem, with auto-scroll,
  **Clear** and Older / Newer paging. Every subsystem shows here whatever reaches the journal.
- **Frozen**: shown only when a loop has stopped; the log then holds one entry with every goroutine's stack.
- **Core link**: the link's summary and each feed's state.
- **Reconciliation**: status, anomaly count, pending outbox and dead letters, with **Sync Order Status**; the
  anomalies by order; and the dead-lettered outbox messages, each with **Replay** (an expired message says so
  instead of replaying).

### Kafka Direct

**Route:** `/manual-message`

Send one protocol message to Core by hand: `edge.register`, `edge.heartbeat`, `node.list_request`,
`order.request`, `order.cancel`, `order.receipt` or `order.redirect`, built from a form with a payload preview.
Core takes an `edge.register` or `edge.heartbeat` from here as the station's own and answers this Edge, so the
register carries this Edge's schema version and the heartbeat is the one its heartbeater would send now: either
leaves the station as its own register and heartbeats left it.
For testing and troubleshooting only.

## Authentication

**Route:** `/login`

On first visit, the credentials entered become the admin account. Subsequent visits authenticate against that account. Sessions are maintained via HTTP-only cookies with a 7-day expiration.

## Real-Time Updates

Pages take live updates from the Edge's event stream (`/events`, Server-Sent Events): order status changes,
counter updates and changeover transitions appear without a page refresh.
