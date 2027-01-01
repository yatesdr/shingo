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

## v0.26.0 — 2027-01-01

Deploy: no migration. Core and the Edges in either order. The first install on each box takes longer: its Go fetches Go 1.27.5 (about 75 MB) to build with. Before Core: its database server is PostgreSQL 15 or newer, and the database password in `shingocore.yaml` is written as it is; one written there with quotes of its own or with doubled backslashes, to get it through, is written plain now. Whitespace around the database name, user and password is ignored, as before, so a file with a space there needs no edit.

- Core and the stations move to current versions of what they are built with. Apart from the lines below, no screen, button, order or count changes
- A page of the plant wiki cannot carry a script in a link, a bare address or an image
- Core's database name, user and password may hold a space inside, a quote or a backslash; a space inside cut the password short before
- On Core's Overview page, a Plant footprint trend line whose data could not be read to the end is left out. It was drawn from the part that came, and looked like a real one
- With SSL mode verify-ca and no root certificate on the Core box, Core checks the database server's name too

## v0.25.1 — 2026-12-31

Deploy: no migration. Core and the Edges in either order.

- After a cancel or a failure, a robot that still stands at the spot its bin goes back to drives out to the aisle first and then sets it down there, by itself and with "Return" alike. It stood still with the bin before, until a person moved it
- A station's Orders and Production pages left open show the last change, such as an order that was just cancelled. A change that came right after another was dropped before, and the page showed the old state until it was loaded again
- Core's Dashboard, an order's pop-up, the Missions list and a mission's own page say who asked for an order in the Orders page's words: "Core · Recovery" for one that brings a bin home, where they said nothing, and "Core · Manual" or a station's name where the pop-up and the missions pages showed an id
- The panel of a station's position whose count is below zero draws an empty level bar, as its tile does. It drew a full red one. The level bar beside the count in a bin's pop-up on Core's Bins page shows now, and is empty below zero too; it never drew
- Core's pages left open keep up: an order's pop-up and a mission's own page show their order's last change also when another order's news comes right after it, the Sourcing page shows a changed verdict within about two seconds while bins move, and the Robots page follows every reading of the fleet. Such news was dropped or held back before

## v0.25.0 — 2026-12-30

Deploy: Core v218–v221, Edge v75–v86. Core first, then each Edge soon after. No copy of Core's database (a dump, a backup) may run meanwhile. Before the Edges: the broker's `group.min.session.timeout.ms` is 10000 or less (its default, 6000, is), or an updated Edge cannot hear Core; and no position that takes bins is without an inbound source, or its line stops at its next swap or changeover. On each station's database, this must list none: `SELECT style_id, core_node_name FROM style_node_claims WHERE retired_at IS NULL AND swap_mode <> 'manual_swap' AND trim(inbound_source) = ''`. The way back: the Edges first, then Core, each by the lines its installer prints.

