# Stations

The Stations page (`/edges`) has one row per enrolled Edge station: its
name, uid, host, release, schema, status, zone, clock, its log, and its
register conflicts.

## Name and uid

- **Name** - yours to change (**Rename**). It is read by nothing but a
  person, it travels on the wire only as a label for the station to show,
  and renaming updates every screen including past orders, because no stored
  row holds it.
- **Uid** - the identity everything is keyed on. It is fixed at enrollment
  and is not editable on the page or anywhere else.

## A new station

An Edge appears on the page once it has been enrolled on Core and its
`station_uid` is in that Pi's `/etc/shingo/shingoedge.yaml`.

An Edge that has never been configured mints its own uid and comes up
working: it appears as **Unclaimed**. That is a question, not a fault: the
box has said it exists, and nobody has said what it is. **Name it** and it
becomes an ordinary station.

## Replacing a station

**If it is REPLACING a station that already exists, do not name it.** Put
the existing station's uid on that box instead (from the Stations page's
list, or by restoring its backup), so its history stays attached. The
unclaimed row can be removed once it is stale. Naming it would leave the old
station's history under one uid and everything after the swap under another.

## Related

- [[Edge/Station Screens]]
- [[Core/Nodes and Loaders]]
