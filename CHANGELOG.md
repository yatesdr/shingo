# Changelog

One section per release, newest first. `## Unreleased`, on top, is what the
next release carries; the merge to main that releases it (`auto-release.yml`)
renames it to the release's heading, `## vX.Y.Z — YYYY-MM-DD — title`.

Every release section opens with its `Deploy:` line: the migrations it applies,
per binary (`Core v176`, `Edge v45–v46`; a range is allowed), which binary goes
first, or `no migration`. Then one bullet per change, one line each, in the
words of the person running the plant. A change that needs a paragraph has it in
its commit message or in `docs/`; this file is the index.

`scripts/check-changelog.sh` holds `## Unreleased` to this: once anything a
binary is built from has changed since the last tag, the section opens with
`Deploy:`, and that line names every migration added since the tag.

## Unreleased

Deploy: Core v191–v193; Edge v61–v64 (v61 the order's cancel sent to Core); Core and Edges in either order. Core v191 drops its copy of a press's third position, which nothing reads; Core v192 drops the Loaders page's own list of what each window can take, carrying a window's list into its Allowed Bin Types where the node has none of its own and inherits none, and stops, naming each window, where the window's list differs from the one its node has, its own or its group's (make them one on the release before, then install again); Core v193 adds the column by which Core knows the group it keeps for each loader and records the two groups a two-stage unloader already has, and groups nothing: every loader keeps its shape until it is saved on the Loaders page, which makes its group (save each loader once after the install; a position standing in another group is named on the page with what to do), and `migrate down 193` drops the column and leaves the groups as groups; Edge v62 drops a press's third position, and refuses to run while a style or a recipe still names one; Edge v63 adds where a tool change holds an Index Swap's back, blank on every claim (its source); Edge v64 keeps a deleted process or screen as a deleted row and sweeps, once, the rows earlier deletes left behind (SPR 1,585 and HOP 113 foreign-key rows to 0, history untouched: `m-door/plant-copies-2026-11-29/SWEEP-v64-prelist.md` in the work folder lists them). Rollback, Core and Edge alike: the steps the installer prints, `migrate down` with the new binary, then the previous binary. An Edge brought back to v0.20.1 loses only the cancel marks on orders still waiting for Core's answer and the spots picked for an Index Swap's back (each waits at its source); `migrate down 64` deletes the deleted processes and screens it kept, as v0.20.1 deleted them.

- Developers' gates no longer queue behind one another: `scripts/gate.sh` and the sim rigs take the machine gate lock only with `GATE_LOCK=1` (a timing study, or a run wanted alone), and a gate beside a timed run is still refused
- The Nodes page deletes a group with slots in it, giving the slots back to the grid; a group or node the bin ledger names is refused, saying so, where both delete doors answered a database error
- Deleting a loader drops the groups Core made for it, its positions back on the grid; while a claim or another loader names one of them the delete is refused, naming them
- The Loaders page names each position a loader's group leaves out because it stands in another group, and what to do: take it out of that group, then save the loader again or add the node again
- Core makes a group for every loader made on the Loaders page, and for an existing one at its first save there, from its positions that stand in no group; a two-stage unloader keeps both its stage groups with one window and in pull mode, and in direct mode stage 1 sends to stage 2's group with one window too. A dedicated loader's position, or a two-stage window, standing in another group is left there, and adding one is refused, saying to take it out of that group and add it again. Nothing changes at a plant until a loader is saved
- Go on the station shows the changeover's whole picture at 1280 by 800: the robot list scrolls under it, and a picture too tall for the room its sentences leave is drawn smaller to fit
- Go's preview on a line keeping a staged spare plans each spare as START does: the spare where it is right, the source where the spot is bare or holds the wrong bin
- The station board's picture draws a staging only where the swap uses it, as the setup screens do: an Index Swap's and a Sequential A/B's inbound staging and a carry-over's outbound staging no longer show as lanes there
- A Tool change block says what its hold picks do once, under the picks, each pick a line named by its position
- The Advanced sheet's heading over Next carrier reads Robots; an unloader station's board names the lines it serves under Lines
- A carry-over Out and back with no "Out and back to" is refused by name at every save: the Edge's API and its store, and Core's plant-spec check
- The Styles screen's "staged at by" note names each position once
- A choice a setting refuses (Out and back on a 1-Robot Swap with no outbound staging) is drawn faded
- Core's Test Orders page names the swap types in the words every Edge screen uses
- Core's Nodes page opens a node's pop-up on a Core with no Edge enrolled or no bin type
- A landing, count or projection at a window two processes hold binds at the process whose order it is, else at the one with the window on a screen, else as before; a node of a deleted process takes nothing
- Deleting a process takes its routing and part lists with it and leaves no position pointing at a deleted screen; deleting a screen leaves its positions on the process, on no screen; a deleted process's name is free at once
- A staging shows on the Styles table, Setup's First style, the pictures and the station's Spots step only where the swap itself uses it: a 1-Robot Swap's inbound and outbound, a 2-Robot Swap's inbound; an Index Swap and a Sequential A/B show none. Where any style of the process marks a position for a tool change, every style's Tool change setting shows where its new bin waits when a tool change brings it in (an Index Swap's inbound staging and its back's own pick, a Sequential A/B's inbound staging), each "waits at source" until one is picked; every value stays stored
- The Styles screen's "staged at by N positions" note no longer counts a staging nothing reads
- A staging shows only where something reads it, and every value stays stored: an Index Swap's outbound staging is picked beside its carry-over Out and back, no longer on the Styles table, and no picture draws it
- Out and back is offered under Tool change on every swap type: a 2-Robot Swap and a Sequential A/B pick its outbound staging beside it, as an Index Swap does, the one place it shows; a swap-mode change no longer drops a stored outbound staging
- A style's Tool change setting names each other style of the process whose own pick moves where a marked position's new bin waits, and how many wait as picked above; each pick says what it does in one short phrase of its own, and the paragraph under the carry-over is gone
- On Core's Loaders page, "What each window can take" is each window's Allowed Bin Types: it lists what the Nodes page set, and a change made there is the Nodes page's change, audited as one. Clearing a window gives it its group's list (or any type when it stands in no group)
- Core asks one question of a loader window's carriers wherever it chooses one (the group pick, the window pulls, a clear's spot and trade, a cancelled return into a loader, the carrier mix): the window's Allowed Bin Types. A bare cart now goes wherever its cart type is allowed in all of them; a clear and a cancelled return refused it where the loader page listed its cart type
- The Tool change setting says where each marked position's new bin waits until Tooling done (a staging spot, or its source) and lets the plant pick it; an Index Swap's back has a pick of its own (Edge v63). An Index Swap picks its carry-over's outbound staging beside Out and back. A tool change with no staging picked saves and starts: each new bin waits at its source
- A changeover whose plan would leave a position the next style uses without a bin, or set a bin down on one still standing there, is refused at START, naming the position; the Styles screen names it too
- Retry on the Edge's Changeover page, with no changeover open, says that no changeover is open; it answered "sql: no rows in result set"
- On Setup's First style, the green Ready dot is drawn beside "Ready"; with a warning under it, it was drawn beside the warning
- The Edge's Styles screen and Setup's First style save a style whose changeover from the running style cannot be planned, which the save itself always took: the bar still names the position and START still refuses that changeover. A part with no position still holds Save until it is placed or taken off
- An Index Swap's back that the other style's own position stands on (a press one position behind or ahead of the other style, a Sequential A/B pair on the press's two nodes) is swapped at a changeover: the old bin to the leaving style's destination, the new one brought. A consume Index Swap changing part no longer moves the leaving part's full forward to the line: each position is swapped by itself
- A 1-Robot Swap changing over to a 2-Robot Swap set to No staging stages the new bin on its own inbound staging before it lifts the old one, so the line stands bare only for the swap; it used to fetch the new bin from the source after the lift
- An Index Swap has two positions, the front and the back: the three-position press is gone from the Processes page, the station's setup and the changeover. The upgrade stops, naming each one, if a style or a recipe still has a third position: set it to two positions on the release before, then install again
- `shingoedge migrate down N` undoes the Edge's newest database change, as Core's does (v61; v60 has none)
- install-edge.sh prints the way back as install-core.sh does, at its end and when an install fails
- Core's install backup is kept in /var/backups/shingo-core, root's alone; it was in /tmp, readable by any user
- Both installers word a refused database, an unset timezone, a failed start and the summary alike
- `shingoedge -config X migrate down 61` (the command after a flag) is refused, as Core's is, not started
- The Edge's Changeover page no longer has the hand-walked Stage, Evacuate, Deliver and Retry Evac buttons: START orders every robot, each row says in words where its orders stand, and a row in error or waiting for capacity shows the reason with Retry and Skip. The station card of a tool-change position no longer shows STAGE NEXT MATERIAL, EMPTY FOR TOOL CHANGE, RELEASE INTO PRODUCTION and SWITCH TO TARGET; its RELEASE and ABANDON stay. Put the new Edge in between changeovers, with no changeover running: a changeover being walked by hand on the old page has no buttons for its next step on the new one
- A part change the Edge cannot plan for a node, such as a 1-Robot Swap position whose next style runs it as a Sequential A/B or 2-Robot Index Swap with no inbound staging, now shows error on the Changeover page with the missing setting named, and Retry and Skip; it used to send the new cart onto the line while the old cart still stood there, with no robot ordered to take the old one away
- On the Edge's Changeover page, Retry on a node in error now orders what START would order for that node (a 2-Robot Swap gets both robots' orders again); it used to send only a cart to inbound staging. Retry is refused, saying why, while one of the node's orders is still running, and on a Sequential A/B side that waits for its partner's cart. A drop waiting for downstream capacity shows Retry in place of Retry Evac, which could not act there: Retry orders its removal again
- A node a changeover could not order now says why on its row of the Edge's Changeover page (for example, that it has no outbound destination), beside Retry and Skip; it used to show only Retry, and the reason was only in the Edge's log
- An Edge restarted during a changeover reads a node whose new cart's order ended while it was down as the changeover means it: delivered, the node is done; failed or cancelled, it shows error with Retry and Skip. It used to read "staged" either way and wait for the Evacuate button. A drop marked for a tool change whose order failed or was cancelled while the Edge was down now reads error too, where it read cleared
- An order that has to move bins out of a lane to reach its cart, cancelled or re-planned while one of those moves is setting its bin down, lets that move finish and confirm; it used to cancel it and ask the fleet to stop its finished job, and a second cancel of the order answered the station twice
- When one of those moves is cancelled by a person or stopped by the fleet and the order re-plans, its history now names that move, where it read "a dig leg failed" or "the dig's plan went stale"
- In a two-robot swap whose other order is stopped, fails or is cancelled after the new cart is on the line, the delivery keeps its CONFIRM and its history records the half-swap; it used to be cancelled, saying it had yet to drop, and the fleet was asked to stop its finished job
- Core's Terminate refuses an order whose cart is already set down, also in the moment before the order reads delivered, answering "cannot cancel this order: its cart is already set down" (it used to cancel it then and stop its finished job); an ended order's refusal reads "cannot cancel this order: it has already ended"
- An Edge's Refresh nodes, Refresh catalog, Sync Nodes and Sync catalog buttons ask Core from the start of a boot (while the Edge was still sending its start-up messages, 70 s or more with Kafka down, they answered ok and asked for nothing), and say nothing was sent while the Edge's messaging is not set up yet, as on an Edge with no Kafka broker configured
- With Kafka down, the same four buttons answer at once that nothing was sent ("Kafka did not take it"); they used to wait about 14 s and then say ok. The Processes page's Sync from Core now says the catalog sync was requested, not that the catalog was synced: the catalog arrives with Core's answer
- An Edge's boot log no longer says "WARNING messaging not connected at boot" on every start: it says so, with the reason, only when messaging cannot be set up (no Kafka broker configured), and "kafka connect succeeded", which printed with Kafka down, now reads "kafka writer built"
- An Edge that starts while Kafka is unreachable registers with Core and asks it for its orders once Kafka answers, within a minute; it used to stay on Core's Edges page as its previous run, and miss order changes whose message was lost, until it was restarted, its Messaging settings were saved, or Core marked it stale after 15 min of silence
- At shutdown Core's engine lets the work it tracks finish before the database closes, drops what is still queued, and stops waiting for it after 30 s
- At shutdown Core finishes the station message it is handling (an order, cancel, release, receipt or ingest) before its engine stops, waiting up to 30 s; the stop used to cut it, and after the restart Core ignored it as already seen, so an order sent as Core restarted could be lost
- When Core crashes or is killed in the middle of a station's order, cancel or redirect, it handles that message again after the restart: it used to ignore it as already seen, so the order could be lost, or a cancelled order that was moving bins out of a lane kept its robots' jobs; and an order or redirect Core had already taken is no longer refused when it comes again (a refused order could show failed at the station while the robots ran it). A message Core handled to the end is still ignored when it comes again
- Core refuses to save a node, group or lane with no name or a name of only spaces, from any door: a request made by hand to the node form or the group and lane editor is answered with the reason and saves nothing, and a robot-map sync does not make a node for a fleet location with no name, and says so in its log. No order can name a node with no name
- A node save that leaves out the node's name, type or parent keeps them, as it keeps the zone; it used to blank the name and clear the type and the parent, taking a lane slot out of its lane. The Nodes page always sends all three, so its own saves are as before
- Core's start-up log names any node with no name, by id, with its parent and the bins standing on it, and changes nothing; a plant with none prints nothing
- An order that has to move bins out of a lane to reach its cart, where one of the moves names a slot that no longer exists, now fails saying which slot wherever that move falls, and frees the lane only after a robot still carrying a bin out of it has set the bin down; it used to plan the moves again, or free the lane under the robot
- An order that has to move bins out of a lane to reach its cart, where one of those bins or the cart stands on a slot with no name, now fails at once naming the slot by its id, before any robot moves a bin for it; it used to plan the same moves again and again
- An Edge that is shutting down no longer sends on a cart it was holding at its wait (for the light curtain, a lift or Core's answer): the hold stays on the order, and the cart goes when the Edge is back up
- At shutdown an Edge lets its background work, and the message from Core it is handling, finish before its database closes, and stops waiting for them after 20 s
- A carrier left on staging by an order cancelled at its wait is sent back by the Edge's once-a-minute check when the send-back at the cancel did not happen (the Edge restarted first, or could not read Core's bins at that moment), as long as no other order of that line has been made since
- An order the Edge cannot queue for Core is no longer left on the screens as pending and never sent: the request that made it reports that it failed
- A CONFIRM pressed at a station while Kafka or Core was down for more than 30 minutes now reaches Core when they are back; it used to be dropped, leaving the order delivered on Core until Core confirmed it on its own, or for good on an order that waits for a person's CONFIRM. It comes with the Edge's update
- A cancel that reaches Core in the moment it sends the order to the robots now stops the robot's job too, whichever way it came (a station's cancel or a cancelled changeover, Cancel Order on Core's order page, or an order cancelled while it moves bins out of a lane to reach its cart); the order used to read cancelled while the fleet kept the job, and a robot could start it
- A keep-staged spot's spare is ordered as soon as the line is free when the Edge was busy with that line at the moment the spare should have been ordered (a request, a SEND BACK, a settings save, the Edge's once-a-minute check), and a RESUME tap at such a moment takes effect then; both used to wait up to a minute, and the tap did nothing. A changeover start or cancel still leaves its own spots to the next moment the spot is decided: after a cancel, the landing of the spare's return
- An order whose cart is already at the line (delivered) can no longer be cancelled at the Edge: confirm it instead. The Orders page no longer offers its cancel on a delivered order, and one pressed on a page drawn earlier is refused, says so, and sends nothing to Core
- Cancelling a changeover no longer cancels a leg that has already set its cart down (delivered): that leg is confirmed as usual, and no robot is sent to move a bin for it
- The Edge's Orders page says Cancel, not Abort: its button, its question (Keep order or Cancel order) and its toast. A person's cancel now reads "cancelled by operator" (it read "aborted by operator")
- Core's order page says Cancel too: Terminate Order is now Cancel Order, and it and the list's Cancel ask Keep order or Cancel order; the Robots page says to cancel the order instead of force-completing it. Re-send Terminate keeps its name: it re-sends the fleet's own terminate for an order already ended
- A Sequential A/B position can run on one node with no partner (its paired core node left blank): each swap takes the old bin out, then brings the next, and a changeover takes the old part out and brings the new one
- On the Processes page a Sequential A/B position with no partner carries one note in the bar beside Save, "PLN_01 has no partner: one node, empty from each lift until the next bin is set down", and the style still saves: the guard against a partner forgotten on a real A/B line
- Setting up a Sequential A/B position on the Processes page, its partner pick offers "No partner (one node)" first and the page no longer picks a partner for it; a position with none says so on its row, is one card with its moves on the station picture, and has a one-slot glyph
- A cancel at the Edge now asks Core and the order ends when Core cancels it: the Orders page's Cancel, a changeover's CANCEL and START, ABANDON, CANCEL SEND BACK and a line idle for its hour. Until Core answers the order stays as Core has it and reads "Cancel sent" (on the Orders page with how long ago, on the station's tile as its pill); it used to end on the Edge at once, before Core heard
- Core answers "Not cancelled" with its reason when the cart is already set down (confirm it at the station) or the order had already ended; the Orders page shows that sentence under the order, and the station's pill says Not cancelled
- With Core or Kafka unreachable a cancel stays "Cancel sent" until Core answers, and goes again when the Edge reconnects; the robot does what Core last told it either way. A changeover's CANCEL still ends the changeover and puts the style back at once, and its orders read "Cancel sent"
- The Orders page's Cancel answers within 2 s: "Order cancelled", Core's sentence, or "Cancel sent; Core has not answered yet". A person's cancel pauses the position's auto-reorder when Core has cancelled the order, so a cancel Core refuses pauses nothing
- A script that cancels an Edge order at /api/orders/{id}/abort still works for this release; the address is /api/orders/{id}/cancel, and /abort goes in the next
- Core's "Not cancelled" for an order that had already ended says how and when it ended, and no longer the history words after it, such as "(receipt: auto_confirm_timeout, count: 0)"; they stay in the order's history on Core's order page
- The Edge's Orders page shows Core's "Not cancelled" as Core's answer, an amber note with no "Error:" in front of it; a cancel the Edge itself refuses, or one with no answer, still reads as an error
- Setting up a 2-Robot Swap on the Processes page (its row on Styles, or Setup's First style), when its bins come from one node and not a group the inbound staging pick offers "No staging (waits at the source)" first: the robot bringing the new bin waits at that node, with no stop on the way, and the node no longer has to be added to the Staging box. A position already staging at its own source reads "No staging"
- A 2-Robot Swap set to "No staging" on the Processes page now keeps waiting at its source when the source is changed later (on its Styles row or in Setup's First style): pick another single node and the robot waits there instead; pick a group and the inbound staging is cleared, and the row asks for one before the style saves. A staging picked as some other node stays where it was. The flow picture's card for such a position reads "Robot 1 waits at" the node, and the node is no longer drawn as an inbound staging under it
- CLEAR BIN is refused on a cart a robot is coming to take, at a loader home or an unloader window: Core answers "Not cleared: a robot is staged at ‹home› to take ‹cart› to ‹line›." when the robot waits there under the cart, and "Not cleared: a robot is on its way to take ‹cart› to ‹line›." while it is on its way or waiting somewhere else. It used to empty the cart, which the robot then took on empty. That includes a second CLEAR or PUSH AS on an empty cart whose empty-out robot is on its way. A cart a robot has set down and is not coming back for, such as a press's finished cart left at an unloader while the robot goes for the refill, clears as before. The boards still offer CLEAR BIN on such a cart
- A Sequential A/B line whose carts come from a loader's home now gets the cart its backfill fetches there: the robot sets it on the line. It used to set it back down on the home it had just lifted it from, and the line was left without a cart. The same for a part change's delivery from a staging spot that is a loader's home
- A cart coming back to a loader that has two homes for its part goes to the second home when its own home is taken and the second stands empty, before any buffer. It used to go to a buffer, or, with every buffer full, wait while Core's message named that empty home as a spot to clear
- A part change, a tool change or an index press's Robot 1 that sets the old cart down at a loader's home on its way now sends it to a free buffer when that home already holds a cart, or waits for a spot when every buffer is full ("Waiting for a slot at" the home). It used to send the robot to set the cart down on the occupied home, and Core then read the cart standing there as in transit
- A 2-Robot Swap may have No staging: leave Inbound staging blank and the robot bringing the new cart waits under it at its inbound source, which must be one spot (a group or a lane is refused with the reason, and so is a line that keeps a spare on a keep-staged spot). A staging that names the source is saved as No staging. A part change on such a line makes the two robots' pair, as a line with a staging does. On a No-staging line the robot taking the old cart away stops counting as the line's work when it lifts the old cart, so the next REQUEST is taken once the new cart is confirmed, while the old cart is still on its way back; a line whose staging named its source becomes No staging the next time it is saved. A line saved with No staging does not run on an older Edge: an Edge rolled back before this refuses its REQUEST, so pick a staging node before rolling back
- A 1-Robot Swap whose cart comes from a loader's home and whose old cart goes back to that same home now sets the old cart down on the home, which its own trip has just emptied; it used to park it in a buffer, where nothing loads it. Core no longer logs a payload mismatch for the line's old cart in a 1-Robot Swap's part change through a loader home (it read the new part's cart, the first one the trip lifts)
- On the Processes page's Styles tab and Setup's First style, the bar warns of a position whose old cart can only go back to a loader's home that still holds its next cart, on a loader with no buffer and no second home for the part: "‹line›'s old bin goes back to ‹home›, which still holds the next bin, and that loader has no buffer and no second home for ‹part›. Each swap waits until someone frees a spot". The style still saves. A 2-Robot Swap through its home gets no note: its other robot lifts the next cart first. The warning is drawn apart from the bar's notes, with its amber mark, on both screens; First style says a position has no partner once, under its partner pick, and not again on the "Ready" line
- Core refuses a complex order with a set-down that names no node, saying which step ("step 10 of 10 sets the cart down but names no node"), and keeps no order for it; it used to send the robot a set-down with no location. Core's Test Orders complex forms answer this when Outgoing is left blank

## v0.20.1 — 2026-11-24

Deploy: no migration. Edge only; Core is unchanged and needs no install.

- On an Edge process's Settings, each operator screen is one row, the same on a line and on a loader or unloader: its name with Rename and Open the screen as buttons. On a line it is now above the positions pick (it was small grey Edit and Open text under the whole node list)

## v0.20.0 — 2026-11-23

Deploy: Edge v60, and no new Core migration (Core's migration 190 is edited in place, as 185's was: a database already at it runs nothing). Core first, then every Edge of the plant. The two run mixed with v0.19.0 either way, with one exception: a v0.19.0 Core can still send the retired Bound message to an Edge whose schema it could not read, and this Edge takes it as a count. An Edge must have started once on v0.19.0: the installer asks before it stops the service and refuses one that has not. Nothing below the floor (Core v0.19.0, Edge v0.19.0) is refused on the wire; /edges marks it. Rollback: the previous binary on either side. The Edge has no down step: v0.19.0 runs on the upgraded database, and the installer's copy holds what the upgrade dropped.

- The sim plant's sizing check (simcalc) fails a kanban that takes back more carts than it draws, or that names no source and stands fewer than a transit's worth, and counts what its keeper pulls from elsewhere
- In the sim plant, the finished-goods unloader sends empty carriers back to the market, so the press-empties kanban no longer fills with one type and starves a press
- In the sim plant, the five-press kanban has ten more carts and positions, so five presses drawing a cart a minute no longer share two spares
- The sim plant's sizing check counts each carrier type's empties in a store against that type's own need, and the sim plant's market has four more empty carts of the type it was short
- A station that is applying every update is no longer flagged "not converging" on Core's Edges page or on the Edge's own status for quoting a copy a few changes old
- A station that applies each sourcing change as Core sends it is no longer flagged "sourcing not converging" on the Edges page
- A station that applies each containment change as Core sends it is no longer flagged "containment not converging" when several come close together
- Several claim or style saves a minute on an Edge no longer flag that process's claims "not converging" while Core is taking each one
- A station stuck on the last update pushed to it is now flagged "not converging": until now that one was never flagged, so a flag may appear where none did
- Core no longer piles up order-matching passes after a burst of plant events, so orders, asks and counts from the Edges are read without waiting behind them.
- A part count no longer holds up the Edges' other messages while Core decides a loader's refill; the refill follows a moment later.
- The Edges page no longer reads an Edge's clock as seconds behind because Core was working through a burst of order-matching passes.
- Core Health and the log say when the order-matching worker has stopped, and, separately, when one pass is running long and for how long.
- The freeze alarm for Core's scan lock now calls it "the scan lock" (it said "the scan pass").
- Stopping Core lets the order in hand finish, waits at most 12 seconds, and starts nothing after it.
- A count or a reset at a node two stations claim reaches both; only the station holding that bin changes.
- Stations flags a node two stations claim, on both rows, until one of them takes it off.
- An Edge's positions picker greys a node another station claims, with that station's name.
- Stations can remove a stale station; its claims, its loader refills and its name go, its history stays.
- Restoring an Edge backup puts the backup in place after a crash too; the live rows the killed Edge left beside the database used to come back over it
- An Edge older than v0.19.0, or a backup from one, no longer upgrades in one install: the Edge refuses it by name and changes nothing. Install v0.19.0, start it once, then this
- A table or column missing from an Edge's database stops the Edge with its name; the table used to be made again, empty, without a word
- An Edge with styles and no process no longer makes up a process named Line 1 when it starts
- An Edge starts with a few statements instead of about 400, and refuses a database a newer release wrote
- The Edge installer asks the new build about the database before it stops the Edge, and calls an install good only when /status answers; a start that fails no longer reads as installed
- The Edge installer keeps its pre-install copy of the config and database in /var/backups/shingo-edge, readable by root alone; copies older installs left in /tmp are not removed
- shingoedge migrate check says, writing nothing, whether a build will start on an Edge's database; a backup it would refuse is refused when it is staged and again before it replaces anything
- An Edge whose database differs from its release's schema says so on /status and Diagnostics, naming what differs; it still starts
- The Edge upgrade drops columns and two leftover tables nothing reads, and repairs a Springfield Edge's links to renamed tables; rows are kept, and v0.19.0 still runs on the result
- Core: `migrate down 190` puts a removed table's id sequence back with the type it had.
- Core: a database restored from a backup older than v0.19.0 upgrades through migration 190 without a hand fix; a name something else holds stops it with a sentence naming the holder.
- Core install: `migrate check` refuses a database whose restore skipped tables, naming them and the Postgres version, before the running Core is stopped.
- The oldest supported peer is v0.19.0 on both sides: an older Edge shows as below the floor on /edges and Core Health.
- An Edge no longer repeats its station id inside a register, heartbeat, robot watch or lineside report: about 36 bytes less on each.
- The heartbeat answer drops its two old fields (claims, bin watch): 14 bytes less a minute on each Edge.
- order.delivered drops the carrier's count, generation and part (about 67 bytes); the landing binds, and a delivery the seat doesn't hold is still said.
- Core docs: the restore commands stop on the first error, restore nothing, and print the Postgres version.
- Core install: a config backup that fails stops the install instead of reporting a backup that isn't there.
- Every Edge gets a carrier's landing; the older Bound message is gone on both sides.

## v0.19.0 — 2026-11-22

Deploy: Core v186–v190 first, then every Edge of the plant (no Edge migration). The two run mixed either way: this Core serves a v0.17.2 Edge and this Edge a v0.18.0 Core, so an Edge may follow later. Nothing below the floor (Core v0.18.0, Edge v0.17.2) is refused; /edges marks it. Rollback: on Core, migrate down 190, 189, 188, 187 and 186 with this release's binary (newest first, as the installer prints them), then the previous binary; an Edge rolls back on its own.

- A count, load or clear from Core (the Bins page, the line's count, a press finishing a cart) that reaches a station late, or after the station took the cart's new life from an epoch refresh, keeps the parts the station counted since; it used to write over them, or be ignored and leave the station's number off Core's
- A cart moved by hand on the Bins page is taken off the station it left in the same step as the move; a move whose notice cannot be written is refused, not made with the station never told
- A late notice that a cart was moved by hand on the Bins page no longer takes the cart off a station it has been moved back to, which stopped the line counting it
- Two Edges that report the same process no longer re-send its claims every two minutes; the Edges page still flags the process on both until one of them stops reporting it, and the flag now stays through a Core restart
- The Edge's Configuration page shows the Station UID as text and can no longer change it; a save from a page that still sends a different one is refused. A replacement box takes the old station's uid with shingoedge --restore
- The Edge reads nothing from namespace, line_id or messaging.station_id in its config; a file that still has them loads, and the next save drops them. An Edge known only by messaging.station_id would start as a new station: put that value in station_uid before the upgrade
- A sim plant file names its own Edge with one station_uid key in place of namespace and line_id, and a process's edge may be any station uid, a minted stn-… one included; seeddev names the dev stations EDGE 1 and EDGE 2 on Core
- The Edge names its station at the top of every page and on its Configuration page, as named on Core's Stations page, with the uid beside it; after a restart it shows the uid alone until Core answers its first heartbeat. A rename on Core reaches the Edge with the next heartbeat
- An Edge asks Core for its node list and catalog once when it starts, not twice; after a silence it asks for its orders only
- An Edge no longer rewrites its payload catalog and redraws its boards when Core sends the catalog it already holds
- An Edge checks its plant claims and bins watch list against Core's copy from what it already holds, so a heartbeat that changes nothing reads nothing on the Edge; a claim written somewhere other than the Edge's own editors reaches Core within five minutes (it was the next heartbeat)
- A counter or tag edit on an Edge reaches Core's production dashboards without a restart, and a cell whose last counter is taken off goes from them; the Edge sends its cells when a counter is saved and whenever Core's copy differs (both Core and Edge on this release)
- An Edge that re-registers (Core restarted, asked for it, or marked it stale) asks for its orders only when Core sends the node list and catalog by itself; against an older Core it still asks for both
- The Edge Processes page's Setup tab no longer puts up an error every five seconds while it waits for a screen and the Edge does not answer; the lost-connection banner says it
- Core Diagnostics: the CMS table drops its Notes column, which Core no longer fills
- A production cell is always the one Core derives from the Edge's counters; the unused save and delete endpoints for hand-made cells are gone, and the cells list answers an error instead of an empty list when it cannot read the cells
- Core Health no longer lists the schema leftovers the v0.18.0 start reported at the plants; each one removed is written to the audit log (as a schema entry), which is what a rollback puts back
- A toast that says a field is missing or wrong is amber (some were red, some grey), and one that says an order or a save went through is green (some were grey), on Core, the Edge and the station
- Every toast on Core and the Edge's admin pages has a × that closes it; tapping a toast's button (Sign in) no longer closes the toast
- A success, info or warning toast stays 10 s (it went at 3.2 s); an error stays 5 minutes or until its × is tapped (it went at 5 s), on Core and the Edge's admin pages
- Core Test Orders: an order that fails while the page is open says so in a toast that stays until its × is tapped (it went after 6 s); the page's other toasts look and last like every other page's
- Station: an error toast stays 5 minutes or until its × is tapped (it went at 3.2 s); a done or a notice stays 10 s; every toast has a ×; still three at most, bottom right above the footer, and an order that failed or was cancelled still stays until its × is tapped
- An Edge that asks Core for its node list or the parts catalog is no longer sent an older copy back on its next heartbeats: after a group was moved or deleted, the map synced or a part edited, the old list, map or catalog could come back for up to two minutes
- A part edited on Core (its carrier types, its manifest, a cat id), from the desktop or the floor, reaches each Edge within a second; it waited for that Edge's next heartbeat
- A node, group, lane, a node's stations, a loader, a kanban level, a carrier type or family, or an Edge's name edited on Core reaches each Edge's node list within a second; it waited up to two minutes, and a group moved or deleted could flicker back
- A changed robot map synced from the fleet, and the fleet's locations it adds or removes as nodes, reach each Edge within a second; they waited up to two minutes
- Core no longer sends every Edge the whole robot map again each time it re-reads an unchanged map from the fleet (each fleet reconnect and the daily map check). Each Edge is sent the map once more after this upgrade
- A count, load or clear from Core, or a cart's new-life notice, that cannot reach a station while the link is down now waits until it can, however long the outage; after ten tries it used to be dropped, and the station's number and Core's stayed apart
- A cell's demand episode that opens or closes while Core cannot be reached now reaches Core when the link is back, however long it was down; it used to be dropped after five minutes or ten tries, and Core did not see it until the episode next changed
- A Core or Edge start that re-runs a recorded migration to repair it, and fails, now leaves that migration recorded; shingocore migrate check and migrate down used to see it as never applied
- Core's Stations page shows each station's Edge version, marked below floor when it is older than the oldest Edge this Core supports (v0.17.2), and Core Health names such a station; nothing is refused
- Core: cancelling an order that has already finished is answered as finished (409), with its status, not as a server error (500)
- Core: a bin move or direct order a robot finished before Core answered is answered as carried out; it was refused with "the move could not be carried out" although the move was done
- Core Payloads: a sequence check that finds nothing wrong is green, and a save Core could not verify is amber (both were grey)
- Core: the unused GET /api/cells/processes is gone
- Changeover: a position the new style does not use, whose removal Core fails because it has no bin to take, shows line cleared with its note again and no longer holds the cutover; it showed an error (both Core and Edge on this release)
- A heartbeat sent from the Edge's Kafka Direct page is the Edge's own: Core's answer to it no longer makes the station refuse every ask to Core and stop deciding from the bins it holds until its next heartbeat, nor makes Core forget which bins the station watches
- A register sent from the Edge's Kafka Direct page carries the Edge's schema version: Core no longer takes the station for an Edge too old for carrier landings, which left a carrier delivered to the station unbound until the Edge next registered (a restart, a reconnect, or Core asking)

## v0.18.0 — 2026-11-21

Deploy: Core v185; no Edge install (the Edges are unchanged). A Core not yet on v0.17.1 installs v0.17.1 first. Rollback: migrate down 185 with this release's binary, then the previous binary.

- The shared migration runner records an adopted chain's first version on Postgres too (it sent SQLite's placeholder)
- Core's --reset-db empties the database whole, its function and sequences with its tables, also where Core's user does not own the schema
- Core starts only on a database v0.17.1 has brought all the way up; on an older one it stops at start, names the versions missing and says to start v0.17.1 first. It changes nothing in that database
- Core stops at start on tables, sequences or functions restored without their schema_migrations rows and says to restore the whole dump; an extension installed in the database does not count
- A new Core database is created in one step from a generated baseline; it lands whole or not at all, never half, and the next start boots it or creates it again
- soakstat's handoff report names the station that counted each tick after a release; it put every tick under a blank station
- Diagnostics' reconciliation table shows no node name under Station for a claim inside another order's dug lane; the node is named in the row's detail
- A robot fault's email, and its fault-cleared email, name the order's station (or Core's door that asked); the Station line never printed
- The CMS posting card says "1 transaction has" and "12 transactions have"; its counted sentences used the singular verb for every count
- Core's database names a station one way everywhere, by its uid; Core's own manual, direct and test orders say which door asked in a column of their own instead of standing in for a station
- The robot map points in Core's records are named as the fleet's, apart from stations; the outbox says whom a message is for
- The tables and columns nothing read or wrote are gone: downtime events, cell targets, and a dozen unused columns
- A registry row with no uid takes the one its station id held; a row that would collide with another Edge's, or has no id at all, is removed and named in the log
- A registry row whose uid is not its station id is left as it is and named in Core's log at the first start: Core reaches that Edge by its uid from now on, so an Edge still known only by the old station id stops hearing Core
- shingocore migrate down 185 puts the previous shape back for a rollback, before the previous binary goes back in
- shingocore migrate check says, before a deploy, whether Core will start on the database and at which version it stands, and changes nothing
- install-core.sh asks the new build whether it will start on the database before it stops Core, and stops there, with Core still running, when it will not; it keeps the new binary as shingocore.next, prints the rollback (stop, shingocore.next migrate down, then .previous back, start), also when it stops after the new binary is in, and waits until Core answers on its web port (up to 15 minutes while it migrates), not just until the service is up, whether the RDS answers or not
- install-core.sh on a fresh box no longer stops with "running an unexpected binary" (systemd 255 or later) or "could not determine shingo-core MainPID" while Core waits for its database: it checks the binary it installed
- install-core.sh run again with the same build keeps the release it replaced as shingocore.previous, and the rollback it prints names that release and every down step back to the version it served
- install-edge.sh run again with the same build keeps the release it replaced as shingoedge.previous
- install-edge.sh on a box with systemd 255 or later no longer stops with "running an unexpected binary" while systemd is still starting the Edge
- shingocore migrate check and down stop, exit 2, when the config file they are given is not there; they used to fall back to the defaults and reach for a database on localhost
- Core stops with its usage, exit 2, when its command line holds a word that is not a flag: a migrate command written after -config, or a debug filter written as --log-debug rds instead of --log-debug=rds, used to start Core and ignore the rest of the line
- Core Health names any table, column, index, constraint, trigger or function that differs from the shape this build ships; it stops nothing
- The column change runs once as Core starts, in one transaction, and Core serves when it is done: on a 7 GB test database (3M orders, 3M telemetry rows, 10M ledger rows) it took about three minutes, and migrate down about three; a plant's time grows with those three tables. Close other clients of Core's database first: one holding a lock stops it within 3 s with nothing changed, and Core tries again every 5 s. If Core is killed part-way, the database still finishes the statement it was in (about two minutes at most at that size) and changes nothing, and Core refuses to start until then. The database grows by about a quarter until a VACUUM FULL

## v0.17.3 — 2026-11-21

Deploy: no migration. Core and Edge both carry it (a shared stylesheet), in either order; only Core's pages change.

- The Orders table no longer runs off the right side of its card: a cancelled or failed order's one-line reason held the Status column at full width and pushed Robot, Created and Actions past the edge. The reason line still ends in "…" with the whole of it on hover, and a row that still cannot fit now scrolls sideways inside the card. The Bins page's anomaly note and the Missions page's label column use the same one-line cut, so a long note or fault name no longer widens those tables either

## v0.17.2 — 2026-11-20

Deploy: no migration. Core only; the Edges are unchanged and need no install.

- And the next round from the same sitting: the column headers now stay put scrolling down (border-collapse breaks the sticky header in Chromium); the robot columns are in the fleet's own order, AMR-02 before AMR-10, instead of the cache's; the legend is a boxed list, one state per row, each word shown in its own colour; and the robot headers no longer paint over the frozen Subsection/Parameter headers when scrolled under them (the corner cells sit one layer above the sticky rung the robot headers share)
- The matrix carries only the sections RoboShop's own Device Config renders — the walked set of 18 (CAN, DI, DO, triggers, charger, motors, controller, and the rest). The model file's other 33 (Gripper, arm, fork, roller, mail senders, empty container shells…) stay stored in every pull but never reach the page; a section joins the matrix only by being added to the parity list, so a mixed fleet's unknown section cannot spray new rows on its own

## v0.17.1 — 2026-11-20

Deploy: no migration. Core only; the Edges are unchanged and need no install.

- The Robots page's Device Config tab no longer blanks the page when clicked: its panel sat outside the tab bar's wrapper, so the tab switcher hid every panel and showed none
- The tab's other display faults, found on the floor at Springfield: Collapse all expanded everything (the button's argument is the string "false"); the filter box lost focus on every keystroke and each expand scrolled the table back to its corner (the whole panel was rebuilt per render — now only the table is, inside the one scroll box); scrolled cells showed through the frozen Section/Subsection/Parameter columns (transparent cells); and the frozen columns overlapped each other by the width auto-layout had grown them (the table is fixed-layout now, so the frozen offsets are exact)

## v0.17.0 — 2026-11-20

Deploy: Core v184. Core only; the Edges are unchanged and need no install.

- The Robots page has a fourth tab, Device Config: every robot's device configuration side by side, the same screens RoboShop's Device Config tab shows (CAN ports, triggers, charger, motors, the controller's numbers), pulled from each robot through the fleet and stored on Core
- Pull fleet asks each robot in turn, a fifth of a second apart, and the table's header carries each robot's pull date; a robot never pulled is a column of yellow, and a robot the fleet no longer lists keeps its column
- A red cell is a value that differs from what most robots hold; when the fleet is split on a row, every valued cell on it is red; light blue is a value that is per-robot by design (the controller's calibration numbers), not a fault; yellow means no value arrived from that robot's pull
- Password-type settings are compared like any other but never stored or shown: the table keeps a one-way fingerprint, a cell shows dots, and a hover says only whether the robot agrees with the fleet
- The June silent-reset (a robot's charger input back at its default, found only once the robot misbehaved) is the fault this tab makes visible: one screen, the whole fleet, what differs from the fleet

## v0.16.0 — 2026-11-20

Deploy: Edge v59 first, at every Edge of the plant; then Core v181–v183. No Core of this release at a plant with an Edge below v0.9.0: that Edge would make a second robot's order from Core's in_transit.

- The station hears every status Core writes, from the write itself: a Core-side release reads in transit
- An order Core has dispatched reads dispatched on its tile, with its robot once the fleet names one
- RELEASE goes at the tap and the tile says released, sent; the leg reads in transit when its robot moves
- A refused release never leaves staged; its tile shows Core's sentence and RELEASE again
- A finished or cancelled order stays as it ended through a re-sync with Core
- A robot the fleet swaps under an order shows on its tile at once, and a reshuffling order reads reshuffling
- A cancel the station sent that Core never had is sent again while Core still holds the order
- Core's order messages and a station's cancel are no longer dropped after ten failed sends
- An order the robot system refuses keeps its waiting look and reason; it never reads dispatched
- A refused order's wait clock runs from its first park, and a retry adds no history rows
- Changeover START, ABANDON and SEND BACK work on an order the robot system is refusing
- Core flags an order the robot system has refused for half an hour as stuck
- Core no longer stops when a two-cart swap through a lane is refused and then re-planned
- After Core restarts partway through sending an order, Diagnostics names the order and its job
- Core's database tests run their end-of-test order checks again; they had gone silent at Core v174
- An order ingest of 0 books the bin empty, not full; the Edge's manual ingest now needs a quantity
- A count typed below zero is refused: LOAD, Load Payload, a release's count and lineside parts, a reorder point, a lineside soft threshold, a refill threshold
- A count typed above the pack is saved as typed, and the box or its answer says so
- Core's Record Count refuses a blank box instead of recording 0
- The Bins page's Cycle Count wizard is gone; a bin's Record Count stays
- An Edge's admin-Move release, changeover-cancel reseat, Order B clear, CLEAR and unfenced count take the count lock
- An admin Move's release or an Order B clear no longer zeroes a carrier that landed on the seat a moment before it
- A part used more than one a cycle shows its count in UoP big, its parts small beside it: floor tiles, the node and release screens, Production, Bins, Inventory and the wall display
- Count boxes take parts and, above one a cycle, show the UoP they make as you type
- The inventory export's UOP Remaining is the count's UoP; Qty keeps the parts
- The threshold calculator's cycle is one assembly cycle, and its answer is in parts
- Changing a part's parts a cycle while its bins or piles hold a count shows what each will read, and saves on OK; nothing stored moves
- A part cannot change between one line and a kit while any bin or pile of it holds a count
- A seat draws and shows its count at the ratio of the part in its bin, not its claim's part
- The Processes page's reorder point, lineside soft threshold and hold limit show the UoP they make as you type
- The loader board, unloader windows, Production's manual swap row, lineside piles and held partials read in UoP too, as do Core's node inventory, Count history, dashboard anomalies, Material flags, demand episodes and Payloads table
- A LOAD of 0 says "Type the count first: a LOAD needs 1 or more"

## v0.15.0 — 2026-11-19

Deploy: Edge v58 (style_node_claims.hold_limit). Each Edge, then Core.

- A strict-pack position has a new setting, Most held off the cart: the most parts its packer, conveyor or accumulator holds while the cart is full or swapping. Past it the held parts are thrown away and logged, and the next cart counts only its own. Blank is one pack, as before
- Core's Bins page keeps its table current while it is open: a bin a robot lifts or sets down, a station's count, LOAD or CLEAR, and an order taking or letting go of a bin show on its row without a reload, and a search or filter follows them
- A bin moved, made or recovered onto a node that already holds one is refused with the bin that is there: "SMN_007 already has CARRIER-0012; move or retire it first"

## v0.14.0 — 2026-11-19

Deploy: no migration. Core first, then each Edge. When this lands, an engineer restates in pieces, on Core, the standard pack of every part whose pieces per cycle is above 1 (a full bin's pieces, not its cycles).

- At a cell's changeover picker with HMI setup on, New part adds a part Core does not have: part number, standard pack, one carrier type, and an optional CATID and tote numbers; Core adds it and the picker carries on setting it up
- Core refuses a part from the floor that its desktop form would refuse, and also a blank part number, one that differs from a part it has only by case, spaces, hyphens or underscores, a CATID another part carries, and a carrier type it does not have; the same station sending the same part again gets its first answer
- Core's payload page says which station made a part at the floor, and when
- Core's desktop create and edit refuse a blank part code and trim spaces from it
- A payload saved on Core reaches every Edge on its next heartbeat instead of up to two minutes later
- A group deleted or moved on Core no longer comes back on an Edge for up to two minutes after the Edge has fetched the new layout
- A bin of one part counts pieces: an assembly spot whose part is used more than one a cycle draws that many each cycle, and its tile shows the cycles left; a press never reads the number
- Produce spots of one style running the same part on one counter share each count between them; an LH/RH die's two parts count as before
- Inventory and its export, the Bins page, CMS postings, the payload form, LOAD and the Production page show a one-part bin's count as it is, no longer multiplied by pieces per cycle; a bin of several parts is unchanged
- The payload form labels pieces per cycle as an assembly consume setting and the standard pack as pieces in a full bin
- A "no cart" line on the strip counts pieces

## v0.13.2 — 2026-11-18

Deploy: no migration. Edge and Core, in either order.

- A produce node's RELEASE SHORT now asks RELEASE PARTIAL or RELEASE FULL; RELEASE PARTIAL sends the cart at its count, as before
- RELEASE FULL sends the cart as full: Core books it at the pack and keeps the counted number beside it in the cart's count history
- A changeover's release never offers RELEASE FULL; it always sends the real count
- Core no longer runs one last sourcing check after it has stopped
- A bin at or over its part's capacity on a buffer spot is a full: Bring partials home no longer offers it
- The buffer strip draws a full as "F" and counts it apart from the partials

## v0.13.1 — 2026-11-18

Deploy: no migration. Core only; the Edges are unchanged and need no install.

- On the Bins page a bare cart's line under its type has no Edit or Delete of its own: the type's Edit sets the robot group for both, and its Delete removes both

## v0.13.0 — 2026-11-18

Deploy: Core v179–v180. Core only; the Edges are unchanged and need no install.

- Core keeps its own record of what each block it sends a robot does, and reads that record when the block finishes instead of the action's name in RDS; every block finishes as it did before
- Orders already on the floor when Core is updated finish exactly as they always did
- The mission page labels each robot action from Core's record
- After a rollback, update Core again only with no orders on the floor; an order the older Core sent and still moving then finishes without moving its carts in Shingo, and they need correcting by hand
- Each carrier family can send its own RDS lift key and wait key: pick them on the family's tab of the Bins page's Bin Types section, and every type of the family sends them
- The keys are picked from the keys Core's copy of the RDS scene lists, the default first; a saved key RDS no longer lists says "not in RDS"
- A family's lift key goes on the lift of its carts, and its wait key only on a wait in front of that lift at the same spot; set-downs and waits made while carrying send what they always did
- A spot whose RDS scene does not list the family's key gets the default key, so keys can be added spot by spot
- A table-turn spot is refused unless it lists Wait, and every wait key it lists recognizes the cart (lift side) or does not (set-down side); a family wait key that would break a table-turn spot is not saved

## v0.12.2 — 2026-11-18

Deploy: no migration; Core and Edges in either order.

- On the loader board, "+N more" opens its section in place and the board scrolls; Show less folds it
- Show all keeps the amber or red on Bring partials home cards, and lists every one of them
- A home's menu offers BRING PARTIAL HOME wherever the board offers its card

## v0.12.1 — 2026-11-18

Deploy: no migration; Core and Edges in either order.

- Bring partials home offers a home holding a partial again, saying "Take the partial bin off"
- Under Show all, a home holding a partial opens its menu, where REPLACE PARTIAL is

## v0.12.0 — 2026-11-18

Deploy: no migration. Core first, then the Edges: an Edge on this release asking an older Core to replace a partial is told "not a carrier the door knows", and nothing is written.

- REPLACE PARTIAL in a home's menu when it holds a partial of its part: partial off, full on, CONFIRM LOAD
- A replaced partial is recorded as leaving the spot, as a CLEAR records it, and the new full gets a fresh FIFO date
- A home holding a full bin says so instead of "wait for outbound move"
- Clear partials is now Bring partials home: take the full bin off, then BIN IS OFF · CONFIRM
- A home holding a partial no longer offers Bring partials home, and says "holds a partial"

## v0.11.1 — 2026-11-17

Deploy: no migration; Core and Edges in either order. A box an earlier tag install left on a release needs `--tag` this once.

- A plain install run installs the newest release; `--tag vX.Y.Z` picks one, `--main` builds main
- A box an earlier tag install left on a release takes a plain run instead of stopping
- Before it asks to go on, an installer prints the Deploy line of every release it brings or takes off

## v0.11.0 — 2026-11-17

Deploy: no migration. Core first, then every Edge: an Edge on this release shows no robot moving until its Core runs it too.

- A robot panel shows its robots already moving within about half a second, pressed or shown again
- Core's robot map draws a driving robot driving on its first frame after a reload
- Core answers a robot panel that just opened from its last robot poll, not the next one
- A robot panel never draws a robot stepping back to an older position

## v0.10.0 — 2026-11-17

Deploy: Edge v55–v57 first, at every Edge of the plant; then Core v178. An Edge from before this release ignores the Edge Core names for a loader and keeps its screens as they are, so pick an Edge under Loaders only once every Edge at the plant runs this release.

- The Processes page is two tabs, Styles and Settings, plus Setup until a new line is set up
- Add process is one sheet: name, group, operator screen, the coloured node pick and the parts
- Setup is three steps, nodes and part, a first style, open the screen; it can be skipped
- Setup's first style names the style, puts a part on each position and fills the routing set's nodes in
- Add process asks for the parts before the nodes
- The node pick is one plain list with All · Groups only · Free only by its filter; on Settings and Add process the page scrolls, not the list
- First style goes one position at a time: a checklist, the open position, Done · next position, Not in this style
- First style can add a position to the line or take one off, asked about first as Settings asks
- The node pick and First style are quieter: a role is a dot; only a box still needed is outlined in colour
- First style shows each name it filled in as a dropdown, inbound and outbound staging apart
- A position in First style can swap its own way; a free one can add a part from Core's catalog
- The Styles tab's staging cell labels its inbound and outbound dropdowns
- Settings groups its sections: the line, counting and part identity, at the station, danger
- Light curtain and Counted somewhere else are cards of their own; Changeover is under Part identity
- Nothing on Settings is cut off, and cards in one row are the same height
- The node pick says the group rule once; on Add process its boxes stay in view while picking
- Setup is done once the line can run and its operator screen has been opened
- Settings lists its sections down the left, one card each, across the full width, with one Save
- Settings' Positions and routing is the same coloured pick as Add process
- The node roles have their own colours, apart from the robot colours
- A line has one screen; + Add a screen shows only on a line with none and takes its positions
- The line's auto-reorder switch saves with the Settings page
- The Edge home page has a strip of buttons, one for each operator screen
- A cell screen's robot panel is off until an operator presses ROBOTS on that screen; the button's colours say off or on
- #tab=styles typed on an open process opens Styles
- With WarLink off, the CATID monitor asks WarLink for nothing at start
- The per-position short lists name only the positions that differ, each added through the node picker
- A recipe group's settings are a list on its card
- A recipe group carries no carry-over; carry-over is on a position marked Tool change
- Counted somewhere else takes several positions in one pick and saves with the rest
- Every chooser on the page is the shared picker; a long part set folds its chips
- The Styles picture folds free positions, and a group's auto reorder is one row
- Taking a position off says the settings it clears; positions on no screen go in one write
- A Core loader's process shows its line, its screens and where Core's loader settings are
- Two styles may bring a press its next carrier with different robots
- A first style saves with no operator screen; the empty flow points to Positions and routing
- The routing set is saved in one write, and saving a style's flow needs a sign-in
- The list paints with its rows, reads its positions once, and does not resend a plant map
- A station board with more tiles than its screen's grid holds adds rows, so no tile draws over itself
- A running style with no changeover on record no longer reads "never run here" beside its running tag
- Settings shows the positions each screen holds, and offers the positions on no screen to each screen
- The Styles tab has one + Add a position, under the table
- Each row on the Styles tab ends with Advanced, which opens that position's settings in a sheet; Allowed parts starts from the row's part
- First style and the Styles tab show a position's robot work lists: each robot and the steps the Edge sends it
- Sequential A/B reads as two robots, one after the other; Index Swap's card holds for every Next carrier
- First style offers no staging on Index Swap or Sequential A/B, whose swaps never stop there
- The Add sheet's "Picking …" line stays in view under the four boxes
- First style asks for an Index Swap's or Sequential A/B's paired position, so both can be finished there
- First style's Done waits until the position has nothing to fix, and says what it lacks in plain words
- Allowed parts reads "other parts this position counts as its own"
- Auto request part is gone: nothing read it, and Edge v55 drops it, values and all
- After this update, a Styles draft left open across the Edge's restart says "the flow changed since you previewed" once on Save, then previews again
- On a loader's or unloader's process, the positions on no screen are listed, not picked; Put them on <screen> moves them
- A loader's process says Core added <window> with Put it on <screen>, and Core removed <window> with Take it off
- A window Core removes from a loader no longer turns its process into a line; Edge v56 remembers Core's windows
- Make a screen puts a dedicated loader's homes on the new screen, not its buffer spots, which the board draws already
- With no Edge picked on Core, a window Core adds to a loader goes onto the one screen here holding its others, and one it removes comes off
- A window Core removes while an order runs there stays on its screen, saying so, and comes off once the order ends
- Core's Loaders: a station's Settings has an Edge pick, the Edge that works it; every existing loader starts with No Edge picked
- When Core names this Edge for a loader, the Edge makes its process and screen and keeps its windows on it, with nobody at the Edge
- A loader Core gives another Edge is not offered here; a screen of it from before stays, says where Core moved it, and loses its windows
- A loader's process says which Edge Core names for each of its loaders, or "No Edge picked: set on Core, under Loaders"
- A position taken off and put back keeps both its rows at the Edge's next start; one put back on no screen is no longer deleted by the start
- A produce position with no inbound source asks Core for an empty carrier, not a full of the part it makes
- Every swap mode refuses a blank outbound destination at request, in the same words; Sequential A/B and 1-Robot Swap sent the robot to drop the old bin at no node
- Picking another Sequential A/B partner, or none, unpairs the old one, in First style and on the Styles table; a row moved on the table keeps its pair
- A position added on a swap that takes no partner sends none, so First style saves 1-Robot Swap rows on a line with back positions
- An Index Swap back picked again leaves room for the new back's part where the old back's part had moved
- A name another process already has is said under the Name field, in Add process, Setup's Change… and Settings; a refused rename saves nothing
- The node pick's name filter and its All · Groups only · Free only stay in view with "Picking …" as the list scrolls
- The Add sheet and Settings say Parts once
- Settings names a single back position in the singular
- A shape found in the flows stays on one line: a long parts list is cut, and Name it… no longer breaks

## v0.9.0 — 2026-11-15

Deploy: Edge v51–v54 first, at every Edge of the plant. Core has no migration, and goes only after every Edge there runs this release: until then Core's old timers are what end a dead Edge's waits.

- A line position's auto-reorder can be held there (paused, off, or switched off) without touching its style's setting
- A held position's station tile says so and why, and the automatic ask waits; REQUEST still asks
- A held tile's chip names its reorder point and the cause in words (REORDER AT 110: PAUSED, LINE IDLE, CORE GAVE UP, SWITCHED OFF, CHECK COUNT); tapping the tile shows the full sentence
- Nothing on the station board is said only on hover: a refusal, a keep-staged note, a containment and a disabled button's reason show in the tile's panel or beside the button
- The station tiles no longer carry the partial line; a held partial's panel still says how long it has been held
- A cancel Core sends, an abort on the Orders page, or a failed order pauses that position's auto-reorder for 10 minutes
- When Core gives up on an order that waited too long, that position's auto-reorder goes off until someone says go
- REQUEST, or turning auto-reorder on in Processes, ends a pause or an off at the position
- Auto-reorder does not ask on a count that cannot be the part's (a press past two packs or below zero, a line past one pack); the tile says so
- A line that counts no part for an hour sends back the robots parked there waiting on a RELEASE, and auto-reorder goes off at those positions
- Not during a changeover, nor within an hour of one ending, of a REQUEST there, or of the robots parking, nor while the counter cannot be read
- Never a robot Core has released or holds at its own wait, and never one the Edge did not hear park (it parked while the Edge was down): that one waits for a person
- That off ends when the line counts a part after the stop, or on REQUEST, even if the Edge restarted in between
- A sequential position's second robot is called when the first is released at the line, not when the first robot is sent, so it no longer waits behind the first with the new bin
- A sequential robot parked at a line idle past its hour is sent back on its own; a release that went out just before the Edge stopped still calls the second robot when it starts
- A cancel the Edge sends no longer expires on its way to Core
- The hour is `demand.idle_cancel_after` in the Edge config
- Processes Settings has an Auto-reorder card: switch a line's auto-reorder off or on, and choose whether its station shows the switch
- The station board shows LINE AUTO-REORDER ON/OFF where Processes allows it; every flip is listed with who, where and when
- With the line switched off and the switch on the board, the tiles carry no SWITCHED OFF chip of their own
- Auto-reorder cannot be turned on at a line with no counter, or one whose counter cannot be read now
- A position added to a line whose auto-reorder is switched off starts switched off
- A Processes save that turns auto-reorder on at a line with no counter is refused and says why
- The Edge's Replenishment page is gone: a position's reorder point and auto-reorder are set in Processes
- Abort and Submit on the Orders page need a login; RELEASE stays open to the station
- Processes can clear a position's reorder point (to 0, which never orders)
- Core no longer cancels a waiting order on a timer; `staging.abandon_stuck` and `abandon_stuck_operator_gated` are ignored and said so at start
- A robot left waiting at a line with no counter, or at a dead Edge, waits for a person to cancel it in Core
- Core files the Edge's idle cancel as abandoned, the system's, not as a person's cancel, and counts it as a cancel, not a failure

## v0.8.1 — 2026-11-15

Deploy: no migration.

- Opening the composer for a screen or a process that no longer exists now says it is not found, instead of a server error

## v0.8.0 — 2026-11-15

Deploy: Edge v50. Core has no migration; the two go in either order.

- Core reads the route the fleet has planned for each driving robot, the route the robot map will draw
- The Edge keeps each order's robot, from the robot's first waybill and from any status update that names one
- Core names the order's robot on each fleet status update it sends, so a robot changed after the first waybill reaches the station at the order's next step
- Core sees RDS move an order to another robot while the order stays in one state, and records the new robot and the swap on the mission's timeline
- When RDS reports a moving order unassigned again, the station is no longer told it went back to dispatched; Core keeps its status and tells it nothing
- An Edge order no longer reads as just updated each time Core repeats its status, so the stuck-order check counts from its last real change
- The wall boards' green connection dot pulses as before without repainting the page every frame, and holds still on a screen set to reduce motion
- The robot map's route comets move as before at up to 30 frames a second, and stop while the tab is hidden or the map is off screen
- The robot map's minimap draws the plant's lanes once, not again on every robot update
- Core no longer builds the live robot feed when no open page is listening for it
- The robot map looks as before but no longer redraws the whole floor on every robot update: the aisles and nodes are drawn again only when the view, the scene, an order's nodes or a docked robot change, and the robots move in place, so a moving robot's glow pulses smoothly instead of restarting each update
- The robot map's header counts, map key and side lists are rewritten only when what they show changes, not on every robot update
- Core makes a short-lived Kafka topic, shingo.ephemeral (60 s retention), checks and corrects its settings, and only then tells the Edges about it; a broker that cannot answer at Core's start is tried again each minute
- While a station shows an order's robot, Core sends it that robot's position and remaining route every robot poll; with nothing shown, Core does no work for it
- An Edge uses the live robot topic only when Core names it and its own config names the same topic; an older Core or Edge sees nothing new
- While a screen's robot panel is open, the Edge watches that screen's driving orders and passes it each robot's position and route as Core sends them, named by the screen's own order; with no panel open it watches nothing and sends nothing
- The robot panel is told whether the live feed is there: not before Core names the live topic, and not once Core has gone unheard as long as the screens' "as of" waits
- The robot panel's map is the Edge's copy of Core's plant map, fetched once and answered "unchanged" until Core's map changes
- The robot map's dashed line for an order not yet driving follows the lanes only the way robots may drive them, as the fleet plans, instead of running a one-way lane backwards
- The robot map draws a driving robot's comet and stopped-robot line along the route the fleet planned for it; a robot with no planned route draws neither, rather than a guess
- The robot map's comets ask the browser for a frame only when they are about to draw one, about 30 a second instead of every screen refresh, with the same look
- On the robot map, a robot parked between two close bays sits on the nearer one, and only that bay shows as taken
- The Processes page's "robot drives via" picker offers waypoints along the way a robot may drive: one-way lanes only in their own direction, a bowed aisle by its real length
- The Processes page no longer draws the routing set on a plant map (Show on map, in Settings and on the process sheet); the lists and the "robot drives via" picker are unchanged
- A cell operator screen shows its robots in a panel at the bottom right while one of its orders has a robot: Core's map, robots and comets around the cell, the cell's nodes marked, each robot's ETA; it goes when none does
- The screen's ROBOTS button turns its panel off or on, remembered in that browser; a tap on the panel hides it until the next order gets a robot, and never presses what is under it
- A robot the panel has heard nothing of for three robot polls fades where it was last seen and its line says Position lost; with no live robot feed the panel hides and does no work
- A robot bringing a bin to the cell draws a solid (carrying) comet on the panel from its first comet, read from where the fleet's planned route ends, even when the panel first sees it mid-carry
- After the live robot feed goes away, the panel comes back on the first view whose Core copies are current again, even when no order changed
- A hidden screen (screen off, another tab) closes its panel's feed and timers, and opens them again when shown
- An order whose robot sends no position within three robot polls shows a Position lost line on the panel, naming no robot
- The station screen's footer says "Operator screen ready", not "Operator Station Ready"
- Core's robot map and the station's robot panel take their map's look from one shared stylesheet and their moving test, calm limit and pickup radius from one shared module, with the same look and behaviour
- The robot panel is told Core's robot poll interval by the Edge when its feed opens, so a robot that never sends a position is called lost after three polls from Core's own setting, not a copy of it
- After Core releases a robot from a lane gate, table turn, vacate or hard release, the robot panel draws it driving with its comet and its ETA instead of calling it Arrived, though the station still shows the order as staged
- The robot panel marks where each robot is going: its destination node takes the map's highlight and the cell's other nodes a quieter mark, and a destination away from the cell is kept in view
- The Processes page downloads less: its plant map no longer sends each lane's straight-line length, which nothing used
- The robot panel's top edge says TAP TO HIDE; a tap anywhere on the panel, the words included, still hides it and the map is the same size

## v0.7.0 — 2026-11-13

Deploy: Edge v49. Core has no migration; the two go in either order.

- A press line never sets aside more than one bin's worth of parts, whether a robot is coming or not
- Past one bin's worth, the set-aside parts are written off whole and nothing more is set aside until another cart arrives or a person counts
- Set-aside parts go only onto a cart an order brought; a cart placed or loaded by hand writes them off
- A count a person enters clears the set-aside parts, so the next stroke counts on from that number
- A person's count of a cart at a press with none recorded records it there, even with parts set aside
- Strokes made with no cart at a press are reported to Core when the Edge stops, not lost in a restart
- A changeover cancel that finds no cart at a press no longer starts "between bins" there
- A bin move or retire refused for a live order names the order and its route, and the refusal is logged
- Moving a bin by hand to a line whose running part takes another cart type warns; the move stands

## v0.6.4 — 2026-11-12

Deploy: no migration.

- A picker's list in a pop-up is no longer cut off by it: it opens above or below its box, wherever there is room
- Every robot at rest on the robot map is one solid disc of one size; a paused robot's fill is faded and an offline one dimmed
- The robot map redraws as soon as a scroll-zoom stops, so robots and names no longer grow and shrink with the zoom
- Parts picked in Setup's Change… show up in the Styles tab's part list without a page reload
- The Styles tab's part list shows this process's parts; Core's catalog opens on its own button or a search

## v0.6.3 — 2026-11-12

Deploy: no migration.

- The robot map no longer draws a blue route line for a robot standing still
- The robot map says why a robot faulted, in a few words, on its row and in the activity line
- The robot map's rail is Active and lists staged robots; faulted robots are red
- Idle and parked robots are grey on the robot map, charging robots yellow, and empty bays are hidden

## v0.6.2 — 2026-11-12

Deploy: no migration.

- Positions, Inbound, Staging and Outbound are one picker: four buckets over one checklist, each in its own colour
- A node already in another bucket is tagged with it; the open bucket's names are removable tokens
- Settings picks positions and the routing set with the same picker, saved as each name is ticked
- The routing roles read Inbound and Outbound on screen (Sources and Destinations before)
- Setup's Change… opens Edit process, the Add process sheet filled in, at the row's section
- Edit process saves only what changed, and stops at the first refusal saying what was saved
- Setup has a Parts row, and its rows say counts: "16 positions", "2 inbound · 1 outbound", "11 parts"
- New style with no recipe picks its name from the process's parts, or takes a typed one-off name
- Settings' routing map waits behind Show on map, fitted to the process, its marks in the bucket colours
- Add a position leads the positions line in the accent, and a dashed Add a position row closes the table
- A style opened from Setup's First style row goes back to Setup when saved, naming the next step

## v0.6.1 — 2026-11-12

Deploy: no migration.

- Every picker's rows are finger-sized, with a bigger tick box and a scrollbar wide enough to grab
- Scrolling to the end of a picker's list no longer scrolls the page behind it
- A picker's list ends with how many rows it has, or how many the search left of how many
- A dropdown picker has a chevron, and a tap on its box opens the list on a touch panel
- Settings' Discard is off while there is nothing to discard
- Settings marks Positions, the routing set and Parts "saved as you pick"
- The counter's PLC field says only PLCs set up in WarLink are listed, and where to add one

## v0.6.0 — 2026-11-12

Deploy: Core v177; Core first, then the Edges.

- A Pull full from home's orders say so: the partial coming home, and the emptied carrier going out to a buffer spot to make room
- A spot taken out of a lane stands at depth 1 in its group, or with none when loose; a lane's depths no longer outlive it
- Spots a removed lane left tiered in a group are set to depth 1 (Core v177), so the group stops filling in that old order
- The startup lane audit no longer warns about a flat spot's depth 1 in a group
- The installers make the checkout match origin before they build: local edits and commits are saved, then discarded
- A box on a branch other than main still installs, with a warning on the run and on the install summary

## v0.5.0 — 2026-11-12

Deploy: Edge v48.

- Static files are gzipped once at start-up and named by their content: an Edge restart costs a screen a round of "not modified", not the whole page set
- The station loads the composer only when the flow panel or the composer opens, and fewer shared files at boot
- No test file is built into or served by either binary
- One overlay stack on every Core and Edge admin page: Escape closes the top layer first and asks before discarding typed work
- One toast, one banner and one request door: a lapsed session says "Signed out" once, with Sign in, and nothing is written while signed out
- A save on an Edge that does not answer says so instead of nothing; Apply no longer sticks on "Saving…"
- Edge admin pages share one event stream, asking only for their own events; a failed htmx refresh says so
- A Core admin page shows the new-version banner on a redeploy; the dashboards and the station still reload
- Core and Edge pages with live updates, and the station, say "Lost connection" with the time the server last answered, until it is back
- A reorder point is the number the engineer set: its source tag (legacy, manual, not set) is gone, and Replenishment's Revert to legacy is Clear
- Re-applying a reorder point on Replenishment no longer makes an open preview stale
- Every node and part field outside the Processes page (Orders, Bins, Test orders, a group's kanban, Manual order, Production, Kafka Direct) is one searchable picker: groups first with their nodes under them, `_TRANSIT` never offered, a robot, a disabled node or a part that does not fit shown greyed with why
- The Processes page's node and part pickers (Settings' routing lists, part set and containment destination, the positions editor, Add process) are the same picker, on the page's one node list: `_TRANSIT` is never offered, and a routing or part pick shows only once the Edge has taken it
- Add and use on a flow's empty source, staging or destination is the same picker: a node the cell cannot take is greyed with why, a name the list lacks can be typed and added, and a refusal is said in the popover
- A station's slot being filled on the Nodes page dims a robot, a disabled node and a synthetic one, and a failed node list on Orders is read again on the next open
- A changed recipe draft asks "Discard the changes?" before a tab, the address bar or + New style leaves it, as Back does; a rename from the rail keeps it
- Add process fits one screen at 900 px on an Edge with a plant map: the map waits behind Show on map on the routing set, and shown it is the sheet's full width
- A process that cannot run yet opens on Setup: positions, routing set, first style, operator screen, in order, the next one to do lit
- A style comes first and a recipe is optional; recipes live with HMI setup on Settings, and HMI setup with no recipe says so
- Add a position asks for the position, then the swap mode, each mode with its own words
- The positions table shows only the columns its rows use and sets Auto reorder on the row; the Advanced badge counts only what the engineer set
- Settings opens on General, Production counter, Positions, Routing set and Parts; everything else is one row with Change…; the PLC is a pick; one positions editor, a position another process holds greyed with why
- The Processes list has one State column and one line per row; a process with a red or amber part-identity item shows one count, and the items open inside it, on Settings; the list reads once per refresh
- REQUEST EMPTY at a manual-swap loader names no part: Core picks the empty from the loader's mix
- On the Processes page a refusal stays on screen, a style keeps its description through a CATID or a rename, a chain of writes resumes at the step that failed, and a changed Advanced sheet asks before a click outside closes it
- Kafka Direct and the RDS explorer escape the names they show; Create bin checks one label as the server makes it; a refused reparent names its orders

## v0.4.0 — 2026-11-12

Deploy: Edge v47. Update Core and every Edge at a plant in one window.

- Every order request can name the press it serves; Core stores it for plain orders as for multi-step ones
- A plain empty for a press is served by a strict kanban that supports that press
- A press's plain move of a contained part to finished goods goes to containment
- An order with no steps draws its pickup and its drop, never the press as a stop between
- Every plain order an Edge makes for a press names that press, SEND BACK's two included
- The demo plant's press empties kanban is strict, so only the presses it supports draw from it
- A tool change can mark positions on any line mode; unmarked positions swap as usual
- A claim with marks names inbound staging: the new carrier waits there for Tooling done
- A tool change clears its marked positions at START and indexes nothing onto the press
- Clearing at START locks the departing count and waits at a live light curtain
- A marked position the next style does not use is cleared at START too; an unmarked one still waits for Ready
- A light curtain's release no longer releases Tooling done by itself
- Evacuate on changeover is gone; a claim that had it on with no marks is logged (Edge v47)
- A tool change clears to the cell's ordinary destination; its own clearance destination is gone, logged where set (Edge v47)
- Which robot brings a press's next carrier is stored as Robot 1, 2 or 3 (Edge v47)
- An index press can use Robot 3: a third trip brings the back its carrier when Robot 2 lifts it
- The index press's mode is called Index Swap on every screen and in every refusal
- A changeover onto a press position the old style never used delivers to it, where it planned a swap that waited for nothing
- A carrier Core sends elsewhere at a release gets the lane and table-turn waits of where it now goes, so the route can finish
- A partial home or a kanban with lanes is entered through its lane's gate
- A parked loader return and a contained part with no wait before its drop go there with the robot's first instructions
- Containment catches a press whose outbound is a group, and the full an index press's Robot 1 carries
- A tool change's carry-over carrier always comes back to its position
- A carrier of another part goes to its own part's outbound: Core decides from the bin, the Edge no longer guesses
- Core stops guessing an order's press for a tops & bottoms pull and a cancelled cart's return (once every Edge names it)
- An empty asked for no press, a loader's included, takes nothing from a strict kanban, wherever it searches (once every Edge names it)
- Where Core picks (a claim's source and its outbound, containment and partial destinations, routing sets, recipes, an API order's source and drop), the Edge refuses a spot inside a node group: name the group, or a node in no group
- There an Edge holding Core's plant-wide node list also refuses a name the list does not have, a slot inside a lane included; a station-scoped list refuses none for its absence
- The pickers for those fields no longer offer a group's spots; staging and a cell's own positions still name the exact node
- A contained part whose claim names a spot inside a group for containment waits, held, until the claim names the group; it never goes to finished goods
- Core logs at start every claim leg that names a spot inside a group, and which are loader homes; the Edge logs the claims, routing rows and recipes the rule refuses when Core's node list changes
- A cart that waits at a press's back position on its way to the line is cleared from that spot when the robot lifts it again: a changeover started later delivers an empty there, where it planned to collect a cart that was not there and waited on "no bins at node"
- A robot's lift clears the spot it lifted from whichever order it belongs to, and only for the cart it lifted

## v0.3.1 — 2026-11-11

Deploy: no migration.

- The red "set to X, but the process is reporting Y" banner clears itself once the press reports a part of X: a die changed after the robots finished no longer leaves it up
- The banner offers Changeover, Update CATID and Dismiss; Update CATID shows only when no other style runs that part, and the desktop "Review part-id config" link is gone from the HMI
- The banner's Changeover opens the changeover picker instead of starting one with a single tap

## v0.3.0 — 2026-11-11

Deploy: no migration.

- A node can turn the robot's jack table before the lift, or before the set-down: its angle is set in degrees on the node page, and Core lifts (or sets down) only when the table reads it
- At a swap's line that turns the table, Release is still pressed once: if the table is not turned yet, Core holds the lift and sends it when it is
- A move, a Material-page release or a quality hold that lifts at a turning node stops there for the turn, about 8 s, with nobody pressing anything
- A table that has not turned after three tries holds its order with the reason on the row and emails an alarm naming the node; the hard release still moves it, recorded with the angle
- The node pop-up shows the node's saved settings again: since 2026-10-08 a group showed default algorithms and no waiting spots, and Save wrote the defaults back
- The node pop-up's Save writes only the group settings you changed, and saves nothing, saying why, until the node's settings have loaded
- The node pop-up's Save stops at a refused kanban change with the reason on screen, and a group shows its own resolve-around, not the last group's

## v0.2.2 — 2026-11-10

Deploy: no migration.

- A keep-staged spot reorders as soon as Core reports the bin moved, not up to a minute later

## v0.2.1 — 2026-11-10

Deploy: no migration.

- A loader's LOAD window opens from the screen's own view, with no wait: a slow Wi-Fi link no longer times out "Manifest"
- The Edge writes the bin's manifest at LOAD from its catalog copy; the screen sends the part and the count

## v0.2.0 — 2026-11-10

Deploy: Core v176, Edge v45–v46. Core first, then the Edge.

- A station counter can read a second tag and counts the two together: one fixture per hand, one hand at a time (Edge v45)
- A dedicated loader's Clear partials can be turned off in Core's loader editor; off hides the board's buffer section (Core v176, Edge v46)
- The loader board grows with the screen past the 1024 tablet, up to twice its size
- An unloader window card reads in three lines: the spot and its state, the part and its count, what to send back
- A window card shows Core's count of the cart, where it showed the window's 0
- No board card cuts its instruction or a part: the line wraps, or the board steps down
- The Production counter settings carry their state in the title, fold unused MES slots and list station counters as rows
- A station counter's position boxes show its bindings after a save, where every countable position stayed ticked
- The CATID notice strip takes the theme's colours; the Processes list shows red and amber, info notes sit on the process's Settings
- Each change to main is tested once, in the run that releases it, where every check used to run twice
- A release page carries only the binaries and their `SHA256SUMS`
- The README opens with the banner as its heading, its chevrons reaching the bottom of the outline

## v0.1.1 — 2026-11-09

Deploy: no migration.

- Every merge to main is released by itself: the number is computed from the changes, the checks run, and the binaries for every platform (32-bit ARM included) are published with a `SHA256SUMS` and this changelog's section as the notes
- The release run's checks no longer cancel one another, which left v0.1.0 tagged but never published
- The README banner is redrawn

## v0.1.0 — 2026-11-08 — Versioned releases, generated docs, the doc gate

Deploy: Core migrations v8–v175, Edge migrations v2–v44 since v0.0.14. Migrate a restored copy first and read the boot lines. Core first, then the Edge.

First versioned release since v0.0.14 (2026-03-21); the intervening changes are in git history and the Before v0.1.0 section.

- A release is cut with `make release VERSION=vX.Y.Z`: from a clean `main` that matches origin and passes the cert gate, at no lower a version than its changes call for; it commits, tags and pushes
- A GitHub release's notes are its version's section of this changelog
- A change to what a binary is built from is refused without an `## Unreleased` entry whose `Deploy:` line names every migration added since the last release
- Core's and the Edge's Logs pages show the running version and commit
- `install-core.sh` and `install-edge.sh` take a release tag (`--tag vX.Y.Z`): they check it out, build it and stamp the binary with it
- Release binaries carry their commit as well as their version
- Releases also ship 32-bit ARM binaries (`shingocore-linux-arm`, `shingoedge-linux-arm`, armv7) for a Pi on a 32-bit OS
- A plant spec with a `two_robot` claim and no outbound destination is refused at seed, not stranded at dispatch
- The Edge installer's first config says the Edge mints its own station uid; Core's notification settings no longer claim to need a restart
- Every gate checks the docs: a doc naming a test, symbol, file or link that no longer exists, or citing a line number, fails it
- Tables the code already states (wire messages, schemas, config keys, routes, pages, loops, state diagrams) are generated into the docs by `make docs-gen`
- Every doc names the commit it was last verified against; `make docs-verify` restamps them at the end of a change
- `docs/ground-rules.md` says where a doc goes, how docs and comments cite, the gate and how a release is cut
- 20 docs that were pointer lists, finished proposals, duplicates or links outside the repo are gone; what was worth keeping lives in the doc that covers it
- `shingo-edge/shingoedge.example.yaml` lists every Edge key at its shipped default; Core's defaults are rendered to a committed snapshot as the Edge's are
- The README is the front page: what shingo is, where it runs, how to run, deploy and release it, and an index of every doc

## Before v0.1.0

The dated merge log this file was until the first versioned release, newest first.

### 2026-11-08 — Post-merge tidy

Core v175; Edge v44 (a backfill, no schema change). Deploy Core first, then the Edge.

- A cart's part is recorded at its bind: the order's, else Core's, else the claim's part assumed (v44); a flip changes no seat
- Core: a late draw is booked at the node its cart was lifted from (v175), never at _TRANSIT
- Core: a late draw applied after its cart landed at another seat sends that seat's Edge the count, fenced
- START reads its own row back under the door and by its id: a switch in between leaves it its row
- Core: a pull-parts clear of a cart below 0 is recorded `released_overpack` with the declared count and the overpack

### 2026-11-03 — The cutover follows the PLC

Edge v37-v43; Core changes the lift's stamp (no schema) and dev tooling (plantspec, seeddev, simcalc): deploy Core first, then the Edge. Migrate a restored copy first. Roll back only to a ≥ v32 build (it re-adds v42's column and boots); open holds are not charged while rolled back. The first boot publishes every monitored identity tag on WarLink.

- One door completes every changeover; start and cancel run under its mutex
- A release with no typed count declares the seat's count in the fence's instant; an untouched pre-fill and the changeover's evac send none, and both sides log every release fenced or not
- Core: the lift's stamp is the generation's close: any other bump clears it, a landing or a storage lift does not, so a pre-lift draw reaching Core after the cart is set down applies; the stale drop records window_start, lifted_at and the node
- A press counting the incoming part a minute past its CATID change completes the changeover
- With no changeover open, a part one other style runs moves nothing: its draws at the positions whose part differs are held, and the strip's wrong-part item offers that changeover in one tap
- The wrong-part item names an unpinned style to pin before it offers the changeover; START refused by a staged swap of the part it replaces says Cancel, not Release
- A part standing since before a landing is run-out: it is the outgoing style's part, and nothing offers a changeover back
- Mark as running completes an open changeover past its gate and records the switch
- 0 and negative CATIDs name no part; a CATID both styles run never fires
- A counted tick carries the PLC's part and its style; walk, hourly and Core count it there (v39)
- The CATID monitor reads, confirms and times its windows on the engine's clock
- An unmapped or off-plan part's draw is held in the ledger (v40) until a person Charges or Writes it off
- A flip records each consume seat's cart that could not say its part as the departing style's part (source flip); a changeover's flip leaves alone the seats bound since it started
- A landing that names no part takes the part its order delivered (source delivery); lineside_at keeps the engine's clock
- A consume stroke never draws a cart recorded as another part: it is logged
- With a changeover open, a cart that cannot say its part, bound before the start at a position whose part changes, is the departing part: the incoming strokes are logged, not refused
- A consume stroke charges the cart of its part standing at the position, into the negative if the count goes there (the release records it); with none there it is logged against the position and the part with the last cart released there (v43), a count on the strip; nothing is held, replayed or pre-paid, and the next cart lands at its full count
- Core: a release declaring a count below 0, or releasing empty a cart Core reads below 0, is written as 0 and recorded as `released_overpack` with the declared count and the overpack (the bins page: "released at 0 (overpack N)"), a note only; the Edge sends the count unclamped, and a Core from before refuses a negative with `manifest_sync_failed`, as it did
- Every row of the ledger reads info on the strip, a share ("N held on CATID V") as a no-cart row; red stays the wrong-part item's
- The parts in the line, the end-of-line sentence and the parked-ticks notice are gone; the Counting block keeps the MES slots and the station cards
- One CATID names one style: the pin, the one-click and Confirm refuse a taken value
- With two live styles and one pinned, a CATID outside the pin is taken as the other style's part (attribution, the declaration and force, the one-tap); the strip asks for the pin, yellow; nothing is pinned for you
- The request guards and the changeover's participant gate refuse by position: a position whose part both styles run is supplied through a changeover
- The guards read a door call's changeover, claims and task once (21 statements to 12 at a common position); a position with no task is a change, and a failed read that turns a request away is logged
- One changeover gate at every door (REQUEST, the produce door, the sweep): REQUEST refuses an indexed-over position too, a failed participant lookup refuses everywhere, and the re-ask under the cell's lock is for every claim
- The reporting point's last poll is stamped on the engine's clock, so a station counter's rollback verdict fires on the sim's clock too
- A changeover records the CATID at its start and at its watch's close (v38)
- An A/B pair is two positions naming each other; one lit side is charged per tick
- The reporting point follows its tag (v37); the poll reads one point per process
- A counter or identity edit is refused mid-changeover and re-primes the CATID monitor
- A counter tag WarLink does not list (a struct member) is enabled and read
- Station counters (v41) charge the positions bound to them, where the part leaves the cart
- A station stroke on an off-plan part holds its share at each position
- The MES sibling slots are watched once a minute; a slot the PLC counts on is a strip item
- The strip's click re-points the counter to that slot
- The click seeds the new slot at its count when the PLC moved: the strokes since count
- A station counter's card owns its positions; the only station pre-ticks the unbound ones
- Station tags are suggested by the family's convention; the process's own MES slot is refused
- The process page's Counting block labels each line discovered, confirmed or measured
- The CATID health strip: per process, Edge-wide, and a list on Processes
- The Charge's preview is POST /api/catid-holds/{id}/charge?mode=preview
- processes.auto_cutover_enabled is dropped (v42); catid_holds and line_counters live in the chain
- plants/master.yaml is the one sim plant; the old specs are its named sections
- A seeded cart's seat knows its part (source seed); a bin with no part seeds one that cannot say
- The sim operator sends back a cart recorded as another part: its strokes are logged, so it never runs down
- The sim operator runs a common position's cart down through a changeover; only a changeover's leg, or a position it changes, goes back with parts
- The fake PLC runs a line with program changes; the 4x2-shaped cell's scenarios run S1-S9
- The fake PLC's line pauses its loading and drains (POST /api/sim/pause-loading)
- scripts/sim-4x2.sh runs one shape on the dev stack (make dev-sim-4x2 SHAPE=S1..S9)
- Its ledger is carts + logged + written off = loads; it prints lost at the lift (asserted 0, never summed), every partial release fenced and the lowest cart; its person releases with the pre-fill and cancels a staged swap of the replaced part
- A wait in scripts/sim-4x2.sh takes its budget again while the cell still moves (a slow host is slow, not stopped); a STOP on a wait that ran out writes the forensics, the Edge's and Core's logs, the line with its readiness answer (GET /api/sim/line "ready") and the gate; the final ledger quotes each overpack Core recorded

### 2026-11-03 — An order's carts are its rows

Core v173-174, then kanban's v169-172 (2026-11-01, below). Before a deploy, migrate a restored copy and read v173's and v174's boot lines. Ship Core and Edge together.

- An order's carts are `order_bins` rows, one per lift (`pick_step`, `drop_step`), written at the claim and kept after the order ends
- `orders.bin_id` and the junction's `action`, `node_name`, `dest_node` are gone (v174); where a lift happens is its plan's step
- v173 writes rows for every live order by the allocator's walk, carries ended orders over, and lists what it cannot place
- v174 waits while v173's `live_pick_step_ambiguous` list names a live order, re-runs each boot, and finishes once it is empty
- `plants/order-carts.yaml` is the multi-cart fixture: a press-index swap and a single-robot relay

### 2026-11-01 — At the station, recipes follow Settings

No migration. Edge only.

- The station's changeover card shows only where the process's HMI setup is on
- With HMI setup off, a style tap asks "Change over to <style>?" Back / Start, and Start starts it
- The search box says "type a part number"; a CATID still finds its style, but no row prints one
- The Spots picture fits the screen and keeps its scroll across taps
- A Spots chip appears only once a part moves, and its ✕ undoes the move
- A tap on the search box raises the touch keyboard
- An on-deck spot with nowhere to go can't be tapped

### 2026-11-01 — Kanban: a loop of carts around a process

Core v169-172, on order-carts' v173-174 (run `store.KanbanMigrationCensusSQL` and `store.FamilyCensusSQL` first), Edge one literal. Ship Core and Edge together.

- A group with a level is a kanban: `kanbans`, `kanban_levels`, `kanban_supports`, `kanban_layer_levels`, `kanban_sources`, `kanban_families`
- `maintain_enabled` is gone; station and strict leave properties for columns; plain groups keep their overflow property; a kanban has none
- Carrier families: `carrier_families`, `bin_types.family_id` NOT NULL, every type a family of one until grouped on the Bin Types page
- `kanban.SameFamily` is the one test of what a cart may be set as, read by the walk, arm, save, CLEAR door, simcalc and the Edge's panels
- CLEAR refuses a type of another family; the admin re-type stays. `FloorSize` is `Footprint`, a label and a check, never a decision
- Want = level + cover, the positions the effective style's claims put on the line; a mixed style covers each type with its own
- Pool per family, typed, at the minimum until said; found by place, flights included, in one read of the loop
- A cart of the loop lands whenever a slot admits it, at intake, the scanner, cancel-return and the lift; the cap stays for strangers
- A door's one read says which line has a slot for the cart, so it pays for one fit wherever the cart goes
- A cancelled order's cart of a loop goes home, whichever order carried it, asked from where that cart was lifted
- The keeper asks outside only for a family's deficit, by a counted forecast; a type short inside a whole family is the arm's
- A cart above another kanban's pool, flights counted, is any deficit ask's first, past sources and strict; never one it owns
- The arm moves the largest surplus in the family, oldest arrival, to a window lit as the short type, leaving windows for the changeover's evacs
- Episode keys are by id, so a rename leaves an open episode whole
- The keeper's tick is 3 statements, any plant size; the bins build 9; a door 8; a CLEAR 22, unchanged
- The card reads per family: pool, found by place, room, floaters, minimum; strangers and lost carts in words
- The save warns on room, minimum, a slot taking part of a family, an unlevelled claimed type, members disagreeing; it refuses two kanbans levelling one family on one support
- Sources: an ordered list a kanban's keeper pulls from; empty means plant-wide. A kanban with no supports runs no keeper
- A cancel also cancels a supply whose evac could not be created; a changeover's episode names its target and reaches Core once the outbox clears
- "Cleared · robot on its way" says so only with a robot, and after "No group is short"
- `plants/kanban-press.yaml` and `plants/kanban-press5.yaml` are permanent certification rigs; R1, R5 and five-press steady run in the docker shards, R1-R6, the walks and P1-P6 on the stack
- A plant file's change now runs the tests that seed it, in CI and in `gate.sh scope`
- A kanban's Supports offer every position of a claim, paired ones included

### 2026-11-01 — A kanban is called a kanban

Core v171, Edge no migration. Ship Core and Edge together: until both are up, a claim save naming a kanban as its inbound source is not refused on the Edge.

- Pages, docs and the glossary say Kanban, Level, Cover, Supports, Sources, Strict
- Routes move to `/api/nodes/kanban/*`; the levels read is `/api/nodes/kanban/levels`
- `NodeInfo.maintained` is `kanban` on the wire; each Edge's node digest moves once at the upgrade
- The plant spec key `maintained_groups` is `kanbans`
- The episode kind is `kanban`; v171 rewrites `demand_origins.kind`, and the `core-mnt-` uuid prefix stays, since live orders carry it
- The old "kanban" of UOP reorder is now "threshold replenishment", and the Edge's retired `/kanbans` redirects are gone
- A short row held by its keeper says so in its title, instead of claiming asks are out

### 2026-11-01 — The changeover load directive is gone

Core v170, Edge v36, either order: a missing wire field reads as off.

- The "tell this station which carrier to load" checkbox is gone; no card ever showed it
- An opted-in loader's empty request is attributed to the cell episode, not the changeover

### 2026-10-30 — The wall map can be turned

No migration. Core only.

- The Robot Map has a Rotate button: each tap turns the map 90 degrees, and that screen remembers it
- Until a screen is rotated, the map orients itself as it does today

### 2026-10-30 — A recipe follows the process's Settings

One Edge migration, no recipe takes a new version. Deploy the Edge alone.

- A recipe's source, destination, staging and evac destination resolve by role from the routing set when it is read
- A role with one node stores the role only and follows Settings; with several, the recipe keeps the node it chose
- A role with no node is a finding on the card, and the mint refuses by it
- The card, the preview, the mint, the Spots step and the drift compare read through one resolver
- Removing a routing node no longer refuses: it goes, and warns the recipes it orphans and the styles still on it
- Removing a position warns only about the recipes whose current version names it, with a count

### 2026-10-30 — Inventory: positions and lines, opening on what needs a look

No migration. The Edge carries only CSS (the unused tab and meter rules leave).

- /inventory and Count history are two tabs of one page
- Supermarket positions: part, spot, in loop with its threshold line, time to empty, UoP threshold, on the way
- Lines lists every claim of a running style, consume and produce: in bin, time left, reorder point, on the way
- Each table opens on the rows that need a look, least time left first; the rest fold behind "Show N more"
- A one-bin home at a threshold of a pack or more needs a look when it is empty, not at its threshold
- With nothing to look at, a table reads "All N positions healthy", never an empty body
- The UoP threshold is set in its row on Enter; every change writes one audit_log row, shown on hover
- ABOVE HOME CAPACITY is the one badge
- The calculator opens only from the UoP threshold ⓘ, uncalibrated, and saves only on Confirm
- The calculator offers nothing before a home's first L1 cycle; its cycle is the part's median measured rate
- A bin below zero or not confirmed is named above the tables, linked to its recount
- Count history holds the count ledger lists, the tick feed and the flagged carriers; the daily drop chart went
- The keeper's levels moved to the Nodes page's group; the lineside buckets to the Bins page
- The local gate's race step runs the docker tests, as CI's docker-race shards do
- Every tab bar in Core and the Edge is the one shared pattern at one size; Bins, Orders, Diagnostics and Test orders moved to it

### 2026-10-29 — Partials to stage 2, the miscount tolerance, stage 2 is produce

Core first, then the Edge at once: Core 168 makes stage 2 produce, and an Edge before v33 drops a produce stage 2
with no parts. Edge v33–v34. The day the Edge lands, a strict claim declares nothing until the plant types a
percentage.

- A two-stage unloader's stage 2 is produce; the wire says so with takes_bare (Core 168)
- A stage-2 window acts as an unloader's whatever its role, and nothing asks a carrier into it
- REQUEST FULL is no longer offered at a stage 2
- A held partial at stage 2 has one button: PARTIAL OFF · EMPTY ON, COUNT small beside it
- A bare cart at stage 2 offers EMPTY ON or PARTIAL ON, with a typed count
- An emptied carrier is no longer held, so its card goes with the partial
- A strict claim's pack tolerance (0–20 %) decides the full stamp; outside it the count ships (Edge v34)
- The produce tile reads RELEASE SHORT when the count is outside the tolerance
- The unreachable produce release screen is gone
- One Finished goods section: strict pack, its tolerance, where partials go
- Pulled directly is a setting of any loader but a stage 1
- /inventory says "no pack" from the stamp's reason, not from its numbers
- /inventory lists hold drops as runs with their totals, not a line per stroke cut at 200
- A consume side's stage 2 puts a full on (FULL ON, count at the pack) or a partial; both sides offer all three
- Stage 1's button reads BIN OFF on either side

### 2026-10-28 — The loader board, fitted to a 10-inch tablet

Edge-only; no migrations. Core then Edge at SPR to keep both on one commit.

- A cell that has asked lights its Load card amber even at a count below 0
- The cells row says "count unknown" for any uncounted row, never "null left"
- A refusal on a waiting, uncounted cell says "waiting", not "has none left"
- The cells row folds to one line; a tap opens the tiles and the board scrolls
- Card columns: three from 1000 px, four from 1360, five from 1800
- A full arrived at an unloader window is green, pulses and says where
- An unloader's presses row folds like the cells: one shared status line
- A cart cleared at a window says "Cleared · robot on its way"
- A card's spot name is larger and bold; no card grows for it
- A compact fourth card size comes before any card goes behind "+N more"
- A code the compact size cannot hold takes a column back rather than clip
- A refused part a cell runs is red again, under "No parts available"
- A queued move from a home to its line no longer hides the home's LOAD
- Core's loader threshold leaves the Edge: no copy, no wire field (Edge v31)
- A cell episode's level is its reorder point, not Core's threshold (Edge v32)
- The dev sim seeds demo-sim.yaml by default, with Core stopped across the seed
- demo-sim.yaml gets demo.yaml's PANEL-D; edge2's drain gets Core auto_push
- The dev configs and plant notes say what the code does today; jitter_pct goes

### 2026-10-27 — Press tranche 2, the route strip, and positions from Settings

Core then Edge in one window; Core 164–167, Edge v29–v30. SPR runs c350a1ba; the Settings positions work is not deployed.

- REQUEST judges a press's on-deck by the carrier standing on it
- A changeover plans and lifts each press position by what stands on it
- A vacant on-deck is fetched from its claim's source, or waits for one coming
- A press's chain goes ahead of its swap, never instead of it
- A pair held for its on-deck reads WAITING FOR OUTSIDE MATERIAL
- START cancels a changing press's queued clear and prime, and a moving SEND BACK
- Tops & bottoms is a carrier state of its own, never an ordinary empty (164)
- retrieve_tops_bottoms pulls exactly that, from its source
- An unloader's drain boxes pull ticked part-less carts into free windows (165)
- An empty off a line goes to the maintained group short of it
- SEND BACK on a tote press: the line, the route and CANCEL
- An empty's wanted height rides the order as `want` (166)
- Every order is issued holding the cart, bin or window its door declares
- A pickup binds what its step lifts; availability asks the quality hold too
- The loader pool ranks empties on the finders' height ladder
- A swap is not downgraded onto a carrier the Edge has just seen land
- Core's boards draw an order's route as a strip, from `orders.steps_done` (167)
- Edge v29 clears stale paired positions on modes that use none; v30 adds `want`
- The recipe generator and "Import from…" retire; a recipe is built by hand
- "+ New recipe" opens an empty draft; a recipe saves only rows its mode can run
- Taking a position off a screen names the recipes and styles still claiming it
- Settings lists a process's positions and adds them from a checklist
- Core's node list marks the nodes a loader shares
- `--pprof-port` serves net/http/pprof on loopback; off by default
- The Bins page lays a type's dimensions out W, L, H
- Tests: the press scenario matrix, the order census, bind and availability tables

### 2026-10-26 — Changeovers at two-buffer cells, and FIFO kept honest

Core, Edge and protocol; no migration. Not deployed. UOPAdjustment gains two optional fields.

- A changeover release offers no PULL PARTS; the cart goes back with its count
- The release refuses a pull on a changeover cart at every door (gate G9)
- The sim operator no longer pulls parts at a changeover
- A swap's supply lifts where its return can land, through a buffer if it must
- A return with nowhere to land says which spots to empty
- A person's restamp in Core tells the station what the carrier now holds
- A correction keeps a carrier's place in FIFO: same part, within 20 minutes

### 2026-10-24 — Recipe groups, and the cell picture by relation

Edge only; no migration. Not deployed; lands on `main` with 2026-10-22's spots v0.

- An engineer sets a recipe's groups: Left Hand and Right Hand on a two-off
- A group lists its spots and each spot's on-deck, third and lanes; a node serves one
- The save refuses a group that disagrees with the recipe's cells, by name
- A group carries its own Advanced, and the mint lays it on that part's spots
- A grouped recipe's Spots step offers only its groups; no other recipe lends
- An on-deck spot follows its spot where the old one is not allowed; the chip says so
- Parts are placed after the spots move, so a part lands where it last ran
- A changeover cell is drawn by relation: who stands beside whom, a card per spot
- What is not in play fades; chevrons sit on the card that moves; L/R group tags
- Lanes sit under the spots they serve; a cell off the map is shown in order, and says so
- Loaders, unloaders and cells with no changeover keep today's picture
- The HMI's Which recipe, Spots and Go and the desktop recipe draft draw it
- The HMI asks for the Left Hand part, then the Right Hand part, on grouped recipes
- The desktop recipe draft sets up groups and says what the floor can pick
- The desktop's New style sheet gains the Spots step and sends the moves
- The desktop's Out to picker offers the process's other stations' positions
- Swap types are named in title case: 2‑Robot Index, 2‑Robot Swap, 1‑Robot Swap
- Today's picture orders a north–south station north first
- A dock note names a lane two cells share once

### 2026-10-22 — The floor picks only the pairings an engineer set up

Edge only; no migration. Not deployed.

- A press spot moves only to a spot its recipes run with its on-deck spot
- An on-deck spot moves only where a recipe sets it up for its press
- A lane moves only to a lane; a spot never to a lane, a deck or another station
- The mint and the preview refuse any other move by name, saying what to add
- Spots no longer swap: two spots trading places is refused
- The pre-fill keeps only moves the Spots step allows
- Spots step: "move here" marks where the tapped card may go; nothing dims
- Tapping the on-deck card selects the deck, never its press; nothing swaps
- The hint and the chips name the job: "PLN_005 · on deck for PLN_010"
- The HMI and the desktop open a recipe on the pre-fill as the server ships it
- Settings › HMI says moved spots are checked against the recipes
- A recipe re-saved with new nodes or routing keeps its name as the next version
- Another structure (mode, role, fields, slots) under that name is still refused
- A recipe naming a node the cell lost is refused at preview and mint, by name
- Its card and the desktop rail say why; the HMI shows it and does not offer it

### 2026-10-21 — A position changes from the desktop

Edge only; no migration. Not deployed.

- The desktop's Position cell is a picker: a position moves whole, its Advanced settings with it
- The desktop's positions table has a delete control on each row
- The picker offers only the row's own station's free positions, never an unloader's window
- The running style may change a position when no bin is left behind on it
- A change that would leave a bin on a node the style stops naming (head, pair, third, staging) is refused, naming the bin and the Core move to make first
- A move onto a node holding another part's bin is refused the same way

### 2026-10-21 — A recipe suggests the spots the cell last ran it on

Edge only; no migration. Not deployed.

- A recipe's pick step is pre-filled with where the last style built from it on this cell has its spots
- A recipe never used on the cell suggests its own stored nodes, as before
- The HMI's Spots screen and the desktop's Use a recipe both take the suggestion; the step is never skipped
- A suggested node the screen does not draw is left out

### 2026-10-21 — An order's whole route, and the words for a parked leg

Core only (web pages and the parked sentence); no migration. Not deployed.

- The orders board, the Dashboard card, the order pop-up and the task board show every stop of a complex leg
- The stop the robot is at is in bold; the pop-up lists the full chain with its waits under the route
- An order with no steps reads From → Line → To as before
- A leg parked for the station's RELEASE reads "Parked at <node> — the station must release it."
- The orders page's summary chip for that code reads "Waiting for partner or release"

### 2026-10-21 — A new counter starts counting from its first read

Edge only; no migration. Not deployed.

- A reporting point's first read seeds its count and charges nothing to the bound bins
- A first read of 0 is a read; a failed read is not
- A process whose counter moves to another tag has the style's own reporting point re-pointed to it, which seeds again
- The old tag no longer keeps counting onto the same style beside the new one

### 2026-10-20 — Between bins, and the A/B strand: strokes wait for the next bin, and a parked leg no longer blocks a dig

Core and Edge; no migration. Not deployed.

- Strokes after a bin leaves through Shingo are held, up to one pack, until the next bin lands
- A pile that would pass one pack is dropped with a row, and the seat logs until a bin lands
- A dig refused by a same-part bin held for a later pickup exchanges the bins: the order that can go now takes the mouth, with no dig
- A dig whose blocker is held behind a station wait says so (dig-blocker-held-at-station), naming the holder
- A release checks the order's plan before it appends, so a re-pointed pickup is never sent stale
- On a sequential changeover the pulling side's leg is created when its partner delivers, and held while the partner is in error

### 2026-10-20 — Strict pack: a produce bin stops counting at its pack

Core and Edge (Edge v26; no Core migration). Deploy Core before Edge. Deployed at SPR 2026-10-20.

- A produce claim may set strict pack: its bin is charged to its pack, the rest waits for the next bin (v26)
- A bin's count is never written down; a count already past the pack takes nothing more
- An unbound produce seat holds strokes only while a live order is bringing a carrier
- With nothing coming, a standing pile is dropped with a row and the strokes are reported as one no_bin row
- A 60 s sweep and a boot pass drop standing piles with no carrier coming; the first boot writes off today's piles
- A cutover clears the departing part's produce holds with a row
- A sequential flip carries the released side's held parts onto its partner's bin
- A station's RELEASE FULL of a short strict bin is stamped by Core to the booked part's pack, with a row
- A produce release reads its count under the count lock, so a stroke during the release is not lost
- A tooling evacuate no longer turns off counting on a press-index press
- A sequential pair a tooling evacuate left dark counts on the side the next carrier lands on
- Dropped holds and stamps are listed on /inventory's ledger page, node and time on every row
- Strict pack on with no resolvable pack is logged once per claim
- Sim builds only: `/api/sim/overrun` lets a sim PLC keep stroking past a full or absent bin (test equipment)

### 2026-10-19 — Pick a part: the floor describes, Shingo finds the engineer's recipe

Edge v25; Core binary (seeder and plantspec) only, no Core migration. Deploy Edge; Core at leisure. Not deployed.

- CHANGEOVER is a part-first modal: pick the part (or two off), Go, Start; the station composer is torn out
- A part with no style mints one from the engineer's recipe (`POST /flow/mint`); a part that runs in a style uses it
- A minted style is named for its parts: the code, a shared prefix for two (`1234-567/8`), the made parts for more
- A minted style has manual reorder (source "unset"), the process's containment route and the node's light curtain
- The desktop suggests a cell's recipes and imports one from another cell
- Add-process no longer switches on HMI setup
- The boot-time routing backfill is gone; Edge v25 fills a process with no routing set once, and the seeder writes them
- The demo seeder writes routing sets, part sets and a press's back positions; a plant file may list extra parts
- Settings edits the parts a process runs; light curtain is in the Advanced sheet
- A desktop flow save keeps containment and light curtain (they were cleared on every save)
- The claim editor endpoints, Generate variants, claims copy-to, `GetStyleByName` and the flat picker are deleted
- The cell picture says press words only on a press-index cell
- HMI setup (the per-process switch) decides the station's changeover: off lists the styles only; on sets one up
- With HMI setup off the HMI writes no flow at all, a first one from a recipe included; every other cell starts off
- A part asks One Part, One Spot / Two Parts, Two Spots / One Part, Two Spots; the last splits one part to both spots
- Parts that already run in a style ask Use saved style or Set up new; setting up always passes the spots screen
- The second part's list leads with the codes one character off the first; such a pair is named `SYN44/5-PARTA.06`
- Go says what comes off, what comes on and from where, and draws the press it makes; no dropdown
- The station's read-only pictures leave out positions the running flow does not use
- The desktop rail lists Recipes, then Styles; a recipe opens to change and saves as its next version
- The desktop rail re-reads its lists, so a style built on an HMI shows without reopening the process
- A suggested press-index recipe never puts an on-deck spot in front
- Words: Recipe is spots and robot moves, Style is a recipe with its parts; Presets is now Recipes

### 2026-10-16 — A produce line's partials go home and come back; one door off every line position

Core and Edge (Core 159–160, Edge v24). Deploy Core before Edge. Not deployed.

- A produce claim may name a partial home; an unfinished carrier off the line waits there (159)
- The line's next fetch takes the oldest held partial of its part before a fresh empty
- A held partial records when it entered its home (160); the board shows it
- REQUEST on a finish-later cell lists the held partials; the one tapped is the one fetched
- A held partial is not cleared by mistake: UNLOAD and COUNT replace CLEAR at its window
- A load at a partial home needs its count; a bare cart takes its carrier's type first
- A loader that takes partials to unload cannot be a partial home, refused from either side
- Containment goes first: a contained part's carrier keeps containment's drop
- The keeper takes a partial of its own part as a right spare
- Every lift off a line position goes through its release, press-index changeovers included
- The Material page's count reaches Core; it was dropped on every move
- A release keeps the part a carrier was counted as; it no longer relabels it
- A changeover evac whose count cannot be read is refused, not emptied
- The keeper is a keep-staged spot's only refill owner, through a changeover too
- A single-robot changeover collects the carrier it parked, never a stray
- A plant spec with an unknown key refuses to load, naming it
- The plant validator refuses a lane zone with no wait point
- The relay-pair handling no builder reaches is gone
- The gate checks and fixture anonymisers are Go programs, not python
- The sim PLC carries a part-identity tag a run can set (`POST /api/sim/catid`)
- The integration cell's Edge registers like a plant's and gets landings
- Pins: every door off a produce line, keep-staged changeover shapes, the recovery table

### 2026-10-15 — Air-knife cleaning on the Robots page; board display settings; robot dispatchability

Core and Edge (Core 157–158, Edge v23). Not deployed.

- A station board's hide-idle and all-parts choices are settings of their own (157, Edge v23)
- The robot pop-up says why a robot is not dispatchable, and can release control
- Force complete is refused on a robot carrying a Shingo order
- Cleaning and robot-hours tables, their stores, and one plant-zone resolver (158)
- The hourly robot record, the air-knife cleaning tick, and lidar hours via the RDS relay
- The Robots page has Fleet and Cleaning tabs; Clean is in the robot pop-up
- The cleaning loop runs around the clock, every 4, 8, 12 or 24 hours
- Each robot's cleaning is a switch on the Cleaning tab's table; Clean ignores the schedule
- Only a yaml timezone writes the plant location, as before

### 2026-10-14 — Restarted changeovers leave finished nodes alone; stranded staging carriers go home

Core and Edge (Core 156, Edge v22). Local main; not deployed.

- A changeover planned again skips a node already holding the new part
- A done node still cancels or waits on the outgoing style's orders at start
- A changeover with every change done can be started from the composer
- A changeover sends the old carrier to its real home, as REQUEST does
- The cancel reconcile records the rebound carrier's part
- A deleted process's claims are retired and no longer answer
- ABANDON - SKIP THIS STEP on the station node popup, offered by the abandon's own rule
- The whole-changeover exit is labelled Cancel changeover
- A carrier set down at staging and then cancelled goes back where it came from
- A linked part with no cat id no longer arms the wrong-part check
- Old four-column payload sheets import column 3 as the part's cat id too
- The curtain's release gate is the crossing bin's own claim, not the node alone (Edge v22)
- The curtain's render half obeys the bin-dictates rule too
- A loader's Settings card names the station
- The Nodes page can edit a display name; the fleet's name is never touched (Core 156)
- Core quotes unreported mirror processes so their Edge can clear them
- Process column on Core orders, home active orders and bins
- Operator REQUEST refusals are logged
- Text says "process", not "press"
- A press changeover with a bare position plans each position on its own, as REQUEST does
- The three CI failures on the last push are fixed

### 2026-10-13 — One planner, one order ladder, lanes and drops by one rule, changeovers that finish

Core and Edge (Core 155, Edge v21). Local main; not pushed or deployed.

- An order's slots, bins, lane and status are taken in one transaction
- Each Edge gets its own sourcing feed: a snapshot at registration, a backstop every 30 min
- No door cancels a leg carrying a bin; one dig per lane wall
- One planner decides every pick; every Core door births its order through one builder
- The wire door picks once; acquiring reads that pick
- The level keeper never takes a cell's paired position as an empty
- A loader's outbound move is filed at LOAD, carrying its part
- A parent cancel lets a leg carrying its bin finish its store
- Orders are born pending and wait as queued, with the cause they wait on
- A fleet refusal queues the order again; it no longer fails it or its partner
- `sourcing` is gone from the statuses; shown as queued with its reason (148)
- A dig starts only where its group can still park its blockers, never under a granted mouth
- A store aimed at a lane by name takes the lane's slot selector
- A full on a carrier its part may not ride is stored held, with the reason
- A gate re-bind of an interior drop keeps the order's destination
- A dig takes its lane in its parent's hand; a swap pair is one hand
- The lane gate serves a waiter on its own event; a refusal names who it waits behind
- A swap never drops a bin in front of one it will pick up in the same lane
- A drop asks its group with what it carries; acquiring makes every group choice again
- Every lane has a waiting spot; a lane is added only to a group with one
- A person's bin move with nowhere to park the bins in its way is refused at once
- An unsent order holds no slot it only names; its store choices are made again when acquired
- A plan never blocks a committed robot or its leg's parking
- A carrier's landing is announced once, in its move's transaction, to the station that binds there
- Ticks counted after the lift are not charged to the carrier that left
- A LOAD whose reply was lost files its outbound move when pressed again
- The lineside report compares only rows that flushed; six unread columns dropped (149)
- A labelled carrier at 0 at a loader asks to be cleared first; the window offers CLEAR
- Every drop in a group is chosen by one chooser, at every release
- The nodes page renders its groups and lanes again
- An admin move onto a seat no station claims reaches every Edge of the plant
- The lane floor records only the waits it ended
- A no-mix loader's replenishing empty rides a carrier its parts may ride
- With two Edges, load, clear and count messages go only to the Edge that owns the seat (152)
- LOAD refuses a carrier the part may not ride and names the carriers it may
- A carrier flagged as the wrong type no longer counts toward the reorder level
- A wait on a full its part may not ride names the carrier rule
- The drop-changeover release writes its count and carries the fence
- A loader's Core-born order carries its part from birth
- The Edges page shows each Edge's clock offset; one more than 5 s out is flagged (154)
- A demand record carries its tense; a forecast row is legal (153)
- Bins page: Request move files a move (it filed nothing)
- Six ways Core could freeze are closed; every lock has a rank the test build checks
- A changeover cancel no longer confirms a leg while it holds the cell's locks
- A bare on-deck empty pickup is fetched from its claim's inbound source
- A loader's payload union is two reads
- A dig's steal and a hand's claim of one bin serialise; three claim-sweep findings fixed
- The dry-source guard reads "absent" from the sourcing feed: one round trip less per pair
- The sourcing page forecasts each place's next need and scores the forecasts; nothing is reserved
- A loader's top-up goes to the Edge that owns the loader
- A second RELEASE of a swap that has already gone is refused; Core declares nothing twice
- A frozen Core or Edge says so on Health, /status and Diagnostics; nothing restarts by itself
- An order that confirmed or was cancelled is never reported failed afterwards
- A fleet settings save while robots are polled is safe; a silent Kafka broker no longer hangs start
- A press stroke counted while a release, a pickup or a count is written is not lost
- A person's move that takes a promised bin re-finds the waiting order at once
- An arrival frees its own slot, not a stranger's
- Changeover START cancels an order still on its way to lift a changing node's bin
- A changeover at a position already empty just brings the new bin
- The node report reads a loader's part list through the loader service; the lineside seeder reads only live claims
- Code nothing calls removed; comments say what the code does
- Gate: the lock guard on in every step; merge-conflict marker lines refused
- Sim builds: the operator clears a carrier at 0, pulls a pack's last parts lineside, and runs a scheduled changeover START to CUTOVER
- Rig: soakstat prints the stranded-orders table first, fixture balance, lineside divergences and the Edge's statements per order

### 2026-10-10 — UI cleanup and versioned feeds land

Core and Edge (Core 143, Edge v18). Local main; not pushed or deployed.

- Both Configuration pages share one settings shape and one save
- One colour scheme and set of status tokens across both apps
- Bare asset URLs on both apps; favicon cached
- Bins: one POST per action, history only on the Journal
- Five controls wired to their actions; dead fields and page code gone
- Core and Edge pages page their lists and read less
- Core and Edge compare feed digests on each heartbeat; send what differs
- Node list, scene and catalog no longer resent every two minutes
- Containment page reads the Edge's own copy, no Core calls (Edge v18)
- A lost supply-refusal message heals from Core's open set
- LOAD clears a refusal on both paths; Undo closes only what it removed
- A plant with no map, or a deleted one, converges
- Core keeps each process's claims digest and asks for what differs (143)
- An Edge reconciles its orders after a gap in acks
- /status and Diagnostics show the Core link: offset, ack age, feeds
- Production keeps one stream; debug log only on Diagnostics
- Sourcing writes only rows that changed

### 2026-10-08 — Keep-staged keeper, bins placed where they are set down

Core and Edge (Edge v17). Pushed; deployed to Springfield at e801c9e5.

- One keeper decides a keep-staged spot, idle lines too
- A paused keep-staged line resumes from its board chip (Edge v17)
- A keep-staged REQUEST asks only for the line and re-arms the keeper
- A REQUEST waits for a spare already on its way
- A produce tick carries its part, so Core labels the bin
- A robot already on its wait node stages its order
- A bin set down during its order is placed where it was set down
- Core's own orders are named on the orders board
- Gate: docker modules run at once; keep-staged tests faster

### 2026-10-07 — A faster gate

Tooling only. Pushed.

- Race and sim run beside the docker step; lint is the vet step
- Each gate step prints its time
- Comment-reference and JS parse checks run faster

### 2026-10-06 — Edge process setup: fixes, plain words, a cleaner cell picture

Edge only (Edge v16), plus a gate lock. Not pushed or deployed.

- A removed position leaves its screen's list
- Name lookups prefer the live position over a retired one
- A screen cannot claim another process's position
- Changeover state words derived; two unused columns dropped (Edge v16)
- Setup screens use one set of words: part, 1-robot swap
- One editor per fact; one dialog size and Escape rule
- Fix button gone; the problem line takes you to the position
- Cell picture redrawn as fixed modules on a grid
- The picture draws every move and place its claim names
- "Core is unreachable" only when it is
- A part taken off a saved flow now saves
- One gate per machine, with a lock that names its holder

### 2026-10-05 — Core UI: one plant clock, Overview numbers that add up

Core 142. Pushed; not deployed.

- Charts read the plant clock and plant days
- Overview fleet, stuck and cancel numbers corrected
- Fleet vendor times read as seconds; stored ones fixed (142)
- Orders board pages and searches on the server
- Inventory, Bins, Nodes, Robots and wall-display cleanups
- Test-node generator and unused parts endpoints removed
- Login page no longer shows default credentials
- HTML escaping covers quotes
- UI style guide split into per-section files

### 2026-10-04 — One answer per button, keep-staged in every mode

Core first, then Edge (Core 141, Edge v14–v15). Not pushed or deployed.

- A buried demand's wait is no longer rewritten on every scan pass
- Each change of wait is told once; the per-order wait map is gone
- A dig leg is released only after its lift, on events and the periodic check
- A resumed parent keeps the wait its scan writes
- One bare-line decision for both roles; a bare produce line gets an empty
- The empty-bin button goes through the produce request's plan and guards
- A press's bare paired position is primed for both roles
- A lane is refused on every claim leg and routing row; pickers offer none
- Every button refuses while a swap runs or a bin is on its way to the line
- A sequential line refuses a second request while its swap runs
- Keep-staged spot named on the claim (`keep_staged_node`), every swap mode
- Station view no longer 500s when two holds disagree
- Engine tests use Core stubs with no deadline and no wall-clock waits
- A spare is judged by its bin: a full by its part, an empty by its carrier
- No keep-staged decision reads a clock; same-carrier changeovers keep the empty
- A spare's return names its bin and lifts nothing once it has left (141)
- The empty scan leaves a press cell's paired positions alone
- Live orders bound for a line are read through an index (Edge v14)
- A keep-staged line's orders are read without its history (Edge v15)

### 2026-10-03 — Keep-staged spare, slot reservations, single-robot recovery

Core first, then Edge (Edge v13). Not pushed or deployed.

- The Return button uses the declared-place chooser
- Nothing is dug, appended or held for an order that has ended
- Every slot chooser, the shuffle walk included, skips reserved slots
- Keep-staged: a line keeps a staged spare on its own spot
- The single-robot changeover collect names the incoming part
- A supply pickup asks for the part its step names
- A dig leg's bin notice goes to the order the Edge placed
- A changeover start cancels a digging order
- An ended order clears its queue text with its status
- Stored `keep_staged` flags from before the feature are cleared (Edge v13)
- The station is told when a waiting order's cause changes
- A store that loses its slot aims back at the group
- A cancelled changeover finishes the parked bin's trip
- One live swap per single-robot line
- Staged bins no longer expire; `staging.ttl` is ignored
- Node list marks maintained groups; Edge refuses fulls from an empties group
- A bare single-robot produce line gets an empty
- A cancelled single-robot changeover clears the staging it left
- Loader placement skips slots other orders hold

### 2026-10-02 — A cancelled order's bin goes home

Core first, then Edge (Core 140, Edge v12). Not pushed or deployed.

- Carried-bin set-down has one door
- A cancelled order's carried bin returns to its source (140)
- The station is told what became of a cancelled order's bin (Edge v12)
- Sim robots carry a deck, honour the vehicle pin and inject faults
- A buried source at intake is left to the scanner

### 2026-10-01 — Release layer, fact owners, stage 2 pulled directly

Core first, then Edge (Core 137–139, Edge v1–v11). Deployed SPR and HK at 6378a6c6.

- Guards run on every push; gate failures print only failing tests
- A private IP in a tracked file fails the gate; fixtures moved to TEST-NET
- Dead lint rules fail a test; raw status and `claimed_by` writers pinned
- soakstat reports a failed check instead of a clean 0
- Faulted orders stay on the Edge orders screen past 7 days
- Typed Edge–Core HTTP contract in `protocol`
- One migration runner for Core and Edge; Edge old chain frozen at v1
- `/edges` shows each station's schema version (137)
- `production.report` and `tag.verify` deleted
- `quality_hold` bin status retired; rows move to `flagged` (138)
- A robot landing no longer un-flags a bin
- Release only releases staged bins; bin edits write only their own fields
- One order's release no longer deletes another's reservation
- Produced bin manifest follows its payload
- Payload capacity must be at least 1
- bin-load names its bin on multi-bin nodes; unknown payload refused
- Unconfirm writes a ledger row
- Running styles can't be retired; groups with live orders can't be deleted
- Dead routes, `staging_ttl`, two orphan Edge tables dropped (Edge v2)
- `payload_catalog.cycle_seconds` dropped (Edge v3)
- Style flip reaches Core in one message
- Releasing a sequential position flips the line to its partner
- Departing carrier clears its lineside identity
- Retiring a node or process retires its piles
- Pullback and consolidation intents survive restart (Edge v4)
- Release-path fixes: no-op past a held wait, errors never fail the order
- Next wait stages without RUNNING, and once after restart
- Repeated release captures lineside once; double-tap refused
- SEND PARTIAL with 0 releases the bin empty
- One RELEASE on sequential A/B moves the line to B
- Changeover station RELEASE goes to the changeover act
- Produce count splits at RELEASE in every mode (Edge v5)
- FG curtain configured per node (Edge v6)
- Produce ingest never expires and is epoch-fenced
- Pickups and releases never dead-letter
- RDS resolve failure keeps the block
- Staged orders carry station-wait number and kind (Edge v7)
- `releasePoints` Core read (Edge v8)
- Release layer: pure plans, one loader, one commit site
- Station waits name a purpose: swap, ready, tooling_done
- Release is an intent a worker keeps (Edge v9); sim release cap retired
- Board renders release from persisted columns
- Curtain wait only before a pickup; drops finish
- Sim light curtain is a writable BOOL tag
- Two-stage stage 2 can be pulled directly (139, Edge v10)
- CLEAR at a pulled-directly stage 2 leaves the cart
- Intent worker reads through a partial index (Edge v11)
- CI: lint pins Go 1.25.0; citation guard same on every OS

### 2026-09-29 — FG light curtain, display fits the screen

Edge only; no migrations.

- FG light-curtain release interlock
- Operator display zooms to fit; kiosk fixed at 1024 wide
- Flow composer: set position role, add/remove parts
- Negative count picks the empty robot group; plain help text

### 2026-09-28 — Vacated-slot swap rule

No migrations. Deployed SPR at cae7f8cf.

- Swap drop may land on a slot a committed lift vacates
- Two-stage stage 1 gets a group of its windows
- Node group as screen position is its nodes

### 2026-09-25 — Lineside piles as levels, quality containment, and the two-stage unloader

Piles now mirror to Core as levels, quality containment lands, a loader return with nowhere safe to go
waits, and the two-stage unloader runs end to end with Core moving carts into stage 2. Deploy Core first,
then the Edge (Core migrations 131–136, Edge `core_loaders.leaves_bare`; no Core rollback past v131).

- A lineside pile is `(node, payload, state)`, mirrored to Core as levels (131–132)
- The pile migration strands piles of parts the running style does not claim
- The Edge stops the engine before its final count flush at shutdown
- Quality containment: payload flag, bin hold marker, and a divert to the containment route (133–134)
- Edge containment floor verbs, kiosk page, and composer toggle
- Held bins are never sourced; a diverted bin is stamped held on arrival; held bins can be unheld
- The Payloads page renders every payload again
- Copy node claims between styles, with per-claim overrides
- A loader return with no free home or buffer waits (`loader-park-no-slot`) instead of colliding
- Buffer slots in a node group show their bin on the loader box
- A two-stage unloader is one station: stage 1 names its stage 2 (135)
- Bare is a property of the bin type: `bin_types.bare_of` names the carrier, `bare` is derived (136)
- Stage 1's CLEAR stamps each cart's own marker; stage 2's Send on gives the cart its type back
- A stage 1 with nowhere to send the cart refuses the CLEAR before clearing anything
- Core pulls waiting carts into free stage-2 windows (`core-s2-`) and confirms each move on landing
- A direct pair's stage-2 windows share a group Core makes, keeps in step, and renames with the pair
- A marker fits wherever its carrier fits; mixes, maintained levels, tier 2 and tier 4 never take a bare cart
- `bin_loaders.fed_directly` stores "fed directly from process" (136)
- The operator board is one tap per stage (Full off, Send on) and never shows a marker code
- The Edge tells the operator when a cleared carrier has nowhere to go
- Stations are set up on the Nodes page: a three-question card, a box of slots, tap-to-assign, and Settings
- "Fill one window at a time" replaces the layout dropdown; the bins-page bare checkbox is gone
- The style guide gains placement boxes, choice buttons, and the cart and bare-marker glossary rows
- www no longer imports store for containment or copy-claims rows
- The plant-claims mirror test builds its tables from the schema snapshot
- Bin moved by hand onto a loader home lands available
- Per-part loader keeps fulls on its own spots
- Nodes page: one tile size, one card style

### 2026-09-24 — One count per carrier, a count feed that heals itself, and stranded bins told the truth

Deploy Core first, then the Edge (migrations 126–130; an old Edge keeps working against the new Core).

- The threshold monitor keeps no copy of `demand_registry` or `demand_origins`: every evaluation reads
  the payload's bindings and each place's open episode, one index probe each, and memory holds only timers
- One place is one demand: bindings collapse to `(core_node_name, payload)`, the episode key, and a
  place bound under two stations logs `DUPLICATE BINDING` instead of minting twice
- A read error at any fire path decides nothing; the config-edit and reconnect doors no longer fire off
  a total of zero
- No episode, no order: a fire whose mint failed is refused rather than sent with a blank origin
- Every fire path decides off Core's count (`SystemUOPForPayload`). R1 is deleted: the edge-adjusted
  total, `lineside_decision_mode`, and the lineside report as a fire trigger. `used_edge_reports` is no
  longer written
- The childless pass leaves threshold episodes alone, as it already did maintain
- The registry derive logs one line per station and refuses to empty a station it could not resolve
- Every count message carries its scope's running net, and Core applies the net minus what it has
  applied (migration 126): a lost, late, duplicated or reordered delta heals on the next one, and the
  ledger row says how much it healed. An old Edge's deltas apply as before
- A redelivered delta is a duplicate before it is a stale epoch: no stale-drop exception for a delta
  Core already applied
- A count that went backward (an Edge restored from backup) records `edge_rollback` and starts the bin
  a new generation; a bucket records the exception only
- The Edge keys bucket scopes by `core_node_name`, as Core does: two nodes with one core name no longer
  mute each other
- Count deltas never dead-letter and are never purged undelivered
- Core commits a Kafka offset after handling the message, not before
- Load and count announcements (`UOPAdjustment`, `BinEpochRefresh`) no longer expire; an empty slot
  refuses a late bind of the carrier that just left it. `repairEpoch` answers once a minute per
  carrier, not once until Core restarts
- A dispatch claim of a partly consumed carrier starts a new generation and tells the station
- A count carries Core's applied net and seq, and the counting station rebases on it instead of
  overwriting ticks in flight. A count taken at the line now reaches the station too
- The lineside report is a per-carrier checksum (migration 127): a count, epoch, placement or bucket
  divergence opens an episode on the Inventory page. The report states each count as of the last
  flushed seq, at no extra cost on the Pi
- The production tick feed ships from `counter_snapshots`, one message per station per poll pass, with
  no outbox row and no expiry (migration 128). `production_tick_dedup` and the unwritten
  `cell_part_events.payload_code` are gone; a tick with a bad timestamp no longer sinks its page
- Parts are counted by delta, not by row, and cycle time divides by it
- The PLC is the truth: a counter jump and a counter reset are counted at the read, charged to the
  carrier bound then, and shipped on the tick feed. The operator confirm/dismiss gate is gone, with
  the Edge's anomaly bell; `counter_snapshots.anomaly` stays as a record
- The heartbeat counts a jump or a reset as parts, and shows the gap it ends as counter offline, not
  as a stop; cycle time and target math skip that gap
- The tick feed's lag (unsent ticks, the oldest one's age) and rejected ticks show on the Edge status
  page and on Core's Inventory page
- The Edge reports every consume seat it runs, an empty one as a row with nothing bound, every interval,
  with no rows when it runs none. An episode closes when its seat reports empty, and a counted Core
  carrier at a seat the Edge reports empty opens `empty_seat`
- A report divergence is an inventory count anomaly: a tile and a list on Core's homepage, and the same
  name on the Inventory page, each giving the carrier, the seat, both counts and how long it has been open
- Delta integrity counts a refused delta that the running net later landed as recovered, not lost
- Unregister `production.tick` (the old per-tick subject) in the first change after both plants' Edges
  run this build
- The Edge journal gets Core's `logging.stderr_subsystems` allow-list; by default `outbox`,
  `inventory_delta`, `kafka` and `reporter` stay out of it (and in the log UI and the debug file)
- An unchanged map fetch records the version confirmed (migration 129), so a stable map is fetched once a
  day instead of every 5 minutes after the first day; a map edited back re-opens its older version
- A superseded map version keeps its map but not its laser scan (migration 130)
- The fault-email buffer is 3 minutes, as documented; the constant said 1
- A cleared email threads under its fault alert (the fault's own subject, replied to), and a recovery
  with no fault email behind it sends nothing
- A stranded bin is blamed on a robot only if that robot's pickup leg is on record; otherwise the note
  says to find it on the floor. "In transit" (RDS RUNNING) is not a lift
- A bin cannot be hand-moved to `_TRANSIT` or onto a robot; the Move dropdown no longer offers them
- A stranded bin's row names its last order instead of reading "in transit"
- The vendor state is recorded when a complex release already moved the order's status: it no longer
  sticks at WAITING for a staged order's last leg
- An order's wait ends when the order moves, not only when it ends: a dispatched order no longer shows
  its old "Waiting for …" on the orders list, the dashboard or the detail page
- The order modal drops an ended wait, and fleet notices show only what concerns the order's robot;
  the per-robot roll-call collapses to one line until a robot is assigned
- A dedicated loader's home draws empties from its own loader's buffers: Springfield's supermarket
  refills had queued "Waiting for an empty bin" beside empties on those buffers

### 2026-09-23 — The half loader, and an unloader that refills itself

- A move of an empty carrier is not judged by the part's carrier rule — Hopkinsville 2233/2234
  parked "Waiting for material" with the carrier standing at the source
- The Bin Types table shows which robots move an empty carrier, picked from the fleet's own groups:
  every carrier type was blank, so every empty in the plant was open to any robot
- Automatic unloader pulls (U1) take fulls again: 2163e51c's exemption also covered them, since
  every U1 is no_demand. Only the carrier standing on a named source node escapes the drain-window
  rule; choosing from a group or a pool is still a selection. `bin_loaders.accept_partials`
  (migration 123) lets a consume loader take partials by config
- The empty-out (U2) names no part: the stale tag drove a home-location removal as a pool Drain
  (the wrong bin) and gated the destination on the cleared part
- LOAD confirms its L1 again — Core's echo renamed the order type and the confirm lookup missed it,
  so the L1 stayed `delivered` and that window never got another. Completion now reads the loader
  Core owns (stored claim, else SynthClaim), so `loader_empty_in` and `manual_swap` match at
  Core-owned loaders
- The echo keeps the Edge's own process node: since cdc95c55 it re-credited a cross-node Edge move
  to its destination, which wedged a stage-2 window and blinded stage 1's double-tap guard
- A carrier on a live loader's own position belongs to that loader: an empty dropped at a loader
  window was free for any plant-wide empty request. `NOT IN` over live homes, hashed once
- **Bare bin type** (migration 124): stage 1 of a two-stage unloader CLEARs its carrier as the
  loader's bare type, the U2 takes it to stage 2, and PUSH AS re-stamps it. No empty finder, count
  or soak invariant ever offers a bare carrier, and a bare type can never be in a payload rule
- A consume shared-window loader may declare no payloads (the stage-2 window), in the domain and in
  plantspec
- `bin_loaders.auto_push` (migration 125) replaces the retired claim's flag, which SynthClaim never
  set — every Core-owned unloader's re-pull gates were off, so stage 1 sat empty with fulls in the
  market until an Edge restart
- An auto_push unloader re-pulls when its U2 lifts the carrier, not when it lands; the landing
  stays as a local-check fallback. A stage-1 cycle costs one Core read, down from four
- Every re-pull gate asks only its own loader or unloader, one read each; `MaybePushLoader` and
  `MaybePushUnloader`, which walked them all, are deleted
- CLEAR learns that a carrier was there from the clear itself: a failed pre-read no longer strands
  the cleared carrier without its U2
- A delivery at a Core-owned window binds its bin, count and lineside carrier: the remaining
  stored-claim-only readers use `claimAtNode`
- A LANE or single-node source for a full stays in that source and queues if empty; it no longer
  falls through to a plant-wide pull from another cell's group
- A named source that no longer exists waits with `finder-source-missing` instead of being filed as
  a transient read failure; a held compound leg names the lane that refused, not its delivery node
- A home-location loader keeps its changeover load directive
- `scripts/check-dead-identifiers.sh` fails a comment citing a Go identifier that no longer exists;
  the citations it found are repointed
- Plant PLC names and CATIDs in comments and test literals are synthetic now, and the part-number
  guard also refuses a `MES_P<digits>_` struct name
- `Dockerfile.dev` builds from a git worktree; the sim operator no longer CLEARs a node whose
  delivery went elsewhere

### 2026-09-22 — The Allowed Bin Types fence, in service

- The per-node Allowed Bin Types fence refuses things now: five of seven store call sites passed a
  nil carrier type, so it never had. The resolver derives the type from the order it is placing
- A resolution states which bin type it is placing, or that it could not tell — "anywhere" and
  "unknown" were one nil, and a KD went to a TOTE-2415-only slot at Hopkinsville
- The Allowed Bin Types picker works (every row read "undefined", and a type could be added twice)
  and is a checkbox list with every option visible, not a type-ahead
- The nodes page comes back where you left it after a save
- The orders page shows the fleet's own error text instead of "[object Object]", and drops the
  every-robot 80004 roll-call while keeping the exception inside it
- An operator's move of an empty carrier onto a drain window is not a selection (Hopkinsville 2213)
- `PUSH AS <type>`: the empty-carrier panel lets the operator correct a carrier's type on the way out

### 2026-09-21 — A quiet Edge keeps its thresholds

- Core no longer wipes a silent Edge's `demand_registry`: those rows are Core's own derivation from
  Core's own loader config, and the wipe closed live demands `threshold_removed` that nobody removed
- A silent Edge is still detected and still announced — only the config withdrawal is gone
- The monitor's memory follows the registry: `Resync` unions what the database says about a station
  with what memory still holds, so a station whose rows were just emptied no longer returns having
  dropped nothing
- Retiring a loader closes its episodes `threshold_removed`, not `threshold_changed` — zero is the
  binding ceasing to exist, not a new denominator
- The reconciling sweep rebuilds the bindings it closed and logs `STALE BINDING IN MEMORY` with the
  registry row count, which is the fact the journal never carried
- That sweep never creates an order and never judges a level: the rebuild and the evaluate are now
  separate functions, and only the two notification doors call both
- An Edge order carries its own origin at `Create` — the push never projects a complex order, and
  the reconcile only sends rows the Edge does not already hold, so an Edge-authored complex order
  carried no attribution and never could
- Deleting a process closes the demands it owned, through the existing writer, `claim_removed`
- A claim's four legs reach Core, so the mirror holds edges and not just nodes (migration 121)
- One derivation of the level a claim is judged against — a produce cell can ask early instead of
  asking at the one moment it can no longer use the bin it is holding
- The three per-node Edge walkers read their rows once: the level sweep 2N+1 to a flat 3, the
  stranded scan and the counter walk 3N+1 to a flat 4 — the cost that matters on a Pi
- `idx_payload_catalog_code`, so the catalog lookup those walkers share stops scanning

### 2026-09-21 — The plant's own velocity, at the grain the cell runs at

- Every line's time-to-empty read the plant-wide payload rate; two cells sharing a payload at
  different velocities got the same projection, so the fast cell's would have read late
- One scan now folds into two maps: plant-wide for the loop-wide projections, per-node for a cell
- The per-line time-to-empty is kept on every pass instead of discarded (migration 118) — it had
  survived only for GREEN/YELLOW styles with the yellow tier enabled, which is neither plant
- A sample is scored against the demand episode that followed it, so the forecast's error is
  measurable before a table, a projector and a Pi field are built on it
- A monitored loader place is sampled too (migration 122, `kind`), and each arm of the score reads
  only its own kind — Springfield's 22 bindings sat at nodes no claim named, so the arm that grades
  three quarters of its demand had nothing to join and never would have
- A UOP delta records the node the bin stood at; the grain cannot be recovered afterwards, because
  joining bins later returns where the bin is now, not where the tick landed
- The delta's reason is a column, backfilled from the metadata it already lived in (migration 119)
- A lineside drain leaves a row of its own (migration 120): it is consumption at a node from a pile
  rather than a bin event, and the bucket row deletes at qty 0, so no history survived there

### 2026-09-21 — One sourcing predicate, and a disabled node is dead to automation

- Thirteen implementations of "may this bin be sourced" disagreed; they are one predicate now, in
  `store/internal/helpers`, with the four divergences ruled on rather than quietly reconciled
- Status is an allow-list, once: every hand-spelled reject-list is deleted, because a reject-list
  answers true for any status it forgot to name and the column carries no CHECK constraint
- The bin-type rule binds every door, not only the SQL readers — a bin loaded with a part its carrier
  may not hold counted as stock and could never be fetched, so the plant read as supplied
- The produce door records a finding instead of refusing: the parts are already in the bin, and
  refusing a finalize writes down that something which happened did not
- The finding clears itself in the transaction that makes it false, in both directions
- A count on `/inventory`, a row per carrier on `/material-flags`, and a second sentence on the RED
  sourcing reason — "there is no stock" and "the stock is in the wrong carrier" are two actions
- Disabling a lane cascades to its slots; it was a single-row update, so the lane was off and every
  place a bin actually stands was not
- The dig readers compose the shared fragments rather than a near-copy, and stay reservation-blind —
  a reservation on a buried bin is the reason to dig it, not a reason to leave it
- An unreadable `node_bin_types` refuses, instead of reading "could not be read" as "no restriction"
- A payload with no declared carriers is never flagged, counted or named: Springfield declares
  carriers for one payload of 128, and flagging the other 127 would bury the one case worth walking to

### 2026-09-15 — A drained bin may go to a smaller robot than a full one

- A payload names a second robot group and a fill threshold; at or below it, the bin dispatches to
  that group instead — so a 600kg robot can answer a heavy bin that is nearly empty
- A carrier type names the group required to move it, which refuses the relaxation and never applies
  to a loaded bin: an empty FG rack stays on the big robots whatever its payloads permit
- The decision is one pure function over a bin row, and every fact it needs was already on the join
- The threshold is cross-multiplied, never divided — integer division truncates to 0 for every
  partially-drained bin, which would have relaxed the whole plant
- A negative count is not a drain signal: it cannot bound the remaining fraction either way, so it
  dispatches on the payload's own group and says so in the log
- All three fleet-order builders resolve the group through one site and record which rule decided;
  only the plain path logged it before, so a wrong-robot report on a complex or gated leg could not
  be chased
- An empty-carrier fetch ignores the payload tag the carrier is still wearing from its last life
- `dispatchGated` loses a parameter that existed only to feed the old helper
- Renaming or deleting a payload template is refused while bins still carry its code — `payload_code`
  is the column that skipped its foreign key, and an orphaned bin silently dispatches to any robot
- Unconfigured plants dispatch byte-identically: every new column defaults to off

### 2026-09-13 — The flow composer: one model, two screens, a per-press switch

- An operator edits the press flow at the station; an engineer composes the same flow on the desktop
  Processes page, and both screens run one shared state object
- `flowspec` is the single table of what a swap mode uses — the server validates against it and the
  client asks it what to show, so a control is never offered for a value the save would refuse
- A flow is previewed through the same derivation that saves it, and a fingerprint says whether the
  floor is running what was drawn
- A preset is a shape, not a copy: drift is computed from it, and an apply names every refusal
- Scene geometry is on the wire, so both surfaces draw the press from one source
- Swap-mode glyphs say what a mode does in 28 pixels, from tokens both surfaces declare
- A claim records where it came from and who asked for it
- Per-process switch `flow_composer_enabled` — off, the button is not there and nothing else changes
- The composer's CSS and JS load on first open, not at boot
- The desktop read has a byte budget and the station read a query budget, both pinned
- Plant fixtures are synthetic, derived by a seeded script from a pull held outside the repo
- A gate test refuses two classic scripts on one page declaring the same top-level name — the failure
  that had quietly killed every write button on the Processes page
- Every `/static` asset the pages name must answer with bytes and arrive gzipped
- About 40 seconds off the edge test suite: one hostname, one fixture built once instead of ten times

### 2026-09-13 — `docs/` is reference again

- Reports are out of `docs/` — censuses, a coverage map, seven test-case ledgers — with their durable
  sentences folded back into the reference docs first
- The rule: a doc that records a measurement at one commit is a report; a doc that says how the
  system works is reference
- Three surfaces taught operators a changeover state machine the code never had
- `material-flow.md` said three swap modes; there are four configurable
- `wire-protocol.md` documented an order status that does not exist
- `rds-api-reference.md` had carried corrupt bytes since the commit it arrived in; every symbol in it
  re-derived from source
- Twelve reference files across the Core and Edge doc trees checked against the code
- Dangling links removed, and nine code comments citing moved docs repointed
- `docs/` is 28% smaller, and what is left is true

### 2026-09-11 — A dig stops parking on its own delivery

- `planUnbury` excludes the requesting order's own destination, which had wedged held-bin orders in
  `reshuffling`
- The dropoff count reads holders rather than statuses, and the comments that argued safety from the
  old count now name what actually protects it
- A fleet-demoted order re-competes at recovery
- A cloned style no longer carries the `keep_staged` and `manual_swap` values the write gate refuses
- A reserve miss says which miss it was
- Three test binaries stop leaving databases in the temp dir

### 2026-09-10 — One coordinated swap, and the last dispatch-time gate goes

- A coordinated swap dispatches both legs in one pass or neither
- One position takes one inbound carrier at a sequential changeover — the double supply is gone
- A pair whose partner is digging, missing or refused is held, and a pair released as one shows as
  one wait
- A node is judged as the plan will find it at each step
- The evac anti-strand hold, the peer-terminal arms and the last dispatch-time swap gate are deleted
- `keep_staged` is withheld from plant configuration
- An unannounced line rebind raises a recovery action
- `changeover_auto_cutover` and `cutover_delay` deleted — two settings nothing read

### 2026-09-09 — The loader question is asked by name

- A swap mode names a step-list shape, not a node kind
- `manual_swap` is retired as a persisted swap mode; stored loader claims are quarantined
- One precedence for the loader facts Core owns, and one place that answers which nodes a claim
  occupies
- `migrateloaders` and the Edge copy of the loader layout fact are deleted
- A supply parked on a dry source survives its evac's death
- A comment's `file:line` citation must now resolve in CI

### 2026-09-08 — One plant clock, and the Hopkinsville CMS feed

- A plant's clock is set once on Core rather than per box, and five pages stop rendering times on the
  viewer's clock
- Hourly counts bucket in UTC; the daily rollup, which had no caller and no content, is deleted
- The Hopkinsville CMS feed posts — field contracts, emission, one row per movement
- The unloader's clear books a CMS departure
- A board whose module graph fails to link heals itself, and every shipped `.js` must parse in CI
- A stray brace in `openReleasePrompt` had broken every operator board
- RELEASE FULL said the bin was empty and a changeover believed it
- soakstat measures residence in visits, and overlapping residence at one node is an invariant

### 2026-09-07 — The acceptance families fixed: a held emission, a bounded witness

- A simulator resolver miss holds the transition instead of dropping it — parity
  with the RDS poller, which always retried (acceptance Family A)
- The commit re-validates after the resolve window, so an attempt lands on a
  moved-on order is voided rather than committed over it
- Emit moved after commit: an event never describes a transition the vendor did
  not take
- A drawn-but-unreported fault is latched and re-reported roll-free, so a
  resolver outage cannot flip a drawn fault into a clean run or shift the
  seeded sequence
- A deferred first RUNNING keeps its robot; the full-pool check exempts holders
- A never-dispatched lane witness stops counting once motionless — no status
  change for 15 core-clock minutes retires it (acceptance Family C2; the
  14-sim-hour 379/376 wedge)
- The three physically-coming keep-arms are untouched — a dispatched store, a
  robot in the corridor, a dweller at the mark survive any age, which is why
  the wall soak's protection is structurally unaffected
- The age read is `LatestHistoryTimes` — the per-status batch shape with the
  filter dropped; cause-stamps update in place and never fake liveness
- A witness absent from the history read keeps; the safe direction in a filter
  whose philosophy was "the set only grew"

### 2026-09-06 — One clock everywhere, carrier identity, the CMS ledger, departed legs

- Both binaries render one plant-local clock through `shared/planttime`, at first paint
- Every surface converted: templates, Go views, 15 `toLocale` sites, three duplicate `formatTime` copies deleted
- The plant timezone is seeded by both installers, editable on /system-config, reported on /edges
- An unconfigured zone renders as a warn badge rather than a plausible wrong time
- The rendered clock is pinned Go against JS, byte for byte
- The server owns `now` — elapsed stopped differencing a browser clock against a server stamp
- `ui-style-guide.md` gains the Timestamps section and its anti-patterns
- A carrier reports what was delivered, stamped at delivery and cleared at pickup, not what the claim asked for
- "Known to be empty" and "nobody has said" stop reading as the same zero — the ALN_007 suppression
- A node with nothing established reports nothing rather than a guess
- Three more sites that invented a count for a carrier nobody had counted
- The cached count leaves with the carrier at pickup
- The cell level check moves off the PLC tick onto the sweep
- `below_reorder_since` was written in a layout its own reader could not parse
- A bin crossing a storeroom boundary reaches the CMS ledger, end to end
- The boundary is a node property, not inferred from parentage — `_TRANSIT` and every robot node had counted as one
- The transaction count is derived at emission, not read from a stored quantity nothing rewrote
- A replayed completion does not re-book the move; a failed boundary lookup is not "no boundary"
- `payload_manifest.quantity` renamed to `parts_per_cycle` (v99), measured at both plants first
- A part carries both of its names — the number CMS books and the cat id the PLC declares
- The wire binds the manifest line's part, so a kit and a single-part bin need no branch
- Two blockers and nine bugs from five CMS review rounds
- A CMS health surface that says why the poster is not green, with the number behind it
- The + Part button stopped writing `[object HTMLButtonElement]` into the part number
- A leg departs the cell at its last cell step, derived from the steps and never from `claim.SwapMode`
- A leg that placed cannot depart until the placement is recorded
- Confirm belongs to the leg that placed on the press, not to a position literal
- An auto-confirm leg never arms CONFIRM, departed or not
- A pickup takes the bin that is at the node, not the order's `bin_id`
- A pinned home refuses a carrier that is not its own — SMN_029 held one for 11h24m
- The evac leg goes where the carrier belongs, not where the request does
- A consume A/B refill asks for the incoming payload, not the one it just stopped
- EDGE 2, a second edge paced slowly enough to watch a changeover window
- Both rigs carry EDGE 1 / EDGE 2 in their station identifiers
- The sim speed ceiling is 5x, measured in orders finished per wall minute — 10x runs at less than half of 2x
- A hold that cannot resolve stops looking like a queue
- The position-hold answer is typed; a nobody-owned blocker is data, not prose
- The machine-ready predicate gets one spelling, in the engine
- A release goroutine no longer outlives the engine it holds
- simcalc drops three rules the plant and the dispatcher had both moved on from
- simcalc: an N-input consumer has N ways to stop, its single-input producer one
- simcalc: the carrier check reads the downtime the edge config already declares
- soakstat: an exhausted carrier type is a deadlock nothing else notices
- plantspec: an A/B pair needs at least two containers, and the seed says so
- Both tiers run `--log-debug`, and the debug file gets rotation
- Both installers ship the journald retention drop-in
- Edit-triggered backups skip cleanly when storage is unconfigured
- The changeover picker scrolls — a picker must fit the screen it opens on
- The orders-board rendering tests do not race the fulfillment scanner
- Test-database clones are bounded against one postgres
- 114 discarded lookup errors converted in the docker suites; the rest held by a count ratchet
- The append-mode probe asserts on the line's tail, not its head
- Docs-truth pass over the round-14 range — ten of eleven docs carried a flat falsehood

### 2026-08-31 — Wait causes and their releasers, the lane gate's group model, and a fixture that had been lying

**Every wait names its own releaser.** The through-line of this range: an order
that is waiting should say what it is waiting for and what will end it, and the
arm that DECIDES a refusal should be the arm that NAMES it. Causes stopped being
hardcoded at call sites, refusals stopped being flattened to "blocked" on the way
up, and the boards learned to show what is sourcing rather than only what is
moving.

**The waiting spots moved from the lane to the group.** A robot standing at a
lane's own mark has committed to that lane before anybody asked whether it was
the right answer. Moving the marks to the zone is what lets a gated release
re-ask the whole group — and it is the plumbing under the widen and the oracle.
No plant carries a per-lane `gate_point` any more; the key survives in Go as the
documented legacy fallback.

**The fixture was the bug, four times out of five.** A duplicate loader home, a
halved WELD-1 rate, two unloaders eating the line's own feedstock — all of it
config, most of it inherited, and 96 commits were spent diagnosing production
against it. The last eleven correct the fixture and write down what it cost. The
release-disposition fix is the one that mattered: a consume node's release now
declares what is physically in the bin on every swap mode, so carriers clear
themselves and the SM pool is a circle without an unloader in it. One PANEL-B
failure remains open at this tip — a recurrence of the known tick-gated-reorder
family (W3), not a new wedge (report outside the repo).

- Every order's timeline starts at its own creation, atomically
- A wait's cause lands on that wait's own history row
- One door for every fleet refusal — armor off, paper kept
- Operators see what is sourcing, why, and for how long
- The demand ranking becomes one comparator, and the take at a blocker uses it
- The board can be narrowed to what is waiting, and says what it holds back
- The promised cause survives the trip through the wait error
- A lane refusal reads as a lane wait, from every door
- The complex capacity arms write the cause they computed
- The swap gate's verdict carries its cause — a third face was built and buried
- The empty-out is minted after the clear commits
- The arm that decides a refusal is the arm that names it
- The burial tripwire stops dating holds with two different clocks
- A hard claim is dated by when it HARDENED, not when its order was created
- The carried-bin recovery cannot send a robot to a slot it cannot reach
- A gated dig may park its blocker in another gated lane
- The group store resolvers are owner-aware
- The mark exemption covers every dig-mode acquire
- An occupied fungible dropoff re-asks its group instead of waiting on one slot
- A swap survivor whose partner already finished gets released, from either order
- The waiting spots belong to the group, not to each lane
- A gated release widens to the group when its own lane will not open
- The oracle widens on "not my turn", not only on "no slot"
- The finder looks PAST a bin the caller cannot use, accessible and buried
- A bin inside another order's dug lane cannot be claimed
- A dig does not accuse the order its own lock is holding
- Every lane dweller is woken; a terminal order wakes the lane it stood outside
- A carrier on a cell's own position is not the plant's to take
- A consume node's release declares what is in the bin, on every swap mode
- UNLOADER-B and UNLOADER-C deleted — an unloader takes finished goods only
- WELD-1 restored to the line rate; its halving compensated a deleted drain
- simcalc counts flat positions, and judges a drained payload on more than ticks
- The restart-safety sweep drives the A/B cutover too
- The gate runs the sim-tagged tests, with the race detector
- No source comment cites a commit SHA from this branch

### 2026-08-25 — Cancelled-order bin placement, changeover tooling, claim routing

**Where a cancelled order's bin went.** The deployed build could not name the
place a robot set a bin down: the point a robot reports is map furniture
(`AP102`, `CP37`, `PP95`) and never a Core node name, so the lookup missed every
time at Springfield, and the operator got a note pointing at wherever the robot
had driven to next. This corrects the 2026-08-22 entry's claim that the
RDS-point-to-node mapping is IDENTITY — that is the simulator's case, not the
plant's; at a plant the scene's own bin locations carry the translation (report
outside the repo).

- Map a robot's reported point to the station it serves
- Resolve a reported point, and name every refusal
- Freeze the reading that says where a bin was set down
- Both placement paths re-arm the anomaly-note log
- A move off _TRANSIT clears the anomaly it was carrying
- Scene-sync failures back off instead of logging each tick
- Name the nodes whose bin-type config accepts nothing
- Ask the robot holding a bin to set it down
- Pin the cancelled-order incident and the placement rules
- A decline that says the position means nothing prints none
- A repeated decline writes the same bytes every pass
- Stamp the witness, and never re-take an expired reading
- Show why a carried bin has not settled; clear it on recovery
- Pickup age is the first in_transit row, not the last
- The tier-3 comment claimed more than the field can do
- Pin the freeze lifecycle's four failure modes
- The witness only advances from a live reading
- Describe a point once, not once per name that reported it

**Changeover and tooling.** A note on terminology, because these entries
straddle a rename: what the earlier ones call a *seat* is now a *position*,
and the marks name nodes rather than a position layer of their own. Both
renames land in this same range, at the end of the group.

- Validate the staged tooling mode and its owner
- Reach SituationEvacuate, fan out per marked seat
- The staged per-seat tooling evacuation
- The loader card becomes a loading directive
- A fanned-out press seat can be driven to completion
- The load-directive seam, and a seat without it
- Tooling decorates the finished plan, not a fan-out
- Both tooling shapes stay reachable on the fixture
- Clearance is normal routing — there is no tooling bay
- The first changeover sees every marked seat
- One "setup done" releases the whole press
- Build UNLOADER-B's station; refuse one nothing builds
- Marks name nodes; the position layer is gone
- Carried-over parts get a disposition
- Resolve every node it touches, not just marked ones
- A press-index slot is a position, not a seat

**Claims, routing and the claim editor.**

- Absent means untouched for the four unowned columns
- One server-side statement of what a claim must look like
- Show the unresolved-participants advisory on changeover
- Parked orders say why, not just their status
- Claim validation renders on the field, not in a toast
- Hiding a claim field no longer eats its value
- Filter and rank the claim editor's six node pickers
- A modal must fit the screen it opens on
- Density pass on the claim editor
- Controls for the hidden claim fields; un-hide Auto-Request
- Styling written but never applied — dup attrs, dead utils
- Register the new claim fields in the visibility table
- A primes-only swap tells the operator to press again
- Per-seat tooling relevance and an evac destination
- Controls for per-seat tooling and the evac destination
- Seven operator actions acknowledge, not ship an order
- Mint both swap-leg UUIDs before either is created
- An unreadable child list decides no compound's fate
- Carry SEER key routes from the claim to the fleet
- An unreadable parent releases no compound's lanes
- Route the disposition by the leg's steps, not its slot
- Unify duplicated CSS by component, and retire one route
- All six optional claim columns are absent-means-untouched
- Gates run before side effects, on both release paths
- Validate against the plant map, not Core's node list
- A refill leg names the style its carrier is for
- A leg's payload survives the replay

**Function-size ceiling.** Long functions are split where the ceiling caught
them; each exclusion retired names the condition that let it go.

- Retire two cleared funlen exclusions
- Four dead or unchecked branches found in the funlen audit
- Answer the gate — funlen extraction, gofmt, one unused field
- Three funlen extractions, and a pin for one sheet
- Four funlen extractions, and a restore-prompt test
- Three funlen extractions on the hot path
- Entries name their exit condition, and the three rules

**Everything else.**

- Prime a bare press-index position, not a dead swap
- No alarm when the leg was never leaving a bin here
- The documented utilities belong to Edge, not to shared
- The staged tooling changeover end to end
- Flip which robot fetches the replacement carrier
- Never place onto a press that is not clear
- Drop the auto-confirm override left unreachable
- One completion read, rows.Err, split detectors
- The change rail reads its lanes in one query
- A pinned order that asks a robot to set its bin down
- Press-index pair liveness and the release paths, end to end
- A golden pin for the whole BuildView payload
- The station board reads release errors once per tile
- RunCarriers prints three named sections
- CheckInvariants becomes a registry
- The node-report kiosk batches, and shows read errors
- Unshadow tags in reconcilePLC — counting was dead
- BuildView becomes five named passes over one boardData
- RollUp gets one accumulator
- Close the archive's writers before deleting the temp dir
- One road for adding a claim column, not two
- Pin that fetched tags reach mp.Values
- A refused carried-bin recovery no longer burns its uuid
- Two carried-bin guards fail closed on a read error
- Small riders — a leak, a log storm, two censuses, three docs
- The simulated fleet is the driver's pool
- Seed the new claim config, and give the trigger a target
- The operator can push RELEASE, and the window is a knob
- The release tests share one real-step fixture
- The settled-order release test stops contradicting its pin

### 2026-08-22 — Faults: the reason on the row, the clock on the screen

- A faulted order recorded the word and nothing else. All 730 faulted history rows in a 30-day Springfield window carry the identical detail `fleet state: FAILED`, `code` NULL, and a `ref` that says where and had nowhere to say why — while the fleet's own reason rode `ev.Snapshot.Errors` through five layers to the one line that never looked at it. `TermRef` gains `vendor_code` / `vendor_desc` and `MarkFaulted` takes the ref.
- `MarkFaultedRecovered` is now the recovery path. It had no callers: the fleet reporting RUNNING mapped to `in_transit` and wrote "fleet reported in transit", the same row an order that was never in trouble writes — so 706 of 730 faults, the ones that recover, recorded nothing about themselves. The recovery row carries the dwell and the reason it recovered from.
- Grace expiry carries the fault's reason onto the terminal row, and `"grace_timeout"` becomes `protocol.TermGraceTimeout`. The poller has dropped its deadline entry by the time it fires, so the faulted history row is the last place that reason exists.
- `rds.fault_notice_after` (default 60s) is the one number that decides what an operator is told. Below it a faulted order is described as REPLANNING, at or above it as a FAULT with the fleet's reason. p50 recovery is 20s and p95 is 249s; 60s is three times the median and well inside any grace window. Config, not a constant, because it will be wrong at a plant whose replans run longer. Validated as `0 < notice < grace` but reported rather than fatal — a wording threshold must not stop a plant's core booting.
- One formatter, `protocol.FormatFaultSentence`, and one line builder, `protocol.BuildFaultLine`, feed Core's board, the order modal, the robots tiles and the Edge board. The threshold and both wordings are server-rendered; the browser ticks the durations and swaps the word when the clock crosses. `shared/utils.js` gains `installLiveDurations`, whose interval runs only while there are nodes to tick.
- No live order is ever described as failing. 706 of 730 faults recover on their own, and a floor told "failing" 730 times has learned to ignore the word by the time it matters. A table test walks every phase × ref × elapsed × notice combination, including a fleet that hands us the string "Task Failed" itself.
- The orders board stops reloading itself. `onSSE('order-update')` called `location.reload()` two seconds after any event, discarding the text filter and the scroll position each time — and no page that reloads every two seconds can host a one-second clock. Rows now come from a partial both the page and a fragment endpoint render, reconciled by order id, with a 30s sweep as the backstop for a dropped event.
- The board gains a Faulted status filter (there was none) and one summary chip counting only faults past the threshold. The robots tiles name the order each robot is on and its fault state. `/status` and the health strip gain a faulted gauge read from the DB, not from `Poller.FaultedCount()` — that is poller memory and reads zero after a restart.
- `/missions` gains a Faults card: outcomes with dwell percentiles, faults per day split replanning vs fault, and top-10 by robot, node and fleet reason. It uses a `LEAD` window rather than `DwellStats`, whose `MAX(from)→MAX(to)` pairing would put an order that faulted twice into two outcome buckets at once.
- Three additive `omitempty` fault fields plus the reference and the threshold cross to the Edge on `OrderUpdate`, `OrderStatusSnapshot` and `OrderProjection`; the Edge stores them (v36) and renders the same sentence with its own clock. Cleared from the status, never from a pushed empty value — an absent field and a deliberately empty one are identical on the wire, which is the queue_reason defect of 2026-08-03 pointed the other way.
- Two deliberate non-changes, named so nobody re-opens them by accident. There is no `FaultCode` vocabulary: 22 events under one vendor code is not a population to classify, `order_history.code` stays empty on faulted rows, and the vendor code is a reference. And no robot alarms appear on any fault surface — reflector and localization alarms fire constantly, and an unproven alarm printed beside a fault reads as its cause. The existing Failure Pareto, which does use robot alarms, is untouched.
- **Stranded in-transit bins are placed, not searched for.** A bin the robot had picked up sat at `_TRANSIT` with its claim released and nobody knowing where it physically was; the only exit was an operator finding it and pressing "I found it, it's at X". Core now asks the robot: an empty deck at a station that resolves places the bin there as `system:inferred`, a loaded deck moves it to a per-robot `_ROBOT:<vehicle>` synthetic node until the jack unloads, and anything else is an anomaly carrying the robot's last position (`bins.anomaly_note`, v96) so the search starts at a map pin.
- The placement goes through the SAME `RecoverTransitAnomaly` the operator's button calls, so the empty-node guard is never bypassed — an occupied node means the inference is stale and it falls through to the anomaly. A deck mid-travel is not an answer and does not get one.
- `jack_state`, `jack_isFull` and robot-level `isLoaded` are ingested; all three left the wire-drift allow-list, where they had been recorded as having no consumer. `jack_height` stays as the fallback proxy for a fleet that reports no state. There is no jack-unload EVENT — the jack is sampled state — so the unload is watched on the 2-second robot poll Core already makes, at no new RDS traffic.
- The RDS point → Core node mapping is IDENTITY, not a table: Core sends the node's own dot-name as the block Location, so the station names RDS reports back are Core node names. `CurrentStation` is empty while a robot is between points, so `LastStation` is the fallback.
- `ReconciliationService.Loop` re-runs the whole decision over every stranded bin — the guarantee behind the terminal-event fast path. **It is a backstop, not a backfill: it does not clear the pre-existing backlog, by design.** The inference reads the robot's CURRENT telemetry, which answers "where did this bin go" only while the robot has not moved on, so it considers `_TRANSIT` bins whose order ended inside `rds.stranded_sweep_window` (default 2h, comfortably longer than `fault_grace`) and leaves older ones as anomalies for an operator, exactly as before. An earlier cut swept everything regardless of age and described it as a feature; placing a days-old bin under whichever robot last held it invents a bin at a node the floor is then dispatched to fetch. Carrier (`_ROBOT:*`) bins are exempt from the window — the jack is a fact about now. The bins page keeps cargo and route decoration on a stranded bin (it lost them at exactly the moment the claim was released, so the bin most needing identification was the one the page said least about) and shows the inferred position; `/api/dispatch/anomalies` carries it too.
- Branch A places only from a PARKED robot. `ResolveRobotStation` falls back to `LastStation` when `CurrentStation` is empty, and `CurrentStation` is empty for most of the time a robot is moving — so without a `Busy` check the inference would place a bin at a node the robot merely drove past. The jack being at rest says nothing about the vehicle under it.
- A bin riding a robot is not a lost bin, and `/api/dispatch/anomalies` no longer says it is. `_ROBOT:*` nodes are synthetic and their bins unclaimed, which is the literal definition the anomaly query matched, so bins whose location was known exactly were listed as needing physical recovery — and the recovery button was live on them, which would have recorded a bin at a node while the real one was still on a moving deck. `RecoverTransitAnomaly` now refuses a carrier-node source as well as a synthetic destination. Excluded by prefix, not by narrowing back to `_TRANSIT`: a bin stray on a node group or lane root is still an anomaly nobody else lists. Carrier nodes are also deleted once nothing is on them, so they stop accumulating one permanent row per vehicle.
- The verdict goes degraded past HALF THE GRACE WINDOW, not past the notice threshold. The gauge keeps both counts, but 60s still fires on ordinary slow replans several times a shift, and a strip that cries wolf is not read. Past half of `fault_grace` an order is likelier to be written off than to recover, which is a degraded core and is rare enough to mean something.
- No new idle cost on the robot poll. The carried-bin watch moved behind the fleet-hash short-circuit (the jack is part of the hashed status, so an unload moves the hash by construction — the tick that matters is never the one skipped), the robots page's order lines are not built when no SSE client is connected, and the health gauge's per-faulted-order history read became one batched query. All three previously ran every 2 seconds, or per faulted order, whether or not anyone was watching.
- One duration ladder. `shared/utils.js formatDuration` now matches `protocol.FormatDuration` byte for byte, and the table is pinned in both suites. They had drifted on more than the space the original commit admitted — the JS kept seconds to an hour where Go drops them at ten minutes, zero-padded nothing, had a millisecond tier and no days tier, and rendered zero as `-` against Go's `0 s` — so every faulted row visibly rewrote itself one second after painting, and again after each reconcile.
- `/orders/rows` answers a failed read with 500, not 200 and an empty `<tbody>`. The fragment replaces the board's rows, so a DB blip rendered as "nothing is happening" on the page whose job is to say what is; the client now keeps the last good rows and logs.
- **Known issue, not fixed here:** `orders.DwellStats` pairs an order's OUTERMOST spans (`MAX(from)` → `MAX(to)`), so the /missions Dwell card over-reports for any order that passes through a state twice — a fault, a recovery and a second fault are counted as one long span. The Faults card is unaffected: it is built on a `LEAD` window that pairs each row with the one that actually followed it.
- `BinService.MarkAnomaly` finally has a non-test caller. Its comment claimed the failure path called it; the failure path stamps `anomaly_at` inline in SQL instead, so the comment described a real effect through a call site that did not exist.
- Migration heads: Core v96, Edge v36.

### 2026-08-22 — Messaging durability: outbox mute, expiry by class, snapshot cleanup, ledger rename

- The outbox doorbell was also a retry-cadence change and nobody noticed: a drain retries EVERY pending row, so under a transport failure each enqueue spent one of the message's `MaxRetries`. A publish failure now stands the wake arm down until a ticker drain succeeds, restoring the `MaxRetries × interval` tolerance — ~50 s at Springfield's interval, against ~20 s observed and ~0.5 s at the settle window's limit.
- `inventory.bin_uop_delta` and `inventory.lineside_bucket_delta` carry no expiry. Every other data subject is a snapshot whose successor carries the same truth seconds later; these are increments, and a dropped one is a permanently wrong count. Before the edge was hardwired, ~17 deltas a day arrived past the 5-minute default and were discarded at Core's ingestor — averaging 142 minutes late, peaking at 23 hours — while the edge recorded every one as sent. Safe to arrive late because Core dedups on `SequenceID` and routes a superseded generation to the discrepancy audit.
- A zero TTL now means no `exp` on the wire rather than "expires now": `now.Add(0)` stamped `exp = now`, which reads as expired on the next tick. Both stamping sites go through one helper so they cannot drift.
- Core counts expired-envelope drops, names the SUBJECT in the log line, and puts a 5-minute windowed count in the `/status` verdict. This was the larger of the two silent loss channels and nothing observed it: Springfield discarded 797 envelopes on 08-20 and 544 on 08-21 against zero on the four preceding days, with no signal anywhere. The subject is not on `RawHeader`, so it costs a second decode — taken only on the drop branch.
- Edge `/status` gains `dead_letters`, `kafka_last_publish_ok` and `kafka_last_publish_at`. `outbox_depth` cannot be read alone: during an outage it rises while rows retry and then FALLS AS THEY DIE, so a depth returning to zero reads exactly like recovery. `kafka_connected` keeps its name and value but is documented as "a writer exists" — `Connect()` does no I/O, so it cannot go false; use `kafka_last_publish_ok` for reachability.
- Dead letters are kept seven days, delivered rows one. A shared 24-hour cutoff destroyed the evidence twice in one week — once making a written claim that Springfield had never retried a message, which had to be withdrawn. The purge is two statements in one transaction; the `OR` could use no index on either arm, but that was worth milliseconds and is not why it split.
- The dead-letter Replay button refuses an expired envelope and says when it expired. Two production deltas were replayed on 08-22: the rows got `sent_at`, the edge logged "published", the dead-letter count fell by two, and Core discarded both because the envelopes had lapsed 23 hours earlier. `exp` is deliberately NOT re-stamped on replay.
- A full snapshot supersedes its unsent predecessors in the edge outbox, in one transaction, on an allow-list that REFUSES the delta subjects. After an outage the edge published an hour of superseded lineside reports in a burst, most of which Core discarded on arrival anyway.
- `plant.claims` publishes on change and on registration, hourly as a safety net — was every 5 minutes, one message per process, ~65/hour of unchanged config and 66% of everything Core discarded for expiry. Registration covers Core restarting: Core asks an unknown edge to re-register and the ack triggers a full snapshot.
- `apiCreateStyle` and `apiUpdateStyle` never signalled a spec change, so a created style or a rename left Core's mirror wrong. Every other mutation already did; the 5-minute timer had been hiding the gap.
- Core's lineside-report upsert is latest-wins on `reported_at`. It overwrote unconditionally, so a replayed or out-of-order report could move a row BACKWARDS past the 3-minute staleness window and drop that node back onto the pure ledger — the "reads STOCKED while the line starves" case the feed exists to correct.
- `edge_lineside_reports` rows older than seven days are pruned on Core's existing daily retention tick. Latest-wins cannot clear a row nothing will ever update again: one decommissioned station had been logging a 570-hour-stale fallback every monitor cycle.
- The lineside report feed is documented as LIVE. It has decided replenishment by default since 2026-07-24 (`lineside_decision_mode=edge_reports`), while eight comments and the file name still called it a shadow — which cost a full investigation that concluded it was dead code. `threshold_monitor_shadow.go` → `threshold_monitor_lineside.go`. The v52 DB table comment still says shadow; deferred to its own migration.
- `bin_uop_audit` → `bin_uop_ledger` (v95, metadata-only). It holds every applied delta with before/after totals and eight files read it as one; "audit" reads as archival, which is why nothing looked at what querying it cost. `bin_uop_exception` keeps its name — it is the audit. Earlier migrations' postconditions resolve under either name, because they are re-verified on every boot and would otherwise all report as failing.
- Applied deltas record their wire epoch in the ledger row. It was written only when a delta was DROPPED, so a delta that arrived on a stale generation and applied left no trace of which generation it carried.
- The two `/audit/*` routes are removed — zero callers in any page or script — and the `actor` index proposal is closed with them: they were the only queries filtering the ledger on a column that is 99.2% one value on an insert-only table.
- Two edge handlers were untestable rather than merely untested: `apiStatus` answered 503 because the test stub failed a type assertion, and `apiReplayOutbox` panicked because the stub's reconciliation service was nil. Both are now covered.
- Deferred, so nobody goes looking: `MaxRetries` is still a COUNT, so its real-world tolerance silently rescales with the drain cadence — expressing it as a duration is the open item. The active-dial half of the Kafka liveness probe is unbuilt. The active-order partial index and the edge single-connection instrumentation exist as design documents, not code.
- Migration heads: Core v95, Edge v35 (unchanged).

### 2026-08-19 — Permanent UOP records, wave-1 fixes, synthetic destinations

- `bin_uop_exception` (v93) is the permanent ledger for the four exception kinds — `negative_crossing`, `stale_epoch`, `payload_mismatch`, `boundary` — written in the same transaction as its raw twin. It carries no retention, ever, because the raw stream it is derived from now expires.
- `bin_uop_delta_daily` (v94) is the permanent daily roll-up, grain (day, bin, epoch_seq, payload_code, reason, actor) at ~10 rows/day. After retention it is the only permanent record of daily part flow.
- The raw `bin_uop_delta` stream is purged at 90 days (~7,000 rows/day). Delta rows only — bump ops, cycle counts, operator overrides and drop observations are never dropped. Both permanent records ship in the same binary and backfill inside their own migrations, so the durable history exists before any process can run the purge.
- The v94 daily job scoped its epoch window to the day, so a bin whose last boundary predated yesterday rolled into epoch 0 every day forever — disagreeing with its own backfill and with `bin_uop_exception`'s numbering, and collapsing the epoch dimension for every multi-day binding. The window runs over the whole stream again; the parity test now pins the epoch rather than only the row count.
- `production_log` is DROPPED (v92). Every row since the §14 cutover was a strictly-lossier copy of a `bin_uop_delta` row — diff = 0 on rows and on summed quantity for eight consecutive weeks at Springfield and every week at Hopkinsville — and its sole reader is gated on a `demands` table that is empty at both plants. `IncrementProduced` is kept; this removes a duplicate ledger, not the demand feature. Rollback self-heals: a pre-v92 binary re-creates the table empty from its own baseline.
- Edge SSE stall detection cancelled its context and the read loop read that cancellation as a clean shutdown, permanently exiting the loop while the edge still reported connected. Springfield ran five hours "online" with no event stream, no reconcile loop and no counting, recoverable only by re-saving the WarLink config. Stalled and stopping are now distinguishable, and a stall returns a reconnectable error.
- A `BuildLoaderInfos` failure replied without the `Loaders` key, which the Edge cannot distinguish from "no loaders configured" — and `ReplaceCoreLoaders(nil)` then truncated all five loader cache tables in a committed transaction. The handler now declines to reply at all, so the Edge keeps last-known-good and re-requests on the next tick.
- Catalog sync is one transaction with a conditional upsert. It ran 57 implicit transactions per two-minute sync (~41,000 write transactions/day, one hold observed at 2,450 ms) to write back rows that almost never change; an unchanged row is no longer written, and the prune is atomic with the upserts.
- The dormant kanban demand-signal path is removed. The produce leg emitted ~14 signals/day that the Edge registered only to discard, and the consume leg had zero `demand_registry` rows at either plant. Plant-visible behaviour is unchanged by construction.
- `NodeInfo.ParentNodeType` leaves the wire with its only consumer.
- The Edge's consume-claim LANE-parent guard is deleted — a four-month-stale fork of `isStorageSlot` that rejected exactly the NGRP-parented supermarket slots that ARE storage slots, while passing everything else through an empty-parent escape hatch.
- The double-occupancy alarm was structurally dead: an `INNER JOIN node_types` dropped every untyped node, and untyped is the normal state for a concrete process node. `LEFT JOIN` + `COALESCE` wakes it. Retired bins are excluded — Hopkinsville has two parked on watched nodes, and without the filter the first live delivery there would fire a false critical.
- `CountTypedInboundToGroup` asks its status predicate in positive form. The `NOT IN` anti-join was the only term in the query scaling with the unbounded orders table: 0.841 ms → 0.036 ms, 324 → 25 buffers.
- The dead `NodeTypeName` join projection is dropped from every node SELECT.
- A synthetic node can no longer reach the fleet. A group names a SET of positions, so a create carrying one is rejected outright (SEER 50001) and the order dies holding a name nothing resolves; it is now refused at the single create seam, which covers all three dispatch arms and every leg of a plan rather than one resolver.
- The fulfillment scanner resolves a deferred group destination to a concrete child. Intake defers deliberately when a group is full — it leaves the group name on the order and queues it, on the promise that dispatch narrows it — and that promise was made at three sites and kept at one, so a queued order reached the fleet naming a node no robot can drive to. Hopkinsville: 26 such orders since 2026-06-04, none of which ever completed.
- `ReserveStorageDropoff` returns the destination it settled on. It already rewrote `delivery_node` (group resolve, dug-lane re-aim) and told no one, so both scanner arms declared the old lane, confirmed the slot whose reservation the re-aim had just released, and planned the robot into the lane the re-aim exists to avoid — with the record showing the new destination throughout.
- An unresolved group parks under `ngrp-resolve`, not `fleet_unavailable`: the refusal happens before any create, so the fleet was never asked and the old cause pointed at a robot system that was not down.
- The localization board's window is an explicit from→to day picker and its comparison is day against day. It asked the window as 7d/30d presets and the comparison as two arbitrary ranges, and nothing in the verdict arithmetic survives unequal windows intact.
- The schema-convergence test proved its dump ran by the exec's exit code, which testcontainers reports as 0 for an exec the daemon has not scheduled yet — so on a loaded runner it copied a file `pg_dump` had not written, and failed naming the missing file rather than the cause. The dump now prints its own sentinel and the drain that reads it is the synchronisation.
- A best-effort container reap could panic out of a path documented never to fail the run, and inside a `sync.Once`, so one unresolvable docker socket failed every test in the binary.
- Migration heads: Core v94, Edge v35.

### 2026-08-18 — Maintained node groups

- A node group can be told to hold a level of empty carriers per carrier type, and Core orders the difference on a tick (`node_maintain_levels`, `node_maintain_supports`).
- The level is a subtraction of three separately-counted populations — resident, already asked for, already inbound — because collapsing any two lets a group over- or under-fill with nothing reporting an error.
- A shortfall is recorded as a demand episode on its own `maintain` kind, keyed `mnt|group|type`, with a partial unique index as the duplicate guard.
- Strict sourcing reserves a group's empties for the processes it serves. Off by default; sharing stays the plant default.
- A group never sources from itself, and two maintained groups cannot drain each other — reciprocity falls out of the supports rule rather than being configured.
- The level is a ceiling as well as a floor: a group holding what it was told to hold refuses another carrier under `ngrp-at-level`, not `ngrp-full`, because its positions are usually free.
- An optional overflow destination takes the extras — one hop, never a chain, decided at admission. Without one the push waits and backpressures into whatever was pushing.
- A press empty pull derives its carrier type from the position it is going to, where exactly one type fits there.
- Empty selection consults the excavation lock instead of selecting a carrier another order is digging toward.
- A failed search no longer reads as an empty plant: `sql.ErrNoRows` is none-found, and any other error parks under its own reason.
- `inbound_source` is resolve-checked at save time rather than failing silently months later at read time.
- Three projection columns (`payload_desc`, `origin_id`, `origin_class`) were being sent by Core and discarded by the Edge on insert.
- Scoped material waits dropped the node they had searched — it was populated in a field the formatter reads only for slot waits.
- The park messages for a reserved group and for an at-level group both said the opposite of what was happening; each now names the real situation.
- Operator text across the group editor, park messages and board cards rewritten in plain language, with a one-page floor guide.
- The loader keeps "carrier mix" and the group editor says "maintained level" — two mechanisms, two names.
- CORRECTION to the line this entry first carried: the dry-buffer notes claimed a buffer group could be declared maintained and refilled by the keeper. Validation refused exactly that configuration, in three places, under the one-owner-per-level rule. The pull did park scoped to the buffer; the remedy did not exist.
- A loader's staging group (`bin_loaders.buffer_dest`) is retired. It named a group empties were pulled from, outranking `inbound_source` with no fallback — a second spelling of one question. Both readers, the wire field, the form row and the card zone are gone; a loader has one source and one destination. Zero rows carried a value at either plant.
- The one-owner-per-level refusal goes with it: with no staging group to collide with, a group cannot have two owners of its level, and the guard becomes unrepresentable rather than unenforced. Declaring a former buffer group maintained is now configurable, which is what the corrected note above wanted.
- The outbound group is asked of every loader layout. It was hidden on dedicated loaders, which made "an inbound group and an outbound group" — the shape a dedicated loader wants — unenterable on the screen that edits it.
- The `buffer_dest` columns are DROPPED in this release too — Core migration v91, and a plain `DROP COLUMN` on the Edge cache table. They were blank at both plants, confirmed by a live census before the retirement landed, so this removes a column rather than data. The trade taken knowingly: a pre-retirement binary names `buffer_dest` in its loader read, so rolling a plant back needs the column re-added first — one exact statement, `ALTER TABLE bin_loaders ADD COLUMN buffer_dest TEXT NOT NULL DEFAULT ''`, because every value was blank.
- Kept-partial slots (`home_kind='buffer'`) are a different mechanism and are untouched.
- A loader position now carries its `home_kind` to the Edge. An unpinned home and a buffer slot both have no payload, and the Edge classified by that emptiness — so a home the operator had dragged in but not assigned read as a buffer, and Core excludes exactly that position from the loader's source pool. Additive and unsentinelled: a Core that predates the field sends nothing and the Edge falls back to the old inference.
- The downward loader projection resolves member names in one query instead of one per home. Springfield's loader has 33 of them and the sync runs every ~2 minutes.
- Three node-tree walks became one definition, two pages stopped loading their script twice, and a parentage cycle became uncreatable.
- Migration heads: Core v91, Edge v35. The maintained-group surface is inert until a group is enabled; v91 is the buffer_dest drop.

### 2026-08-17 — Lane campaign (work dated 2026-08-16, merged 08-17)

- The lane mouth is a durable reservation (`resource_kind='mouth'`) with a work direction — `inbound`, `outbound`, or `dig`; the rows own the hold, not an in-process lock.
- A dig's lane claim drops when the last blocker leaves the lane, handing the corridor to the order collecting the uncovered bin rather than releasing it into open contention.
- Blockers are never restocked — they lie where the unbury parked them and become ordinary findable inventory.
- Admission is one decision asked in one place, and refusing is the default; it answers lane safety only, with ordering left to the tiered-entry classifier.
- Reachability has one definition (`LaneBlockerPredicate`), replacing seven disagreeing spellings across the tree.
- Every queue cause declares what ends it, enforced total by test, backed by two 60s liveness floors (`SweepLaneWaiters`, `SweepStalledChapters`).
- A demand owns the lane it sourced from until the bin leaves by its mover, which generalized the source hold from `outbound` to `dig`.
- A dig dwells in the lane it is digging and yields to the dig already there; depth-1 lanes are exempt.
- A capacity group admits only the digs it can feed, and every order names its origin.
- Superseded compound generations become closed chapters, with `orders.open_for_children` making sealedness explicit (v84).
- The synthetic compound parent ("folder") is deleted and a five-symbol ban fence stands where it was, with no exceptions clause.
- Staging is declared in the Edge's cell config rather than inferred — a staging node is a station with no parent, and both destination gates stand down for it.
- Plant specs assert packed lanes and one lane's worth of group headroom at seed time (`plantspec/census.go`).
- Added the `occupancy` reservation kind (v76) — the in-lane hold, separate from the claim.
- Dropped `pending_lane_extensions` (v85, the expose bridge) and `pending_restocks` (v70, the restore-blockers subsystem).
- New lane-stress rigs (`plants/lane-stress.yaml`, `lane-stress-packed.yaml`) plus `soakstat`, `soak-watch.sh`, and a sharded CI suite.
- The sim rig's clock ran at two speeds; every measurement taken before the fix was against the wrong timeline.

### 2026-08-11 — CI and notification tuning

- GitHub Actions updated to Node 24 compatible versions.
- Fault notification throttle removed and the buffer reduced to one minute.

### 2026-08-10 — Per-AMR confidence grain

- The localization map filters to one robot's world, on a per-lane-per-robot grain (v83).
- A watch band added between fair and poor.
- Fixed the robot-filter dropdown, which fetched the wrong endpoint and read the wrong field.
- `lane_robot_rows` is appended rather than inserted in the schema snapshot.

### 2026-08-07 — Localization board, install-script fixes

- The robots page stops being a stub and becomes the localization board, drawing the overlay `www` now serves.
- A lane was a 1.3-pixel click target; clicking one now does something.
- The map's corner brackets framed the viewport rather than the floor.
- The board drew with a colour token that does not exist, and carried a NUL byte.
- The missions timeline held a second copy of the state mapping, and the two disagreed.
- Confidence stores the distribution, because percentiles do not re-aggregate.
- `install-*.sh` re-execs after the self-pull, so a fix lands on the run that fetches it.
- `install-*.sh` reads the config path off the systemd unit rather than a filesystem scan.
- Threaded fault/cleared notification emails, time-faulted display, and a test-chain button.

### 2026-08-06 — Scene map

- Core fetches and versions the scene map RDS refuses to expose, via `POST /generalRobokitAPI`.
- Scene areas and reflectors that RDS throws away are parsed and stored.
- A lane is fingerprinted as one piece of floor drawn twice, so the two halves reconcile.
- Scene sync diffs before overwriting and refuses a lane it cannot name.
- The scene-drawing substrate is extracted so a second map need not copy it.
- A map edit now has a magnitude and an owner.

### 2026-08-05 — Robot localization confidence

- Confidence is sampled off the robot poll Core already makes, rather than a new feed.
- Migration 77 adds the confidence tables, with daily roll-ups kept forever and raw samples aged out.
- Roll-ups key on the geometry a reading was actually taken on.
- `confidence <= 0` is a ReflectorArea sentinel, not a robot position — excluded everywhere.
- A four-band scheme drives the map; the HMI chip stays on the vendor's 0.8/0.3.
- An unnameable lane is quarantined rather than renamed, and an unpolled scene is not an empty one.
- The roll-up cannot hang off a 24-hour ticker on an 11-hour process.

### 2026-08-04 — Email notifications

- SMTP notifier, config UI and query module added; STARTTLS certificate verification skipped for corporate SMTP.

### 2026-08-03 — ClaimSync deleted, operator-station and changeover fixes

- `ClaimSync` is deleted — the Core half had no sender left, and had been unreachable the whole time.
- The operator station asks the partner leg rather than the oldest order in the room.
- A hold reason must not outlive its hold.
- Core announces the completions it decides on its own.
- A changeover points the runtime slots at the legs the applier just created.
- A wedged queued order now says so.
- A demand that already asked for a carrier must not ask again.
- Fixed a health endpoint 500 from an uncast staleness bound.

### 2026-08-02 — Core owns loader replenishment

- Core owns each loader's replenishment settings; the Edge's half is deleted.
- Every loader empty routes through one reservation seam, and every order through one path into the orders table.
- A loader's declared carrier mix is honoured when choosing an empty.
- A full carrier only goes to a window whose job is to empty it.
- The loader form is rebuilt around the kind of loader it is.
- The order API moves behind the admin gate, with queueing split from replying.
- A child order gets its own payload, source and reason.
- An Edge database refuses to migrate over a live one.

### 2026-07-31 — Operator station and release path

- The operator station says WHY the other robot has not come, and stops rebuilding the modal under a finger.
- One swap-pair resolver, which verifies the pair.
- The Edge mirrors Core's order status instead of validating it.
- A swap leg waiting on an operator is not a forgotten robot, so the abandon sweep leaves it alone.

### 2026-07-30 — Changeover cancellation and supply refusals

- A changeover cancels the orders it makes pointless, and blocks only when a robot is actually doing something.
- An acknowledged order for the old style no longer outlives the changeover.
- The cutover gate asks where the bin lands, not which slot points at it.
- A loader can refuse a supply call and take it back; the refusal reaches Core, and Core tells everyone.
- Refusals are notice-only — they never load and never gate demand.
- A starving cell reads red on a dedicated home, against the configured threshold.

### 2026-07-29 — Node report, sourcing, loader board

- A bin already standing in the process counts, so sourcing stops calling it missing.
- The changeover picker colours its style buttons with Core's sourcing verdict.
- The loader board marks ACTIVE styles and reds a queued call with nothing coming.
- Node report: overflow, dynamic row sizing, unified scroll, STOR-only filtering, and a transit bar.
- The two inventory ledger panels are read as a pair, so they sit side by side.
- The delta panel stops asserting a cause it cannot support; a large negative is an indicator, not a diagnosis.
- The health strip's anomaly count is windowed, and the verdict names what it found.
- An edge may introduce itself, but only a human says which station it is.
- Install scripts: the build stamp fell through to dev/unknown under sudo.

### 2026-07-28 — Edge identity, foreign-key repair, demand forensics

- Core mints Edge identity, making the duplicate-station failure inexpressible; enrollment becomes mandatory.
- Two Edges took turns owning one registry row, and the statement that allowed it deleted the evidence.
- A foreign-key audit on a real plant database found live defects, and the generator that was still producing them.
- Springfield stopped counting for three and a half days because PLC status is only pushed on a change.
- Open one demand and read every order it caused, with the child-order mix and orphan rate.
- Cycle time from the counter trail: one distribution per station, part and direction.
- Station display names resolve at render time and are never stored.
- The retention ladder gets its permanent rung, bounding the tables that grow forever.
- Wall displays are named after what a passer-by reads off them.

### 2026-07-27 — PLC cutover removal

- PLC-driven cutover removed: its tag was never wired, and its flag hid the operator's CUTOVER button.
- Edge re-derives PLC status periodically in SSE mode, so a missed transition heals itself.
- `install-edge.sh` takes its backup after the stop, not before it.

### 2026-07-24 — Loader HMI performance, one order view

- The 44s bin-loader view fixed: the per-node claim walk is gone and `loadView`'s timeout is widened.
- The manual-swap claim walk collapses from ~53 queries to 2.
- Per-tile claim and lineside-bucket queries hoisted out of the loop, and the last two unconditional ones batched.
- The plant-wide lineside scan is gated and batched.
- `loadView` is single-flight and station-view builds coalesce, so the refresh loop stops stacking.
- The poll chain stopped extinguishing itself, and the load-bin manifest fetch no longer hangs forever.
- One order view — the detail page is retired, the empty modal fixed, and controls move into the shared manifest.
- The order manifest is reworked for hierarchy and flow, keeping `queue_reason` and quantity visible.
- The faulted grace period is raised to 45m and exposed on `/config`; faulted moves off amber to orange so it separates from sourcing.
- The Edge store DSN is fixed so WAL and `busy_timeout` are actually applied.
- Every `ManagedPLC` gets a safe default status via one constructor, and PLCs that disappear from WarLink are evicted rather than only restatused.
- The Edge throttles its station liveness write and caps the raw-message log preview.
- The "N rejected deltas" count drills into which carriers.

### 2026-07-22 — Nodes page cleanup, map token promotion, template-var check

- Node tiles move onto the shared palette, which lets the dark-mode overrides drop and renames the undefined `var(--card-bg)`.
- The dead "Check Occupancy" block, which errored on live plants, is removed.
- Map floor-plan colours and the map JS's two local hex palettes move into `shared/tokens.css`, with no visual change.
- New `TestNoUndefinedCSSVarsInTemplates` fails CI when a template references a `var(--foo)` no stylesheet defines.

### 2026-07-22 — Inventory page rebuilt (v2), exception-first

- New `GET /api/inventory/monitor-totals` returns DB on-hand, the monitor's cached total, thresholds and description per payload.
- `ThresholdMonitor.Snapshot()` reads the monitor's in-memory totals and bindings under its lock.
- Lineside buckets carry `updated_at`, so the page can colour a bucket that has not moved in a month.
- The page leads with a Replenishment Health table, a five-tile KPI strip, and a conditional alerts banner.
- The old bins table moved to `/bins`; consumption, produced and cycle-time moved to the per-payload drill and Missions.
- The consumption drill shows window totals rather than a daily trend, because consumption is recorded per part number and does not map one-to-one to a payload.

### 2026-07-22 — Map: zoom/pan and truthful route rendering

- Wheel-zoom at the cursor and left-drag to pan, with a Recenter button that resumes auto-follow.
- Route comets point along the leg the robot is actually driving, inferred from proximity to the source and locked in at pickup.
- Empty runs draw hollow dots and loaded runs solid; a stopped robot shows a static line, a faulted one a red line.
- The map has no automated UI test — the leg inference needs a running scene to confirm visually.

### 2026-07-22 — UI refresh groundwork: tokens, icons, cleanups

- Design tokens add a five-step type scale, a 4px spacing scale, teal and diverging ramps, and motion tokens with a reduced-motion rule.
- A ~22-icon Lucide subset is vendored as one SVG sprite, inlined once into the Core layout.
- `loaders.js` uses the styled confirmation dialog instead of native `confirm()`; `diagnostics.js` colours move to theme tokens.
- Visible "UOP" becomes "UoP" across six pages, leaving code names and JSON keys alone.
- The chart palette is reordered so two adjacent series no longer collapse for red-weak viewers.
- New `TestNoEmojiInTemplatesAndPageJS` fails on any emoji in a template or page script.

### 2026-06-12 — Bin-loader multi-window refactor (C0–C4a)

- **C0** adds `domain.Loader`, a first-class Edge aggregate whose two constructors make invalid states unconstructible.
- **C0** adds typed `LoaderID` / `NodeID` / `PayloadCode` newtypes as a compile-time guard against counts keyed on the wrong node string.
- **C0** puts an explicit position `kind` (`window` | `dedicated`) on the wire, replacing the empty-payload-means-window convention.
- **C1** makes loader empty-in creation atomic per loader via `reserveLoaderEmpties`, a per-`LoaderID` mutex serialising count→fire.
- **C1** pins the re-entrancy rule: no order-event subscriber may synchronously re-enter the seam for the same loader.
- **C2** collapses the two loader-config duals behind a consumer-defined `LoaderStore` interface, resolving from an atomically-swapped immutable snapshot rather than the DB.
- **C2** fails closed on a real store error so a DB flicker drops a demand signal instead of rerouting it.
- **C3** makes the reservation seam Loader-first, retiring the `manualSwapNode` shim as the unit of resolution.
- **C4a** activates multi-window delivery behind a default-off flag: one demand of N yields exactly N empties, one per window, never 2N.

### 2026-05-17 — Test infrastructure cleanup (Phases 1–6)

- Stripped the `TC-*` test-comment scheme and renamed 25 `TestTC##_*` functions to `Test<Subject>_<Behavior>` form.
- Deleted `shingo-core/docs/test-catalog.md`; it covered 70 of 262 tests and admitted in-doc it was outpaced.
- Hoisted `Eventually` / `AssertEventually` to `protocol/testutil/` and replaced 8 sleep-based polling loops.
- Annotated 14 intentional `time.Sleep` calls with KEEP headers so the intent is unambiguous.
- Split `engine_test.go` (1734 LOC) into 7 behavior-clustered files and renamed 19 `*_coverage_test.go` files.
- Added `t.Parallel()` to ~1,600 top-level test functions, unlocking the per-test DB isolation already in place.
- Added `-race` to core, edge and protocol CI as warning-only for 30 days before gating.
- Added `testutil.MustNoErr` and migrated ~1,224 error-check sites across 139 files, for -2,342 LOC.
- Added a local-only `make test-explain` target for the bins-store EXPLAIN-plan regression harness.
- Fixed the TC-60 "10-step swap" discrepancy in the fleet-simulator docs — the code is a 9-step sequence.

### 2026-05-06 — Dispatch coverage, retrieve-algorithm collapse

- Collapsed the FIFO/COST/FAVL retrieve variants into one algorithm parameterized by sort key.
- Closed test gaps in `classifyEmptyGroup`, lane-lock acquire/release, and store-strategy routing.

### 2026-05-05 — UOP runtime cache, side-cycle guards, debug log UI

- The runtime UOP cache binds to release-click and `OrderDelivered` rather than operator confirm, which had let the HMI show stale UOP for the whole delivery window.
- A `skip_auto_confirm` flag stops reconciliation re-confirming side-cycle orders the swap dispatcher already confirmed.
- The operator station gains a RELEASE button for two-robot swap during changeover.
- `SituationAdd` delivers directly to lineside, skipping the staging hop that created phantom in-flight orders.
- Loader payload cards render NO DEMAND instead of a false QUEUED badge.
- Debug log gains colour grouping by source and level, JSON expand on click, and a plant-floor-readable palette.

### 2026-05-04 — Failed order recovery, Edge as UOP authority

- `failed` is no longer terminal: orders enter a non-terminal `faulted` status with a grace period during which the robot can resume without operator intervention.
- Bins become the source of truth for `remaining_uop` with Edge as sole writer; Core's re-deriving reconciler is deleted.
- Race-safe upserts on `process_node_runtime_states`, `style_node_claims` and `node_lineside_bucket`.
- A new Lineside Buckets page lets engineering override slot UOP capacity without a YAML edit and restart.
- Operator HMI keypad and release prompt scaled for 7" displays; failure toasts carry the actual error string.
- Stripped UTF-8 BOMs from Go sources, which Go 1.25 rejects.

### 2026-05-03 — Coverage reporting, fuzz targets, changeover floor

- CI coverage reporting plumbed through all three modules with merged HTML uploaded as an artifact.
- Store tests moved from the facade into the per-aggregate sub-packages so coverage numbers mean something.
- Protocol fuzz targets added for envelope decode, order validation, and waybill round-trip.
- Mode-aware changeover step builders consolidated so phase 2 reuses phase 1 rather than diverging.

### 2026-05-02 — UOP bin-as-truth refactor

- Bins gain `remaining_uop_cached` so HMI rendering and dispatch read one column, retiring the compute-from-claim path from hot paths.

### 2026-05-01 — Bin transit state, forklift-scale loader, migration hardening

- `bin_transit_state` gives Core explicit visibility into the delivery cycle (`parked → claimed → en_route → at_destination → released`), replacing inference from order status plus bin node.
- A UOP audit at each transition flags drift before it reaches the operator.
- The bin-loader board is redesigned for tablet-on-fork use, with large tap targets and demand grouped by payload.
- Each migration runs in its own transaction, so a partial failure leaves the DB at the previous version.
- Startup self-heal repairs migrations that left broken state from before the per-version wrapping.
- Complex orders bypass the dropoff-capacity gate, which was designed for simple deliveries and blocked them spuriously.

### 2026-04-30 — Press-index, typed constants, two-robot release polish

- An optional `second_paired_core_node` supports press cells with a back-side material position.
- Two-robot release auto-picks the correct bin from the manifest when a lane holds mixed payloads.
- Release is accepted on `in_transit` orders so two-robot fan-out can release Robot B while Robot A is still moving.
- Order status, order type, claim role and bin status string literals migrate to typed constants.
- The Plan/Apply pattern is formalized for swap dispatch — `Plan` resolves without side effects, `Apply` commits.
- `/static/*` is cache-busted per restart via ETag, so operators no longer hard-refresh after a deploy.

### 2026-04-29 — Side-cycle relocation, replenishment, press-index

- The L1 side-cycle trigger moves from `OrderDelivered` to release-click, making it a decision the operator can abort.
- The delivery envelope carries the bin's `uop_remaining`, so replenishment uses the arrived UOP rather than a later lookup.
- New `two_robot_press_index` mode pre-stages material at the back while the previous cycle finishes at the front.
- `NODE_GROUP` and its direct physical children are treated uniformly as storage slots by the dispatcher.

### 2026-04-28 — Side-cycle hardening, floor-jam guards, JS cleanup

- `payload_bin_types` becomes advisory rather than strict-enforce, matching how the plant actually uses it.
- The L2 outbound move always auto-confirms, instead of waiting at `delivered` for a click that was not coming.
- A stale-bundle guard refuses to dispatch a swap bundle when an underlying order went terminal after the bundle was built.
- Half-built complex orders are rejected at build time rather than reaching the dispatcher.
- Operational queries skip retired bins, which had been producing phantom matches.
- `operator.js` and `nodes.js` are split into ES modules; `location.reload` is replaced by DOM patching on SSE paths.
- Dead code deleted: the `ConfirmNodeManifest` stack, `forceTransitionOrder`, `DeleteLinesideBucket`, `operator-canvas/`.
- Release endpoints require `called_by`, and unhandled dispositions log at WARN with the resolved mode.

### 2026-04-27 — Architecture finishing pass, side-cycle bin loader

- The depguard ratchet is drained: import rules tightened to the post-Stages-1-9 architecture and remaining violations fixed.
- Kanban auto-request is deleted entirely; side-cycle subsumes it and surfaces line demand on the loader UI.
- A node never appears as a source for an order whose destination is itself.
- Two-robot release gates on Robot B staged then fans out to both, removing the Robot-A-first ordering that created stuck cycles.
- Confirm binds to the actual delivery receipt rather than order status, fixing the two-robot teleport.
- SEER battery level (0.0–1.0) is scaled at the mapper for 0–100 display.

### 2026-04-26 — Stage 10: order state machine, Phase 6/7 parity

- The order state machine moves behind a typed `Lifecycle` facade with explicit pre/post-conditions on every transition.
- Compile-time exhaustive switching on the `Status` enum catches missed transitions.
- The Edge module gains the same narrow-interface treatment Core got in Stages 5–9.

### 2026-04-25 — Two-robot release consolidation

- Robot A and Robot B receive their release in a single transaction.
- A stuck-cycle guard fires after a configurable timeout when the fan-out hangs.
- An admin disposition path lets engineering unstick a cycle from diagnostics without restarting Core.

### 2026-04-24 — Dispatch skip-reason visibility

- Skip-reason logs route through the ring buffer so "why didn't this dispatch" is answerable from the web UI.

### 2026-04-23 — Two-robot release manifest, supply-bin guard

- Fixed the two-robot manifest stuck at `SMN_003` via a bin-lookup fallback plus a runtime-reset guard.
- Supply-bin status is tracked per order so partial failures roll back without dragging siblings down.
- The bin manifest binds at operator release-click rather than order creation, so payload can be reassigned up to release.

### 2026-04-22 — Lineside inventory, multi-payload manual_swap

- Edge tracks inventory per lineside slot and resets the bucket counter on release.
- A process's PLC reporting-point change updates the tag binding without a service restart.
- Every node with active demand highlights on the operator board, not just the most recent.
- Fixed multi-payload `manual_swap` loading, which rejected loads the claim's allowed list permitted.

### 2026-04-21 — Architecture overhaul Phases 1–5, demand sync

- Module-boundary cleanup, naming alignment, depguard rules, and initial shared-lifecycle extraction across core, edge and protocol.
- `core/demand_registry` reaps stale entries when an edge stops reporting, ending phantom demand from a powered-off station.
- Edge pushes claim upserts and deletes to Core on UI action rather than waiting for the next heartbeat.
- A cleared bin can satisfy a `manual_swap` request at a concrete lineside node.

### 2026-04-19 — Two-robot single-click release, toolchain downgrade

- One operator click releases both robots in a two-robot swap, resolving siblings via the durable claim pointer.
- Rolled Go 1.26.2 back to 1.25.0 across all modules — 1.26.2 rejected BOM-prefixed sources that Windows editors had introduced.

### 2026-04-18 — E-Maint robot telemetry stub

- `/api/telemetry/e-maint` and `/download` expose per-robot maintenance telemetry (odometer, runtime, jack/lift, voltage, current, controller state).
- `fleet.RobotStatus` gains 14 telemetry fields, populated by the SEER mapper.
- An E-Maint tab on Diagnostics renders from the in-memory robot cache.

### 2026-04-18 — Architecture refactor: Stages 1–9 (shingo-core)

- **Stage 1** replaces `engine.DB()` with 116 named single-purpose query methods on `EngineAccess`, so handlers stop picking arbitrary queries off a shared handle.
- **Stage 2A** lifts pure data types into a persistence-free `domain/` package, with aliases keeping every call site compiling.
- **Stage 2C** splits `engine/wiring.go` (~1050 LOC) into per-concern siblings, keeping the master registry in one place.
- **Stage 2D** decomposes flat `store/` into `bins/`, `nodes/`, `orders/`, `payloads/`, with cross-aggregate methods staying at the outer level.
- **Stage 3** pilots the service layer with `BinService`, moving validation and mutation out of the bins handler.
- **Stage 4** follows with `OrderService` and `NodeService`, consolidating the duplicated node-assignment flow.
- **Stage 5** extracts `dispatch/binresolver/` behind a 14-method Store interface, with 19 fake-backed tests and no DB fixtures.
- **Stage 6** extracts `material/` (CMS transactions), taking `cms_transactions.go` from 246 to 74 LOC at 89.6% coverage.
- **Stage 7** splits `engine.go` into eight files and extracts `fulfillment/` behind a consumer-side Store interface.
- **Stage 8** collapses a three-line dedup guard copy-pasted across eight handlers into an `InboxDedup` decorator.
- **Stage 9** adds consumer-side narrow interfaces, extracts `scenesync/`, and gates 39 Postgres-backed test files behind `//go:build docker`.
- `protocol.RawHeader` gains `Src`, letting routing identify the sender without a full payload decode.

### 2026-04-17 — Toolchain bump, dead-symbol flagging

- Go 1.25.0 and x/crypto v0.48.0 pinned uniformly across all three modules.
- New `protocol/version_test.go` fails if Go or x/crypto versions drift apart again.
- Six callsite-free symbols annotated `TODO(dead-code)` for a later pruning pass rather than removed.

### 2026-04-16 — Traffic page, fire alarm toggle

- Operators configure heartbeat/PLC bindings and count-groups from a Traffic tab instead of editing YAML.
- Core count-group changes persist to `shingocore.yaml` and hot-reload the Runner without a restart.
- The fire alarm feature and its auto-resume default are togglable from the web UI.

### 2026-04-15 — Count-group light alerts, fire alarm pass-through

- Core polls RDS per count group and emits Kafka commands Edge translates into PLC tag writes, for advanced-zone safety lighting.
- N-of-M hysteresis (on 2, off 3) prevents flicker, with ON biased to commit faster than OFF.
- A fail-safe timeout forces lights ON after sustained RDS communication failure.
- Stale-group warnings escalate when a group never reports occupied (WARN at 5m, ERROR at 30m).
- Fire alarm activate/clear relays to RDS via `/isFire` and `/fireOperations`; RDS owns all robot logic.
- Both features are config-gated, with an empty group list starting no polling goroutine.

### 2026-04-14 — Order failure hardening, bin protection

- Refuse to create or move bins onto already-occupied physical nodes, preventing stacking.
- Lineside bins are protected from poaching by staging logic.
- Edge is notified on order failure; the broken auto-return is disabled pending redesign.
- Async order failures persist as a sticky toast on the operator HMI instead of disappearing.

### 2026-04-13 — Wait block, operator UX, route visibility

- Replaced pre-position dropoff with the RDS native Wait block, eliminating dummy location visits.
- Operators can load an empty bin already at the node without waiting for a delivery order.
- Mission detail and test-order pages show the full block-by-block route.
- New consumer-side `EngineAccess` interface (26 methods) plus an `EventBus()` accessor; all 14 `.Events.Emit()` calls migrated.
- `ListPendingOutbox` and `ListDeadLetterOutbox` were missing `sent_at` in SELECT and Scan, misaligning row scans.
- seerrds mappers import status constants from `protocol` rather than `dispatch`, removing an adapter-to-orchestration import.

### 2026-04-12 — Cross-module deduplication

- Duplicated types and helpers extracted into shared packages across core, edge and protocol.
- Inline test assertions replaced with `testdb` helpers across core tests.

### 2026-04-11 — Structural refactoring

- Characterization tests added to lock behavior before five structural refactors across core and edge.
- Shared helpers extracted from changeover and demand code.

### 2026-04-10 — Bin loader/unloader multi-order queue

- Loader and unloader nodes support queued multi-order workflows with automatic kanban-style demand generation.
- Fixed bin arrival on delivery, a cancel guard, and transition idempotency, all found in plant testing.

### 2026-04-09 — Bin loader stabilization, URL encoding

- Fixed wrong UOP count, a missing confirm step, and stale HMI state after load operations.
- Bin movement auto-confirm works, with a claim-level auto-confirm setting for loader nodes.
- `bin_loader` retrieve-empty orders skip the staging step.
- Fixed URL encoding for PLC names, tag names, node names with spaces, and manifest paths in Edge HTTP clients.

### 2026-04-08 — Migration repairs, node guards

- Migrations v11–v13 repair `payload_bin_types`, `payload_manifest` and `node_payloads` foreign keys referencing the stale `blueprints` table.
- Reparent and delete guards use structural error classification to prevent orphaning nodes.
- Payload template save no longer silently discards bin-type and manifest errors.

### 2026-04-07 — Diagnostics and move-order fixes

- Fixed diagnostics tabs not displaying content, from a CSS `hide` class conflicting with tab switching.
- Fixed move orders from an NGRP source not updating bin location — `planMove` was missing group resolution.

### 2026-04-06 — Edge cancel, operator HMI fixes

- Fixed cancel notification delivery to edge stations.
- Added cache-busting to prevent stale operator HMI state after actions.
- Fixed the CONFIRM button not appearing after delivery.

### 2026-04-05 — Operator HMI simplification

- Removed the rarely-used release-empty and release-partial actions, adding a manifest-confirm action for verification at delivery.

### 2026-04-01 — Changeover automation, production hardening

- Automated style changeover lands (Phases 1–5): abort in-flight orders, A/B cycle material slots, dispatch new material, confirm completion.
- Bins staged at lineside are preserved across a changeover when the payload is shared between styles.
- Production is timestamped at cell completion for FIFO audit traceability.
- Fixed compound orders confirming before all children completed, and orphaned bin claims from non-atomic terminal transitions.
- Complex orders fail at planning when no bin is available, giving immediate feedback instead of a silent dispatch failure.
- Orders queue on `claim_failed` rather than failing permanently.
- Staged order vehicles are pinned on release so RDS does not re-dispatch to a different robot.

### 2026-03-30 — FIFO retrieval, bin dispatch fixes

- Strict FIFO retrieval enforced across all paths, with a COST mode added for NGRP lanes.
- `planRetrieveEmpty` detects buried empty bins and triggers a reshuffle to reach them.
- Bins are claimed at dispatch time, preventing races; staged bins at core nodes become claimable.
- `.gitattributes` added and all files normalized to LF.

### 2026-03-29 — Compound order fixes

- Cancelling a compound parent cascades to all children.
- `maybeCreateReturnOrder` correctly sets `SourceNode`.
- Added the `order_bins` junction table for complex orders moving multiple bins.

### 2026-03-28 — FIFO, concurrency testing

- Oldest eligible bin always retrieved first from NGRP lanes.
- Fleet-simulator framework added for deterministic multi-robot scenario testing, with 9 initial tests.

### 2026-03-27 — Dispatch safety

- Refuse to dispatch when no bin is available at the source node.
- Bin claims released when the fleet reports order failure.

### 2026-03-26 — Performance, SSE stability, UI polish

- PostgreSQL connection pool limits added and made configurable from the Config page.
- Order enrichment and robot handlers read the in-memory cache, eliminating N+1 fleet round-trips.
- Client-side SSE debounce prevents DOM rebuild bursts from freezing the browser during telemetry floods.
- The SSE `/events` endpoint moves outside Chi's compression group, which had been buffering flushes and delaying disconnect detection.
- A `beforeunload` listener closes the EventSource, freeing one of the browser's six per-origin connections.
- Complex orders now specify `JackLoad`/`JackUnload` bin tasks — robots had been navigating without picking up or dropping off.
- The Completed tab splits into Delivered (amber) and Confirmed (green).
- Form elements get explicit background and color, fixing dark controls rendering in light mode.

### 2026-03-25 — Universal node naming alignment

- `pickup_node` / `PickupNode` renamed to `source_node` / `SourceNode` across protocol, schema, Go structs, handlers, dispatch, UI and docs — a wire-breaking change requiring core and edge to deploy together.
- Complex-order test form fields renamed to match style/cell vocabulary (`InboundSource`, `InboundStaging`, `OutboundStaging`, `OutboundDestination`).
- `outbound_source` renamed to `outbound_destination` on `style_node_claims` — it was a dropoff destination, not a source.

### 2026-03-24 — Queued order fulfillment

- Orders that cannot be immediately fulfilled become `queued` rather than failed, and Core fulfills them FIFO as inventory frees.
- An event-driven fulfillment scanner triggers on bin arrival, manifest clear, and order completion, with a 60s safety sweep and startup recovery.
- `ClaimBin` makes fulfillment claims atomic between concurrent attempts.
- A node-vacancy guard skips fulfillment when the delivery node already has an in-flight delivery.
- Fleet dispatch failure re-queues the order as transient rather than failing it.
- `payload_code` added to Core's orders table (v8) so the scanner can match without re-resolving the original request.
- Loader tiles show AWAITING STOCK in amber while a queued order is active.

### 2026-03-24 — Bin loader nodes, Core telemetry API, NodeGroup removal

- New `bin_loader` claim role for nodes where forklifts load untracked material into existing bins.
- Allowed payload codes on `style_node_claims` restrict which payloads a loader accepts.
- Load Bin and Clear Bin actions added to the operator station and material page.
- New Core telemetry HTTP endpoints replace Kafka for synchronous reads (node bins, payload manifest, node children, bin load, bin clear).
- Edge `CoreClient` makes on-demand calls with a 3s timeout and degrades gracefully when Core is unreachable.
- `NodeGroup` removed from `ComplexOrderStep` — Core auto-detects NGRP nodes as simple orders already did.
- Four edge claim source columns collapse to two (`inbound_source`, `outbound_destination`).

### 2026-03-23 — Delivery cycle modes: sequential, single robot, two robot

- Two source/destination routing columns added to `style_node_claims`, separate from staging areas, each accepting a node or a group.
- Sequential mode staggers two robots, auto-creating Order B when Order A goes `in_transit`.
- The single-robot swap sequence corrected from 7 to 10 steps.
- Two-robot validation requires only `InboundStaging`, since the removal robot goes direct to `OutboundDestination`.

### 2026-03-21 — Lifecycle, messaging, and recovery hardening

- Core persists inbound message IDs and suppresses replayed mutating commands before they reach dispatch.
- Delivery receipts fail closed and duplicate receipts are ignored.
- Core control and data replies use the same durable outbox-backed delivery as dispatch replies.
- Reconciliation detects completion drift, stale claims, stuck orders, expired staged bins, stale edges, dead letters and outbox backlog age.
- Audited recovery actions added for completion drift, stale terminal claims, staged-bin release, dead-letter replay and stuck-order cancellation.
- Edge no longer transitions to `confirmed` if the delivery receipt cannot be durably enqueued.
- Edge requests authoritative order status from Core on startup and re-registration.
- Dispatch planning routes through registered per-order-type planners instead of a hardcoded switch.

### 2026-03-21 — Edge production hardening, domain rename

- Edge domain model renamed to match usage: `Payload`→`MaterialSlot`, `ProductionLine`→`Process`, `JobStyle`→`Style`, `LocationNode`→`Node`, `Resupply`/`Removal`→`PrimaryOrder`/`SecondaryOrder`, with automatic `ALTER TABLE RENAME` on startup.
- API routes renamed to match (`/api/payloads/*`→`/api/material-slots/*`, `/api/lines/*`→`/api/processes/*`, and so on).
- Cancel messages enqueue before the local transition, so a robot cannot continue on a locally-cancelled order.
- Orders stay `pending` if the envelope fails to build or enqueue, preventing stuck `submitted` orders Core never receives.
- If a removal order fails after resupply succeeds, the resupply is automatically cancelled.
- A payload slot resets from `replenishing` to `active` when order creation fails, so auto-reorder can re-trigger.
- Production reporter deltas are restored on outbox enqueue failure, ending silent data loss.
- Navigation restructured into three public tabs plus an Admin dropdown, with Production, Manual Order and Operator moved behind admin login.