- A station and Core stop in about a second where they took up to ten (Core up to eighteen), so a restart leaves the station unable to hear Core for that much less
- A station that crashed or lost power hears Core again about 10 s after it is back, not about 30 s. `messaging.kafka.session_timeout` in the station's yaml sets it, from 6 s to 30 min (none, or 0, is 10 s); any other value stops the station at boot, saying why. Core keeps its 30 s
- When Core changes an order's route, it tells the station the new steps, and the station follows them: where the order now ends, whether anyone signs for it, and whether it still comes to the line
- Core tells the station who cancelled an order and why, and the station stops what the order was for accordingly: a person's cancel stops it until someone restarts it there, Core's own cancel or a failure waits ten minutes before asking again, and a swap partner's cancel stops nothing, nor does the end of an order already carrying its bin away from the line
- Cancelling a spare's refill, or the trip that takes a bin home from a keep-staged spot, stops keep-staged at that position from the press on, and nothing else; the line's auto-reorder keeps asking for its own bins
- A full or a partial on a keep-staged spot counts as the spare only when its part may ride its carrier, as Core checks at the pickup: a REQUEST fetches from the market instead, and the bin is taken home like any other bin that is not the spare
- Core decides what a keep-staged spot needs, from its own bins and orders: the right spare stands, nothing is done; the spot is bare, one bin is brought; a wrong bin stands there, it is taken home and the spare is then brought. The station asks, once a minute while the spot does not show its spare and at once when a robot lifts there, and asking twice makes nothing twice
- A station tile is filled only when a person must act: blue for the operator's move, red for what stays stuck until someone fixes it. Every other tile is dark, with a level bar in green, amber or red, one short status, and the line's name and count clear of everything. The names of the robots, the reasons, the reorder point and each RESTART are in the panel the tile opens
- When Core can do nothing about the bin on a keep-staged spot, the tile is red and says "Move bin off spot", and its panel says which bin, which spot and why ("It is locked."), and to record the move in Core afterwards
- A wrong bin on a keep-staged spot goes home even while the line's own swap waits to set its bin down there. While a person has stopped keep-staged nothing moves: the tile says "Keep-staged off" and its panel names the bin and the spot
- From a changeover's START the station asks for the entering part's spare, and after its CANCEL for the staying part's. A spot no line keeps any more, after a changeover or a save, is cleared the same way
- With a Core that does not know the new ask, keep-staged waits and the position's panel says Core must be updated; REQUEST still works
- On an index line Core brings the back position its bin and takes a wrong bin off it, from its own record, as it sends the swap; the station ordered both itself, ahead of the swap, from its copy. When the wrong bin has nowhere to go, the wait says so and asks for it to be moved by hand
- REQUEST stays lit, and auto-reorder keeps asking, while a bin is on its way to or from a keep-staged spot. Both waited for that robot, for as long as the market was dry or the bin had no home with room
- The unloader's board judges an empty by every bin type a line's part may ride, as Core does: an empty of any of them shows ready, the line's tile and the stage-2 banner name them all ("KD-1 or TOTE-1"), the Empties tile has a line for each, and CLEAR lights a cart's own type when the waiting line may ride it; for a part with no bin types listed, an empty of any type shows ready
- A line's auto-reorder switch is the line's own setting: switching it off stops auto-reorder and keep-staged at every position of the line, and switching it on again no longer clears a stop a person put on one position
- The station shows who stopped auto-reorder or keep-staged at a position, when and why, on a line of its own in the position's panel, with a RESTART beside a stop a person can end; the tile says "Auto-reorder off" or "Keep-staged off"
- Auto-reorder and keep-staged restart at a position only at a person's word: a REQUEST there restarts both, a RESTART in the position's panel restarts one, and the line's own automatic request no longer restarts keep-staged
- A changeover restarts auto-reorder and keep-staged only at the positions it changed, when it cuts over; its START no longer restarts keep-staged on every line
- START asks first when the changeover would send a robot home with its bin: the screen says how many robots are in process and that they will be sent home with their bins, names a faulted robot and asks for the team lead, and offers CONFIRM and CANCEL; CANCEL changes nothing. After CONFIRM the screen lists each robot sent home as awaiting the fleet until the fleet accepts it or it is cancelled, then goes back to the page START was pressed on. This holds on the station's changeover screen, the Changeover page and the processes page's health strip. A robot sent home reads "Going home" on its position, not "Arrived", and offers no RELEASE. A station whose Core is older than it refuses START, saying Core must be updated first, and changes nothing; CANCEL is refused the same way. When Core has not answered the station since it started, START and CANCEL say to try again in a minute. A keep-staged refill on its way to a line the changeover does not change no longer refuses START, and START no longer cancels it: it runs on
- Removing a position from a screen warns of each stop a person put on it, auto-reorder's and keep-staged's, and the stops go with the position; deleting a process says the stops on its positions go with it
- A tap refused because Core has not answered the station says so, in a notice ("Core has not answered, nothing was done"), and no longer says the station is waiting or tells the operator to try again or press again: START and CANCEL before Core has answered the station, a load, clear, push, count, request at a loader or BIN OFF HOME before Core has answered the station since it started, a load at a window where the station knows of no bin, a quality hold or send back while the bins are not known, the market's bin list, and the flow composer's save. Add part with no answer from Core says the part may not have been made and that sending the form again is safe
- A button pressed at a station that Core has not answered is kept until Core takes it or refuses it, across a restart of the station too: LOAD, CLEAR, PUSH, the count, a REQUEST EMPTY or FULL at a loader, the manual order form, BIN OFF HOME, UNHOLD, SEND TO QUALITY HOLD, VERIFY GOOD, SEND BACK and a recall. The place it was pressed says "LOAD sent, waiting for Core since 10:42", or Core's refusal until the next press there. A LOAD, CLEAR, PUSH or count behind another at the same window is kept too, and Core does them in the order they were pressed
- With Core silent a LOAD, a SEND TO QUALITY HOLD, a VERIFY GOOD, a SEND BACK and a recall can be pressed on the bin the station last saw, and Core decides: it refuses one whose bin has been loaded, cleared or put on hold again since. Only where the station knows of no bin at the window does LOAD's form read CORE HAS NOT ANSWERED in place of CONFIRM LOAD; it stays open, and lights once Core answers
- On a station that Core has never answered, SEND TO QUALITY HOLD, VERIFY GOOD and SEND BACK in a position's panel are greyed with "Core has not answered" under them, where each was pressed and refused; each lights once Core answers, its panel still open. LOAD, CLEAR, PUSH, PUSH EMPTY, PUSH AS and the requests stay pressable
- The station's sign says "Core has not answered" whenever the station's buttons would wait for Core, and "Bins not known yet" on a station that Core has never answered; it no longer reads "Live" for the minute or more when Core has gone quiet but the bins are not yet out of date
- Core no longer changes the route of an order that has ended, or writes an older route over a newer one
- When Core refuses or hands back a RELEASE at a changeover position, the position's changeover step goes back to where it stood before the RELEASE, so the changeover no longer counts it done and RELEASE is offered again; the counts the person gave at the RELEASE stand
- When one robot of a swap is cancelled or fails, the other robot is cancelled only while it still has to set a bin on the line or take one off it: a robot already carrying the line's bin away now finishes, and the order page notes it. A robot carrying the new bin to the line is still cancelled
- A bin left on a robot by a cancelled order goes home by one rule: back where the order fetched it from if there is room, a set-aside bin back on its position, a bin on quality hold to containment, a finished full to its outbound, otherwise where its process draws it from. A spare goes back onto its spot, not to storage
- When a robot restarts with a bin on it, Core books the bin where the robot stands once it knows its place, where the bin was marked lost
- The note on a lost bin opens with how far it is from where it was going, which robot set it down and when
- A bin a robot sets down away from any spot is marked lost, with where the robot stood. Core booked it back at the last spot the robot had passed, often the one it was lifted from
- A bin a person moves with a robot is booked where they set it down. The order's page says so, and no robot is sent back to the old spot for it
- Moving a bin off a loader's window by hand ends the trip that was waiting to take it
- A quality hold and its release go with the bin's order: both happen or neither does
- A tool change that waits for the new part's bin names the new part. It named the old one
- LOAD on a bin another order holds says "no robot sent yet" when that order still waits for its robot. It always said a robot was on its way
- Retry on a changeover position with nothing to order also says when the empty bin already there is the one the new style can use
- A bin a cancelled order set down partway, on staging or short of where it was going, now goes home by the same rule, in a move any robot can take, and the station's order list shows where it is going. The station no longer moves a bin left on staging itself, at the cancel, at the next request or in its check every minute
- When an order fails, its bins go home the same way once its robot is idle. A failure where the robot's load does not match Core's record is left for a person, and so is a bin whose return is itself cancelled or fails
- Core can send a robot standing at a station's wait home with the bins it set down or carries, on the same robot, in place of the rest of its route; a changeover's START and CANCEL ask it. Such an order ends delivered at home and confirms itself, Core refuses the station's RELEASE on it and hands back to the station a RELEASE it was holding there, and on the station it no longer counts as its position's changeover order, and if it is later cancelled or fails it stops nothing at its position: the line's auto-reorder and keep-staged keep running. When the robot system does not take the route home within five minutes, Core cancels the order and its bins go home as after a cancel
- A changeover's CANCEL goes through Core as its START does: Core sends home a robot waiting at the line with a bin, cancels the others, and their bins go home as after a cancel; the station asks the operator to confirm first only when a robot will be sent home with its bin, showing how many robots are in process with CONFIRM and KEEP CHANGEOVER, on the station's CANCEL, the Changeover page and the cancel button on a request refused for the changeover, and no longer cancels the changeover's orders one by one. CANCEL takes only the changeover's own orders: an order of another flow at its positions is left to run, and the station's CANCEL says so before it is pressed, in place of its line that every robot on the way would be recalled. The changeover is cancelled once none of its own robots is in process at the positions it changes: at once when none is, otherwise when the last one finishes, leaves the position or is sent away by Core. Until then the changeover reads cancelling on every screen and the tap says "Cancel sent — the changeover is cancelled once its robots in process are clear"; a second CANCEL sends nothing, unless Core never answered the first, which it asks again; the changeover's RELEASE, CUTOVER, the switch of the running style, Retry and Skip are refused, and the Changeover page offers none of them; and nothing orders a part to the positions it changes. Every screen shows the cancel when it finishes, without a refresh. A station restarted meanwhile finishes the cancel when it can, and asks Core again unless its first ask has not gone out yet. If Core refuses, the changeover is open again as it was and the operator can try again. The positions the changeover does not change keep running throughout: their auto-reorder, REQUEST and RELEASE work as before. A keep-staged spot goes back to the style the line keeps running, except a bin one of the changeover's robots set down there and still has to lift, which goes home with its order
- A changeover START refused once CONFIRM is pressed no longer leaves behind a press position it added to the process; START adds one only once it goes ahead
- A changeover completed past what it was waiting on (Mark as running, or the switch on the counted part) first has Core turn back a robot still bringing the old part to the changeover's positions; the changeover's own robots carry on
- A changeover position waiting for the old style's robots reads "Ordered once Core has answered and the robots already in process here are clear" on the Changeover page, with Skip
- A changeover position with no order yet offers Retry beside Skip, with the reason when it could not be ordered. Retry sends no second robot to a position already ordered for
- Once Core has answered a START, each position the changeover changes is ordered as soon as no robot of the old style still works it, also after a restart
- If Core refuses a changeover's START, the station takes the START back and says so; press START again when ready
- While a changeover clears the robots already in process, their RELEASE is not offered, and the station says why
- While a changeover is being cancelled, the station offers no RELEASE at a position it changes, also once Core has gone quiet past the cancel's wait: the tile shows the RELEASE greyed with "the changeover is being cancelled, so nothing is released where it changes the line", a tap that still arrives is refused in those words and records nothing, and a RELEASE pressed before the cancel waits until the cancel ends. A position the changeover does not change keeps its RELEASE. The Orders page draws that order's Release dead with the same words. Complete Station on the Changeover page answers "the changeover is being cancelled, so the line stays on the running style" where it reported the station done; Skip says the same
- A changeover of a Sequential A/B line that makes parts leaves a side alone only when an empty the new part may ride stands on it: a bin there, no parts in it by the station's count, and Core's record showing the same bin. It used to leave out the side the line was not pulling from, so after a RELEASE the side still holding its full was left out and the empty was swapped. A side left out is finished, and the changeover completes without a Skip
- Once a changeover has started, nothing orders the old part to a position it is still changing: a sequential position's backfill, the back position's next carrier on an index line whose third robot refills it, and the keep-staged refill while the position waits for Core
- A changeover position waiting for material no longer offers Abandon or Accept Half-Swap on the Changeover page, or ABANDON - SKIP THIS STEP on the station; the changeover's CANCEL is the way out
- A changeover position whose new bin's order waits at Core for material reads "Robots ordered: in progress" on the Changeover page, as any position whose robots are on their way, where an older Core could make it read "Waiting for material at the line..."; the order's own line on the Orders page says it waits for material
- An order cancelled or changed while Core was handing it to the robots no longer waits as "Robot system not responding" with its bins let go; Core reads it again on its next pass
- The station footer's count of finished positions during a changeover counts every position the changeover is done with, a released or unchanged one too, as the cutover does
- The Changeover page's history shows, for a changeover completed past what it was waiting on, what it went past
- A bin a failed order left on its robot or set down partway, whose robot stays busy through the stranded window (two hours by default), is held for a person with a notice to the station, where before it was left without a word
- A held bin's notice, on the Orders and Changeover pages, says where the bin is, on its robot or set down at a node, where it said "held on the robot" for every hold; the times it gives read as 2h 00m
- An order that left more than one bin, on robots or set down partway, shows on the Orders page a line for each bin saying where it is going, where before it showed one bin's line and refused the next bin's news once the first was home; the Changeover page puts them on one line
- The station screen stays within the kiosk's width during a changeover: when its top line is full, the words saying what the screen knows wrap, so ROBOTS, the last position's tile and the CHANGING OVER sign stay on screen. The Changeover page's history keeps each style's name on one line
- On the station, a changeover position still waiting whose plan failed, or one waiting for downstream capacity, no longer reads "Auto-skipped": nothing was skipped, and the reason is on the Changeover page beside Skip, and Retry where a plan failed
- A station's badge on the Changeover page says how many of its positions are done as the cutover counts them, released and unchanged ones included ("1 of 2 positions done"), where before it read waiting, in_progress or switched and moved only when a position switched
- A changeover keeps a bin for the new part (an index press's bins moving forward, a back two styles share, a Sequential line's parked empty) only when the new part may ride that bin by Core's carrier list, the one Core checks at every pickup: the bin's own type, and every carrier a part may ride, not only its first. A part with no carriers listed rides any bin, as at Core
- A position holding a bin of another part than its style asks for names the part the bin holds on its station tile, in the tile's panel and on the Production page, with the style's part beside it as the part the position needs ("PART-B (needs PART-A)"), where it named the style's part over that bin's count
- PULL PARTS names the part on the bin, and asks first when the bin holds more than a tenth of a full one
- Every line swap needs an inbound source and an outbound destination. A line saved without a source is held at the station, which says what is missing
- Core no longer searches the whole plant for a swap's bin
- Auto-reorder asks for a position holding a bin of another part than its style asks for, as it does for an empty one, after a cancelled changeover or at any time: it swaps that bin for the part the position needs, as REQUEST does there, where it read the bin's count as the needed part's and asked nothing, or stopped on it as "more than a pack". It still asks nothing at a position a changeover is changing, while the changeover is open or being cancelled. The demand record of such an ask, and of a REQUEST there, says none of the part was on hand, and a REQUEST there no longer counts as asked above the reorder point. A filling position whose bin still holds parts of another part is asked for at once too, through its own REQUEST swap, which sends that bin home by what it holds and brings an empty, where it waited for the bin to fill or stopped on a count past two packs; an empty bin recorded as another part is filled, and the first part made into it records the bin as the part the position makes, so its tile shows that part and it is asked for when full, not swapped away at its first part; swapping such a bin by hand no longer counts as early
- A person can no longer put a bin, by a move on Core's bins page, a new bin or a lost bin's recovery, on a spot a robot is on its way to set its bin down on before going on, such as a two-robot swap's staging: Core refuses and names the order and where it goes on to, as it does for a spot an order is delivering to
- A REQUEST, auto-reorder and a changeover ask Core for the line's whole swap every time, and Core decides which bin and which steps when it sends the robots: with a bin on the line the swap runs whole; with none, Core leaves out the lift and brings the new bin only; with the right spare on the keep-staged spot, that bin goes to the line. The station no longer chooses between a swap and a plain delivery from its own copy of the bins, which could be out of date after a restart or while Core was not answering, so a REQUEST pressed then works and is never held for a second press
- A line's second order is refused only while an order, from any station, has still to set a bin down there ("order 12 is already bringing a bin to LINE — wait for it to land"); an order that only takes a bin away, or only ends there, no longer holds a REQUEST back, in every swap type
- A changeover's START no longer refuses when the station has not read what stands on a keep-staged spot
- A swap robot Core cancels is announced on the station also when the swap's other robot had already finished, or was never sent because the line had no bin to take away, where it ended without a word
- After a station restarts, it takes Core's heartbeat answer and its registration answer only when they answer the station's own messages since the restart: a late answer to the run before no longer reads as Core heard, confirms what the station holds or renames the station, and the Core link on Diagnostics counts each one it ignored ("ignored acks")
- A station told of a bin's move just as Core answered its heartbeat uses the new bins at once, where it could hold them as not confirmed by Core and refill or clear nothing for a minute
- Core stops sooner when it is restarted: its stop no longer waits for the kanban keeper's count of the kanbans to finish, which took several seconds
- Core's kanban keeper counts the kanbans in milliseconds every 30 seconds, where the database spent several seconds compiling the count before running it; no read of Core's is compiled any more
- The kanban count, and an empty cart's search past the loader homes, no longer read every order Core ever kept to ask whether a home's clear is running: on 200,000 orders the count took 2 seconds, and takes 20 ms
- A demand episode still open no longer reads Superseded on Core's episodes page after Core restarts: reading an older episode's start at the same place again closed the newer one until it next changed. An episode's start now closes only an episode started before it
- A station's request for a loader's bins, or a line's empties pushed with no window, that Core reads a second time (after Core restarts, or after its link to Kafka stalls) no longer orders the bins again: Core sends its first answer again
- A station and Core send their messages in the order they were made: when Kafka refuses one, the ones behind it wait for it, where they went ahead and it came after them (a changeover's START read before the REQUEST it was to stop left that REQUEST's robots running). One Kafka will not take after ten tries is stepped past, so it cannot hold the rest for good
- A move a person asks for at the station names the bin that was there when it was pressed, so one Core reads late never takes another set down there since: VERIFY GOOD, the Material page's RELEASE, and QUALITY HOLD at a line with a curtain. A RELEASE at a position the station holds no bin for names none, and Core takes what stands there
- A REQUEST pressed while Core or the network is down gets its robot when they are back, however long that takes. Before, Core dropped one it read more than ten minutes after the press, and the station dropped one it had failed to send ten times; either way the station went on showing an order no robot was coming for. A CANCEL pressed meanwhile still ends it
- After Core was down, or could not reach its database, it sends no robot until it has read all that the stations sent meanwhile and has done the presses among it. A REQUEST called off with CANCEL sends none, and no robot takes a bin as an empty that a LOAD just filled. A CANCEL still held at a station that is cut off is not covered
- VERIFY GOOD tapped twice sends one robot: the second tap is refused while the first move is still on its way, as QUALITY HOLD's is
- A request the station has sent and Core has not taken reads "Request sent" on the position, where it read ROBOT IN TRANSIT or WAITING FOR OTHER ROBOT with no robot coming, and the panel offers CANCEL until a robot moves for it. CANCEL calls the whole request off, a swap Core has taken only half of too, and stops auto-reorder at the position as any person's cancel does, until REQUEST or its RESTART restarts it. A changeover's own orders read the same with no CANCEL: only the changeover's CANCEL calls them off
- A second press of a request Core has not taken answers "request already sent", as a notice, where it said a swap was in progress and to wait for the cycle or abort it
- The list of homes to take a full off says Core has not answered when the bins are not known
- PULL FROM MARKET is gone from the loaders' board, and with it the clear its delivery made by itself: no delivery empties a bin now. A bin that has to come back to a loader is moved there by hand and cleared with CLEAR
- While the station's own computer restarts or cannot be reached, the station screen says "Station restarting" and greys every button that sends something; what only opens a panel or moves about stays live. It clears by itself when the station answers. Core being away greys nothing: a REQUEST is saved and sent when Core is back
- A tap the station never answered says "That tap may not have gone through. Check the tile." and the words stay up until closed, also over the page's reload after a restart, where they went with the page. Nothing is sent twice. It replaces "Network error" and "No answer" on the station
- On the station's change-over screen, CANCEL goes back after a confirmed START was refused or got no answer, and the card says the refusal, where both buttons went dead with nothing said. A button on a position's panel whose request was refused can be pressed again at once
- A changeover started while Core is down, or just behind a REQUEST that had not reached Core, clears its line by itself once Core is back: the station asks Core again, within about two minutes, to stop the old style's robots for as long as one still works a position the changeover waits on, also after the station restarts and after a changeover completed past what it was waiting on. It asked once, and when Core missed it the position waited until the old robots finished or somebody cancelled them. A changeover being cancelled is asked for again the same way
- A changeover position whose old robots are gone is ordered within a minute even when the station missed the last one's end
- START is grey and reads "Core has not answered" on a station that Core has never answered, on the station's changeover screens, the Changeover page and a process's Health items, and lights by itself; it could be pressed there and was refused. While Core is away it can be pressed, and says that Core has not answered and nothing was done
- An order Core does not have no longer holds its line for good: when Core lost it, or refused it and the refusal never reached the station, the station went on showing an order no robot was coming for. It now asks Core about its live orders every five minutes, ends one Core says twice it does not have (not one still waiting to be sent, nor one already delivered), says so on the screen, and REQUEST is offered again
- A changeover into or within an Index Swap sends both robots, whichever of its positions stands bare: Core brings a bare back its bin and leaves out the lift at a bare front. It ordered each position a trip of its own, and left a spare standing on the keep-staged spot
- A tool change sends the same trip whatever the station last heard of the bins. A position that keeps its part and stands bare is brought a bin after Tooling done, from its keep-staged spot or its source; that bin was fetched at START
- A tool change's robot that waits at a keep-staged spot first takes home the bin that is in its way there, as Core reads the spot when it sends the robot. A bin that cannot be moved holds the trip, and the reason says what to do; a bin the new style can use is left, and used
- A tool change brings a kept part's own bin back, not the spare from the keep-staged spot
- A changeover robot the fleet refused no longer takes away the new bin its partner has just brought
- Where old bins go to the node new ones come from, a part-used or contained old bin's set-down is moved, not the next bin's
- Core sends no refill, and lets no person move a bin, onto a spot where a robot is to hold its bin until it is released. That robot is not sent while a bin that is staying stands there
- A tool change on a bare line whose old and new bins share one market no longer sets the leaving part's spare on the line: that spare goes to the market and the new part is brought
- A REQUEST whose bin already stands on its keep-staged spot sends its robot at once when the market is out of that part; it could wait up to a minute. The same goes for a bare line whose outbound group is full
- A two-robot swap at a bare line keeps its take-away robot until the other robot is sent, so a bin put on the line by hand meanwhile is taken away; that robot was dropped at once
- When Core's database cannot save a robot's route, the order says it is waiting and tries again; it said "Robot system not responding", though no robot had been asked for
- The changeover preview names the place a tool change's new bin comes from, where it could name the line or the keep-staged spot
- A cancelled swap leaves the right spare on its keep-staged spot. Core no longer sends a robot to take it back
- A bin whose home is full goes to the next place that has room. If none has, it stays where it is and the reason names each place
- A bin set down with no room at home is reported held once, and the station shows it returning when room comes
- A CANCEL that Core could not read no longer ends the order on the station's screen
- A changeover's history no longer lists an order that had already ended
- A RELEASE Core never took is sent again within about two minutes, with the count the bin holds by then; it left the robot standing at its wait
- CANCEL takes back a REQUEST that has not left the station yet, so no robot is sent for it
- After a long outage the station still learns that a robot stands at its wait, and offers its RELEASE. Needs Core updated
- CANCEL CHANGEOVER that the station did not answer says "That tap may not have gone through. Check the tile."
- The station sends Core nothing for its keep-staged spots while Core is away
- A bin on a loader's or an unloader's window has one trip out, made by Core with the LOAD, CLEAR or PUSH, so it leaves even when the station restarts or misses Core's answer
- Loading a window's bin again, or clearing it, replaces a trip no robot has yet. Once a robot has the trip, the tap is refused
- A window's tile says NOT SENT when nothing is taking its bin away, and PUSH sends it
- A LOAD receives the empty before it asks Core, so a station restarted in between no longer holds up the window's next empty
- A bin loaded at a window whose loader holds its bins is held from the moment it is loaded
- When a loaded bin lands from a loader whose empties the operator asks for, the station keeps hearing Core while it asks for the next empty. It heard nothing from Core for 2 s at each such landing
- A CLEAR or PUSH that reaches Core after the bin was loaded again is refused, saying what the bin now holds. It cleared or sent the new load
- A window offers PUSH on its next bin as soon as a robot has lifted the last one, not when that one is delivered
- The loader and unloader pages say lines, part and bin, and name the place the empty goes to. They said cells, payload and carrier, and "the supermarket" wherever it went
- A refill that waits for a robot follows the bin it picked when that bin is moved, and picks another when it has lost it. It waited at the empty spot, with the part in the market, until another bin landed there or someone cancelled it
- QUALITY HOLD on a bin someone has already moved away is refused at a line with a light curtain, as at any other line. It put the bin on hold where it stood
- When the fleet refuses one robot of a swap and it is sent later, that robot no longer waits at the line for a RELEASE over work its partner has already done
- A move whose bin has left its spot waits for a bin to stand there. Its robot could be sent to the empty spot
- A bin left on a robot by an order that ended is no longer marked lost now and then, for up to five minutes, before its robot takes it home
- Core's bins page says a bin "needs a count", and why, where it said "counts refused". It says so only of a bin that stands on a spot, and no longer of one that was lost and brought back
- RELEASE FULL declares the full pack at a position a changeover leaves alone, and is offered by the rule the bin on the line is counted under, also where the two styles pack by different rules
- The station's card says why a changeover stopped at a position, and where Retry and Skip are
- PULL PARTS takes its parts off the bin they came from when the station had not bound that bin. The parts were counted at the line and on the bin
- A cutover is refused when a side left out of the changeover has since been filled with the old style's parts. That side's swap is then ordered; a forced cutover goes past it and records it
- Skip and Retry pressed together no longer leave an order at a skipped position
- The Changeover page offers no Retry on the Sequential side that waits for its partner, and says what it waits for
- A RELEASE that waits for both robots of a swap says its reason once
- After a station has been cut off from Core, the last count of a bin wins wherever it was made, and only the parts used after it come off. An older count could win, and parts used before a count came off it again
- A count pressed at the line before someone counted the bin at Core is refused, with Core's number and time
- A COUNT followed by CLEAR, UNLOAD, PUSH, REPLACE PARTIAL or BIN OFF HOME before Core has answered is no longer lost: the bin is cleared, booked out or sent on at the counted number
- A LOAD can be pressed right after a CLEAR of the same bin, and Core does it after the CLEAR. It was refused, to wait for the bin's trip out
- Parts used from a bin before a CLEAR, a LOAD or BIN OFF HOME no longer come off the bin after it when they reach Core late. An emptied bin could read below zero
- A request at a loader that Core reads late does not bring a second bin for one ordered since, and says so
- A station that restarts while Core is away shows its bins and its catalog at once, with the time they are from, and its buttons work as they do when Core goes quiet: a press is sent, and waits for Core. It said "COULD NOT LOOK" and refused most of them. Right after this upgrade it has nothing kept yet, so a station whose first start on it comes while Core is away works this way once Core has answered
- A bin sent out of quality hold goes back on hold, under the same name and time, if its order ends before a robot lifts it
- VERIFY GOOD works at a spot of a containment group
- A recall shows each bin that waits for Core or was refused, and why
- After UNLOAD, or PARTIAL OFF · EMPTY ON, at a held partial the tile names that button while it waits for Core
- The Stations page shows a station's clock as the station measured it against Core's, without the time its message waited
- A button that cannot reach Core says why in the same words everywhere: "Core has not answered" when it ends by itself, "Core must be updated" when someone has to act
- START after a restart no longer refuses an Index Swap for want of bin types; it says that Core has not answered
- A restarted station checks node names in its settings against the last list Core sent, before Core has answered
- A station no longer says "Core has not answered" for up to a minute after Core has just sent it its bins, most often after a restart
- A LOAD, CLEAR, COUNT, PUSH or BIN OFF HOME is made on the bin its button was opened on. If that bin has gone, or has been loaded or emptied since, the press is refused and nothing is written. It could land on a bin nobody had looked at
- A page left open through the upgrade says to refresh when one of these is pressed
- A count refused because the bin was loaded again is no longer written on the new load
- REQUEST FULL works at an unloader's second window while the first window's full is still being unloaded. Where it cannot, it says which window is taken and by what
- A RELEASE that waits for Core is shown as a notice, not an error
- An unloader no longer says "Request sent" when nothing was sent
- A station restarted while the last parts of a changeover run out still counts them off the old bin, and still checks the PLC's part for the two minutes after the cutover
- A line that stopped, and whose station restarted meanwhile, gets bins again at its first part; it no longer waits for someone to press RESTART
- A spare left on a keep-staged spot no line keeps any more is taken home even when the station restarts first, however long ago the line left it
- After a restart the station strip no longer calls an ordinary run-out a stopped station: it keeps the deepest run-out it has seen
- A process's page keeps saying why a loader Core gave this station was not taken, after a restart and after changes to other loaders
- A station set up by hand with its uid and no login key keeps the key it makes, so a restart no longer signs everyone out
- Core takes a station's messages as fast after months as on the first day. Each page took longer every day, and every station's messages waited behind it
- The inventory page no longer slows with each old disagreement between a seat and Core
- A station writes less to its card for what Core only confirms
- An order that confirms itself is confirmed though its station restarted just as Core was telling it of the delivery, and the station asks Core then to put right a position that does not hold the delivered bin. Before, the order waited for Core's sweep and the delivery never asked
- A station keeps the times Core last confirmed its copies in one write every five minutes, where it made seven
- Developers: the readings history and all that shipped it are gone from the station (Edge v83). A station upgraded in one step from before v0.24.0 does not send Core the readings it still lacked. Core still takes a history page from an older station
- REQUEST EMPTY can be pressed at each window of a loader, one bin a window, and is offered at the window that is free; where it cannot, it says which window is taken and by what
- A bin a person moves off the line onto the spot where its waiting order was to set it down is the one that order goes on with, and it goes home if the order is cancelled. The order forgot it, and the bin stayed there
- A button of quality containment, SEND BACK, UNHOLD or a REQUEST at a loader is made on what its screen showed. If the bin or the orders have changed since, it is refused and nothing is done
- A line's request that Core refuses says so on the tile, with the reason. It said nothing
- After Core refuses a RELEASE the line shows the count it had, less the parts used since. It read 0 with the bin still there
- A RELEASE that waits for Core, one that Core refused, a START refused after its tap and a CANCEL SEND BACK are said on the tile, not in the panel alone
- REPLACE PARTIAL and BRING PARTIAL HOME wait under their own names
- On a station screen with lines and an unloader, a tap on the unloader's open window opens its panel, so REQUEST FULL can be pressed there
- Clear Bin on a Production page opened before an upgrade says to refresh the page. It did nothing
- A press Core could not carry out because its database did not answer says so and what it could not read or write, and to press again. It was told as a refusal ("no bin at node", "node not found") or as nothing needed
- A START or a CANCEL of a changeover whose orders Core could not end says so. It was told they were cancelled
- A refused count, load, clear or push names the bin by its label, not by its number. Where Core has the bin somewhere else, on a robot, or does not know where it is, the refusal says so, and that a bin that is there is moved on Core's page first. It said only that the bin was not there
- A home's clear pressed while Core still reads what waited says only "Full recorded", and its robot goes as soon as Core has read it
- One row of a station's log that Core cannot process no longer stops that station's counts at Core: the row is set aside with the reason and the rest counts. What the row counted is on no bin until the bin is next loaded or counted
- The Core Health strip names each station with log rows set aside in the last 24 hours, and each whose counts wait at a row, with since when and why. Three rows set aside, or a station that waits, turns the verdict to degraded
- A station no longer rebuilds its database file by itself, which held every tap and stroke while it ran. The freed space is used again
- A LOAD, a CLEAR, a PUSH or a count pressed at a station while Core is away is kept in the station's log beside the strokes before and after it, and Core does it at that place when it reads the log: a LOAD of 60 with five strokes after it leaves 55. It is done once, however often it is sent
- The tile names every button that waits for Core at a position, in the order they were pressed, each with its time. One that was not done says when it was pressed and on which bin
- When Core answers after an outage that a bin stays where it is, the tile says why until the next press there. It went blank
- A press Core could not do is tried three times, about a minute apart, or for about 15 minutes where Core's database was away, and then says so. It holds up the later presses at its own window and on its own bin, and no other. The Core Health strip counts the ones Core gave up in the last 24 hours, with the rows of the log set aside
- A robot does not take a loaded bin out of a loader's window while a press on that bin still waits. For a LOAD it waits however long the station is away; for any other press, three minutes. The order says which, and the Stations page counts the presses that no longer hold a robot
- A LOAD or a count pressed at a station before somebody counted the bin at Core is refused and says so, with the count; a CLEAR is done, and /inventory names the bin with both numbers
- A count sent from the line is compared with what the bin held when it was pressed, not with what Core had counted since
- Clearing a bin sends CMS the same count that the ledger and the answer give
- A receipt is written in one step: an order can no longer be left confirmed with no completion time
- A home clear that Core was restarted in the middle of shows on the station's board as soon as Core goes on with it
- The journal says once, not on every poll, that a counter cannot be read, and says it for station counters and for a PLC that is away too
- A line whose running style is cleared stops counting, and counts what it missed, once, under the style it is given next
- A new process on a tag another counter already reads is refused when it is made, not at its first "Mark as running"
- A counter cleared and given the same tag again, or a process made again on a deleted one's tag, starts from its first read instead of counting everything since
- A count that comes back from Core no longer holds up the line's strokes while the station reads through its whole log for it
- The installers convert the database before they start the new Core or station, and print how long each step took. FAILED now says that the program did not start, not that a long conversion was still running
- No step of the database's conversion is cut off after 30 seconds any more
- An update that is tried again keeps the backup from before its first try
- A station's log goes on after Core was put back from a backup or given a new database. It stopped for good at the first row the station no longer had. Core Health names in red the rows that never came, and asks for that line's bins to be counted
- One damaged row at the start of a station's log no longer stops the rows after it
- After a station restarts, a press it cannot read no longer hides the others that wait for Core
- Strokes are counted at the next read when the station could not read its own database while it counted them. They were lost
- A counter whose strokes cannot be counted shows on the station's strip as one that cannot be read does, with why
- A RELEASE that waits reads "Released" on the tile, with when it was pressed and what it waits for: Core, another robot or the light curtain. It read "Tap to release", and a second tap changed the first answer; now the first stands
- At a light curtain a RELEASE already pressed says that the robot goes by itself when the curtain is clear
- A time on a tile that is not today's has its day before it
- When Core cannot read its database for a moment, an order waits and is tried again, a new one too, and says so: "Core's database did not answer. Core tries again by itself." It could end, or one robot of a swap could go without the other
- A Recover of a bin that a robot carries waits, too, when Core's database does not answer, and goes by itself. It ended, and had to be pressed again
- When one robot of a swap ends its trip early, the other is stopped even if Core's database did not answer at that moment
- A CANCEL that Core could not write is no longer answered as done: the station asks again, and Core's Orders page says that the order is not cancelled
- Core ends a database session that has stood idle in the middle of its work for 10 seconds, so a request that hangs keeps no count or bin locked
- A bin whose LOAD waits for Core is drawn with what was loaded, and its panel no longer offers that LOAD again
- A refused REQUEST at a loader leaves the tile when a bin lands there
- The automatic reorder asks for nothing at a position that Core has made a loader's window
- A line's counter cannot be changed to a tag that a station counter reads, on the same PLC either. The two would count the same strokes
- A cell with two lines on one PLC shows the line that runs. It could show "no data" for one that never ran

