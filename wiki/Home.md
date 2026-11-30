# Shingo Wiki

The plant's own documentation - how to run, configure, and live with Shingo
Core and Shingo Edge. Written by the people who do the work.

This folder is a plain set of markdown files: it reads fine on GitHub, it
opens directly as an [Obsidian](https://obsidian.md) vault (File → Open
folder as vault → this `wiki/` folder), and Core serves it at `/wiki`.

The developer documentation lives in [`docs/`](../docs) and is a different
thing: it is held to the code by CI. This wiki is held to the floor by the
people who write it.

## Start here

- [[Runbook/Morning Checks]] - the five-minute walk before the line starts
- [[Runbook/When Things Stall]] - the triage order for a stopped line
- [[Runbook/Changeover Runbook]] - the operator's steps for a style switch

## Core

- [[Core/The Orders Board]] - every order, its route, its reason, its history
- [[Core/Recovery - Stuck Orders]] - reading and repairing a wedged order
- [[Core/Demand Episodes]] - the why behind every order
- [[Core/Nodes and Loaders]] - the plant map, the loaders, the + Station flow
- [[Core/Robots and the Fleet]] - the AMRs, the controls, the map
- [[Core/Inventory and Counts]] - the bins, the counts, the cycle counts
- [[Core/Daily AMR Reports]] - the two daily reports and how to read them
- [[Core/Config Reference - Email]] - the email settings and the test buttons

## Edge

- [[Edge/Production Page]] - the line's live view
- [[Edge/Loader Boards]] - the operator's home screen, tile by tile
- [[Edge/Station Screens]] - what every word on the glass means
- [[Edge/Changeovers]] - the system side of a style switch

## Reference

- [[Reference/Glossary]] - the words, one line each
- [[Reference/Node Naming]] - what SMN, ALN, PLN, and the rest mean
- [[Reference/Order Statuses]] - the life of an order
- [[Reference/Two-Stage Unloaders]] - stage 1 takes a bin off, stage 2 puts one on

## Conventions

- One page per topic, named in plain words (`Morning Checks.md`)
- `[[Wikilinks]]` between pages - Obsidian resolves them, GitHub renders
  them as plain text until it learns better
- Every page starts with one sentence saying what it is
- When the floor changes how something works, the page changes the same day