## v0.24.2 — 2026-12-16

Deploy: no migration. Core first, then the Edges, in any order. The Edges are unchanged: nothing has to be stopped or shipped first, and each installer restarts its own side.

- Parts a line makes after its bin is picked up and before the next one is set down now come off the bin that left, which can go below zero; they were on no bin. It stops when the next bin is set down, when the old bin is set down at another claimed position, loaded, cleared or counted, or after one pack of the part; after that the parts are on no bin, as before. Inventory's Parts with no bin shows only those

## v0.24.1 — 2026-12-16

Deploy: no migration. Core only; the Edges are unchanged and need no install.

- A part change whose routing names a loader's group no longer waits for good when the old bin's home and every buffer are full: Core takes the new part's bin out of a buffer, so the old bin has that spot to go to. It did this only when the routing named one of the loader's spots, and stopped for lines moved to the loader's group since v0.21.0
- A part change already waiting for a spot picks its bin again each time Core looks, so one that reaches a buffer later sets it going; nobody has to cancel it and start it over

## v0.24.0 — 2026-12-16

Deploy: Edge v66–v74, Core v199–v217. Stop every Edge of the plant first, then install Core, then each Edge: the steps below. Nothing below the floor (Core v0.19.0, Edge v0.24.0, this release, the first whose Edge writes the station log) is refused on the wire; Core Health and /edges name it, and this Core no longer takes the old count stream, so an Edge below the floor counts nothing at it. Core v199 adds Core's record of every bin set down at or taken off a position a station claims, and writes one row for each bin standing at one; Core v200 adds the tables where Core keeps the rows of a station's log it could not store and where it closed a station's log era, and each station's log on the Stations registry; Core v201 keeps each station's highest placement stamp its heartbeats named, and the eras of a station's log Core left without closing them, with the row it applied in each; Core v202 copies the last 90 days of PLC counts and applied bin counts into Core's copy of each station's log, as its history; Core v203 adds the tables where Core keeps its verdict on each row of a station's log that moves a bin, each count declared for a bin, and the corrections it built for a station's positions, none sent, and counts the heartbeat answers per station; Core v204 records, on each Edge's report of a process, the nodes Core refused it because another Edge holds them, and marks the side of a bin's placement whose node several Edges claim (a double claim made before this release) as several rather than no Edge, including the rows Core v199 wrote; Core v205 keeps one position correction per disagreement (the bin the position holds and the bin Core holds there), moved forward by its later counts, with when it was sent, and folds the corrections Core v203 kept into one per disagreement; Core v206 adds four read indexes (a station's verdicts by position, a bin's history newest first, and the rows of a station's log saying whether it hears Core), drops the ledger's old (bin, time) index the new one leads with, and keys the corrections Core keeps for a station on the unsent ones, so a count Core makes after one was sent is kept to send; it changes no row (`migrate down 206` keeps the newest of the corrections that then share a log row). Core v207 adds, on each verdict, the bin's count at Core after a row Core counted from the station's log, and an index on each station's cutover row, and changes no row. Core v208 corrects the database's description of when a bin's lift time is cleared, and changes no row. Core v209 adds, on each order, the row of the station's log its count stands at (a Material page move's), and changes no row. Core v210 records, for each era of a station's log Core closes, the era the close moved the station into and the last count declared before it, and adds the table of the first counts of a station's counters after a close; it changes no row. Core v211 drops what the old count stream left that nothing reads: the PLC ticks Core projected from it (`cell_part_events`, with its monthly partitions), the daily roll-up of applied bin counts (`bin_uop_delta_daily`), and the four tick-lag columns on the Stations registry; `migrate down 211` brings them back empty. Core v212 drops the two columns where a bin's lift time and the position it was lifted from were kept, which nothing reads since a lift no longer starts a bin's generation; `migrate down 212` brings them back empty. Core v213 records each bin's count at the upgrade as a count declared for it, for every bin that has none, and changes no count; `migrate down 213` deletes exactly those. Core v214 tidies node groups: the ASRS switch and the keys nothing reads go, every node standing directly in a group takes depth 1, a lane's own depth goes; every change is recorded in the audit log, and `migrate down 214` puts it back. Core v215 adds two rules on a node's depth and refuses to install, naming the nodes, where a node in a group or lane has no depth or two slots of a lane share one (neither plant had either after v214); `migrate down 215` drops them. Core v216 adds an index on the verdicts the doubtful list starts from (the catch-ups), and changes no row; `migrate down 216` drops it. Core v217 adds an index on each bin's verdicts by the stay they belong to, so a bin's count reads only what came after its last count, and changes no row; `migrate down 217` drops it. Edge v66 marks the positions an Edge keeps only because a style's claim names them (a press's back position no screen shows); Edge v67 keeps the bin a produce RELEASE shipped on its position until the robot lifts it; Edge v68 gives each position a told stamp, the newest bin move Core has told the Edge of at its node; Edge v69 adds the Edge's log (station_log), empty; Edge v70 moves the bin a produce RELEASE shipped from its column to the Edge's log, writing a RELEASE row for each position holding one; Edge v71 copies the counter readings the Edge keeps (its last 14 days) into the log's readings history, starts its stream above the newest of them, and records on each counter's reporting point the log row of its newest reading that counted parts; Edge v72 is the cutover: for an Edge that sent bin counts it writes one cutover row in its log carrying, for each bin, its latest generation's last sequence number and running total (an Edge that never sent one writes none), marks every unsent bin count in its outbox sent, and drops every open CATID hold with one hold-dropped log row per position and part (reason "upgrade"); from that row Core counts the Edge's strokes from its log; Edge v73 drops the old count stream's tables (the counter snapshots, the tick feed's cursor and the CATID holds) and the four columns where a position recorded its last release, which nothing reads; Edge v74 drops the three columns where a position kept the last count Core fenced on the old count stream, which nothing reads since a count Core states at a station on the log names its row (`migrate down 74` brings them back at their defaults). Rollback: the pair together from step 7's dump, as below (rehearsed); or, keeping what Core recorded after the dump (not rehearsed), in this order, since a Core taken back first takes no more of the Edges' logs and the Edges' own down steps then drop what Core never applied: with the line idle, stop each Edge once its `/status` `station_log` shows `behind` 0; with every Edge stopped, on Core `migrate down 217`, `migrate down 216`, `migrate down 215`, `migrate down 214`, `migrate down 213`, `migrate down 212`, `migrate down 211`, `migrate down 210`, `migrate down 209`, `migrate down 208`, `migrate down 207`, `migrate down 206`, `migrate down 205`, `migrate down 204`, `migrate down 203`, `migrate down 202`, `migrate down 201`, `migrate down 200` then `migrate down 199` with the new binary, and start the previous Core; then on each Edge `migrate down 74`, `migrate down 73`, `migrate down 72`, `migrate down 71`, `migrate down 70`, `migrate down 69`, `migrate down 68`, `migrate down 67` then `migrate down 66` with the new binary, and start the previous Edge; the history Core v202 copied goes with its down step, Core's record, its copy of the stations' logs and its verdicts go with their tables, the refusals and the several marks with their columns, and the Edge's log with its table (`migrate down 71` deletes the readings history and the reporting points' newest-reading columns and nothing else; `migrate down 73` puts the three tables back empty and the four columns at their defaults, so `migrate down 72` reopens no hold, and it keeps the log's rows and the outbox's marks, so an Edge taken back below it is recounted by hand). The previous Edge binary reads those positions as positions on no screen, as it reads the ones a changeover START makes, and a released bin's position as empty, as its own RELEASE leaves it.

**The deploy, at each plant** (rehearsed on copies of two plants' databases, the line idle and running). Steps 1 to 6 and 8 to 9 at every Edge; step 7 once.

0. The day before: both installers on this release.
1. On the Edge's box: `sudo touch /run/shingo-deploy-in-progress`, so the stop posts no "STOPPED (manual)" to Teams (the installer removes it).
2. If you can, let the line stand idle for 5 s.
3. The Edge's `/status` reads `outbox_depth` 0, `dead_letters` 0 and `production_ticks_pending` 0: wait for all three, since a count still on its way when Core is upgraded can be refused. Dead letters: stop and look.
4. `sudo systemctl stop shingo-edge`, then `systemctl is-active shingo-edge` prints `inactive`. A stop that runs the full 90 s and prints `failed` means the Edge had lost the broker: go on; the upgrade carries what it had not sent.
5. With nothing writing it, read the Edge's database and keep the output in the deploy log (no row, or only `inventory.bin_uop_delta`; the tick cursor; 0, or the last pass; every bin's last count sequence):

   ```
   sudo sqlite3 /var/lib/shingo-edge/shingoedge.db <<'SQL'
   SELECT msg_type, count(*) FROM outbox WHERE sent_at IS NULL GROUP BY msg_type;
   SELECT COALESCE((SELECT last_id FROM production_tick_cursor WHERE id = 1), 0);
   SELECT count(*) FROM counter_snapshots
    WHERE id > COALESCE((SELECT last_id FROM production_tick_cursor WHERE id = 1), 0)
      AND delta > 0 AND style_id <> 0;
   SELECT s.scope_key, s.epoch, s.next_seq, s.net FROM inventory_delta_seq s
    WHERE s.scope_kind = 'bin'
      AND s.epoch = (SELECT max(t.epoch) FROM inventory_delta_seq t
                      WHERE t.scope_kind = 'bin' AND t.scope_key = s.scope_key);
   SQL
   ```

6. On Core, for the station (`$1`): `SELECT scope_key, epoch, last_seq, applied_net FROM inventory_delta_dedup WHERE station_uid = $1 AND scope_kind = 'bin';` matches step 5's last result, and `SELECT max(edge_snapshot_id) FROM cell_part_events WHERE station_uid = $1;` is at or above the tick cursor step 5 printed. Keep both in the deploy log.
7. With every Edge stopped, take a dump of Core's database (`pg_dump -Fc`, the database `shingocore.yaml` names), then `sudo bash install-core.sh`; it backs up Core's configuration only, and the rollback restores this dump. Its migrations run at its start.
8. `sudo bash install-edge.sh`. It backs up the Edge's database and configuration to `/var/backups/shingo-edge/shingo-pre-install-<time>.tar.gz`, starts the new build, and the Edge's migrations write its cutover row before it sends anything.
9. After the start: the Edge's `/status` shows `station_log` `state` going from `starting` to `shipping`, with `outbox_depth` 0. On Core, `SELECT schema_version, log_era FROM edge_registry WHERE station_uid = $1;` shows this release's schema and a log era (NULL on the first heartbeat only), and `SELECT era, id, applied_at FROM station_log WHERE station_uid = $1 AND kind = 'cutover';` returns one row at an upgraded plant, none at a new one. The board shows the new build; Inventory's doubtful list names any bin the restart's catch-up left in doubt.

A new plant runs steps 7 to 9 only.

While the Edge is down (about a minute and a half from step 4 to `shipping` in the rehearsal) the board shows "Not answering · data from <time>" and takes no requests, RELEASEs or counts, and it reloads onto the new build when the Edge answers. The PLC keeps counting, and the first read after the start counts the whole stretch.

**Rollback, the pair together** (rehearsed once): stop every Edge, then Core; drop and create Core's database and `pg_restore` step 7's dump into it; put each Edge's database back from step 8's backup, removing first what a stop that was killed can leave beside it (`sudo rm -f /var/lib/shingo-edge/shingoedge.db-wal /var/lib/shingo-edge/shingoedge.db-shm`, then `sudo tar xzf /var/backups/shingo-edge/shingo-pre-install-<time>.tar.gz -C /`); then install the release the plant ran before on both, Core first (`--tag`). Core comes back as it was at the dump: the PLC counts it took after the dump are gone, and each bin's count is put right by its next count. Never roll Core back alone. If Core is held on the old version past the Edge's 14-day keep, the Edge's log will show a gap on /status and needs a hand cleanup.

**Restoring one Edge from a backup** (the swaps made since the backup are stranded): load the saved Edge database and start the Edge; in Core, cancel that station's open orders; count the bins at that station's spots.

- Core counts every bin from the Edge's log (Edge v72); bin counts and ticks stop
- The Bins page shows a dash, not a count, for every bin with no part; a bin released empty showed the strokes made before the robot took it, as a count below zero. The count Core keeps for it is not changed
- Core's and the Edge's pages, screens and messages say bin where they said cart: "Waiting for the bins in front of … in lane … to leave", "Not cancelled: its bin was set down at …", "Full bins out", "New bin on its way", "Most held off the bin". A two-stage unloader's screens, and a loader home's clear, still say cart for the carrier a bin is taken off or put on
- A stroke's time on a bin's timeline is closer to the stroke, by up to 5 s
- A bin with no count declared at Core gets no count correction from it: its position keeps its own count until a person counts the bin. Core v213 declares every bin's count at the upgrade, and every bin made since starts declared at 0 when it is created, so Core puts the Edge right for a new bin too
- In poll mode (the sims, or a site set to `mode: poll`), a WarLink outage now stops counting as in stream mode: the PLC shows Disconnected and each counter unreadable on the station health strip, and the first read after it is a catch-up
- A counter jump with no outage counts as plain strokes, not as a catch-up
- Developers: the Edge's release-empty route requires `partial_count` and answers 400 without it (every page sends one); the release that declared no count (`ReleaseNodeEmpty`) is gone
- After a counter could not be read (WarLink down, a restart), the parts read late go on the one bin that came to the position while it was not read, less what the bin that left lost by its release: 400 left in the old bin, released empty, and 1,000 read late, the new bin takes 600; 300 read late, it takes none. The old bin's count is never changed, and what its release took off is taken from the parts read late whichever bin gets the rest; a count a person typed or a clear on the Material page ends the old bin as a release does. Only a bin a robot brought takes the rest: a bin made at the position or set there by hand keeps its count. Where Core cannot tell which bin the parts were on (more than one bin came, a bin of another part, a bin made or set there by hand, the bin left with none coming, or the Edge kept no stamp from before), the rest goes on no bin, and Inventory's Lines table counts it in the spot's Parts with no bin while no bin stands there
- Inventory's doubtful list names the bins a counter that was not read leaves in doubt: the bin the late parts went on ("1,000 parts read late put on this bin"), the bin that left while the counter was not read, where no person confirmed its count ("left before 1,000 parts were read late"), and every bin at the position when the parts went on no bin ("600 parts read late put on no bin", the parts the bin that left did not take). A bin a person cleared or typed a count for is not listed, and where a person confirmed the bin that left, neither bin is
- A bin leaves the doubtful list at its own next count, clear, load or release. A release at the station's own number ends the listing too, though that number may still be off
- A stroke on a bin whose lift Core learned from the seat repair counts on that bin, where it was flagged
- Developers: a catch-up's draw carries the seat's bin and count from when the counter stopped being read (`cart_before`, `count_before`); the discrepancy list (`/api/audit/discrepancies`) no longer counts as missing the parts a split took as used, and each split is a `catch_up_absorbed` row on the old bin's ledger, naming where the rest went
- A counter's stop ends at the first read after it, even one that moved nothing, so the first stroke after an idle restart is no longer a catch-up; the Edge's log keeps one 0-part reading per stop per counter
- A replaced Edge started fresh under its station's uid counts at Core from its log's start, its RELEASE, Material page and count door counts at their rows, where Core counted none of its strokes
- A move within a lane is sent like any pull: it waits at the lane's spot, goes in its turn (priority, then the oldest call, among the robots that can reach their bin), and keeps the lane from its lift until it sets the bin down or ends; it no longer waits on a pull at the spot for good, in a group of one lane or several
- A waiting empty pull moves to the lane's front bin only when that bin is the height the empty finders would pick
- A held pair RELEASE says what happens: "its robot goes to its wait and drives in by itself"; its chip reads "Release:", where it read "Release error:"
- An order's wait says what it waits for: a lane another order is using, an empty bin or tops & bottoms where it named the part, the bins in front of a buried bin where it said "Waiting for a slot" (its Orders page chip now reads "Rearranging storage"); a bin behind bins other orders are collecting reads "Waiting for the bins in front of … in lane … to leave" where no dig is planned, where it said "Rearranging lane …"
- Saving a group's layout as one lane while the group has several bin types says to set the group to one bin type first
- Adding a lane beside a lane or beside separate spots no longer asks for a bin type or refuses
- v215's install refusal no longer says "on the release before"
- Developers: the release plan's unread wake label is gone; a re-evaluated leg is covered only at its intent's purpose; the census of raw claim writers names each writer
- When a station claims a node a bin already stands at (a style's claim, or a position on a screen), Core records the bin there, and a position the save makes there asks Core after Core has the claim, so it counts the bin's strokes at Core too: Core's count follows the line's for that bin, where it stayed at the count it had
- A line's positions saved on a screen, on no screen or by a loader screen reach Core's copy of the line's claims within a quarter second of the save, where they took up to five minutes
- Developers: Core drops the tables the old count stream fed and nothing reads (the PLC tick projection, the daily roll-up of bin counts) and the Stations registry's tick-lag columns (Core v211)
- Developers: a robot's lift no longer starts a bin's generation (a load, a clear or a claim does), and a produce release's count reaching Core after the lift is at the bin's generation; Core drops the lift's time and position columns (Core v212)
- The Edge keeps no held strokes: Charge, Write off and the held lists are gone
- Developers: the Edge drops the old count stream's tables, the counter snapshots, the tick feed's cursor and the CATID holds, and a position's record of its last release (Edge v73); `migrate down 73` puts them back empty
- The Edge's Logs page shows the station log's road to Core: reaching Core or not, the era, the row Core holds it through and how far behind, and "counts are not reaching Core" with why when none does
- Developers: the Edge reads its counted reads from its log, the 14 days before the upgrade included (CATID health's parts on a wrong part, the last count the slot watch and repoint read, a style delete's snapshot count, and the pending counts on /status and the heartbeat); the heartbeat carries no pending counts until Core's first answer of a run
- Developers: the record's last count (the CATID slot item's "strokes since", the Counting block) and the wrong-part item's relight at start read from each counter's newest counted reading, which the counted poll records on its reporting point in the statement it already writes; a process that never counted reads no log, and a counter re-pointed to another tag or process no longer answers for its counts from before until it counts again
- Developers: on upgrade the Edge copies its last 14 days of counter snapshots into its log as a readings history (Edge v71) and sends Core, once, every one its tick feed would have sent, newest first, a page for each row it writes or heartbeat answered, behind the live counts, so a tick published and never consumed still reaches Core, which keeps the ones it holds; `migrate down 71` removes exactly them
- An Edge that no longer holds the row Core wants next in an older era Core holds open says "counts are not reaching Core" on its Logs page and /status, naming the era, where it read shipping
- An Edge upgraded before its Core, whose log's first rows aged out before Core took the log, starts the log again at the oldest row it holds, where it stuck with "counts are not reaching Core"
- While the PLC runs another style's part, its strokes no longer count down a bin at a position the running style uses for a different part: they count on no bin, recorded under the PLC's part as wrong part; a position both styles use for the same part counts as before
- The Processes page's wrong-part item stays up, with its changeover offer, through a part-identity read that fails or reads no part, until the PLC reads the running style's part again or the changeover lands
- A Core started on a database whose placement stamps are behind a station's (a backup restored apart from the rest) moves them above every stamp a station's heartbeat named before its first move, where a bin moved before that station's first heartbeat could be refused at its position as stale
- Core's Stations page shows, under a station's applied row, how many of its counts Core placed on the station's word (the position's last bin move was newer than any Core holds, as after Core is restored from a backup) and how many the count rule, run again at Core, disagreed with; neither changes a count
- Core's Stations page says under a station's status when the station's own log says Core's answers stopped reaching it: "not hearing Core since Dec 08 14:02", the last answer it had, until it hears Core again
- Core's Stations page says under a station's applied row how many rows of its log Core could not store, in any era Core holds ("3 rows set aside"; what they carried counts on no bin), linking to the Rows set aside list below the table: station, era, row, kind and reason, the newest 50 a station has
- Core's Stations page opens on its table: the paragraphs under its title (what a station's name and uid are, an unclaimed Edge, and not naming a box that replaces a station) are now the wiki's Core/Stations page, and a Core with no station reads "No stations are enrolled yet."
- A bin retired on Core's Bins page that stood at a node a station claims says, once retired, where it is and to take it away: "Bin is at LINE1-IN. Remove it from the floor before the next delivery." Core reads that node empty from then on. The Actions tab's Retire Bin button retires as the status Retire does, redrawing the bin in place where it reloaded the page; a retire there is now in the bin's audit trail and reaches other open pages at once, as every other retire did
- After Core is restored from a backup, count every bin at the lines: Inventory does not list the spots where the station and Core hold different bins
- After a Pi restore, count that station's bins; parts made while it was down are not counted until then. Core keeps what it counted from the rows the restored Pi lost, and the first count of each of the station's counters after the restore is flagged and counts nothing at Core; Inventory's doubtful list names each bin the restore touched as "station restored" until a person counts it, and Core's Stations page names each era of a station's log Core closed under its era: "era 1 closed before row 12, Dec 08 14:05". A Pi restored from a backup taken before this upgrade writes its cutover row again; Core keeps the first, and the second's carry moves no bin's count
- Core's cycle time reads a stroke on a station's log at the time of the reading that made it, on the Edge's clock, where it read when Core applied the page: two strokes in one page keep their gap, and a page sent after an outage puts its strokes over the outage; the consumption rates and sourcing still read when Core applied it
- Developers: a produce RELEASE's ingest names the row of the station's log its count was read at (`log_era`, `log_id`, the row that closed the seat), and Core anchors the counts the ingest declares there instead of at its own applied row; an older Edge's ingest names none and keeps Core's anchor
- A count typed at the Material page's RELEASE is a person's count, as Record Count's: the position shows it at once (it showed when Core claimed the bin), its held parts are dropped and its stop lifted, and the count's row names who typed it; a position holding no bin takes nothing
- Developers: where Core counts a station from its log, it takes a count typed at the Material page's RELEASE from the station's log at the row it was typed, whatever becomes of the move (refused, or cancelled before its claim, it was lost at Core); the claim of a count already taken there writes no second one
- Developers: a RELEASE or a Record Count that names a row of the station's log stands at that row only where Core counts the station from its log there (above its cutover row, or a station born on the log) and, for a RELEASE, the row names the bin; elsewhere the RELEASE starts a new count generation and the count is taken as stated with the station's stream fence, as before the log
- Developers: the Material page's RELEASE writes the count its move carries as a count row of the station's log, in the transaction that creates the move, and the move names that row (`log_era`, `log_id`); Core keeps the row on the order (Core v209) for the bin claim, which claims as before until the flip
- Developers: Core builds the corrections it would send a station's positions (which bin is there; that bin's count as of a row of the station's log), only for the bin still at the position, and lists rather than holds one where a station has more than one position on the node; none is sent
- Developers: Core keeps one correction per position that disagrees with Core about which bin is there, moving it forward with each count that disagrees the same way, until a count there agrees or a person counts there; it reads the corrections due to send and marks one sent, so a disagreement goes to the station once; none is sent yet
- Developers: a count correction Core has not sent moves to Core's later count of that bin; one sent stays, and the later count is a new one, at the same row of the station's log too
- The per-bin timeline reads one page of a bin's history, where it sorted the whole history for each page
- Developers: Core records each count declared for a bin with where it stands in a station's log (the RELEASE's row, the count's row, or Core's applied row for a count made at Core), and folds a bin's count from the latest of them and the verdicts after it; the fold is computed beside the live count and replaces nothing
- Developers: Core judges each count a station's log carries against the bins it set down at and took off the count's position, by stamp and log row, never by a clock, and stores the verdict once per row (station_log_verdicts); a count waiting on its bin's lift settles on the position's next bin word, or flagged at the third heartbeat answer; nothing counts from the verdicts and no page shows them
- Developers: Core's daily pass, after the station log's 90-day purge, purges its verdicts, the corrections it built and the counts declared for bins past 90 days, keeping every verdict a bin's folded count adds and every count declared in a bin's latest stay, so no bin folds differently after it
- One node, one Edge, at Core: an Edge's claim, position or paired node at a node another Edge holds, by a claim or a position, is refused by Core and the rest of its report is kept, so an older Edge, or two Edges saving at once, can no longer make a double claim, and two Edges no longer share a position; Core's Edges page flags the refused node on that Edge's row with the Edge that holds it, and once that Edge lets go of the node the refused Edge's claims are taken with no step at it. A node two Edges named before this, two shared positions included, is kept and flagged on both Edges' rows. Node groups stay shared
- The Edge's Processes page says so under a flow Core did not take: "Core has not taken this flow: N is claimed by Line A. A node may be claimed by one station only: pick another node, or remove the claim on Line A first."; Settings' Positions box marks such a position "not taken by Core: claimed by Line A". An Edge older than this release shows neither
- A free position Core did not take is drawn as refused in the Processes page's picture once shown: "not taken by Core:" on its card and "claimed by Line A" in red, Settings' words
- A hand move on Core's Bins page tells the position the bin actually left, where a bin moved since the page was read told the position the page showed
- Inventory's doubtful bins sit behind one chip, "N doubtful", which opens a short list (Bin, Spot, Reason, Reads / Pack), each row linking to its bin, in place of a line of text
- Inventory's doubtful list also names a bin whose count Core folds far below zero or over its range (marks at 20% of its pack each, `display.far_below_zero_pct` and `display.over_range_pct`, shown on the Reads / Pack ⓘ), and a bin a station holds at a position where Core retired it, holds no bin, or holds another bin, each linking to that bin; the page says bin throughout, never cart
- Inventory's doubtful list also names a bin with parts Core could not place since the bin's last count ("19 parts not placed"), until the bin is counted again: parts a station counted on the bin, or parts it counted on another bin at the position where Core held this one. An emptied bin is not named for this, so parts counted on a bin after PULL PARTS LINESIDE emptied it are on no list
- Inventory's doubtful list also names a bin whose two counts at Core differ, the one Core keeps and the one its last count and the parts since come to ("reads 480, but its last count and the parts since come to 500"), until its next count, clear, load or release; Core corrects neither
- Inventory no longer slows to many seconds as the station logs build up: it reads only the parts counted since each bin's last count, where it read every one kept. With 4 million, about 90 days' worth, its read took about 10 seconds and takes 0.3 to 1.3
- Inventory's Lines table no longer shows a line by default for a bin on its way: a line shows by default when it is past its reorder point, has a doubtful bin, or has parts with no bin
- Inventory's Lines table shows a spot drawing parts with no bin there and no bin of any part on its way, with those parts in its new Parts with no bin column, counted since a bin last came to or left the spot, and the spot named beside the line, linked to its node; a swap's or a changeover's gap, a bin on its way, never shows there
- A hand move on Core's Bins page that another move beat twice says where the bin is now and to try again ("bin 12 was not moved: another move took it to Rack 3 first; try again"), or that it was retired or deleted, where it said the bin was already at the destination
- Core's Stations page shows each station's log as of its last heartbeat: its era at Core, the row Core has applied and the rows behind; a station whose log Core has never held reads "old stream", one whose last heartbeat named no log, as an Edge's does while it starts, reads "not in last heartbeat", and one still writing in an era Core closed says which; one writing in an era below Core's that Core holds open shows that era, the row Core applied there and the rows behind, as its rows arrive; Behind counts the rows of the station's own era, and an older era Core still holds open (after Core is restored from a backup) is named beneath it, with no count, since the heartbeat names no head there
- Developers: Core answers an Edge's log on the heartbeat ack (the capability, the station's era and the row Core has applied), closes the era when the Edge's log went back (the Edge's start rows against Core's copy) and names the next, and counts the acks a station's oldest unapplied row stood; an Edge that sends no log is on the old stream, its applied row untouched
- Developers: Core's heartbeat answer names each era of a station's log it holds open below its own, with the row it applied there (eras), and takes that era's pages from the next row: a Core restored to before it closed an era is sent that era's rows again, where its copy kept a hole, and an Edge writing in an era below Core's ships there, where every page was refused; stationlog.CountsSQL is which rows of Core's copy count
- Developers: Core takes a station's log pages (log.page) into its copy of the station's log, one page at a time above the row it has applied, and keeps a row it cannot store, with why, beside it (station_log_exceptions); nothing counts from them, no page shows them, and Core keeps them 90 days, but the rows a position's released bin is read from while it stands there
- Developers: Core copies each PLC count of an Edge on the old stream, and every bin count it applies, into its copy of the station's log as it applies them (the history eras), and the consumption rates, cycle time, the cells pages, the Overview's processes count and the delta-integrity panel's healed units read that copy, where they read the ledger and the PLC count table; their answers are the same, except that the processes count lets a process go 90 days after its last count, where it kept it until the month of that count was dropped, up to about 30 days later; a PLC count copied from the old stream counts only when it was read before the station's log started, so the cells pages count a tick once when its Edge starts sending its log; and a station sending its log pulses the cells pages and the heartbeat kiosk as Core stores each of its ticks, as a station on the old stream does, once a tick, though it also sends its ticks on the old stream
- An Edge whose log Core holds open in an era below Core's own (eras) sends it there, oldest era first, before its own era, and keeps those rows until Core holds them; an Edge writing in an era below Core's that Core holds open reads "shipping" on its status page, where it read that counts were not reaching Core
- Developers: the Edge sends its station log to Core (log.page) from the row Core's last heartbeat answer holds: nothing before Core's first answer naming the log, nothing to a Core that does not, and a restored Edge moves its rows into the era Core names; the heartbeat names the Edge's era, head and start rows. The Edge keeps each row until Core holds it and it is 14 days old (14 days with a Core that takes no log), but the row a position's released bin is read from while it stands there, and its /status says whether counts reach Core (station_log)
- Developers: Core records every bin set down at or taken off a position a station claims, with that station's place in its log, in the move's own transaction (bin_placements); no page shows it
- Developers: each row of Core's bins feed carries the stamp of its position's latest bin move (placed_seq), so every Edge watching a position with one is sent its bins copy once after the upgrade; an older Edge ignores the stamp
- A position holding the bin Core has there, but which missed a bin move Core made there (the bin lifted and set down again, both words lost), is asked about after two heartbeats as a position holding another bin is, and takes Core's count, where it went on counting from its own
- Developers: the Edge takes a higher generation of the bin a position holds from Core's bins copy, as it takes Core's epoch refresh, except while the copy shows a bin move the position missed
- Developers: a seat repair's landing carries the stamp of the placement that put the bin there, where it carried none, and the Edge binds it on an equal stamp too
- The Edge watches Core's bins at the positions it keeps only because a style's claim names them, and at the places of a line whose screens show none: a decision there read "not on the watch list", and a bin Core records there that the Edge does not was never asked about
- After an Edge restarts, a bin delivered as it went down, whose landing it lost, is recorded at its position on Core's first answer, where it waited two to three minutes for the Edge to compare its positions with Core's: the position read empty meanwhile, its swap waited, and a produce position could throw its set-aside parts away
- After an Edge restarts, the bins it decides from are current from Core's first answer, where for up to a minute they waited for the next heartbeat: its RELEASEs recorded no bin for the count, and its swap pairs were held as occupied
- Developers: a produce RELEASE keeps its bin on the Edge's seat, its count closed, until the lift; no page changes
- Developers: each Edge seat keeps a told stamp, the highest placement stamp of any bin word the Edge applied at its node (a landing, a lift, a Released, a seat repair's landing or leave), and the heartbeat's stamp names the highest; no page changes
- An Edge killed in the middle of a PLC count, or of a bin's landing, lift or Released at Core's word, keeps all of it or none of it, and the next read counts the strokes once: a kill between its writes could keep the count's reading without charging the position's bin, or bind a bin without its identity or a late landing's charge
- Developers: the Edge writes its log (station_log) in the transaction of what it records: each counted poll's reading and draws, each position's count, bind, leave and hold with who made it, each bin word's told stamp, each RELEASE with the pack its rule declared; 14 days of it at Springfield's rate measure about 380 MB
- A position whose bin is not the one Core records there is asked about after two heartbeats of Core's records, whatever bin Core records on each, where each change of Core's bin there started the wait again and a busy position could go unasked; an answered position is asked again, once, when Core's bin there changes
- A position just made where Core already has a bin asks Core and takes that bin with Core's count, at once for a changeover START's new position, and for a claim saved or a position put on a screen just after it reaches Core (about a quarter second after the save; Core's second heartbeat answer after it, if it was never sent), where it read empty until two heartbeats of Core's records had stood (five minutes on the sim): its strokes counted on no bin meanwhile, and the auto-reorder could order a swap for the full bin; a position made as the Edge starts asks on Core's first answer, and one whose ask ran out unanswered while Core was not answering asks again on Core's next answer
- A bin set down at a press position no screen shows but a style's claim names (a back position) is recorded there, where the Edge dropped the landing; the first changeover START plans that position from the start, where only the second did; the boards show what they showed
- When another line's screen gives up a position a press's style names, the press takes it in the same save, so a bin set down there is recorded at the press, where until the press's next claim save or a restart it was recorded at the other line's removed position
- A position a style still names, taken off every screen, keeps the bin recorded on it, where the Edge forgot the bin; it leaves every screen and list as before, and its light curtain, station counter and auto-reorder off are cleared as before. A position deleted with a bin on it keeps the bin and its count on the Edge's record, where both were dropped
- On a line with auto-reorder switched off, a position a changeover START adds starts switched off with the line, where it asked for material
- Developers: the Edge's fourth release door, a changeover position's evacuation with a borrowed claim, is gone; no screen or rule sent it
- An Edge links a swap pair's two orders both ways or not at all: a link naming an order that is not there is refused, where it wrote one half
- Developers: the Edge builds its writer to Core in one place, and a guard in Core and in the Edge holds every Kafka writer to its acks and its short batch wait
- Developers: code nothing called is gone (the release-partial route, CancelOrderAsEdge, IsTerminalSuccess, two delivery-node counters, unused planner parameters, hold_dropped's order_id, which Core stored and nothing read); two test-only helpers moved to the tests
- A LOAD of 0 or less is refused on the Bins page and the Production page: a LOAD needs 1 or more; to mark it empty, CLEAR it. The operator station already refused a 0; it asks for the count
- The Production page's count box opens blank for a part with no pack, not on 0; the Bins page's Record Count says 0 if none are left, CLEAR to empty it
- On a sequential line, a flip whose carry would take the partner past one pack now drops the partner's whole pile and stops it, where it dropped the excess
- Two releases of one order at one wait no longer both reach the robot: the second (a double click on Core's test-orders page, or two of Core's own releasers at once) is turned away, where both went and the robot was sent the segment twice; the test-orders page says another release of this order is at the fleet now
- PULL PARTS is refused on every release of a changeover, on every swap type and at every button, where some let it through, some took it and booked it nowhere, and the changeover buttons dropped it without a word: this release pulls no parts: release without PULL PARTS
- PULL PARTS is a consume button: a pull sent to a produce release is refused with the same sentence, where its parts were ignored; no page sends one
- A count sent with a changeover release that lifts no bin off the line (a TOOLING DONE, a supply's release) is not applied, and the order's history says so, where the per-order RELEASE shipped it and the changeover buttons dropped it without a word: count not applied: this release lifts no bin off the line and ships none
- A LOAD with the count left blank, for a part with no standard pack, is refused on the Bins page and the Production page, where it loaded the bin at 0: this part has no standard pack: type the count. The Bins page's count box marks it required
- At a consume press, a changeover release's prompt says what that release does to the line, from its own steps, where the button pressed chose the words: at a TOOLING DONE, or a supply's per-order RELEASE, the robot sets a bin down on the line and the one button is RELEASE, with no count; a release that moves nothing at the line says so. A produce press's changeover release has no prompt: it releases at the press
- A changeover release that lifts the bin off the line says the bin on the line leaves on this release, where it said the bin went back to the supermarket with its parts, over RELEASE EMPTY too; the Edge does not know where the bin goes
- A changeover release that lifts the bin off the line at a count of 0 releases at the press with RELEASE EMPTY, its one answer, as a steady release with nothing to pull does, where its screen opened with nothing to choose
- At a Core loader's window and at a press position a changeover fanned out, the Edge's Orders page and the release itself offer what the station shows, where they read the node as having no claim and asked a count the station did not
- An order in flight across this upgrade, at its second wait (a held part change's TOOLING DONE), shows what that release does, a bin set down on the line, as the release decides, where the screen said nothing reaches the line
- A produce RELEASE SHORT at a changeover releases at the press on every button, where a tool change's per-order RELEASE opened RELEASE FULL; a changeover ships the real count
- The Edge's Orders page asks a count only where the station opens its count keypad; elsewhere it confirms and releases with the station's one button (RELEASE EMPTY at a count of 0 with nothing to pull, as at a changeover lift), where it asked a count the release did not use or the station did not offer
- At a produce press a changeover drops, the evac's release ships the PLC's count: a count sent with it is not applied and the order's history says so, as the station and the Orders page already offered none
- The release screen's count is labelled Bin leaving the line with, where it said the bin was returning to the supermarket; the Edge does not know where the bin goes
- The Edge's Orders page draws Release in its no-count confirm as an ordinary button, where it was red as if the release were destructive
- Developers: the sim operator presses what the station offers: its changeover RELEASE, a pull only where PULL PARTS is offered, no count where the release takes none
- A tool change on a produce press making the same part with its front drained clears the position, where it was planned unchanged and nothing cleared it
- A position marked for a tool change needs only its tool change's fields: a 1-Robot Swap with no outbound staging plans, where it was refused for that field
- A tool change missing its own field is refused by name: the leaving style's outbound destination, or the entering style's source when no staging holds the new bin
- At a produce Sequential line's parked side, a tool change's clearing trip lifts the on-deck empty, where it asked for a carrier of the leaving part
- A position a tool change clears that the entering style gives to another part is refilled with that part, held at its staging, where it was brought the entering press's empty
- Developers: the planner reads a position's tool change before its swap type; the pass that rewrote the finished plan is gone
- Core's engineer release (the Orders page's Hard Release, now Release If Clear) no longer forces a robot past a hold: it runs the wait's own release now (the lane's turn, the bin it waits to leave, the table turn), and the robot goes only if that lets it; otherwise it stays where it is and Core says why and which order holds it, where one does. The order's history records who asked and what the release answered
- Release If Clear on an order still held shows the hold's answer on Core's Orders page as information (Not released: why), where it showed as an error
- With a table that will not turn, the ways out are cancelling the order or clearing the node's angle; no button forces the lift past the table
- When the fleet took an order's next move but Core did not hear back (a timeout, a database write that failed, a restart), Core asks the fleet what it holds before anything else, and a move already taken carries the order on as if the release had answered, where Core sent it again, the fleet refused it and the order stranded mid-plan
- A station's RELEASE says one of three things: sent, not sent, or outcome not known yet, which Core settles against the fleet on the next ask; NOT SENT is no longer written after a timeout, and a second press cannot send a robot that may be moving twice
- A station's second RELEASE after outcome not known yet first asks the fleet: if it took the first, the order moves on and the press writes nothing, where it wrote its count onto the bin and planned the drop again
- A station is told the wait the robot is parked at, where after a lost write it could be told the one before
- An order the fleet holds at other places than Core's plan is stopped with a cause naming the place, and nothing moves until a person decides
- A dig robot standing in the lane it digs, whose next move the fleet refused once, is tried again on the next pass, where it stood there for good
- A dig robot waiting in the lane it digs gets its destination in one write: if Core stops or a write fails part-way, the next pass chooses again from the start, where it could send the robot two drops
- A lane dug open for an order that sets its bin down in that lane on the way stays held until that drop, where the dig's end could let another robot in ahead of it
- Of two of Core's releases reaching one order's wait at once, the one turned away takes nothing (no slot, no lane, no plan change), where it kept what it had taken
- A lane release retried after the fleet did not answer first asks the fleet whether the first try landed, so a robot already driving it is not given a second slot
- A robot is no longer let into a lane for a bin behind one just set down there: Core gives the lane back once that bin is recorded in its slot, where it gave it back a moment before, and an order cancelled in that moment is refused with where its bin was set down
- On a lane a dig holds, the stores the dig lets in go deepest first, where its order could drop at the mouth in front of its own store still coming to a deeper slot
- A robot waiting at a lane's mark for its own dig is let in by the lane's normal turn, the lane checked as it stands then, where the dig's end sent it in on its own
- A dig robot waiting at a lane's mark before its pickup is let in by its group's turn, where one turned away when it was created stood at its mark for good
- A new order into a gated lane takes its turn behind the older orders waiting in that group, where it could go in ahead of them
- A lane dug out for an order not yet sent stays held for that order until its bin leaves the lane, where a robot already on its way could drop in front of the uncovered bin and bury it again; a robot turned away takes another lane of its group or waits at its mark, saying which order the lane is held for, and the order's own row says it holds the lane
- Developers: the simulator and the test fleet refuse a move naming a block the order already holds, as RDS documents, so a sim that sent one twice now shows a refusal; the dug lane's hand-off to its order, which nothing reached, is gone
- A lane release the fleet did not answer, holding none or only part of it right after, keeps its slot and lane and says outcome not known yet, which Core settles on the next ask, where it gave them back while the fleet could still be driving the robot in and a second robot could be let in
- A first-cycle produce release held by the curtain ships its count at the hold, as every other cycle does, where it shipped none and the bin kept its count
- A release on a node's first cycle, at a press position a changeover fanned out, or at a Core loader's window keeps the operator's count and choice, where they were dropped; after a Switch to a style that does not claim the node, the release offers what the bin's claim offers, where it offered nothing
- A bin put by hand on a slot a robot is delivering to (a move on the Bins page, a new bin, or a found bin recovered there) is refused, naming the order on its way, as dispatch already treats that slot as taken, where it was accepted and the robot held at its drop behind a bin nothing was sent to lift
- One node, one Edge: a flow save claiming a node another Edge claims is refused on the Edge's Processes page, naming the node and that Edge (A node may be claimed by one station only: pick another node, or remove the claim on that Edge first), where both claims were kept and Core flagged them on its Edges page; node groups are shared as before; a node two Edges already claim is kept and stays flagged; once the first Edge removes its claim, the second claims the node with no other step
- Developers: the Edge's style restore (`POST /api/styles/{id}/restore`, which no page sends) refuses a style whose claim names a node another Edge claims, with the same sentence, and leaves it retired, where it brought the claim back; a node this Edge already claims stays restorable
- Maintenance's Release keeps the robot in maintenance when RDS answers the release with an error (an RDS outage, or a refusal) and shows what RDS said, where it closed the call anyway, and the robot sat at its maintenance spot while Core showed it in service with no Release button left; the call closes when RDS says the order finished or was stopped, or that it holds no such order: if RDS keeps refusing, stop the order in RoboShop and press Release again
- A held bin released by its PUSH, by its dwell running out, or by the loader's hold being turned off is offered at once to a line waiting for it, where the line could wait up to a minute, and Core sends the station the bin's new state at once, where it could wait for the next heartbeat; Core's audit trail records the unlock
- A held bin moved off its window by hand, or whose loader was deleted, is released once it has been held 5 minutes, where it stayed held until a person unlocked it; a bin an order claimed as it was loaded is left to the order, where it was held as well
- A count Core makes for a bin at the position of a station on the log (a person's count on the Bins page, a Load Payload or Clear, a press finishing the bin, a claim or a release that starts the bin's count again) reaches the Edge at the row of the station's log it was declared at, and the Edge counts the strokes drawn since that row on top of it, as Core does, where it wrote Core's number over them; the line's Record Count's announcement names its row too. Developers: `inventory.uop_adjustment` carries the row (`log_era`, `log_id`), only in the copy to that station; an older Edge ignores it, and an older Core's announcement names none and is taken as before
- Developers: the Edge keeps no count fence: a count Core states naming no row of the station's log is written as Core stated it, where it was rebased on the old count stream the upgrade stopped, and an older Core's count delivered late is no longer refused for an older place in that stream; a line count Core took as stated still drops the position's held parts. Core's copy naming the row carries no fence; the copies naming none keep theirs for an Edge below the floor. Edge v74 drops the position's fence columns
- Developers: the lane release's wiring comment says what the code does: the lane is released at the lift, while the robot is still in it
- Developers: every kanban read takes a kanban's slots to be its own positions and its lanes' slots (nodetree.SlotsBelow): the door, the picture, the above-pool exception, the card's room and the holds-bins confirms
- Developers: "a robot can lift this bin now" has one spelling in the bins store (liftableSQL), shared by the empty finders, the drain, the bare-cart and the partial reads
- A kanban's surplus re-type sends a bin a robot can lift now (in a lane, the front one) before an older bin standing behind it
- A kanban may hold its level in a lane: the save no longer refuses a group with a lane in it, and a plant file may give a kanban's zone lanes
- Developers: POST /api/nodes/kanban/save saves every part of a kanban's card at once or nothing, and refuses with "Changed since you opened it." when the kanban's supports changed after the card loaded them
- Developers: the process-options read says what the kanban editor does with a process only some of whose positions are stored: ticks it only when all are, says how many are, and keeps them through a save that does not touch them
- Developers: Core reads a set of slots off the synced map (one row and its way in, separate spots, or a shape it will not guess at), and where a waiting spot would sit on a lane's way in, on its path, or close its last way out (`scenerow`)
- With a map synced, a group's waiting spot is refused when it is a lane's way in, on its path, closes its last way out, or is not on the map; the refusal names the spot and why
- Core's boot log no longer lists lane-geometry warnings (a slot with a depth outside a lane, a lane inside a lane); the Nodes page marks a group the map shows as a row
- Developers: `GET /api/nodegroup/layout` answers the group pop-up (settings, lanes front to back, waiting spots, the map's reading, the kanban's state); `POST /api/nodegroup/wait-spots` lists the map points a waiting spot may be picked from, greying the ones refused and why; the Nodes page carries each group card's map mark
- A node saved with its display name unchanged no longer adds a "display name set" row to its history
- Developers: `POST /api/nodegroup/settings` writes only the group settings sent (display name, on/off, stations, bin types, the three algorithm settings, overflow), asking the holds-bins confirm first; it refuses a value the setting does not take, and an overflow into the group itself, to a name that is no group, or on a kanban
- The Nodes page refuses a node setting Core does not read, or a value its reader does not take (an algorithm name it does not know), naming what it takes
- Deleting a lane that holds slots says how many and to move them out first, instead of "rows of nodes name it"
- Moving a node on the Nodes page is refused while a live order is bound to it (its source or delivery names the node, or it holds a slot or a bin there), naming the orders; an order that names only the node's group no longer blocks the move, and the move no longer fails it
- Developers: the kanban rules can be asked inside a caller's transaction (`NodeService.ValidateKanbanTx`), judging the layout that transaction wrote before it commits; the store's node, slot, bin-type, loader and kanban reads they use take a transaction as well as the pool
- Developers: a lane's slots that share a depth are listed by id, the same order on every database
- Dragging a node out of a group into a lane no longer renumbers the group's other nodes or the lane itself: they keep their order (it used to change which node a store filled first)
- A node dropped into a lane at a taken position takes it, and the slots from there back move one back (they used to tie)
- A lane's own number no longer ranks put-aways: lanes tie, emptiest first, after the group's separate spots
- A node given a group or a lane with no depth now takes one: 1 in a group, the back of a lane (it used to have none, and ranked first for an empty pull)
- A scene sync no longer undoes a group layout saved while it ran (it wrote back each node's old parent and depth with its zone)
- Every node standing directly in a group is a position at depth 1. Where a group mixed no depth with 1, the slot with none is no longer the first empty pull: the slots tie, and the lowest bin number (a put-away: the emptiest slot) decides. Where a group's slots had different depths, v214 sets them all to 1 and its empty pulls go by bin number from the upgrade on, where they went in the depths' order: at Springfield, one group of six slots
- A carrier at a node outside any group now comes before a group's carriers in an empty pull with no group named (it used to tie where the group's slot had no depth)
- A group's "Enable ASRS" setting is no longer read: a group uses the algorithms set on it (v214 removed the setting where it was off, so no group changes)
- A lane's own waiting spot (lane_gate_point) is no longer read: every lane waits at its group's spots, and boot names a lane whose group has none (v214 removed the rows; neither plant had one)
- A node in a group or a lane always has a depth, and two slots of one lane never share one: the database refuses either, naming the lane and the slots
- Developers: one store write applies a group's whole layout (its nodes, lanes, slot order, waiting spots and a one-lane group's one bin type) in one transaction, refused if the layout changed since it was read; the group pop-up is to call it
- Core's boot log no longer prints the lane-depth audit: a slot in a lane with no depth can no longer be written (v215)
- A node save the database refuses because two slots of a lane would share a depth now says which in a sentence, instead of an internal error
- Developers: the old group layout read (`NodeService.GetGroupLayout`, `store.DB.GetGroupLayout`) is deleted; the group pop-up reads `GET /api/nodegroup/layout` (`NodeService.GroupSetup`)
- A robot waiting at a group's spot is not sent into a slot that a layout save in another group took a moment before: its release is refused, and the next pass chooses again
- A group that is one lane is refused a bin-type save that would let it take two types, or any type, in the group's settings ("a group that is one lane holds one bin type"), before anything is written
- Developers: `GET /api/nodegroup/layout` answers the layout's `version`, which the layout save is to send back as `was`
- The group pop-up's layout is saved in one go (`POST /api/nodegroup/layout`): its nodes, a node taken from another group, its lanes and their slot order, and its waiting spots. A save is refused, with nothing written, when the group changed since it was opened, when a live order is bound to a slot it moves or to a lane it renames or removes (naming the orders), when it breaks a kanban rule the group kept, or when the map refuses a waiting spot
- Developers: the group pop-up's save pins (partly covered kanban supports, the tile fields, the reload) characterise today's behaviour before the group setup screens change it
- Nodes page: a node group opens its own pop-up (General, Nodes, Lanes, Bin order, Kanban, Contents); Save writes only what changed and the page does not reload
- Nodes page: Make it a lane builds a lane from the row the map shows, its waiting spots picked nearest the way in; Show on map draws the group on the map
- Nodes page: the group pop-up drops the ASRS tick, the algorithm codes, the waiting-spot comma box while a map is synced, the per-lane override rows and the name-only Add lane box
- Nodes page: a kanban partly covering a process says how many of its positions are saved, and a save keeps them as stored
- Nodes page: dragging a node on a group card saves the group's layout and redraws the card, with no reload
- Nodes page: a group card carries the map's one word for it, as Core reads it: "Map shows a row", "Map differs" (a lane the map reads in another order), "Waiting spot not on map" or "Waiting spot has no route to the lane" ("to a lane" on a group of several: no drive from a picked spot to a lane's way in; the pop-up's Lanes title says it too, and the spot's chip is drawn in the warning style; marked, never refused at save)
- Nodes page: the group pop-up's lists open inside the pop-up, nothing cut off at its edge, Make it a lane's Bin type list under its button too; a waiting spot ticked in Add… is a chip, and an unsaved change, at once
- Nodes page: the waiting-spot list measures each spot by the drive from it to the lane's way in, as a robot goes, over one-way aisles in their direction; a spot with no route to the lane (Core's `no-route` kind on `POST /api/nodegroup/wait-spots`) may still be picked, says "no route to the lane" ("to a lane" on a group of several) and comes after the spots with a route; "straight line" is said only past the nearest 40 spots, which are not measured by drive
- Nodes page: the waiting-spot lists (the pop-up's Add… and Make it a lane) put the lane's way in and the points on its path after the spots a robot may wait at, each part nearest the way in first
- Nodes page: Show on map frames the lane and the spots nearest its way in; it no longer draws the lane's own points as spots, says why only on the way in and on a spot that would close the ways out, draws such a spot dashed as the way in is, draws the aisles between points it shows, and faintly those of a route between two of them through points it leaves out (a waiting spot's way to the lane), never one that leads on to nothing, and puts every point's name beside its own point, a long reason wrapped to two lines with it, every label off the slots and nearer its own point than any other
- Nodes page: a plain group's Overflow is a button like Stations and Bin types, opening the same list; a group no longer on the page still names it
- Nodes page: a group layout save that would remove a lane a kanban takes from asks first, naming the kanban; yes saves it and the kanban drops that source
- Nodes page: when Core fails a group settings save part-way, the pop-up reads the group back and shows what Core holds, said in one line
- Nodes page: the group pop-up says under In use what Off does, by the group's kind: on a kanban with a level "Off: Core stops kanban refills here. Orders to its slots still run.", on any other group "Off: Request Move to this group is refused. Orders to its slots still run."
- Nodes page: Delete group… asks once, in Core's words, when a kanban takes from one of the group's lanes or active orders take from it; yes deletes it, no keeps it
- Developers: `settingsPage` (shared/settings.js) says a section's own save that answers `partway` in the door's words alone, or "saved in part: …" beside other parts, never "Not saved."; the group pop-up's part-way settings save uses it
- Developers: the Nodes page's kanban editor saves only through POST /api/nodes/kanban/save; the per-part posts it replaced (/api/nodes/kanban/level, /level/remove, /supports, /sources, /pools and /settings) are deleted
- Developers: the group doors no page calls are deleted (POST /api/nodes/reparent, /api/nodegroup/reorder-lane and /api/nodegroup/add-lane; GET /api/nodes/lane-gate-points and /api/nodes/lane-waiting); POST /api/nodes/properties/set writes only a node's table turn and CMS storeroom, and refuses a group's waiting spots and settings, naming the save that writes them
- Developers: `POST /api/nodegroup/wait-spots` gives every map point a `kind` beside its reason (`way-in`, `on-path`, `closes-exits`, or `pickable` where there is no reason), for the group screens to sort and filter on
- Removing a lane a kanban names as a source no longer drops the source unseen: the group pop-up's layout save and the group delete ask first, naming the kanban and the lane, and remove it on a confirm; the Nodes page's delete and a loader's delete keep the lane and say which kanban names it
- Developers: `POST /api/nodegroup/layout` and `POST /api/nodegroup/delete` answer 409 `{error, needs_force, kanbans}` for a lane a kanban names as a source, and write on a re-post with `force`; the holds-bins 409 writes `drain` only when it names an order
- Request Move to a group switched off says the group is not in use, the word on its pop-up's switch; a node switched off is still "disabled", the word on its form
- A kanban's own bin waiting to go back to a kanban switched off, with no source short of it that has a slot for it, says the kanban is not in use, where it said no slot of the kanban admitted the bin; it waits as before
- A kanban's own bin left on a robot's deck that the cancel-return or the bins page's Return cannot put back into a kanban switched off, with no source short of it that has a slot for it, says the kanban is not in use (on the hold row and the station's notice, or to the person who pressed Return), where it said no slot of the kanban admitted it; it stays on the deck as before
- A kanban's own bin whose kanban could not be read says so: waiting, "Waiting on destination <kanban> — cannot be resolved right now", where it said it waited for a slot there; held off a robot's deck, "could not read whether <kanban> or a source of it has a slot for it", where it said no slot of the kanban admitted it. It waits, or stays on the deck, as before
- A kanban's own bin says the same when the kanban's door was read but its slots, or a short source's, could not be, where the failed read said no slot of the kanban admitted the bin, and so did every later push of that type in the same pass
- A kanban's own bin that no source takes no longer says none of the kanban's sources is short of it: a source can be short with every slot standing a bin. Waiting at a kanban switched off it says "waiting for it to be in use, or for one of its sources short of a bin of <family> to have a slot for it"; held off a robot's deck it says "no source short of it has a slot for it"
- Developers: `POST /api/nodegroup/settings` answers a save some of whose parts fail to write with 500 naming only the parts not saved ("Stations of <group> were not saved: ...; bin types of <group> were not saved: ..."), and still writes every other part (a failed station or bin-type write was only logged and answered 200); a 4xx answer writes nothing
- Deleting a group asks once, naming in one line the kanban sources it drops and the orders waiting to take from it that it fails ("1 order waiting to take from <group>: deleting the group fails it."), and a confirm does both; where both applied, it asked about the sources alone and the confirm failed the orders unnamed
- Developers: `POST /api/nodegroup/delete` without `force` answers one 409 `{error, needs_force, kanbans, order_ids}`, each list written only when it names any, before it writes or fails anything; the sources' 409 used to come alone and its re-post with `force` failed the waiting orders unnamed, and the orders' 409 had no `needs_force` and read "cannot delete group: N active order(s) reference ... as source"
- Developers: `POST /api/nodegroup/layout` reads the orders bound to what it moved again after it commits, and a save that wrote answers `issued`, one line naming an order its check did not see ("Saved. Order N was issued to a changed slot while this saved."), for the page to show; nothing is undone and no door that issues orders waits for it
- Nodes page: a group layout save that wrote while an order was issued to a slot it changed says so once, on a notice that stays ("Saved. Order N was issued to a changed slot while this saved."), in place of the plain "Saved" or "Lane … made": the pop-up's Save, Make it a lane and a drag on the card
- Nodes page: a group settings save that Core writes only in part names each part it did not save by the pop-up's word for it ("the Full bins out setting", not "retrieve_algorithm") and says the database write failed; the database's own error goes to Core's log, not the screen
- Nodes page: deleting a group that orders wait to take from, from the node form, says it in the group pop-up's words and what to do ("1 order waiting to take from <group>: let it finish or cancel it, then delete the group."), instead of "cannot delete group: N active order(s) reference ... as source"
- Nodes page: Show on map's legend says "Can be picked: nearest 8 shown" when there are more spots a robot may wait at than it draws; the Add… list still holds them all

## v0.23.3 — 2026-12-16

Deploy: no migration. Core only; the Edges are unchanged and need no install.

- One nonsense localization reading from a robot no longer takes Core down: a confidence outside 0 to 1 is refused and logged with the robot's name, one already stored is skipped, and a failure in the nightly confidence roll-up is a line in the log instead of a crash that repeats on every restart

## v0.23.2 — 2026-12-15

Deploy: no migration. Core only; the Edge is unchanged.

- The Maintenance page's Release completes the robot's hold order at the fleet for real: the blockless completion is RDS's `/markComplete` verb — the empty `/addBlocks` it sent before left the order open, so the robot stood on its sg-maint mission after a release that looked done
- The maintenance kiosk drops the call-over setup and the call history: the wall offers the call-over and the robots with their Release — the points and floors are managed on the tab, and who called what when is the tab's and the audit trail's business

## v0.23.1 — 2026-12-12

Deploy: no migration. Core only; the Edges are unchanged and need no install.

- The Global Parameters tab lists every modified parameter, the advanced ones included: eight lines missing at the plant (BackBasedOnRecPath, FG_DWA, FG_AVOID_ADVANCED, ManualSlowDownDist, ManualStopDist, EmergencyStopDist, RobotName, RobotNote) sat behind a Show-advanced-params checkbox that is now gone
- Pull fleet, the master dropdown and Compare sit to the right of the colour legend instead of above it

## v0.23.0 — 2026-12-12

Deploy: Core v197–v198. Core only; the Edges are unchanged and need no install.

- The Robots page has a fifth tab, Global Parameters, to the right of Device Config: each robot's global parameters (the set RoboShop's Parameter Configuration screen edits) pulled through the fleet and stored on Core — read-only, with no way to change a parameter from Core
- Pull fleet asks each robot in turn and the table grows as it goes: a row appears the moment any robot reports a parameter changed from its default, and a robot not yet pulled shows its cells filling in; the whole set is stored, not just the changed ones
- Pick a robot as the master and press Compare: every value that differs from that robot's turns red — including values that differ only because the two robots' firmware defaults differ, which carry "(Default)" after the value; a robot sitting at its own default shows light blue
- The compare works across firmware versions, where RoboShop's own parameter-comparison tool refuses (it would not compare AMR-01 against the rest of Springfield's fleet); and float drift of a few millionths is ignored, so a firmware's rounded 30 is not flagged as a change
- No pull history is kept, for this tab or Device Config: a pull replaces that robot's previous row (the tabs are verification tools, not archives), and v198 prunes the Device Config pull rows accumulated since 2026-11-20 down to each robot's latest pull

## v0.22.0 — 2026-12-08

Deploy: Core v194–v196; Edge v65 (the bin hold's loader side); Core and Edge in either order. Core v194 adds the bin hold's columns; Core v195 renames the cleaning tables to maintenance and drops the cleaning schedule (frequency, hours, opt-outs); Core v196 adds the kiosk key; Edge v65 adds the hold columns to its loader copy. Rollback: release every robot in maintenance first (Core v195 turns open calls into rows the previous binary does not know), then the steps the installer prints, `migrate down` with the new binary, then the previous binary.

- The air-knife cleaning tab becomes Maintenance: a person picks a robot and a move point and calls it over, and the robot stays out of service until released — who called, which robot, which point, in the log and the audit trail. The cleaning schedule is gone: frequency, the hours window and the per-robot opt-outs died with it, and the tab's fields are the move points and a battery floor
- A hold-enabled loader can hold its loaded carts until the operator pushes them (or a dwell expires), so the load can be finished before an order takes the cart away; the hold rides the bin's lock, the tile shows the countdown, the PUSH panel releases, CLEAR unlocks, and turning the hold off releases everything held
- The stage-2 operator board's running banner names the lines the stage 2 feeds and the bin type each is running; a changeover takes the line's chip over to the incoming type, and a line with a parked order wears the amber waiting tag
- The stage-2 screen's bare-cart words: a cart reads "cart here" with its type, the headline names the type with "no bin", and a truly empty window is no longer tappable
- The Maintenance tab opens as a wall page at its own URL (`/maintenance-kiosk`): the same panel with a clock and a refresh, reads public, and the Kiosk link hands the monitor a write key once — no login, nothing to expire; Regenerate revokes the monitors holding the old key
- A plant wiki at `/wiki`: the runbook, core, edge and reference pages, read-only, with the daily AMR confidence report and its 6 AM email behind the same branch

## v0.21.1 — 2026-12-01

Deploy: no migration. Core only; the Edge is unchanged and needs no install.

- Core's boards name an order's process by its line position alone: an order at a position no process names shows no process, where it showed whoever owns the drop-off (a press's changeover evacuating to an unloader window another press's leftover setup still names read as that other press)
- A store waiting on a storage slot Core picked for it, which another order filled or claimed first, now picks again from that slot's group and, when the group is full, waits for any slot in it; it used to wait on that one slot until it emptied. A drop a person named or redirected still waits on its own slot

## v0.21.0 — 2026-12-01

Deploy: Core v191–v193; Edge v61–v64 (v61 the order's cancel sent to Core); Core and Edges in either order. Core v191 drops its copy of a press's third position, which nothing reads; Core v192 drops the Loaders page's own list of what each window can take, carrying a window's list into its Allowed Bin Types where the node has none of its own and inherits none, and stops, naming each window, where the window's list differs from the one its node has, its own or its group's (make them one on the release before, then install again); Core v193 adds the column by which Core knows the group it keeps for each loader and records the two groups a two-stage unloader already has, and groups nothing: every loader keeps its shape until it is saved on the Loaders page, which makes its group (save each loader once after the install; a position standing in another group is named on the page with what to do), and `migrate down 193` drops the column and leaves the groups as groups; Edge v62 drops a press's third position, and refuses to run while a style or a recipe still names one; Edge v63 adds where a tool change holds an Index Swap's back, blank on every claim (its source); Edge v64 keeps a deleted process or screen as a deleted row and sweeps, once, the rows earlier deletes left behind (SPR 1,585 and HOP 113 foreign-key rows to 0, history untouched: `m-door/plant-copies-2026-11-29/SWEEP-v64-prelist.md` in the work folder lists them). Rollback, Core and Edge alike: the steps the installer prints, `migrate down` with the new binary, then the previous binary. An Edge brought back to v0.20.1 loses only the cancel marks on orders still waiting for Core's answer and the spots picked for an Index Swap's back (each waits at its source); `migrate down 64` deletes the deleted processes and screens it kept, as v0.20.1 deleted them.

- Core's log says a waiting order's per-pass lines once per wait, not on every scanner pass: a pair waiting on one cause wrote each line hundreds to thousands of times (one reserve miss 9,140 times in a kit fault)
- Core no longer sends three facts no Edge reads: an inbound order's bin type, payload and source on every bins push (65 bytes each), a count's adjusted time (47 bytes) and an order update's fault notice (20 bytes); an older Edge reads what it always read
- Core Health's schema drift report reads `baseline.sql`, the schema's one home, and says the same as before; the schema snapshot files, `docs/data-model.md`'s Schema Reference and its generator are gone
- Developers: the changelog's merge log from before v0.1.0, the scenario recorder, `make cover`, the `seedlineside` tool, 29 RDS client methods nothing called and the Go and page functions nothing called are gone; the recorded fleet-status captures keep one robot each with every key the tests read
- Developers: code comments follow one standard (`docs/ground-rules.md`, "Comments and scars"): at most 10 lines outside a function and 5 inside, no dates or working-document references, a symbol and never a line number, and every "pinned" naming its test; the repolint holds new files and the directories in `comment-scope.txt` to it, and `docs/scars.md` records the incidents no test pins yet; whoever changes a function re-reads its comments against the new code, and a stream's hand-back lists the claims it checked
- Developers: the comments across Core, the Edge, protocol, shared and integration, and in the pages' JavaScript, are rewritten to that standard, each claim checked against the code and the ones that did not match fixed; every Go directory is in `comment-scope.txt`, and staticcheck's doc-comment checks run everywhere
- Developers: `scripts/gate.sh` refuses to start while another gate runs in the same worktree, naming it; the gate-timing tool is out of the repo, keeping only what the gate's test sets run
- Developers: test error checks with a fixed message use `testutil.MustNoErr`, and shared's one-script JavaScript test wrappers are one table test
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

## v0.20.2 — 2026-12-01

Deploy: no migration. Edge only; Core is unchanged and needs no install.

- When a press's part ID can't be read from the PLC, the Edge no longer refuses material requests or flags a cutover on the part it read before
- When the part ID can be read again, the first parts counted go to the part the press is on now, not to the part it was on before the outage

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

First versioned release since v0.0.14 (2026-03-21); the changes between the two are in git history.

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
