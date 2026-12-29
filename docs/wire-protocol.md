# Shingo Wire Protocol Specification

Verified against: b3dfbae2

**Protocol version:** 1

## Overview

The Shingo wire protocol defines a JSON-based messaging format for communication between Shingo Core (central server / dispatch) and Shingo Edge (shop-floor client) nodes. Messages are transported over Kafka. The protocol carries the full order lifecycle for material transport, plus a generic data channel for everything else: registration and heartbeat, the feeds Core keeps each edge's copies current with, inventory counts, and asks and their answers.

This document specifies everything needed to implement a compatible producer or consumer in any language or system.

## Transport

### Broker

| Broker | Edge -> Core Topic | Core -> Edge Topic | Both ways, lossy |
|--------|-------------------|--------------------|------------------|
| Kafka  | `shingo.orders`   | `shingo.dispatch`  | `shingo.ephemeral` |

### Topic Architecture

The protocol uses **two durable topics** for strict separation of traffic direction:

- **`shingo.orders`** -- Edge -> Core. Carries order-related requests and data channel messages (registration, heartbeats) from edge nodes upstream to the core server. Core subscribes to this topic. Edges publish to it.

- **`shingo.dispatch`** -- Core -> Edge. Carries order replies and data channel responses (registration acks, heartbeat acks) from the core server downstream to edge nodes. Edges subscribe to this topic. Core publishes to it.

Edges never see each other's order traffic. Core never sees its own replies echoed back.

The topic names are the defaults; both services read them from `messaging.orders_topic` and
`messaging.dispatch_topic`.

A third topic, **`shingo.ephemeral`** (`messaging.ephemeral_topic`), carries the messages whose successor
carries the same truth seconds later: see [The ephemeral topic](#the-ephemeral-topic). Nothing on it is
durable, and none of this section's or the next's guarantees apply to it.

### Kafka Configuration

| Parameter | Value |
|-----------|-------|
| Consumer group (Core) | `messaging.kafka.group_id`, default `shingocore`, on `shingo.orders` |
| Consumer group (Edge) | `shingo-edge-{station_uid}` on `shingo.dispatch`, always derived (`(*Config).KafkaGroupID`); there is no configurable override |
| Start offset (new consumers) | **The first retained offset.** That is the kafka-go reader's default and neither service overrides it, so a new or changed group id replays the topic from the start of retention |
| Message key | the station uid on Edge publishes (`PartitionKey`); Core publishes with no key |
| Partitions | **1** (`ensureTopics`), which makes the message key and the balancer inert |
| Balancer | `kafka.Hash` on both writers |
| Topic retention | broker default (no topic configs are sent at creation); the ephemeral topic's are [below](#the-ephemeral-topic) |

A replay under a new group id is bounded by expiry: the ingestor drops an envelope past its `exp` before any
handler runs. A no-expiry message (see [Subject-Specific TTLs](#subject-specific-ttls)) does reach its handler,
which is why each of those handlers is safe on a repeat.

The key and the `kafka.Hash` balancer do nothing while each topic has one partition. Raising the partition count
is a broker-side operation; it is what turns the Edge's station-uid key into per-station ordering and per-edge
partition assignment, and it turns Core's empty key into live reordering (see
[Delivery guarantees](#delivery-guarantees)).

**The consumer group is why a duplicate edge goes deaf.** One partition is
assigned to exactly one group member, so two edges sharing a station uid share a
group and one of them receives no dispatch traffic at all while still
heartbeating, registering and publishing. Distinct `station_uid`s prevent it,
not partitioning.

### The ephemeral topic

`shingo.ephemeral` (`messaging.ephemeral_topic` on both services; empty turns it off) carries short-lived,
lossy messages: today the live robot feed, [`robot.watch` and `robot.positions`](#live-robot-feed). It is named
for the class of data, not for what rides it (`protocol/ephemeral.go`).

| Parameter | Value |
|-----------|-------|
| Created by | **Core**, at every connect: `CreateTopics` with 1 partition, RF 1, `retention.ms=60000`, `segment.ms=60000` (both: Kafka deletes whole closed segments only, so `retention.ms` alone keeps data until a 1 GiB segment rolls) |
| Verified by | Core, straight after: it reads the topic's partitions and those two configs back and, where an existing topic disagrees, alters the configs and reads them again. A topic with more than one partition cannot be corrected and is not used. Each attempt runs on its own goroutine, never under the messaging client's lock or on the robot poll, with every round trip under the broker-probe deadline; one that does not verify is tried again every minute (`ephemeralRetryEvery`) until one does, and then no more. |
| Advertised | `EdgeRegistered.ephemeral_topic` and `EdgeHeartbeatAck.ephemeral_topic`, only once verified. The plant brokers auto-create topics, so no Edge may read or write the topic before Core has made it: an Edge touches it only while the last registration or ack named it, and only when that is the name its own config holds. |
| Consumer group | **none**, on both sides; no offset is ever committed |
| Start offset | **the last offset.** A reader that starts, or starts again after an outage, sees only what is published after it: nothing is replayed |
| Publish | direct to the topic: no outbox row, no retry (one attempt, asynchronous; a failure is dropped) |
| Signing | as every other message (`messaging.signing_key`) |
| Expiry | `exp` = stamp + 10 s (`EphemeralTTL`). It is also the clock skew a station tolerates |
| Drops | a bad signature, a message past its `exp` (or with none), and one addressed elsewhere are dropped **with no log line** and are not counted in `ExpiredDrops`. These messages do not go through the ingestor, which logs both |

An Edge or a Core from before the topic never reads it. A new Edge against an older Core is never named the
topic and never touches it; an older Edge ignores the new key on the ack.

---

## Delivery guarantees

What order Core → Edge messages arrive in, and when one does not arrive. The Edge's outbox runs the same
drainer (`protocol/outbox`), so the hole and the exemptions below hold for Edge → Core as well. The short
version is [the rule](#the-rule) at the bottom.

### The guarantee

**Steady state it is FIFO, and stronger than per-station: it is global FIFO.**

- One outbox table, dequeued by `ORDER BY id` on a `BIGSERIAL`
  (`ListPendingOutbox` in `shingo-core/store/messaging/messaging.go`; the table is in
  `shingo-core/store/schema/baseline.sql`). `station_id` and `msg_type` are stored but appear in no
  `ORDER BY`, no partition, and no priority.
- One drainer goroutine (`outbox.Drainer`), publishing the batch in a single loop, called inline so passes
  never overlap.
- One topic, created with one partition (`ensureTopics`). With a single partition Kafka preserves total order
  regardless of key.
- Edge consumes on one read loop per topic and dispatches synchronously through the subject router — a map
  lookup and a middleware chain, not a queue per type. **Edge does not reorder.**

### The hole

**A refused message holds the ones behind it on its topic.** On a publish error the pass sends no more of that
topic, and the next pass begins with the refused message. Two things end the hold:

- **An ordinary message is dead-lettered** at its tenth refusal (`outbox.MaxRetries`), and the next pass begins
  with the message behind it. It never arrives, so it does not arrive late either.
- **A must-arrive message is stepped past.** It is never dead-lettered (the table below). At every tenth refusal
  the pass also offers the message behind it. If the broker refuses that one too, it is the broker that is out:
  nothing is stepped past and the order holds. If the broker takes it, the must-arrive message holds nothing from
  then on, the pass ends, and every later pass offers it first, ahead of the rest, until it goes.

So what may arrive early, once a must-arrive message has been refused ten times, is **one message** where the
refusals were an outage that ended between the two offers, and **every message behind it** where the broker takes
others and goes on refusing that one. The messages that went past it keep their own order. Before the tenth
refusal nothing goes past. The count of a must-arrive message's refusals is the process's own: after a restart it
holds the ones behind it for ten more. Two such messages one behind the other take a hundred passes, as the second
is offered at every tenth: each is stepped past in the end, and an outage risks no more for how long it lasts.

The order is a topic's. Each side writes one topic (the Edge `orders_topic`, Core `dispatch_topic` on every row),
so on Core one refused message holds every station's; a row left on a topic that was since renamed holds only the
rows of that topic. A pass lists 50 rows, so fifty stepped-past ones would leave no room behind them. What is
published without an outbox row (an Edge's registration and heartbeat, the ephemeral topic) has no place in the
order.

`IsConnected()` gates the whole pass, so on Core a disconnect before the first successful connect publishes
nothing. On the Edge the gate fires only before the first `Connect()` (which runs on the connect-retry goroutine
after the drainer starts), and for good when no broker is configured: `IsConnected()` there is `kafkaW != nil` and
`Connect()` performs no I/O, so it is true from the first connect until shutdown regardless of the network. It reports that a writer
exists, not that a broker is reachable — `kafka_last_publish_ok` on the edge's `/status` reports reachability.
It stays that way on purpose: a pass returns early on a false, so a "reachable now" answer would stop retrying
at exactly the moment retrying is the point.

The part to design against: once an ordinary message has failed `outbox.MaxRetries` (10) publishes it is
dead-lettered, and the `retries < N` filter drops it from the stream **permanently** while everything behind it
keeps flowing. That is not a delay, it is a hole. An outage makes them one at a time, in order, ten passes each.

- **Exempt messages.** The must-arrive table's never-dead-letter rows (below) spend no retry on a failed publish
  and stay pending until the broker takes them. A message that panics the publisher is dead-lettered at once,
  exempt or not, and holds nothing.
- **The wake arm mutes on failure.** `(*Drainer).Notify` drains on each enqueue after a 50 ms settle
  (`wakeSettle`), and a drain offers a refused row again. After a failed publish the wake arm stands down until a
  ticker pass succeeds, so a transport failure costs a row at most one retry per tick
  (`messaging.outbox_drain_interval`, 5 s by default).
- **`MaxRetries` is a count, not a duration.** Ten passes are 50 s at the default tick, and longer where a failed
  publish takes the client's 10 s timeout.
- **Dead letters are kept seven days** (`DeadLetterRetentionPeriod`), delivered rows one
  (`MessageRetentionPeriod`); the purge runs every `PurgeCycleInterval` ticker passes.

### Must arrive

The messages whose loss costs more than a late copy, one row each in `protocol/must_arrive.go`. The
never-expire set (`DataTTLFor`, `DefaultTTLFor`) and the drainer's never-dead-letter set (`neverDeadLetter`)
are both derived from it, the latter by the key the sending side's outbox row carries. A row is added only with
what makes a late copy safe at its receiver. Guards: `TestNoExpiry_ExactMembership`,
`TestNeverDeadLetter_ExactMembership`, `TestMustArrive_EveryRowIsAMessageAndSaysWhy`.

<!-- generated: protocol/must_arrive.go MustArriveTable -->

| Message | From | Never expires | Never dead-letters | Outbox key | A lost copy | A late copy is safe because |
|---|---|---|---|---|---|---|
| `inventory.lineside_bucket_level` | Edge | yes | yes | `inventory.lineside_bucket_level` | Core's mirror of the pile is wrong until the pile next changes, which for a stranded pile is never | Core applies a level only above the row's high-water sequence |
| `log.page` | Edge | yes | no | — | the rows behind it arrive late: Core refuses every later page until the Edge, told the applied row on the heartbeat ack, sends again from it | Core applies a page only from its applied row plus one, skipping the rows it already holds, and keys each row on (station, era, id), so a late or repeated page writes no row twice |
| `inventory.uop_adjustment` | Core | yes | yes | `data.inventory.uop_adjustment` | a reset's number never reaches the station, and a person's count is never recovered on it | a count Core states names its row of the station's log and is rebased by the seat's rows since; one naming none is written as stated; a Released clears only a seat still bound to its bin by a landing the move ended (PlacedSeq) |
| `inventory.bin_epoch_refresh` | Core | yes | yes | `data.inventory.bin_epoch_refresh` | the station keeps counting under a generation that has ended, and Core discards every count it reports | a bound carrier's stamp only moves forward (epochAssignOnBind) |
| `transit.bin_picked_up` | Core | yes | yes | `data.transit.bin_picked_up` | strands what only the lift triggers: the slot's flush and clear, a changeover supply deferred to it, the re-pull | each branch is idempotent or gated on the bin still bound at the slot (HandleBinPickedUp) |
| `transit.bin_landed` | Core | yes | yes | `data.transit.bin_landed` | a seat left empty while a carrier stands on it, and every tick there held | the bind refuses a landing not newer than the seat's placed_seq |
| `edge.answer` | Core | yes | yes | `data.reply.edge.answer` | the asking Edge's table and seat stay wrong until something else heals them | an answer is a fact already true at Core |
| `log.correction` | Core | yes | yes | `data.log.correction` | the station keeps a count or a cart Core corrected, and nothing sends the correction again | the station keeps each correction it took as a row of its log, so a copy writes nothing; a count applies as of its row, re-applying the station's own rows after it, and one older than a count the seat took since applies nothing |
| `demand.origin` | Edge | yes | yes | `demand.origin` | an episode's open or close is missing at Core until the episode next changes; a zero-order episode may never show | Core upserts on origin_id under a strictly rising revision (UpsertDemandOrigin), so a late copy loses the comparison, and an open closes only an episode opened before it (SupersedeOpenEpisode) |
| `order.request` | Edge | yes | yes | `order.request` | the station shows an order Core never had, and no robot comes for it | Core picks the bin when it sends the robot, lifts a named bin or none, and answers a second copy of an order it holds with nothing (Dispatcher.requestHeld) |
| `order.complex_request` | Edge | yes | yes | `order.complex_request` | the station shows a swap Core never had, and no robot comes for it | as order.request's, by the bin each step names (ComplexOrderStep.BinID) |
| `order.ingest` | Edge | yes | yes | `order.ingest` | a full produce bin left unconfirmed and invisible to sourcing | Core fences a late ingest by its bin_epoch |
| `order.release` | Edge | yes | yes | `order.release` | a robot Core holds staged, and the station offers no RELEASE for it until its next ask of Core sends the release again | the release echoes the wait it was pressed for (OrderRelease.StationWait), so a copy for a wait already passed is a no-op |
| `order.cancel` | Edge | yes | yes | `order.cancel` | a robot keeps working an order its operator ended | one that does not ask cancels what is still live, and one that asks (OrderCancel.Intent) only an order still on its way; either writes nothing at Core on an order that has ended (dispatch.HandleOrderCancel) |
| `order.receipt` | Edge | yes | yes | `order.receipt` | a cart confirmed at the station that Core reads delivered until its sweep confirms it, and for good on an order the sweep skips | Core confirms only a delivered order, and a confirmed one is a no-op (dispatch.HandleOrderReceipt, LifecycleService.ConfirmReceipt) |
| `order.update` | Core | no | yes | `order.update` | the station shows a status Core has left until its next ask of Core about its live orders | it carries the order's version, and a station applies only a newer one |
| `order.staged` | Core | yes | yes | `order.staged` | the station does not know which wait the robot stands at, and offers no RELEASE for a second one until it has asked Core again | it moves no order Core has versioned, and a release for a wait the robot has left releases nothing and is answered with the wait it stands at (OrderRelease.StationWait) |

<!-- /generated -->

### Two smaller caveats

**The partition key is empty on Core.** `PartitionKey` is assigned only on the Edge. Core's empty key is inert
while the topic has one partition; raising the partition count turns it into live reordering, silently.

**`ORDER BY id` is not commit order.** `EnqueueOutbox` writes on an `Execer`: the pool for an ordinary send, or
the producing transaction for a message that must live or die with the work that caused it
(`EnqueueDataToEdge` given a `*sql.Tx`). An id is assigned at the INSERT and becomes visible at the COMMIT, so a
pass can publish a later id while an earlier one's transaction is still open; the earlier row goes on a later
pass. Two pool enqueues issued in sequence from one goroutine stay ordered. The settle gives a transactional
enqueue time to commit before the wake drain runs; it is best-effort, and the ticker is the backstop.

### The rule

If two messages about the same order are enqueued in sequence from one code path,
they arrive in that order, or the first does not arrive, or it is a must-arrive message the broker refused ten
times. **Do not build on the order alone.** A consumer must tolerate arriving second-first: it takes an outage of
ten passes, not one failed publish, but it does happen.

A consumer that mirrors orders treats "a status arrived for an order I have never seen" as an ordinary case,
not an impossible one. The Edge's order reconcile (`order.status_request`, whose response carries `unlisted`)
is load-bearing, not a backstop.

---

## Envelope Format

Every message on both topics is a single JSON object with the following structure. All fields are present in every message (except `cor`, which is omitted when empty).

```json
{
  "v":    1,
  "type": "order.request",
  "id":   "550e8400-e29b-41d4-a716-446655440000",
  "src":  {"role": "edge", "station": "stn-4f8a1c02b7e39d15"},
  "dst":  {"role": "core", "station": ""},
  "ts":   "2026-02-18T10:00:00Z",
  "exp":  "0001-01-01T00:00:00Z",
  "cor":  "previous-message-id",
  "p":    { ... }
}
```

### Envelope

<!-- generated: protocol struct Envelope -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `v` | integer |  | Version is the protocol version (Version). No consumer checks it: a change of shape is additive instead, field by field. |
| `type` | string |  | Type is the message type (a Type constant); it selects the schema of Payload. |
| `id` | string |  | ID is the message's unique id: a UUID v4, lowercase hex with hyphens. |
| `src` | [`Address`](#address) |  | Src is the sender. |
| `dst` | [`Address`](#address) |  | Dst is the intended recipient. |
| `ts` | timestamp |  | Timestamp is when the message was created, RFC 3339 in UTC. |
| `exp` | timestamp |  | ExpiresAt is the absolute time after which a receiver drops the message unprocessed, RFC 3339 in UTC. The zero time ("0001-01-01T00:00:00Z") is no expiry (NoExpiry), never "expired". |
| `cor` | string | omitempty | CorID links a reply to the message it answers, by that message's ID (an order.ack's cor is its order.request's id). Omitted when empty. |
| `p` | JSON |  | Payload is the type's body, always a JSON object. It stays raw bytes through the header decode and is decoded only once routing has chosen a handler. |

<!-- /generated -->

### Address

```json
{"role": "edge", "station": "stn-4f8a1c02b7e39d15"}
```

A station uid is `stn-` and 16 hex digits. An edge with none mints its own at first boot and writes it to its
config (`main.ensureIdentity`, `config.NewStationUID`), or an operator enrolls the station on Core first
(`POST /api/edges/enroll`) and puts the uid Core minted on the box; see [Registration Flow](#registration-flow).

<!-- generated: protocol struct Address -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `role` | string |  | Role is the sender or receiver class: RoleEdge or RoleCore. |
| `station` | string |  | Station is the station identity. For an edge, its station UID, which the edge mints at first start and keeps in its config. For Core, its configured station id. On a dispatch to every edge, StationBroadcast ("*"). Empty is valid on a message to Core, which is a singleton. |

<!-- /generated -->

### Signing

Signing is optional and symmetric: with `messaging.signing_key` set (the same secret on Core and every edge),
the sender wraps each encoded envelope as `{"env": <envelope>, "sig": "<hex HMAC-SHA256 of the env bytes>"}`
(`protocol.Sign`), and a receiver with a key drops any message that is not wrapped, unsigned or wrongly signed
before reading a header (`protocol.VerifyAndUnwrap`). With no key the envelope travels bare. The two sides must
agree: a receiver with no key does not unwrap a signed message and handles nothing from it.

---

## Two-Phase Decode

The protocol is designed for efficient filtering. Receivers should decode in two phases:

### Phase 1: Header Decode

Parse only the routing fields needed for filtering and expiry checks. In the reference implementation, this is the `RawHeader` struct:

```json
{
  "v":    1,
  "type": "order.request",
  "id":   "550e8400-...",
  "src":  {"role": "edge", "station": "stn-4f8a1c02b7e39d15"},
  "dst":  {"role": "core", "station": ""},
  "exp":  "0001-01-01T00:00:00Z"
}
```

This requires parsing only the header's six top-level fields. The `p` (payload) bytes are never touched.

#### RawHeader

<!-- generated: protocol struct RawHeader -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `v` | integer |  | as Envelope.Version |
| `type` | string |  | as Envelope.Type |
| `id` | string |  | as Envelope.ID |
| `src` | [`Address`](#address) |  | as Envelope.Src |
| `dst` | [`Address`](#address) |  | as Envelope.Dst |
| `exp` | timestamp |  | as Envelope.ExpiresAt; checked before any payload byte is read |

<!-- /generated -->

**Actions in Phase 1**, in the order the reference ingestor (`(*Ingestor).HandleRaw`) runs them:

1. **Signature** -- when signing is enabled, verify and unwrap (see [Signing](#signing)).
2. **Expiry check** -- drop if `exp` is set and in the past (current UTC time > `exp`); the zero time is no expiry.
3. **Destination filter** -- apply topic-specific filtering rules (see [Filtering](#filtering)).

If any check fails, discard the message without deserializing the payload. The one exception is an expired
message that passes the filter while the ingestor has an `OnExpired` hook: Core's decodes the message in full and
answers an expired `edge.ask` as expired.

A consumer should also reject a `v` it does not recognize. The reference ingestor does not read `v`: version 1 is
the only one.

### Phase 2: Full Decode

If Phase 1 passes, deserialize the complete envelope including the `p` field into the appropriate payload struct based on `type`.

For `data` type messages, this involves a **two-level decode**: first into the `Data` wrapper (to extract the `subject`), then the inner `data` field into the subject-specific struct. See [Data Channel](#data-channel).

### Filtering

**Core (subscribed to `shingo.orders`):**
Core accepts all messages on the orders topic. No filtering needed -- every message on `shingo.orders` is intended for core.

**Edge (subscribed to `shingo.dispatch`):**
Each edge filters by destination node:

```
accept if dst.station == self_station_id OR dst.station == "*"
reject otherwise
```

Since edges only subscribe to `shingo.dispatch`, all messages are already `dst.role == "edge"`. The filter only checks `dst.station`.

---

## Message Types

### Type String Format

Type strings use dotted notation: `{category}.{action}`. Two categories exist for typed messages:

- `order.*` -- Transport order lifecycle
- `data` -- Generic data channel (subject-based dispatch)

A third, `robot.*`, rides only [the ephemeral topic](#the-ephemeral-topic) and is not in the registry below:
no router dispatches it ([Live robot feed](#live-robot-feed)).

### Complete Type Registry

Edge → Core types ride `shingo.orders`, Core → Edge types `shingo.dispatch`; `data` rides both. The direction is
the side whose composition root registers a handler that acts on the type (the other side registers an empty one),
and the payload is the struct that handler decodes.

<!-- generated: protocol/types.go AllTypes -->

| Type | Constant | Direction | Payload |
|---|---|---|---|
| `data` | `TypeData` | both | [`Data`](#data) |
| `order.request` | `TypeOrderRequest` | Edge → Core | [`OrderRequest`](#orderrequest) |
| `order.cancel` | `TypeOrderCancel` | Edge → Core | [`OrderCancel`](#ordercancel) |
| `order.receipt` | `TypeOrderReceipt` | Edge → Core | [`OrderReceipt`](#orderreceipt) |
| `order.redirect` | `TypeOrderRedirect` | Edge → Core | [`OrderRedirect`](#orderredirect) |
| `order.complex_request` | `TypeComplexOrderRequest` | Edge → Core | [`ComplexOrderRequest`](#complexorderrequest) |
| `order.release` | `TypeOrderRelease` | Edge → Core | [`OrderRelease`](#orderrelease) |
| `order.ingest` | `TypeOrderIngest` | Edge → Core | [`OrderIngestRequest`](#orderingestrequest) |
| `order.ack` | `TypeOrderAck` | Core → Edge | [`OrderAck`](#orderack) |
| `order.waybill` | `TypeOrderWaybill` | Core → Edge | [`OrderWaybill`](#orderwaybill) |
| `order.update` | `TypeOrderUpdate` | Core → Edge | [`OrderUpdate`](#orderupdate) |
| `order.delivered` | `TypeOrderDelivered` | Core → Edge | [`OrderDelivered`](#orderdelivered) |
| `order.error` | `TypeOrderError` | Core → Edge | [`OrderError`](#ordererror) |
| `order.cancelled` | `TypeOrderCancelled` | Core → Edge | [`OrderCancelled`](#ordercancelled) |
| `order.staged` | `TypeOrderStaged` | Core → Edge | [`OrderStaged`](#orderstaged) |
| `order.skipped` | `TypeOrderSkipped` | Core → Edge | [`OrderSkipped`](#orderskipped) |

<!-- /generated -->

---

## Data Channel

The `data` message type provides a generic, extensible channel for non-order communication. Instead of adding new top-level message types for every feature, data messages use **subject-based dispatch**: the `subject` field inside the payload selects the schema, and the `data` field carries the subject-specific body.

### Data Payload Structure

```json
{
  "v": 1,
  "type": "data",
  "id": "...",
  "src": {"role": "edge", "station": "stn-4f8a1c02b7e39d15"},
  "dst": {"role": "core", "station": ""},
  "ts": "2026-02-18T10:01:00Z",
  "exp": "2026-02-18T10:06:00Z",
  "p": {
    "subject": "edge.heartbeat",
    "data": {"feeds": {"nodes": "3f9c0a1b2d4e5f60", "scene": "", "catalog": "a3c26451e6bac0e0"}}
  }
}
```

#### Data

The subjects are the [Known Subjects](#known-subjects).

<!-- generated: protocol struct Data -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `subject` | string |  | Subject selects the body's schema: a Subject constant, dotted ("edge.heartbeat"). |
| `data` | JSON |  | Body is the subject's payload. It stays raw JSON until the handler registered for Subject decodes it, so an unhandled subject never has its body read. |

<!-- /generated -->

### Two-Level Decode

Handlers process data messages in two steps:

1. **Level 1:** Decode the envelope payload into `Data` (extracts `subject` and raw `data` bytes).
2. **Level 2:** Switch on `subject` and decode the `data` field into the appropriate subject-specific struct.

This design means unhandled subjects never touch the inner body bytes -- only the `subject` string is inspected.

### Request/Reply

Data messages use the envelope's existing `cor` (correlation ID) field for request/reply patterns. No additional fields are needed. A reply sets `cor` to the original message's `id`.

### Known Subjects

The direction is which side's inbound list names the subject (`protocol.CoreInboundSubjects` /
`EdgeInboundSubjects`); the payload is the struct that side's registered handler decodes.

<!-- generated: protocol/types.go AllSubjects -->

| Subject | Constant | Direction | Payload |
|---|---|---|---|
| `bins.snapshot` | `SubjectBinsSnapshot` | Core → Edge | [`NodeBinsSnapshot`](#nodebinssnapshot) |
| `bins.watch` | `SubjectBinsWatch` | Edge → Core | [`BinWatchList`](#binwatchlist) |
| `catalog.payloads_request` | `SubjectCatalogPayloadsRequest` | Edge → Core | none (empty body) |
| `catalog.payloads_response` | `SubjectCatalogPayloadsResponse` | Core → Edge | [`CatalogPayloadsResponse`](#catalogpayloadsresponse) |
| `containment.snapshot` | `SubjectContainmentSnapshot` | Core → Edge | [`ContainmentSnapshot`](#containmentsnapshot) |
| `demand.origin` | `SubjectDemandOrigin` | Edge → Core | [`DemandOriginState`](#demandoriginstate) |
| `edge.answer` | `SubjectEdgeAnswer` | Core → Edge | [`EdgeAnswer`](#edgeanswer) |
| `edge.ask` | `SubjectEdgeAsk` | Edge → Core | [`EdgeAsk`](#edgeask) |
| `edge.cells` | `SubjectEdgeCells` | Edge → Core | [`CellCatalog`](#cellcatalog) |
| `edge.heartbeat` | `SubjectEdgeHeartbeat` | Edge → Core | [`EdgeHeartbeat`](#edgeheartbeat) |
| `edge.heartbeat_ack` | `SubjectEdgeHeartbeatAck` | Core → Edge | [`EdgeHeartbeatAck`](#edgeheartbeatack) |
| `edge.register` | `SubjectEdgeRegister` | Edge → Core | [`EdgeRegister`](#edgeregister) |
| `edge.register_request` | `SubjectEdgeRegisterRequest` | Core → Edge | [`EdgeRegisterRequest`](#edgeregisterrequest) |
| `edge.registered` | `SubjectEdgeRegistered` | Core → Edge | [`EdgeRegistered`](#edgeregistered) |
| `edge.stale` | `SubjectEdgeStale` | Core → Edge | [`EdgeStale`](#edgestale) |
| `inventory.bin_epoch_refresh` | `SubjectBinEpochRefresh` | Core → Edge | [`BinEpochRefresh`](#binepochrefresh) |
| `inventory.lineside_bucket_level` | `SubjectLinesideBucketLevel` | Edge → Core | [`LinesideBucketLevel`](#linesidebucketlevel) |
| `inventory.lineside_level_report` | `SubjectLinesideLevelReport` | Edge → Core | [`LinesideLevelReport`](#linesidelevelreport) |
| `inventory.uop_adjustment` | `SubjectUOPAdjustment` | Core → Edge | [`UOPAdjustment`](#uopadjustment) |
| `log.correction` | `SubjectLogCorrection` | Core → Edge | [`LogCorrection`](#logcorrection) |
| `log.page` | `SubjectLogPage` | Edge → Core | [`LogPage`](#logpage) |
| `node.list_request` | `SubjectNodeListRequest` | Edge → Core | [`NodeListRequest`](#nodelistrequest) |
| `node.list_response` | `SubjectNodeListResponse` | Core → Edge | [`NodeListResponse`](#nodelistresponse) |
| `node.structure_changed` | `SubjectNodeStructureChanged` | Core → Edge | [`NodeStructureChanged`](#nodestructurechanged) |
| `order.projected` | `SubjectOrderProjected` | Core → Edge | [`OrderProjection`](#orderprojection) |
| `order.status_request` | `SubjectOrderStatusRequest` | Edge → Core | [`OrderStatusRequest`](#orderstatusrequest) |
| `order.status_response` | `SubjectOrderStatusResponse` | Core → Edge | [`OrderStatusResponse`](#orderstatusresponse) |
| `plant.claims` | `SubjectPlantClaims` | Edge → Core | [`PlantClaimsReport`](#plantclaimsreport) |
| `sourcing.state` | `SubjectSourcingState` | Core → Edge | [`SourcingStateReport`](#sourcingstatereport) |
| `supply.refusal` | `SubjectSupplyRefusal` | Edge → Core | [`SupplyRefusalState`](#supplyrefusalstate) |
| `supply.refusal_snapshot` | `SubjectSupplyRefusalSnapshot` | Core → Edge | [`SupplyRefusalSnapshot`](#supplyrefusalsnapshot) |
| `supply.refusal_state` | `SubjectSupplyRefusalState` | Core → Edge | [`SupplyRefusalState`](#supplyrefusalstate) |
| `transit.bin_landed` | `SubjectBinLanded` | Core → Edge | [`BinLanded`](#binlanded) |
| `transit.bin_picked_up` | `SubjectBinPickedUp` | Core → Edge | [`BinPickedUp`](#binpickedup) |
| `transit.bin_return` | `SubjectBinReturn` | Core → Edge | [`BinReturn`](#binreturn) |

<!-- /generated -->

Every row links its payload's field table below. The table is generated from `protocol.AllSubjects()` and the
composition roots' handler registrations, so a subject added to the code without regenerating this doc fails the
docgen drift test (`TestGeneratedBlocksAreCurrent`).

A new subject needs no envelope or type change: a `Subject…` constant in `protocol/types.go`, an entry in the
receiving side's inbound list (`CoreInboundSubjects` or `EdgeInboundSubjects`), a payload struct, a handler on
that side's subject router, and a TTL in `protocol/expiry.go` when the 5-minute default is wrong for it. Each
composition root checks at boot that every subject in its inbound list has a handler, and refuses to start
otherwise.

### Subject-Specific TTLs

Data messages have a default TTL of 5 minutes, but individual subjects can override this:

<!-- generated: protocol/expiry.go DataTTLFor -->

| Subject | TTL |
|---|---|
| `bins.snapshot` | 5 min |
| `bins.watch` | 5 min |
| `catalog.payloads_request` | 5 min |
| `catalog.payloads_response` | 5 min |
| `containment.snapshot` | 5 min |
| `demand.origin` | **none** |
| `edge.answer` | **none** |
| `edge.ask` | 25 s |
| `edge.cells` | 5 min |
| `edge.heartbeat` | 5 min |
| `edge.heartbeat_ack` | 5 min |
| `edge.register` | 5 min |
| `edge.register_request` | 5 min |
| `edge.registered` | 5 min |
| `edge.stale` | 5 min |
| `inventory.bin_epoch_refresh` | **none** |
| `inventory.lineside_bucket_level` | **none** |
| `inventory.lineside_level_report` | 5 min |
| `inventory.uop_adjustment` | **none** |
| `log.correction` | **none** |
| `log.page` | **none** |
| `node.list_request` | 5 min |
| `node.list_response` | 5 min |
| `node.structure_changed` | 5 min |
| `order.projected` | 5 min |
| `order.status_request` | 5 min |
| `order.status_response` | 5 min |
| `plant.claims` | 5 min |
| `sourcing.state` | 5 min |
| `supply.refusal` | 5 min |
| `supply.refusal_snapshot` | 5 min |
| `supply.refusal_state` | 5 min |
| `transit.bin_landed` | **none** |
| `transit.bin_picked_up` | **none** |
| `transit.bin_return` | 5 min |

A subject not listed gets the `data` type's TTL (5 min).

<!-- /generated -->

**Nine subjects carry NO expiry at all** (`protocol.NoExpiry`; `protocol/docs_drift_test.go` keeps this count in
step with `protocol/expiry.go`). Every other data subject is a snapshot whose successor carries the same truth
seconds later, so discarding a late copy costs nothing. For these nine a dropped copy costs more than a late one,
and each is a row of the [must-arrive table](#must-arrive), which says what a dropped copy costs and why a late or
repeated copy is safe at its receiver. An `edge.ask` that carries a press the edge keeps has none either
([EdgeAsk](#edgeask)).

A no-expiry message carries the zero time (`"0001-01-01T00:00:00Z"`) in `exp`, which a receiver reads as never
expiring — not `now`, which would read as already expired on the next tick. Both stamping sites go through
`zeroOrDeadline`.

---

## Message Expiry (TTL)

Every message carries an absolute expiry timestamp in the `exp` field, the zero time for a message that never
expires. Receivers must check it before processing:

```
if exp != zero_time and current_utc_time > exp:
    drop message (do not process)
```

### Default TTL Values

These are the TTLs applied by the sender when creating a message. The `exp` field is always an absolute timestamp (not a duration).

<!-- generated: protocol/expiry.go DefaultTTLFor -->

| Type | TTL |
|---|---|
| `data` | 5 min |
| `order.request` | **none** |
| `order.cancel` | **none** |
| `order.receipt` | **none** |
| `order.redirect` | 10 min |
| `order.complex_request` | **none** |
| `order.release` | **none** |
| `order.ingest` | **none** |
| `order.ack` | 10 min |
| `order.waybill` | 30 min |
| `order.update` | 10 min |
| `order.delivered` | 60 min |
| `order.error` | 30 min |
| `order.cancelled` | 30 min |
| `order.staged` | **none** |
| `order.skipped` | 30 min |

A type not listed gets `FallbackTTL` (10 min). A `data` envelope's TTL is its subject's (below).

<!-- /generated -->

`order.release` and `order.ingest` carry no expiry: a dropped release strands a staged robot; a dropped ingest
leaves a full bin unconfirmed. Core fences a late ingest by its `bin_epoch`, and the release's `station_wait` echo
makes a late release for a passed wait a no-op. Neither is dead-lettered.

`order.request` and `order.complex_request` carry none either, and are not dead-lettered: a dropped one is a robot
the operator asked for and never gets. A message offered again is the same bytes, so its `ts` stays the press's
however late it arrives. An Edge older than this stamps ten minutes on both, and Core drops one read later than
that; an older Core reads the zero time as no expiry and runs a late one as it was sent.

### Why Absolute Timestamps

Relative TTLs (durations) are ambiguous when messages sit in a Kafka partition during edge reconnection. Absolute timestamps make expiry calculation trivial for any consumer: compare `exp` to your current UTC clock. No need to know when the message was enqueued or how long it sat in transit.

---

## Payload Schemas

All payloads are JSON objects nested inside the `p` field of the envelope. Fields marked "omitempty" may be absent from the JSON when their value is the zero value for that type (empty string, 0, false).

### Data Channel Schemas

These schemas are used as the `data` field inside `data`-type messages. See [Data Channel](#data-channel).

#### EdgeRegister

Sent by an edge node on startup and on every reconnect via `data` message with subject `edge.register`.

Core resolves the station by its uid (the envelope's `src.station`). A uid Core holds is updated in place (`registry.Register`):
hostname, instance, version, timezone and schema version, with the hostname and instance compared against the
station's binding so a second machine on one uid is recorded as a conflict. A uid Core has never seen is
introduced as an unclaimed station (`registry.Introduce`: no display name, `claimed_at` empty) and then
registered the same way; it runs meanwhile, its work attributed to its own uid, and Core's Stations page lists
it as unclaimed until someone names it. An edge can create a new station this way but cannot become an existing
one: that takes the existing station's uid on the box. The station identity terms are in
[terminology.md](terminology.md). A non-empty `catalog` refreshes the station's cells in `edge_cells`; a cell it
no longer lists is marked stale.

```json
{
  "hostname":   "edge-01.local",
  "instance":   "9a3f7c21d0b45e88",
  "version":    "1.2.0"
}
```

<!-- generated: protocol struct EdgeRegister -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `hostname` | string |  | Hostname is the OS hostname: attribute data and a weak duplicate signal, since two Pis flashed from one SD image share it. |
| `instance` | string | omitempty | Instance is a random id drawn once per process at boot. It is the only field that separates two clones of one SD card (same hostname, same station uid), and Core alarms when a displaced instance returns: a reboot draws a value it has never used and a live process keeps its own. Absent means "cannot judge", as from an older Edge; an older Core ignores it. |
| `version` | string |  | Version is the edge application's software version. |
| `timezone` | string | omitempty | Timezone is the edge's plant display zone (IANA name, e.g. "America/Chicago"), read from its live config at send time, so Core's /edges page shows each station's zone. Empty on an unconfigured edge, which the table shows as "go set it". Additive: an older Core drops the unknown field (the wire decoders accept unknown fields), and an older edge sends nothing, which a new Core reads as "unknown". |
| `schema_version` | integer | omitempty | SchemaVersion is the schema_migrations version the Edge's boot migration left its database at, sent on register only (it cannot change while the process lives) and shown on Core's /edges page beside Core's own. -1 is "could not read it" (a failed Latest at boot); 0 or absent is an edge that predates the versioned runner, not a fault. Additive: an older Core drops it. |
| `catalog` | [`CellCatalogEntry`](#cellcatalogentry)[] | omitempty | Catalog is the edge's cell catalog, as on CellCatalog. Additive and omitempty: an older Core ignores it, and absent means no catalog, not an error. |

<!-- /generated -->

##### CellCatalogEntry

<!-- generated: protocol struct CellCatalogEntry -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `cell_label` | string |  |  |
| `processes` | [`CellProcessBinding`](#cellprocessbinding)[] |  |  |

<!-- /generated -->

##### CellProcessBinding

<!-- generated: protocol struct CellProcessBinding -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `process_id` | integer |  |  |
| `style_id` | integer |  |  |
| `plc_name` | string |  |  |
| `tag_name` | string |  |  |

<!-- /generated -->

The sending station is the envelope's `src.station`, which is what Core's handlers read. The register, the
heartbeat, the robot watch and [`LinesideLevelReport`](#linesidelevelreport) don't repeat it in the body. A v0.19.0
Edge still does (`station_id`, `station`); Core ignores those keys.

#### CellCatalog

Sent on `edge.cells`: an edge's whole cell catalog, with its digest (`CellCatalogDigest` in `protocol/feeds.go`).
Core applies it as the sending station's whole set (`HandleEdgeCells`): the cells it names are live and every other
cell of that station's goes stale, so an empty catalog leaves none, which the register's `catalog` cannot do. The
body names no station; the sender is the envelope's `src.station`. It is a snapshot the heartbeat ack heals, so it
takes the data channel's TTL.

<!-- generated: protocol struct CellCatalog -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `digest` | string |  | Digest is CellCatalogDigest(Cells), set by the Edge where it builds the catalog. Core should keep it with the station's cells and answer OwnedCells with it on the heartbeat ack (OwnedSingleton), never recomputing it. |
| `cells` | [`CellCatalogEntry`](#cellcatalogentry)[] |  | Cells is every cell the Edge reports. NOT omitempty: an empty catalog is a value, and Core empties the station's cells on it. |

<!-- /generated -->

#### EdgeHeartbeat

Sent every 60 seconds by each edge node via `data` message with subject `edge.heartbeat`.

```json
{
  "feeds":      {"nodes": "3f9c0a1b2d4e5f60", "scene": "", "catalog": "a3c26451e6bac0e0"}
}
```

<!-- generated: protocol struct EdgeHeartbeat -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `timezone` | string | omitempty | Timezone mirrors EdgeRegister.Timezone on every heartbeat, read from the live config at send time: a zone saved mid-run is reported from the next heartbeat, though the Edge's own display keeps its boot zone until a restart. |
| `feeds` | object (string → string) |  | Feeds names, per Core feed this Edge holds (FeedContainment, ...), the digest it holds — "" when it holds nothing yet. Core answers each key on the ack and sends the feed where they differ (see feeds.go). Core answers only the keys named, so null and {} alike (an Edge that predates feeds) are sent no feed; not omitempty, so a new Edge sends at least {}. |
| `owned` | object (string → string) |  | Owned is the other direction of THE RULE (feeds.go): per family of data this Edge owns and Core holds a copy of (AllOwned), the family's digest as this Edge holds it, OwnedDigest of its members. Core answers each family on the ack (EdgeHeartbeatAck.Owned) and the Edge sends the members that differ. Absence, three ways. nil (null; not omitempty, so a new Edge sends at least {}) quotes no map, and Core answers no Owned. A family left off is one this Edge could not read: Core answers nothing for it and nothing is sent for it. A family that holds none is present at OwnedDigest of no members, a real digest, never "". |
| `placed_seq_high` | integer | omitempty | PlacedSeqHigh is the highest placement stamp a seat of this Edge was told, 0 for none: of a landing, a lift or a Released applied at its node (BinLanded, BinPickedUp, UOPAdjustment PlacedSeq), each a value Core drew. A Core whose placement sequence is behind it (restored from a backup) moves the sequence up to it and logs it, so its next placement outranks every stamp an Edge holds. Absent from an Edge older than it and from one told no stamp. PIN: TestHeartbeat_AStampPastTheSequenceMovesItUp |
| `clock_offset_ms` | integer | omitempty | ClockOffsetMS is this Edge's clock minus Core's, as the Edge last measured it on a heartbeat Core answered within two seconds: out by one at most. This envelope's own ts cannot say it, as what the heartbeat waited on its way reads as the Edge being behind. Absent from an Edge whose run has had no such answer, and from an older one: Core keeps the reading it has. PIN: TestOnCoreAck_ItReadsItsClockOffAPromptAnswer PIN: TestHeartbeat_RecordsTheEdgesClockOffset |
| `log` | [`LogHead`](#loghead) | omitempty | Log is this Edge's log as it stands (LogHead): its era, its head and its start rows. Core answers it on the ack (EdgeHeartbeatAck.Log). nil (absent) is an Edge on the old stream, an older Edge or one that writes no log: Core answers no Log and leaves the station's applied row alone. PIN: TestLogHeartbeat_AnOlderEdgeIsOnTheOldStream |

<!-- /generated -->

##### LogHead

The station's log on the heartbeat (`log`): the era the Edge writes in, its head (the highest id written in that
era), and the id and mark of every start row it holds in it. Core compares each start row at or below its applied
row with its copy: if Core holds another row at that id, or the head is below the applied row, the Edge's file went
back, and Core closes the era before the lowest start row it does not hold (the head plus one if none) and names the
next era on the ack (`LogAnswer`). An id Core holds no readable row at is no evidence either way. An Edge in an era
above Core's has it taken at row 0, and Core holds the era it leaves open. An Edge in a live era below Core's that
Core did not close has that era held open (at the highest row Core holds there, if Core kept no record of it) and
judged as Core's own: a file that went back there closes it, and Core names the era above its own for the re-key.
Absent: the station is on the old stream, and Core answers no `log`. `acts` is the list of the person's presses that
wait for Core's answer, read after the head (`LogActs`).

<!-- generated: protocol struct LogHead -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `era` | integer |  |  |
| `head` | integer |  |  |
| `starts` | [`LogStart`](#logstart)[] | omitempty |  |
| `acts` | [`LogActs`](#logacts) | omitempty |  |

<!-- /generated -->

##### LogActs

Every act of the station's log (`LogPage`, kind `act`) that waits for its answer at or below row `row` of era `era`, on
each heartbeat (`log.acts`) and on each page that carries an act. It says nothing of an act above that row, so a
list read before a press, and taken after it, ends nothing. An act that a heartbeat's list names, and Core answered 55
seconds ago or more, is answered again. For a page's list none is: a station sends the pages of a backlog without
waiting for Core, so each names acts whose answers are on their way.
One it does not name, that Core has not run, is closed unrun: the station holds its answer. One it names whose row Core
has passed and does not hold is answered "Core could not read this press". Absent: the station cannot say, and Core
runs and closes nothing.

<!-- generated: protocol struct LogActs -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `era` | integer |  |  |
| `row` | integer |  |  |
| `acts` | [`LogActWait`](#logactwait)[] |  |  |

<!-- /generated -->

##### LogActWait

<!-- generated: protocol struct LogActWait -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `act` | string |  |  |
| `kind` | string |  |  |
| `era` | integer |  |  |
| `row` | integer |  |  |
| `bin` | integer | omitempty |  |

<!-- /generated -->

##### LogStart

<!-- generated: protocol struct LogStart -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `id` | integer |  |  |
| `mark` | string |  |  |

<!-- /generated -->

#### EdgeRegistered

Acknowledges a successful edge registration via `data` message with subject `edge.registered`. The `cor` (correlation ID) field in the envelope links back to the original registration message.

```json
{
  "message": "registered"
}
```

<!-- generated: protocol struct EdgeRegistered -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `message` | string | omitempty | Message is a human-readable status message. |
| `ephemeral_topic` | string | omitempty | EphemeralTopic is the ephemeral topic (ephemeral.go) Core has created and verified, as on EdgeHeartbeatAck.EphemeralTopic; absent when it has none. Every registration and every ack states it afresh. |

<!-- /generated -->

#### EdgeHeartbeatAck

Acknowledges a heartbeat via `data` message with subject `edge.heartbeat_ack`. Provides server timestamp for optional clock drift detection.

```json
{
  "server_ts":  "2026-02-18T10:01:01Z",
  "feeds":      {"nodes": "3f9c0a1b2d4e5f60", "scene": "9d1e", "catalog": "a3c26451e6bac0e0"}
}
```

<!-- generated: protocol struct EdgeHeartbeatAck -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `server_ts` | timestamp |  | ServerTS is Core's clock when it answered. The edge compares it with its own and shows the offset on /status, Core's outbox delay in it, and measures the one it reports by it (EdgeHeartbeat.ClockOffsetMS). |
| `timezone` | string | omitempty | Timezone is the plant's IANA zone as explicitly configured on Core, empty when Core has not been told. It is not Core's resolved zone: that folds in Core's own default, which would reach every edge as if chosen and clear the blank-zone warnings. An edge adopts it only to fill a blank, never over a zone typed locally (shingo-edge adoptPlantTimezone). Additive: an older edge ignores the field, and an older Core sends nothing, which a new edge reads as "Core has no opinion". |
| `display_name` | string | omitempty | DisplayName is the station's name for people, as Core's registry holds it (edge_registry.display_name, set on Core's Stations page). Core owns it; the Edge shows it and has no control that edits it. A pointer, because absent and empty differ: nil (no key) is no answer (an older Core, or a registry write for this heartbeat that failed or found no row), and the Edge keeps the name it holds; "" is Core holding no name, and the Edge shows the uid. Additive: an older Edge ignores the key. |
| `feeds` | object (string → string) |  | Feeds is Core's current digest for each key the heartbeat named that Core could read. A key Core failed to read is absent, not "" (a digest of nothing), so the Edge confirms nothing it was not told. Not omitempty: a new Core sends at least {}, and nil is how the Edge recognises an older Core and keeps its own timers running. |
| `owned` | object (string → [`OwnedAnswer`](#ownedanswer)) |  | Owned answers the heartbeat's Owned: per family it named that Core could read, Core's digest of what it holds from this Edge and, only when that differs from the heartbeat's, the members (OwnedAnswer). The Edge sends each member it holds that differs or that Core lacks, sends empty each member Core holds that it lacks, and confirms the rest. Absence, three ways, as on the heartbeat. nil (null; not omitempty) is no answer: the Edge sends and settles nothing. A family left off is one Core could not read (or does not serve): the Edge sends and confirms nothing for it. A family whose answer holds no members is Core holding none. |
| `asks` | string[] | omitempty | Asks is every ask kind this Core answers (protocol.AskKinds, as registered), sorted. The Edge sends an ask of a kind only while the last ack named it, and refuses the act otherwise. nil (absent) is a Core without the ask pair. PIN: TestAskOrRefuse_ACoreWithoutTheKindIsRefused |
| `acts` | string[] | omitempty | Acts is every kind of act this Core takes from a station's log (acts.go), sorted, on every ack, also one that could not answer the log. Absent from a Core that takes none: the station sends its presses as asks, and answers itself those that wait in its log. A Core that takes any checks an order that names the load it was pressed on (OrderRequest.Epoch) however late it comes, so a station may send one off what Core last told it. Additive: an older Edge ignores it. |
| `ephemeral_topic` | string | omitempty | EphemeralTopic is the ephemeral topic (ephemeral.go) this Core created and whose retention it read back and verified; absent when it has none. An Edge touches the topic only while the last ack or registration named it: absent from a later one (an older Core, or one that could not verify it) stops the Edge's reader and writer. Additive: an older Edge ignores the key and does not read the topic. PIN: TestRobotWatch_SentOnlyWhileShownAndNamed |
| `log` | [`LogAnswer`](#loganswer) | omitempty | Log answers the heartbeat's Log (LogAnswer): the log's capability, the station's era at Core and the row Core has applied in it. Absent when the heartbeat named no log, or Core could not read its applied row. An Edge should ship pages only while the last ack names the capability and an era. Additive: an older Edge ignores the key. |

<!-- /generated -->

##### OwnedAnswer

The Edge-owned direction of the feed digests: the data the edge owns and Core holds a copy of, one map each way.
The heartbeat's `owned` quotes, per family, the edge's digest (`OwnedDigest` over the family's members); the ack's
`owned` answers, per family Core could read, Core's digest and, only when it differs, the members Core holds; the
edge sends the members that differ. The families are `AllOwned` in `protocol/feeds.go`: `claims` (a member per
process, carried by `plant.claims`), `bins.watch` and `cells` (one member each, carried by `bins.watch` and
`edge.cells`; an empty list or catalog is no member). Absence: `owned` null quotes or answers nothing,
and nothing is sent for it; a family left off is one the sender could not read, and nothing is
sent for it; a family with no members is one that holds none.

<!-- generated: protocol struct OwnedAnswer -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `digest` | string |  | Digest is OwnedDigest of the members Core holds for the family from this Edge, each at the digest that arrived with it. Equal to the heartbeat's quote: the family has converged, and Members is left off. |
| `members` | object (string → string) | omitempty | Members is what Core holds, member name to digest, sent only when Digest differs from the quote. Absent and {} both mean Core holds none: the digest compare decides whether members were sent, never their presence, which is why omitempty is safe here. A member at "" is one Core holds with no digest (for claims, a mirrored process with no report row): never equal to the Edge's, so the Edge sends it, or sends it empty. |

<!-- /generated -->

##### LogAnswer

Core's answer to the heartbeat's `log`: the capability (`protocol.LogCapability`), the station's era at Core, and the
highest row Core has applied in it, the row the Edge sends again from. An Edge ships pages (`log.page`) only while
the last ack names the capability and an era. `rekey` is set while the Edge writes in an era Core closed: the
Edge moves its rows from `rekey.from` of `rekey.era` on into `era`, as ids 1, 2, ..., and ships them there; Core's
rows of the closed era stay in it, the ones at or above the close being rows the Edge's file lost, and count as Core
counted them (`stationlog.CountsSQL`); the first count of each counter after the close is flagged and counts nothing. `eras` names, oldest first, each live
era below `era` that Core holds open, with the row Core has applied there: the Edge sends each era it holds above
that row, oldest first, before its own, and an Edge writing in one of them ships it there. Core takes a page of an
era it holds open at that row plus one. Never a history era; absent, none. An Edge that predates `eras` ignores the
key.

<!-- generated: protocol struct LogAnswer -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `capability` | string |  |  |
| `era` | integer |  |  |
| `applied` | integer |  |  |
| `rekey` | [`LogRekey`](#logrekey) | omitempty |  |
| `eras` | [`LogEraApplied`](#logeraapplied)[] | omitempty |  |

<!-- /generated -->

##### LogRekey

<!-- generated: protocol struct LogRekey -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `era` | integer |  |  |
| `from` | integer |  |  |

<!-- /generated -->

##### LogEraApplied

<!-- generated: protocol struct LogEraApplied -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `era` | integer |  |  |
| `applied` | integer |  |  |

<!-- /generated -->

#### Live robot feed

Two message types on [the ephemeral topic](#the-ephemeral-topic), sent as plain envelopes (`type` is the
message type, `p` its body; no `data` wrapper), signed, with `exp` 10 s after `ts`.

- **`robot.watch`** (`TypeRobotWatch`), Edge → Core, `dst` role `core`. The Core order uuids this Edge's
  operator stations are showing a robot for, together. Sent at once when the set changes and every 5 s
  (`RobotWatchInterval`) while it is not empty; an Edge with nothing shown sends nothing. Core keys the watch on
  `src.station` (a body naming another station is dropped) and keeps it for 15 s (`RobotWatchLease`) after the
  last one; every watch replaces the one before.
- **`robot.positions`** (`TypeRobotPositions`), Core → one Edge, `dst` station = the watching Edge's uid. One per
  robot poll (2 s, `RobotPollInterval`, which the body carries as `interval_ms`) per station with a live watch,
  built from that poll. Core honours only the watched orders that are the station's own and that the fleet holds
  on a robot (dispatched, in transit, staged or faulted, `IsVendorTracked`, with `orders.robot_id` read each
  poll); an order whose robot the poll did not list connected is left out. **No live watch: no database read,
  nothing built, nothing sent.**

The bodies are `RobotWatch` and `RobotPositions` (`protocol/ephemeral.go`). Each side reads the topic through
`router.ReadEphemeral` over a router of its own, which carries only the types that side reads.

```json
{"v":1,"type":"robot.positions","id":"…","src":{"role":"core","station":"core"},
 "dst":{"role":"edge","station":"stn-4f8a1c02b7e39d15"},"ts":"2026-11-14T15:30:00.1234Z","exp":"2026-11-14T15:30:10.1234Z",
 "p":{"t":"2026-11-14T15:30:00.123Z","interval_ms":2000,
      "orders":[{"order_uuid":"…","robot_id":"AMR-01","x":12.5,"y":-3.25,"heading":1.5708,"path":["LM7","LM31","AP32"]}]}}
```

The registry below is generated from the readers' registrations: each type is read by the one side whose
composition root registers it behind `router.ReadEphemeral`.

<!-- generated: protocol/ephemeral.go EphemeralTypes -->

| Type | Constant | Direction | Payload | TTL |
|---|---|---|---|---|
| `robot.watch` | `TypeRobotWatch` | Edge → Core | [`RobotWatch`](#robotwatch) | 10 s |
| `robot.positions` | `TypeRobotPositions` | Core → Edge | [`RobotPositions`](#robotpositions) | 10 s |

<!-- /generated -->

##### RobotWatch

<!-- generated: protocol struct RobotWatch -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `order_uuids` | string[] |  | OrderUUIDs are the Core order uuids this Edge's operator stations are showing, together, sorted and each once. Core honours only the ones whose order is this station's. Every watch replaces the one before it. |

<!-- /generated -->

##### RobotPositions

<!-- generated: protocol struct RobotPositions -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `t` | timestamp |  | T is when Core's robot poll sampled the fleet (Core's clock, UTC, millisecond precision). |
| `interval_ms` | integer |  | IntervalMS is Core's robot poll interval, so a reader can count the updates it missed. |
| `orders` | [`RobotPosition`](#robotposition)[] |  | Orders is one entry per watched order of this station that the fleet holds on a robot (IsVendorTracked) and whose robot this poll listed connected. Any other is left out rather than sent stale; [] when none is. |

<!-- /generated -->

##### RobotPosition

<!-- generated: protocol struct RobotPosition -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `order_uuid` | string |  | OrderUUID is the watched order's Core uuid. |
| `robot_id` | string |  | RobotID is the robot Core holds the order on (orders.robot_id), read on this poll: the live robot, not the one an earlier message named. |
| `x` | float |  | X and Y are the robot's position in the scene's frame, metres. |
| `y` | float |  | See `x`. |
| `heading` | float |  | Heading is the robot's heading, radians, as the fleet reports it. |
| `moving` | boolean |  | Moving is Core's word on whether the robot is driving, decided on its robot poll from every sample (engine robot_motion.go), so a reader knows on its first message. A Core predating it sends false, so deploy Core first. |
| `path` | string[] | omitempty | Path is the route the fleet has left the robot to drive, as scene point names, the robot's current point first. Absent when there is none to draw: no plan, an id the scene cannot name, or no synced scene. |

<!-- /generated -->

#### Node bins feed

The bins at the nodes an edge's operator stations draw, held by the edge as a copy. The edge owns the watch
list and Core quotes its digest on the ack (`owned`, family `bins.watch`); Core owns the snapshot, feed key `bins`, one per edge.
Both digests are in `protocol/feeds.go` (`BinWatchDigest`, `NodeBinsDigest`).

The contract, as the edge reads it:

- **Scope.** The edge publishes the names it watches (`BinWatchList`), built from its own stations with no Core
  call (`StationService.WatchedBinNodes`). Core answers one row per name and expands a watched group into its
  members. Containment destinations are the containment feed's.
- **Row.** `state` says what the name is: unknown (no node by that name, a renamed one included), group, empty or
  occupied; an unknown name and a group are never an empty. `bins` is how many bins stand at the node, and the
  resident bin is the one of them with the highest id. `epoch` is the resident carrier's generation and moves at
  generation boundaries only; `stocked` and `partial` move at crossings only. `inbound` is the live orders the
  dropoff gate counts as on their way to the node. `placed_seq` is the stamp of the node's latest placement but an
  upgrade's, which the edge's seat repair compares with a seat's told stamp; absent from an older Core. The
  snapshot names the watch list it answers (`list_digest`).
- **The count is for display.** `display_uop` is outside the digest (`NodeBinsDigest`): a tick moves no digest
  and pushes nothing, so the copy holds the count as of the last push sent for another reason. Where nothing draws
  (an unloader window, a loader spot, a held partial) that is the count while the cart stands; at a seat that
  draws it is stale. A screen may show it; nothing decides on it. No time that moves and nothing about who asked
  is in a row, so two edges watching the same nodes are sent the same rows.
- **Currency.** The edge keeps the copy across a restart (`feed_copy`, as it keeps containment's) and draws it as of
  its time until Core is heard. A screen shows a row as current while its confirmation is younger than
  `FeedAsOfAfter` (150 s). A decision acts on the copy only under the decision rule (`Actable`,
  `shingo-edge/corecopy`): a snapshot is held, it answers the edge's current watch list, the last heartbeat
  ack confirmed it or came before it, and that ack is younger than `ActableAckWithin`; otherwise the decision
  refuses with a sentence.
- **Ordering.** The snapshot and the order messages leave Core's one outbox, drained in id order onto one topic of
  one partition; a push follows a change by `binsPushDelay` and reorders only after a failed publish. A row's order
  facts are its `inbound`: no reader should join its own order rows with the copy.
- **Who decides.** The edge interprets what its people and its line mean; a choice between places or bins across
  the plant is Core's, and no decision is split across the transport.
- **Writes.** An edge write should carry what it read (`bin_id`, `epoch`, `expect`, never "expect empty"), and Core
  should refuse a mismatch with a sentence and the rows for the nodes it touched.

#### BinWatchList

Sent on `bins.watch`: the Core node names an edge's operator stations draw, sorted, each once, with their digest.
Core keeps the latest per edge in memory, quotes its digest on every heartbeat ack (`owned`, family `bins.watch`) and answers each
list with that edge's `bins` snapshot.

<!-- generated: protocol struct BinWatchList -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `digest` | string |  | Digest is BinWatchDigest(Nodes). Core quotes it back as it arrived, in the ack's Owned bins.watch family to an Edge that sends Owned, and does not recompute it. |
| `nodes` | string[] |  | Nodes are the Core node names this edge's operator stations draw, sorted, each once. |

<!-- /generated -->

#### NodeBinsSnapshot

Sent on `bins.snapshot`: the bins at the nodes one edge watches, under feed key `bins`. Sent to that edge alone on
receipt of its watch list, after a change at a watched node, and when its heartbeat quotes a different `bins`
digest. The edge keeps it across a restart (`feed_copy`).

Rows come one per watched name, in the list's order, each watched group's member rows directly after it. A row's
`state` is `unknown` (Core has no node by the name), `group`, `empty` or `occupied`; only an occupied row names the
resident bin, and a group row carries its bin count and inbound orders. **A row's count is for display and outside
the digest**: `display_uop` is the carrier's count as the row was built, left out of `NodeBinsDigest`, so a count
tick moves no digest and sends nothing, and the edge holds it as of the row's last push: the count while the cart
stands where nothing draws (an unloader window, a loader spot), stale at a seat that draws. A screen shows it;
nothing decides on it, and a row from a Core that sends none shows no count. A held partial's declared count
(`held_uop`) does not tick either. `stocked` and `partial` are thresholds of the count, so a count that moves
without crossing one sends nothing. No time that moves and nothing about the asker is in it.

Each group line is an outbound group, with levels, of a consume loader with a watched window. A `layers` absent
is the type at any height; a number is a wanted height in layers, and `0` is tops & bottoms (a tote cart with no
totes on it), sent only where the group keeps that row. On an assignment, `group` and `none_short` are words for
the card: the push still names the unloader's one outbound and Core chooses at its door, so an Edge that does not
know them ignores them, and Core deploys first. A plant with no levels sends `groups: []`.

<!-- generated: protocol struct NodeBinsSnapshot -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `digest` | string | omitempty | Digest is NodeBinsDigest of ListDigest, Rows and Groups, computed over the value sent: the bins feed's digest. |
| `list_digest` | string |  | ListDigest is the Digest of the BinWatchList this answers, as it arrived. |
| `rows` | [`NodeBinsRow`](#nodebinsrow)[] |  | Rows are one per watched name, in the list's order, each watched group's member rows directly after it. |
| `groups` | [`NodeBinsGroup`](#nodebinsgroup)[] |  | Groups are the outbound groups, with levels, of the consume loaders that have a watched window; [] for a plant with no levels. |

<!-- /generated -->

##### NodeBinsRow

<!-- generated: protocol struct NodeBinsRow -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `node` | string |  |  |
| `state` | string |  |  |
| `members` | string[] | omitempty | Members is a watched group's members, each named "group.member", in the order Core lists the group's non-synthetic children (by name). |
| `occupied` | boolean |  |  |
| `bins` | integer | omitempty |  |
| `bin_id` | integer | omitempty |  |
| `bin_label` | string | omitempty |  |
| `bin_type_code` | string | omitempty |  |
| `bare` | boolean | omitempty |  |
| `payload_code` | string | omitempty |  |
| `manifest` | string | omitempty |  |
| `manifest_confirmed` | boolean |  |  |
| `epoch` | integer | omitempty | Epoch is the resident carrier's generation (bins.delta_epoch). |
| `placed_seq` | integer | omitempty | PlacedSeq is the stamp of the node's latest placement but an upgrade's or a claim's (Core's bin_placements, a cart set down at or taken off the node), which the Edge compares with a seat's told stamp; 0 for none, for a group or an unknown node, and from an older Core. |
| `stocked` | boolean |  | Stocked is the bin's count above zero. A count at or below zero is not stocked; a count that moves and stays above zero changes nothing here. |
| `partial` | boolean |  | Partial is the count above zero and below UOPCapacity; false with no capacity. |
| `totes_on_cart` | integer | omitempty |  |
| `totes_per_layer` | integer | omitempty |  |
| `uop_capacity` | integer | omitempty | UOPCapacity is the capacity of the carrier's part, 0 with no part. HeldSince, HeldFor and HeldUOP are set for a HELD partial only, an unfinished carrier waiting in a partial home of its part to be called back: when it entered the home (RFC 3339), the line whose claim keeps it there, and its declared count. None of them ticks: nothing draws from a held partial. |
| `held_since` | string | omitempty | See `uop_capacity`. |
| `held_for` | string | omitempty | See `uop_capacity`. |
| `held_uop` | integer | omitempty | See `uop_capacity`. |
| `locked_at` | string | omitempty | LockedAt is the bin hold's lock timestamp (RFC 3339) - the tile's countdown reads it against the loader's dwell; empty is not held. Set only for hold locks (locked_by 'hold'): a person's lock travels as nothing. |
| `display_uop` | integer | omitempty | DisplayUOP is the carrier's count (bins.uop_remaining) as this row was built, for a screen to show beside its part and for nothing to decide on: NodeBinsDigest leaves it out, so a count tick pushes nothing and it is as of the row's last push. Set on an occupied row whose carrier has a part; nil from a Core that sends none, which a screen shows as no count, never as 0. |
| `inbound` | [`NodeBinsInbound`](#nodebinsinbound)[] | omitempty | Inbound is the live orders that will set a bin down at this node, at their last drop or on the way to it, in order id order. This Edge does not read it: Core asks what is coming as it sends the robots. An older Edge does, for whether a keep-staged refill is on its way. |

<!-- /generated -->

##### NodeBinsInbound

<!-- generated: protocol struct NodeBinsInbound -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `order_uuid` | string |  |  |

<!-- /generated -->

##### NodeBinsGroup

<!-- generated: protocol struct NodeBinsGroup -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `group` | string |  |  |
| `wants` | [`NodeBinsWant`](#nodebinswant)[] |  |  |
| `assignments` | [`NodeBinsAssignment`](#nodebinsassignment)[] |  |  |

<!-- /generated -->

##### NodeBinsWant

<!-- generated: protocol struct NodeBinsWant -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `bin_type` | string |  |  |
| `layers` | integer | omitempty |  |
| `want` | integer |  |  |

<!-- /generated -->

##### NodeBinsAssignment

<!-- generated: protocol struct NodeBinsAssignment -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `node` | string |  |  |
| `bin_type` | string |  |  |
| `layers` | integer | omitempty |  |
| `group` | string | omitempty | Group is the group the choice is for, when that is not the group this line is the wants of: a source of it, short of the type while the kanban is whole. |
| `none_short` | boolean | omitempty | NoneShort says no group of the line is short of this cart: BinType is blank, and nothing is lit. |

<!-- /generated -->

#### EdgeStale

Sent by core to notify an edge that it has been marked stale: no heartbeat for longer than
`messaging.stale_edge_threshold` (see [Stale Edge Detection](#stale-edge-detection)).

```json
{
  "message": "heartbeat timeout — marked stale by core"
}
```

<!-- generated: protocol struct EdgeStale -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `message` | string |  | a human-readable detail |

<!-- /generated -->

#### EdgeRegisterRequest

Sent by core to request that an edge re-register: in answer to a heartbeat from a uid Core holds no row for
(reason `station not enrolled`), or to one edge or every edge (the envelope's `dst.station` `*`) from the
dashboard's re-sync action (`(*Engine).RequestEdgeReregister`), so a changed cell catalog is picked up without a
reconnect.

```json
{
  "reason": "station not enrolled"
}
```

<!-- generated: protocol struct EdgeRegisterRequest -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `reason` | string |  | why it should |

<!-- /generated -->

#### NodeListRequest

Sent by edge to request the core's authoritative node list. `scene_revision` is the revision of the scene
geometry the edge already holds; Core leaves the geometry off a response whose revision matches it.

```json
{"scene_revision": "9d1e"}
```

<!-- generated: protocol struct NodeListRequest -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `scene_revision` | string | omitempty |  |

<!-- /generated -->

#### NodeListResponse

Core returns its node list with what the edge resolves against it: the loader aggregate, the payload / bin-type
pairs, each bin type's carrier family and the vendor scene. It carries two feeds: `digest` is the `nodes` feed's
digest and `scene_revision` is the `scene` feed's value.

```json
{
  "nodes": [
    {"name": "STG-001", "node_type": ""},
    {"name": "STORAGE-A", "node_type": "NGRP"}
  ]
}
```

<!-- generated: protocol struct NodeListResponse -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `nodes` | [`NodeInfo`](#nodeinfo)[] |  | Nodes is Core's node list. |
| `loaders` | [`LoaderInfo`](#loaderinfo)[] | omitempty | Loaders is the Core-owned bin-loader aggregate (each loader with its positions and payloads), which the Edge caches in core_loaders and its loader resolvers read. |
| `payload_bin_types` | [`PayloadBinTypeInfo`](#payloadbintypeinfo)[] | omitempty |  |
| `family` | object (string → string) | omitempty | Family is each bin type's carrier family, by bin-type code: two types are one physical cart exactly when their strings are equal, and a CLEAR offers only those. Per type, not per PayloadBinTypes row, because a type's family does not vary by payload. Bare markers are not in it: nobody chooses one. Absent from an older Core, and an older Edge ignores it; an Edge holding none does not filter its picker. |
| `scene_points` | [`ScenePointInfo`](#scenepointinfo)[] | omitempty | ScenePoints and SceneEdges are the vendor map's own locations and the drivable segments between them; the node list is only the subset of points Shingo gives a job to. A key route is in the vendor's universe (a plain waypoint, class LM, is its main use), so it is validated against these names, not the node list, which would refuse a correct route. Names come on every sync, because an older Edge's key-route validator reads them off each one; the coordinates and handles, the bulk of the message, come only when the request's SceneRevision does not match, and the Edge keeps them durably, reads the names off them and quotes the revision back. |
| `scene_edges` | [`SceneEdgeInfo`](#sceneedgeinfo)[] | omitempty | See `scene_points`. |
| `scene_revision` | string | omitempty | SceneRevision identifies the scene the slices above were cut from. Empty when the scene could not be read in full, in which case the Edge must keep whatever geometry it already has. It is a hash of the rows, not a counter: two Cores, or one Core restarted, answer the same scene with the same revision. |
| `plant_wide` | boolean | omitempty | PlantWide says Nodes is Core's plant-wide list: the station has no nodes of its own, so Core sent every root and every physical child of a node group. False for a station-scoped list (the station's own nodes) and from an older Core. The Edge refuses a name its list does not hold, in a role where Core picks, only from a plant-wide list: a station-scoped one leaves out names the station may still route to. |
| `digest` | string | omitempty | Digest is the FeedNodes digest of Nodes, Loaders, PayloadBinTypes, Family and PlantWide as this reply carries them (NodesDigest), on every path that builds the reply. An Edge holding that digest already applies none of them. Absent from an older Core, whose replies apply as they always did. |

<!-- /generated -->

##### NodeInfo

<!-- generated: protocol struct NodeInfo -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `name` | string |  | Name is the node's name. |
| `node_type` | string |  | NodeType is the node type code (NGRP, LANE); empty for a physical node. |
| `kanban` | boolean | omitempty | Kanban is true for a group Core keeps a level of empties in (a group with a level), so the Edge can refuse that group as a full-bin source when a claim is saved, as Core refuses it for a loader. Omitted when false, and an older Core never sends it: absent reads as false, so an Edge talking to such a Core refuses nothing on this account. |
| `accepts_partials` | boolean | omitempty | AcceptsPartials marks a window of a loader whose windows take partly filled carriers (accept_partials), and every group above one. A claim's partial home may not be one: the two say opposite things about the same carriers. False for every other node, and from a Core predating the field. |
| `claimed_by` | string | omitempty | ClaimedBy names the other stations that claim this physical node (a claim's own position or a paired one), by display name, comma separated. The positions picker greys the node with it, and the Edge refuses a claim naming it unless a claim of its own already does (shingo-edge domain.CoreNodeKinds.ClaimedElsewhere). Never the receiving station itself. Empty for a group, for a node only positions name, and from a Core predating the field. |
| `refused_holder` | string | omitempty | RefusedHolder names the stations that hold this physical node, by display name, comma separated, when Core refused the receiving station's claim or position here: one node, one station (shingo-core plantclaims.ReplaceProcessFromStation). Core mirrors none of the station's claims naming it, nor its position there, until the holder lets go; the Edge then reports again unasked. The Edge's processes page says so on the claim. Empty when nothing was refused here, and from a Core predating the field. |

<!-- /generated -->

##### LoaderInfo

<!-- generated: protocol struct LoaderInfo -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `name` | string |  | Name is the loader's display name. |
| `loader_key` | string |  | LoaderKey is the loader's identity: the opaque token Core mints from bin_loaders.id as "loader:&lt;id>". It is the Edge cache key that groups a loader's windows for their shared budget and what the pooled threshold signal names. The loader has no node id of its own (a multi-window loader spans many nodes); its delivery targets are the member nodes in Positions. The Edge holds it as domain.LoaderID, a string type. |
| `role` | string |  | Role is produce (a loader) or consume (an unloader): ClaimRole's values. |
| `layout` | string |  | Layout is LoaderLayoutSharedWindow or LoaderLayoutDedicatedPositions: the one discriminator between a window and a dedicated position. |
| `replenishment` | string |  | Replenishment is LoaderReplenishmentOperator or LoaderReplenishmentThreshold. |
| `outbound_dest` | string | omitempty |  |
| `inbound_source` | string | omitempty |  |
| `funnel_windows` | boolean | omitempty | FunnelWindows restricts a shared_window loader to ONE window at a time: empties funnel to its first window on a budget of 1 instead of spreading one bin per window. Stated as the restriction so the zero value — which is also what a Core predating this field sends — means "spread". Ignored for dedicated_positions loaders. |
| `leaves_bare` | boolean | omitempty | LeavesBare marks the stage-1 half of a two-stage unloader: its CLEAR leaves the cart with no bin on it, and Core stamps the cart's own bare marker, derived from the cart's type. The Edge posts a blank code there and shows a one-tap panel with no type on it: the marker is Core's bookkeeping, not the operator's. False, also what an older Core sends, is an ordinary unloader. |
| `takes_bare` | boolean | omitempty | TakesBare marks the stage-2 half of a two-stage unloader, LeavesBare's mirror: its windows take the bare carts stage 1 leaves, and a person there puts a bin back on. Core sets it for any loader a stage 1 names as its second stage. The Edge draws its windows as an unloader's whatever its role, and asks for nothing into them: stage 1 or Core's stage-2 pull brings every cart. False, also what an older Core sends, is any other loader. |
| `auto_push` | boolean | omitempty | AutoPush re-pulls this unloader's next full when a CLEAR, a PUSH EMPTY or its own empty-out landing frees a window. It is the loader's own setting (bin_loaders.auto_push). False — also what a Core predating this field sends — re-pulls nothing. |
| `pulled_directly` | boolean | omitempty | PulledDirectly marks a loader whose finished carriers the process pulls straight off its windows (a two-stage unloader's stage 2, or any loader but a stage 1): a LOAD or a CLEAR there sends the carrier nowhere, quietly, and the board says it waits for the line. False, also what a Core predating this field sends, is the empty-out to OutboundDest. |
| `hold_loaded` | boolean | omitempty | HoldLoaded marks a produce loader whose loaded carts hold until the operator pushes them (or the dwell expires): the load registers, the tile says holding, and no order takes the cart until the push. False, also what a Core predating this field sends, holds nothing. |
| `dwell_minutes` | integer | omitempty | DwellMinutes is HoldLoaded's safety net, in minutes: the cart auto-releases this long after a load with no push. Zero, also what a Core predating this field sends, reads as the default 5. |
| `board_hides_idle` | boolean | omitempty | BoardHidesIdle: the station's board leaves off cards and homes with nothing to do (an operator-ordered station still shows an empty spot). BoardShowsAllParts: the board lists every part the station takes, not only what a running style needs. Display only. A Core predating these fields sends both false, so deploy Core first. |
| `board_shows_all_parts` | boolean | omitempty | See `board_hides_idle`. |
| `no_clear_partials` | boolean | omitempty | NoClearPartials turns off a dedicated loader's Clear partials: its board never asks a driver to pull a home's full so that a buffer partial goes home, and Core refuses the home clear. False, also what a Core predating this field sends, is the clear every loader has. |
| `edge_station_uid` | string | omitempty | EdgeStationUID is the station uid of the Edge that works this loader (bin_loaders.edge_station_uid): that Edge makes the loader's screen and keeps its windows on it, and every other Edge takes nothing of it. Blank, also what a Core predating this field sends, picks no Edge: each Edge infers from the screens it already has. |
| `edge_display_name` | string | omitempty | EdgeDisplayName is that Edge's display name as Core holds it, so an Edge can name another on its page. Display only; never compared. |
| `positions` | [`LoaderPosition`](#loaderposition)[] | omitempty | Positions are the loader's member homes: its windows (shared_window) or its dedicated positions. |
| `payloads` | [`LoaderPayloadInfo`](#loaderpayloadinfo)[] | omitempty | Payloads is the shared allowed set, on a shared_window loader only. |

<!-- /generated -->

##### LoaderPosition

<!-- generated: protocol struct LoaderPosition -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `core_node_name` | string |  | CoreNodeName is the position's (or window's) node NAME, the Edge's key space. |
| `payload_code` | string |  | PayloadCode is the payload a dedicated position is bound to; empty for a window, a buffer, or a position not yet assigned one (HomeKind tells the last two apart). |
| `home_kind` | string | omitempty | HomeKind tells apart the two things a blank PayloadCode can mean on a dedicated loader: a kept-partial buffer slot, and a home the operator dragged in but has not assigned a payload yet. It is Core's bin_loader_homes.home_kind, which Home.InSourcePool reads to keep an unassigned home out of the loader's source pool while a buffer stays in. Additive, with no sentinel: an older Core sends nothing, every position decodes "", and the reader falls back to the empty-payload inference (LoaderHomeKindHome, LoaderHomeKindBuffer). |
| `ordinal` | integer | omitempty | Ordinal is where the operator put this window: the order an admin screen lets them drag a loader's windows into, persisted by Core. It decides which window a carrier goes to, since the funnel case delivers to "the first window" and spreading fills free windows in order. Additive, with no sentinel: an older Core sends nothing, every position decodes 0, every comparison ties, and the reader falls through to its name ordering. The rule both sides share is in shared/windoworder. |

<!-- /generated -->

##### LoaderPayloadInfo

<!-- generated: protocol struct LoaderPayloadInfo -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `payload_code` | string |  | one payload of the allowed set |

<!-- /generated -->

The loader's UOP threshold is not on this wire: it is Core's alone, and an older Core's `uop_threshold` is ignored
on decode.

##### PayloadBinTypeInfo

<!-- generated: protocol struct PayloadBinTypeInfo -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `payload_code` | string |  |  |
| `bin_type_code` | string |  |  |

<!-- /generated -->

##### ScenePointInfo

<!-- generated: protocol struct ScenePointInfo -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `instance_name` | string |  |  |
| `class_name` | string |  |  |
| `pos_x` | float | omitempty | PosX / PosY / Dir are the point's world coordinates and heading, present only on a response that carries geometry (see NodeListResponse). |
| `pos_y` | float | omitempty | See `pos_x`. |
| `dir` | float | omitempty | See `pos_x`. |

<!-- /generated -->

##### SceneEdgeInfo

<!-- generated: protocol struct SceneEdgeInfo -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `from` | string |  |  |
| `to` | string |  |  |
| `from_x` | float | omitempty | Endpoints, present only with geometry. Pointers for the same (0,0) reason as ScenePointInfo. |
| `from_y` | float | omitempty |  |
| `to_x` | float | omitempty |  |
| `to_y` | float | omitempty |  |
| `ctrl1_x` | float | omitempty | Cubic-Bezier control handles. nil on a straight segment. |
| `ctrl1_y` | float | omitempty |  |
| `ctrl2_x` | float | omitempty |  |
| `ctrl2_y` | float | omitempty |  |

<!-- /generated -->

#### CatalogPayloadsRequest

Sent by edge to request the payload catalog from core. Empty body.

```json
{}
```

#### CatalogPayloadsResponse

Core returns the payload catalog. Used by edge to populate payload code dropdowns and look up UOP capacity.

```json
{
  "payloads": [
    {"id": 1, "name": "Brake Rotor Kit", "code": "BRK-ROTOR-KIT", "description": "Rotor assembly parts", "uop_capacity": 24}
  ]
}
```

<!-- generated: protocol struct CatalogPayloadsResponse -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `payloads` | [`CatalogPayloadInfo`](#catalogpayloadinfo)[] |  | Payloads is Core's payload catalog. |
| `digest` | string | omitempty | Digest is the FeedCatalog digest of Payloads (CatalogDigest). Absent from an older Core. |

<!-- /generated -->

##### CatalogPayloadInfo

<!-- generated: protocol struct CatalogPayloadInfo -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `id` | integer |  | Core's payload id |
| `name` | string |  | the payload template's name |
| `code` | string |  | the unique payload code |
| `description` | string |  | a human-readable description |
| `uop_capacity` | integer |  | the standard pack, in the bin's count: parts for a part alone, kits for a kit |
| `catid` | string | omitempty | CATID is the payload's part identity from its Core manifest: the DISTINCT part numbers, comma-joined (a single-part payload sends one value; a multi-part kit sends the full list). The edge splits it back into the style's part-identity SET — membership semantics, so a multi-part payload contributes every part it carries rather than nothing. Empty when the payload's manifest carries no part numbers. |
| `manifest` | [`ManifestItem`](#manifestitem)[] | omitempty | Manifest is the payload's manifest template: its lines in Core's order (payload_manifest by id), each a part and its per-cycle ratio. The Edge's load modal reads it from its catalog copy instead of asking Core per tap. Absent when the payload has no lines, so a row without a template encodes, and digests, as a row from an older Core does. PIN: TestCatalogDigest_ManifestLines |

<!-- /generated -->

##### ManifestItem

<!-- generated: protocol struct ManifestItem -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `part_number` | string |  |  |
| `parts_per_cycle` | integer |  |  |
| `description` | string |  |  |

<!-- /generated -->

#### PlantClaimsReport

Published by Edge on the `plant.claims` subject so Core can mirror the plant
spec's claim set and continuously compute sourceability (what every process can
source and change over to) without depending on Edge being up. Edge stays the
source of truth for the plant spec; this feed plumbs it onto Core. This is a
**subject on the existing `shingo.orders` topic**, not a new topic.

One message is the FULL claim set for ONE process. Core replaces its mirror for
that process on every message, so a series of messages (one per process) is a
full snapshot. Edge publishes (`PlantClaimsPublisher`):

- the edited process, on every plant-spec change (style or claim edit);
- every process, at boot and on every `edge.registered` (which is how a restarted Core is refilled: it asks an
  edge it does not know to re-register);
- every process whose digest differs from the one Core holds, as the heartbeat ack answers the `claims` family
  (`owned`; the Edge compares from its cached digests and sends through
  `(*PlantClaimsPublisher).SendClaims`), which heals a lost or out-of-order report within a heartbeat or two;
- every process on `plant_claims.snapshot_interval` (60 min by default), only while Core does not quote digests.

No Kafka compaction is used. `config_gen` is not set by any Edge (see the field).

Loaders/unloaders are **excluded**: a `manual_swap` claim never appears in
`claims`. They enter the sourceability computation as pool supply/demand via the
Core-owned loader aggregate, not as style claims; their seats travel as `positions`.

The value schema is **additive-only**: an older Core ignores unknown fields, and an older Core that has not
registered the `plant.claims` subject logs-and-drops the whole message (mixed-version no-op).

```json
{
  "process_id": "SNF2",
  "digest": "f407896ad88a27dd",
  "styles": [
    {
      "style_id": "SNF2-A",
      "claims": [
        {
          "core_node_name": "STOR-01",
          "role": "consume",
          "swap_mode": "single_robot",
          "payload_code": "BIN-A",
          "allowed_payload_codes": ["BIN-A"],
          "uop_capacity": 100,
          "reorder_point": 20
        }
      ]
    }
  ]
}
```

<!-- generated: protocol struct PlantClaimsReport -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `process_id` | string |  | ProcessID is the Edge plant-spec process identifier (the process's Name on Edge — e.g. "SNF2"). Core mirrors it verbatim as the cache key; it is the logical partition for the sourceability computation. |
| `styles` | [`PlantClaimsStyle`](#plantclaimsstyle)[] |  | Styles is the full set of styles this process can run, each with its claim list. A style with no sourceability-relevant claims still appears (empty Claims) so Core knows the style exists for an all-styles recompute. |
| `config_gen` | integer | omitempty | ConfigGen is a stale-report guard Core honours but no Edge sets: the publisher leaves it zero, and zero always applies. Core would skip a report whose ConfigGen is older than the one its mirror holds for the process; with every report at zero that never happens, and a lost or out-of-order report is healed by Digest instead. Kept on the wire so a sender that does stamp it is still understood. |
| `digest` | string | omitempty | Digest is ClaimsDigest of this report, set by the Edge where it builds it. Core stores it per station and process and quotes it on the heartbeat ack to the station that sent it, so a lost or out-of-order report is noticed and re-sent. Absent from an older Edge. |
| `positions` | string[] | omitempty | Positions are the core node names, sorted and de-duplicated, where this process binds carriers that no claim in Styles names: its loader windows and homes and its FG drains (a Core-owned loader has no claim row on the Edge). Core mirrors them so the landing's address read finds this station at those seats. omitempty: a process with none encodes, and digests, exactly as before the field existed, so no Edge republishes on upgrade for nothing; the digest carries the field, so a change re-sends it. |

<!-- /generated -->

##### PlantClaimsStyle

<!-- generated: protocol struct PlantClaimsStyle -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `style_id` | string |  | StyleID is the Edge plant-spec style identifier (the style's Name on Edge within ProcessID). Together (ProcessID, StyleID) is the sourceability computation key. |
| `claims` | [`PlantClaim`](#plantclaim)[] |  | Claims is the set of sourceability-relevant node claims for this style. Manual_swap (loader/unloader) claims are excluded at the publisher; only the material-flow claims the netting reads appear. |
| `active` | boolean | omitempty | Active marks the style the process is currently running — Edge's processes.active_style_id, the field the Edge resolves node claims through. At most one style per process carries it. Additive: an older Core simply never sets its mirror column, and the sourcing page keeps saying no style is marked running. Absent on a report from an older Edge, which is indistinguishable from "this process has no active style set" — both mean Core must not claim to know what is running. |

<!-- /generated -->

##### PlantClaim

<!-- generated: protocol struct PlantClaim -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `core_node_name` | string |  | CoreNodeName is the node the claim binds (Core's node-name key space). The netting nets bin/order/reservation state against this. |
| `role` | string (`ClaimRole`) |  | Role is the material-flow direction: "consume" (node pulls material from upstream) or "produce" (node pushes material downstream). |
| `swap_mode` | string (`SwapMode`) |  | SwapMode is the changeover/dispatch mode for the claim. Carried so the computation can distinguish the flow modes; manual_swap never appears (excluded at the publisher). |
| `payload_code` | string |  | PayloadCode is the binding payload for non-manual_swap claims. For a single-payload claim this is the value the netting matches against. |
| `containment_destination` | string | omitempty | ContainmentDestination is where a contained payload's bins divert instead of the claim's ordinary FG outbound destination (quality containment). Blank = unconfigured = the divert is inert for this claim. Core resolves the divert at dispatch against its own authoritative containment state; this field only names WHERE. |
| `partial_destination` | string | omitempty | PartialDestination is where the claim's carrier goes when it leaves the line unfinished: its part set, its count above 0 and below capacity (a node or a group). Blank = it goes where a full goes. Core judges "unfinished" from its own count and chooses the drop; this field only names WHERE. |
| `allowed_payload_codes` | string[] |  | AllowedPayloadCodes is the effective payload set this claim accepts (the Edge's NodeClaim.AllowedPayloads). For most claims this is just [PayloadCode]; carried as the canonical set the netting reads. |
| `uop_capacity` | integer |  | UOPCapacity is the bin capacity (UOP) for the claim's payload — the denominator context for time-to-empty. Read by the at-risk tier. |
| `reorder_point` | integer |  | ReorderPoint is the role-dependent replenishment trigger, and BOTH roles read it as a UOP count: a consume cell asks for material at it on the way down; a produce cell asks for its empty at it on the way up when it is strictly between zero and UOPCapacity, at capacity otherwise. protocol.ClaimDemandLevel is the one spelling of that rule, called by the Edge's trigger (domain.NodeClaim.DemandLevel) and by Core's inventory loop, which reads this mirrored value from style_claims. |
| `inbound_source` | string | omitempty | InboundSource is the pool this claim's inbound material is picked up FROM — a node name or a group name; Core resolves either. Blank means not reported. |
| `outbound_destination` | string | omitempty | OutboundDestination is where this claim's outbound material is dropped off TO — a node name or a group name, the same resolution as InboundSource. Blank means not reported. |
| `paired_core_node` | string | omitempty | PairedCoreNode is the claim's partner position, and it carries TWO meanings depending on SwapMode — the partner side at a sequential (A/B) cell, the back press at a press-index cell. Mirrored verbatim rather than disambiguated here: the overload lives on Edge's NodeClaim (see its field comment and docs/terminology.md), and a mirror that renamed it per mode would be a second vocabulary for the same column. Blank means not reported. |

<!-- /generated -->

#### SourcingStateReport

Published by Core on the `sourcing.state` subject — the outbound half of the
`plant.claims` feed. Core computes each `(process, style)`'s sourceability from
the mirror and pushes the verdict down so HMI screens know what can be changed
over to before an operator presses CHANGE. A **subject on the existing
`shingo.dispatch` topic**, not a new topic.

Core publishes:

- a **change delta** (`snapshot: false`) carrying only the styles whose verdict
  moved — on status / missing-list / at-risk-membership changes, and
- a **full snapshot** (`snapshot: true`) of that edge's slice (its own
  processes and every process with no recorded station) under feed key
  `sourcing`: sent when the edge's heartbeat quotes a different digest
  (`protocol.SourcingDigest`, which leaves out `computed_at` and the time to
  empty), and at once to an edge whose style disappeared. The edge digests its
  own cache with the same function, so a late-joining or restarted edge, or one
  that missed a delta, is sent the snapshot on its next heartbeat. There is no
  periodic snapshot and none on registration.

Edge persists the feed to SQLite, so the changeover picker reads the last-known
verdict with no Core round-trip at click time and it survives an HMI reload or an
Edge reboot during a Core partition. Steady state publishes nothing (time-to-empty
drift alone is not a change).

`status` is the **gated** result: with `sourceability.enable_at_risk` off (the
default), a projected-empty style is published as `"green"` with `at_risk` omitted,
so no screen shows a yellow the plant has not turned on. The value schema is
**additive-only**; an older Edge that has not registered the `sourcing.state`
subject logs-and-drops the whole message (mixed-version no-op).

```json
{
  "snapshot": true,
  "states": [
    {
      "process_id": "SNF2",
      "style_id": "SNF2-A",
      "status": "red",
      "missing": ["BIN-B", "BIN-C"],
      "reason": "Cannot change over — missing BIN-B, BIN-C.",
      "computed_at": "2026-07-18T20:00:00Z"
    }
  ]
}
```

<!-- generated: protocol struct SourcingStateReport -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `states` | [`SourcingState`](#sourcingstate)[] |  | States are the per-(process, style) verdicts. |
| `snapshot` | boolean | omitempty | Snapshot true is a full replace of the edge's slice (the edge drops rows not in it); false or absent is a change delta of only the styles whose verdict moved. |

<!-- /generated -->

##### SourcingState

<!-- generated: protocol struct SourcingState -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `process_id` | string |  | ProcessID is the process key, plant.claims' process_id. |
| `style_id` | string |  | StyleID is the style key within the process. |
| `status` | string |  | Status is "green", "yellow", "red", or "not_configured". "not_configured" means the style has no sourceability claims, so there is no verdict — NOT that it is fine. It is never selectable. An older Edge that does not know the value must treat it as not-selectable rather than falling back to a capable state; the picker's default arm does that. |
| `missing` | string[] | omitempty | Missing lists the payloads no available bin could satisfy (RED only). |
| `absent` | string[] | omitempty | Absent lists the Missing payloads Core has no bin of at all: none free, none spoken for, none riding a robot (RED only; a subset of Missing). It is the only "dry" an Edge may refuse a REQUEST on, because it is the only one with nothing to wait for; a payload in Missing and not here is congestion. An older Core never sends it, which reads as nothing absent, the safe side. |
| `at_risk` | [`SourcingAtRisk`](#sourcingatrisk)[] | omitempty | AtRisk lists lines projecting empty within the horizon (yellow tier only). |
| `reason` | string | omitempty | Reason is the operator-facing generated sentence (Core owns the wording; the HMI displays it verbatim and never invents text). |
| `computed_at` | timestamp |  | ComputedAt is when Core computed the verdict. |

<!-- /generated -->

##### SourcingAtRisk

<!-- generated: protocol struct SourcingAtRisk -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `payload_code` | string |  | the payload projecting empty |
| `node` | string | omitempty | the line (node) the projection is for |
| `time_to_empty_seconds` | float |  | projected seconds until the line empties (lower fills first) |

<!-- /generated -->

#### ContainmentSnapshot

Sent on `containment.snapshot`: Core's whole containment state (flags, held bins, what stands at each containment
destination) with its digest. Broadcast after a containment write, unicast when an Edge's heartbeat quotes a
different `containment` digest. An Edge older than the subject logs "no handler" once per broadcast.

<!-- generated: protocol struct ContainmentSnapshot -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `digest` | string | omitempty |  |
| `flags` | [`PayloadContainmentRow`](#payloadcontainmentrow)[] |  |  |
| `held_bins` | [`HeldBinRow`](#heldbinrow)[] |  |  |
| `destinations` | [`ContainmentDestination`](#containmentdestination)[] |  |  |

<!-- /generated -->

##### PayloadContainmentRow

<!-- generated: protocol struct PayloadContainmentRow -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `payload_code` | string |  |  |
| `active` | boolean |  |  |
| `reason` | string |  |  |
| `activated_by` | string |  |  |
| `activated_at` | timestamp |  |  |
| `deactivated_by` | string |  |  |
| `deactivated_at` | timestamp |  |  |

<!-- /generated -->

##### HeldBinRow

<!-- generated: protocol struct HeldBinRow -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `bin_id` | integer |  |  |
| `label` | string |  |  |
| `payload_code` | string |  |  |
| `node_name` | string |  |  |
| `hold_by` | string |  |  |
| `hold_at` | timestamp |  |  |
| `epoch` | integer | omitempty | Epoch is the load the bin holds (bins.delta_epoch), which an UNHOLD names (QualityHoldRequest). Absent from an older Core. |

<!-- /generated -->

##### ContainmentDestination

<!-- generated: protocol struct ContainmentDestination -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `node` | string |  |  |
| `children` | string[] |  |  |
| `bins` | [`ContainmentBin`](#containmentbin)[] |  |  |

<!-- /generated -->

##### ContainmentBin

<!-- generated: protocol struct ContainmentBin -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `node` | string |  |  |
| `bin_id` | integer |  |  |
| `label` | string |  |  |
| `payload_code` | string |  |  |
| `uop` | integer |  |  |
| `epoch` | integer | omitempty | Epoch is the load the bin holds (bins.delta_epoch), and HoldAt when its quality hold was put on, nil while it is not held: what a VERIFY GOOD names (OrderRequest.Epoch, HoldAt). Epoch is absent from an older Core. |
| `hold_at` | timestamp | omitempty | See `epoch`. |

<!-- /generated -->

#### SupplyRefusalState

Carried by two subjects. On `supply.refusal` (Edge -> Core) a loader operator says they cannot fill a call, or
takes that back. On `supply.refusal_state` (Core -> Edge) Core broadcasts the refusal's state so the cell can
answer; it is station-broadcast and filtered per process on arrival.

<!-- generated: protocol struct SupplyRefusalState -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `action` | string |  | Action is one of SupplyRefusalOpened / Acked / Closed and decides which of the fields below are authoritative in this message. |
| `loader_node` | string |  |  |
| `payload_code` | string |  |  |
| `refused_at` | timestamp | omitempty | Opened fields. |
| `refused_by` | string | omitempty | RefusedBy is STATION-level. The loader board carries no operator identity, so this is the station name and not a person — named honestly rather than dressed up as attribution it cannot make. |
| `ack_at` | timestamp | omitempty | Acked fields. |
| `ack_choice` | string | omitempty |  |
| `ack_process_id` | string | omitempty | AckProcessID is the process NAME ("SNF2") of the cell that ANSWERED, matching the demand grain. Note it is who answered, not who was told — with a broadcast there is no single addressee to record. |

<!-- /generated -->

#### SupplyRefusalSnapshot

Sent on `supply.refusal_snapshot`: Core's whole open refusal set, to one Edge whose `refusals` feed digest differs
from Core's. The Edge merges it per field and re-sends what it owns that Core is missing.

<!-- generated: protocol struct SupplyRefusalSnapshot -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `open` | [`SupplyRefusalState`](#supplyrefusalstate)[] |  |  |

<!-- /generated -->

#### EdgeAsk

Sent on `edge.ask`: a question that wants an answer — a kind (`AskKinds`, `protocol/ask.go`) and that kind's
request body (`protocol/door_bodies.go`; `loader.retrieve`'s `LoaderRetrieveRequest` is in `protocol/ask.go`).
`part.create` carries `PartCreateRequest`, a part made new at a station's changeover picker, and is answered with
`PartCreateResponse`: the asking process's id, the part's catalog row (`CatalogPayloadInfo`) and its carrier rows
(`PayloadBinTypeInfo`), which the edge writes with no memory of the ask.
`seat.repair` carries `SeatRepairRequest`, a seat's node and what it held ([`SeatSaw`](#seatsaw)), and is answered
with `SeatRepairAnswer`: the cart at the node, or `not_yours` where the landing's rule addresses it to another
station or none. A cart sent to the asker is a `BinLanded` with no stamp that echoes the saw (`repair`), on Core's
outbox ahead of the answer. `reseat`, its older form, answers with a stamped landing and refuses a cart that is not
the asker's (409); Core keeps it for Edges that do not ask `seat.repair`.
`changeover.look` and `changeover.act` carry `ChangeoverAsk` (the process, the Edge's changeover, its episode
`origin` and the changing `nodes`) and are answered with `ChangeoverOrders`, per order what Core would do or did.
START's and a forced cutover's leave `origin`'s orders alone; a CANCEL's sets `only_origin` and Core takes
`origin`'s orders alone. The answer echoes the changeover and `only_origin`, so an edge applies a CANCEL's answer
as a CANCEL however late it comes.
`spare.keep` carries `SpareKeepRequest`, a kept spot and what belongs there, and is answered with
`SpareKeepResponse` (both in `protocol/ask.go`): Core reads its rows, makes at most one order (a retrieve to a bare
spot, or the take-home of a bin that is not the spare), and answers its UUID, or the operator's sentence when it
made none for a spot that is not right. Asked again it makes nothing twice.
A LOAD, a CLEAR, a count, a PUSH and a home's clear (`bin.load`, `bin.clear`, `bin.count`, `bin.push`, `clear_home`)
name the bin they were made on (`bin_id`) and its generation (`epoch`), both as the page drew them when the person
opened the button, whatever stands there by the tap: the edge fills in neither, and refuses a page that says neither
or drew no bin. Core refuses one whose load has ended, and answers a second copy of one with its first answer where it
holds that answer. One that names no generation, an older edge's, acts on what stands there.
`bin.quality_hold` carries `QualityHoldRequest`. An UNHOLD names the held bin's generation (`epoch`) and when its hold
was put on (`hold_at`), both as the page's row drew them (`HeldBinRow`): Core takes the hold off only while it is that
one on that load, and leaves a bin no longer held as it is. One that names neither acts on what stands there.
A person's `loader.retrieve` says what the screen had drawn (`seen`, a `LoaderSeen`): the orders coming to the loader's
windows and the bin at each; a window the screen does not show is as the station had it. The edge refuses a page that
does not say what it drew. Core makes none for a carrier ordered to those windows for that station since, on its way or
standing there, and says so (`skipped`).
One with no `seen`, an older edge's or one no person pressed, is judged on what is coming when it arrives.
An edge sends a kind only while Core's last heartbeat ack named it (`asks`). The ask rides the edge outbox and
expires after `AskTTL` (25 s); Core answers it with `edge.answer` (a reply carrying the ask's envelope ID as
`cor`), and answers one that arrives expired with status 408 (`AnswerExpired`) and does nothing.
The kinds a person's button sends about a bin, or to order one to a loader, are presses. A Core that takes a press from
the station's log (`acts`) gets it there and not as an ask ([LogPage](#logpage)). To any other Core a press goes as
every other kind does, a question. The last ack is kept across a restart, and until an ack of this run comes the edge
sends the kinds it named, and says of any other that Core has not answered. Once an ack of this run does not name a
kind, the edge sends none of it and says that Core must be updated. A Core put back to an older version meanwhile
answers a kind it does not have with status 501 (`AnswerUnknownKind`). A `loader.retrieve` the edge sends by itself (a
freed window's, a release's) names nothing the screen drew and goes as a question to every Core.

What is a question to every Core, and why:

| Kind | Asked by | Why it is no row of the log |
|---|---|---|
| `preflight`, `release_points`, `held_partials` | a screen or a decision, for what it shows or decides now | it writes nothing, and an answer an hour old is about an hour ago |
| `changeover.look` | START and CANCEL, before the person confirms | the person confirms the answer: which orders end, and which robots turn back. It writes nothing |
| `changeover.act` | START's CONFIRM, CANCEL, a forced cutover | the station's changeover row is its record: while a position still waits on an order the act would end, the next ack asks it again |
| `part.create` | Add part, in the changeover picker | it acts on no bin and orders none. The form stays open with what was typed for the ask's whole life, its answer opens the next screen, and a part sent twice is made once |
| `seat.repair` (and `reseat`, its older form), `spare.keep` | the station itself | nobody pressed it, and the station asks again from its own rows while it is owed |
| `loader.retrieve` with no `seen` | the station itself, for a window that came free | nobody pressed it. It is asked again when the next window comes free and on the next register |

The changeover picker's save asks Core nothing: it writes the station's own rows.

<!-- generated: protocol struct EdgeAsk -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `kind` | string |  |  |
| `body` | JSON |  |  |

<!-- /generated -->

#### EdgeAnswer

Sent on `edge.answer`: Core's answer to one ask, a reply whose `cor` is the ask's envelope ID — the kind, the
door's status and sentence, its response body, and Core's bins rows for the nodes the act touched. It never
expires. The edge applies it by its kind (rows into its bins table, then the kind's own fact) whether or not a tap
is still waiting. The answer to an act of the station's log (`LogPage`, kind `act`) is the same body with `act` set and
the act's uuid as its `cor`; the edge applies it only while the act waits. What it sets at the seat and the row that
ends the act in the station's log (`answer`) are one transaction there: where that fails, the act waits on. Core sends
the answer again on each heartbeat that still names the act 55 seconds or more after Core closed it (`LogActs`).

A door answers one of three things:

| Answer | Status | What it means |
|---|---|---|
| taken | 200 | the press was done and is committed; what follows from it (a robot sent, a screen told) is Core's to finish |
| refused | 400, 404, 409 | what was asked, or what stands there, says no, and the sentence says which |
| could not | 500 | a read or a write of Core's failed. It says nothing of what stands there, nothing is known to have been done, and the sentence says what Core could not do and to press again. The error itself is in Core's log |

A door that panics answers "could not" too. Two failures that come after the press's own commit say what was done
instead: a part that was made and could not be read back (500, send it again) and a home's clear whose bin is recorded
empty and whose robots could not be arranged (409).

<!-- generated: protocol struct EdgeAnswer -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `kind` | string |  |  |
| `status` | integer |  |  |
| `sentence` | string | omitempty |  |
| `body` | JSON | omitempty |  |
| `rows` | [`NodeBinsRow`](#nodebinsrow)[] | omitempty |  |
| `act` | [`ActAnswer`](#actanswer) | omitempty | Act is set on the answer to an act of the station's log (acts.go): the act it answers, which is the envelope's CorID too, and the count for its seat. Absent on the answer to an ask. Additive: an older Edge writes no act. |

<!-- /generated -->

#### BinPickedUp

Sent on `transit.bin_picked_up`: the robot has the bin — the pickup half of a transit, distinct from delivery.

<!-- generated: protocol struct BinPickedUp -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `order_uuid` | string |  |  |
| `bin_id` | integer |  |  |
| `location` | string |  |  |
| `picked_up_at` | timestamp |  |  |
| `epoch` | integer | omitempty |  |
| `placed_seq` | integer | omitempty | PlacedSeq is the lift's placement stamp: a bin_placement_seq value drawn in the lift's own UPDATE, so it is after the stamp of the landing that put the carrier where it was lifted and before the stamp of any landing that brings it back (BinLanded.PlacedSeq). A seat bound at a newer stamp holds a landing this lift did not end. 0 (absent) is no stamp: an older Core, or a pickup retry that moved nothing. An older Edge ignores the key. PIN: TestLift_ThePickupCarriesTheLiftsOwnStamp |

<!-- /generated -->

#### BinLanded

Sent on `transit.bin_landed`: a carrier came to rest at a node a station binds at — the drop half of a transit,
and the only door that binds a carrier Core placed.

<!-- generated: protocol struct BinLanded -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `bin_id` | integer |  |  |
| `core_node_name` | string |  |  |
| `count` | integer |  |  |
| `epoch` | integer |  |  |
| `payload_code` | string | omitempty |  |
| `payload_known` | boolean |  |  |
| `order_uuid` | string | omitempty |  |
| `placed_seq` | integer |  | PlacedSeq is the placement stamp: a value of Core's bin_placement_seq taken in the arrival's own UPDATE (a reseat's, after its lock on the bin), so it grows with every placement. A seat repair's (Repair) draws none: it carries the stamp of the placement that put the cart at the node, 0 where the node has none. The seat keeps the stamp of the landing it last bound and refuses one not newer, so a redelivered or overtaken landing is harmless (the Edge has no inbound dedup, and this subject never expires). A stamp, not a clock, because a clock can step. PIN: TestPinD10_AnOlderLandingDoesNotDisplaceANewerCarrier |
| `repair` | [`SeatSaw`](#seatsaw) | omitempty | Repair is set on a seat repair's landing (AskSeatRepair) alone: what the asking seat held, echoed from the ask. Such a landing carries the stamp of the placement that put the cart there, never a fresh one, so it outranks no move Core made after it; the Edge binds it only at the seat whose held ask saw this, only while the seat still holds what it saw, at a seat whose stamp equals its own as well as at one with an older stamp, writing the stamp when it carries one (0: none, and the seat's stays). Absent on every other landing; an older Edge never asks the kind, so never gets one. PIN: TestRepairLanding_NeverOutranksAMove, TestSeatRepair_TheLandingCarriesThePlacementsStampAndNamesWhatTheSeatSaw |

<!-- /generated -->

#### SeatSaw

What a seat held when its Edge asked the seat repair (`seat.repair`): the open cart, the closed cart a produce
RELEASE kept, and the seat's placement stamp, each omitted when none. The ask carries it, and Core's answer and
the repair's landing (`BinLanded.repair`) echo it, so the Edge binds the repair only at the seat that asked and
only while that seat still holds exactly this.

<!-- generated: protocol struct SeatSaw -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `bin_id` | integer | omitempty |  |
| `closed_bin_id` | integer | omitempty |  |
| `placed_seq` | integer | omitempty |  |

<!-- /generated -->

#### BinReturn

Sent on `transit.bin_return`, notice only: the bin a cancelled or failed order left on a robot, or set down short of
its last drop, is returning, returned, or held — keyed by that order's uuid, naming the bin by its label. The Edge
keeps one per bin and prints a line for each. A hold's `reason` says where the bin is when Core knows; the station's
line names no place. No status or count changes.

<!-- generated: protocol struct BinReturn -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `order_uuid` | string |  |  |
| `bin_label` | string |  |  |
| `payload_code` | string | omitempty |  |
| `state` | string |  |  |
| `destination` | string | omitempty |  |
| `reason` | string | omitempty |  |
| `at` | timestamp |  |  |

<!-- /generated -->

#### NodeStructureChanged

Sent on `node.structure_changed`: a node was reparented or deleted, so the Edge's topology view is stale.

<!-- generated: protocol struct NodeStructureChanged -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `node_name` | string |  |  |
| `action` | string |  | "reparented" or "group_deleted" |

<!-- /generated -->

#### UOPAdjustment

Sent on `inventory.uop_adjustment`: an operator's UoP correction on Core, pushed so the Edge's Bins view agrees.

<!-- generated: protocol struct UOPAdjustment -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `bin_id` | integer |  |  |
| `core_node_name` | string |  |  |
| `new_remaining` | integer |  |  |
| `actor` | string |  |  |
| `released` | boolean | omitempty | Released means the bin left CoreNodeName in Core by a hand move, a retire, or a ghost eviction under another carrier's arrival: the Edge clears that node's active_bin_id, so its ticks stop charging a bin that has left, and ignores NewRemaining. An older Edge ignores the field. |
| `placed_seq` | integer | omitempty | PlacedSeq is set only with Released: a placement stamp (a bin_placement_seq value) drawn in the transaction that moved the bin off. Every landing the move ends was stamped before it and a later return after, so the Edge refuses a Released when the seat's placed_seq is greater: that seat holds a landing the move did not end (processes.LeaveSeat). Absent or 0 is an older Core, and the Edge clears a seat that still holds the bin; an older Edge ignores it. PIN: TestHandleUOPAdjustment_ALateReleasedDoesNotClearTheCarrierLandedAgain |
| `epoch` | integer | omitempty | Epoch carries the bin's delta_epoch. Set on a plain count correction (record_count): when the correction lands on a staged-but-unbound bin, Edge binds it with this epoch, so the resumed delta stream carries the bin's current generation, as Core's epoch-aware dedup needs. Zero on the Released path and from older Cores. |
| `as_of_net` | integer | omitempty | AsOfNet and AsOfSeq are Core's applied_net and last_seq for (AsOfStation, BinID, Epoch), read in the transaction that wrote NewRemaining. An Edge below the floor holding BinID at Epoch rebases: remaining = NewRemaining + (flushed_net - AsOfNet) + unflushed ignoring an AsOfSeq below the last it took for the (bin, epoch). A current Edge writes the count as stated, the fence telling only a current Core's lifecycle copy from an older one's. Set on every copy naming no row (net 0 at seq 0 with no cursor, as after a reset); nil on the row's copy, a cursor with no net, a placement, and an older Core's. PIN: TestAnnouncement_EveryCountMadeAtCoreNamesItsDeclarationsRow PIN: TestCount_ACountWithNoRowIsWrittenAsStated |
| `as_of_seq` | integer | omitempty | See `as_of_net`. |
| `as_of_station` | string | omitempty | AsOfStation is the station whose stream AsOfNet measures: the copy's own addressee. Any other station modelling the node takes NewRemaining as is. |
| `log_era` | integer | omitempty | LogEra and LogID name the row of the addressee's station log the count was declared at: the declaration's own anchor (Core's appendDeclaration, the Edge's row a count names, else the row Core had applied; behind a correction as of a later row, the row Core has applied, NewRemaining the bin's count as of it), set only in the copy to the anchor's station; zero for none. The station applies the count at that row, rebased by the parts its seat's own rows after it moved the cart by, unless a later row set the cart's count (the Edge's countAtRow), as it applies the line count's reply. Additive: an older Edge ignores them. PIN: TestHandleUOPAdjustment_ACountAtItsRowIsRebasedByTheRowsAfterIt PIN: TestPeerWire_AnAddedKeyIsTodaysAndThePeersIgnoreIt |
| `log_id` | integer | omitempty | See `log_era`. |
| `payload_code` | string | omitempty | PayloadCode and PayloadKnown name what the carrier holds after a reset a person declared (an admin Load Payload or Clear, a non-lifecycle Actor): the part, or a known-empty carrier for a clear. The station records it as the carrier standing at the node, so the counts it sends carry the part the carrier now holds. PayloadKnown is false on every other adjustment: a count does not assert identity, and a lifecycle reset's carrier is named by its own landing or departure. Older Edges ignore the fields. |
| `payload_known` | boolean | omitempty | See `payload_code`. |

<!-- /generated -->

#### BinEpochRefresh

Sent on `inventory.bin_epoch_refresh`: re-anchor a bin's counting epoch without a full resync.

<!-- generated: protocol struct BinEpochRefresh -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `bin_id` | integer |  |  |
| `core_node_name` | string |  |  |
| `epoch` | integer |  |  |

<!-- /generated -->

#### OrderStatusRequest

Sent on `order.status_request` for startup reconciliation: the Edge names the orders it wants authoritative status
for.

<!-- generated: protocol struct OrderStatusRequest -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `order_uuids` | string[] |  |  |

<!-- /generated -->

#### OrderStatusResponse

Sent on `order.status_response`: the answer, plus `unlisted` — orders for that station the Edge did **not** name.

<!-- generated: protocol struct OrderStatusResponse -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `orders` | [`OrderStatusSnapshot`](#orderstatussnapshot)[] |  |  |
| `unlisted` | [`OrderProjection`](#orderprojection)[] | omitempty | Unlisted carries orders for the asking station that the Edge did NOT name — Core-authored ones it has no row for. This is the healing half of the reconcile, and it is why the reconcile is load-bearing rather than a backstop: the Core → Edge outbox drops a message permanently once it is past its retry limit, so a lost projection is a normal event and the only thing that repairs it is the Edge finding out here. Additive: an older Edge decodes the snapshots and ignores this field, which leaves it exactly where it is today. |

<!-- /generated -->

##### OrderStatusSnapshot

<!-- generated: protocol struct OrderStatusSnapshot -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `order_uuid` | string |  |  |
| `found` | boolean |  |  |
| `status` | string | omitempty |  |
| `error_detail` | string | omitempty |  |
| `queue_reason` | string | omitempty | QueueReason is Core's current blocking signal for a queued order (orders.queue_reason) — e.g. "no bin of requested payload in node group AMR Supermarket". Re-evaluated by the dispatcher/scanner and cleared on dispatch, so Edge refreshes it on each status resync. |
| `queue_code` | string | omitempty | QueueCode is the structured category behind QueueReason (protocol.QueueCode). Carried on the snapshot (additive) so an Edge resync doesn't lose the code; old Edge ignores it. |
| `fault_since` | timestamp | omitempty | Fault fields mirror OrderUpdate's, so a boot reconcile restores a faulted order's clock instead of leaving the board with a badge and no sentence until the next push — which, for an order that is already stuck, may never come. Same semantics: set only while faulted, cleared by the Edge from the status. See OrderUpdate for why they are not QueueReason. |
| `fault_deadline` | timestamp | omitempty |  |
| `fault_notice_after_s` | integer | omitempty |  |
| `fault_ref` | [`TermRef`](#termref) | omitempty |  |
| `version` | integer | omitempty | Version is the row's orders.version, as on OrderUpdate: the reconcile applies a snapshot only when it is newer than what the station last applied. 0 is an older Core. |

<!-- /generated -->

#### OrderProjection

Sent on `order.projected`: a whole order row, so an order the Edge did not create still appears on its board.

<!-- generated: protocol struct OrderProjection -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `order_uuid` | string |  |  |
| `order_type` | string (`OrderType`) |  |  |
| `status` | string |  |  |
| `quantity` | integer | omitempty |  |
| `source_node` | string | omitempty |  |
| `delivery_node` | string | omitempty |  |
| `payload_code` | string | omitempty |  |
| `payload_desc` | string | omitempty |  |
| `retrieve_empty` | boolean | omitempty | RetrieveEmpty distinguishes a pull of an empty carrier from a pull of a full one. Carried explicitly rather than derived from OrderType, because the Edge column is separate and the two have drifted before. |
| `origin_id` | string | omitempty | OriginID / OriginClass are the demand-episode attribution, passed through so a projected row answers "why does this exist" the same way a locally created one does. |
| `origin_class` | string | omitempty | See `origin_id`. |
| `queue_reason` | string | omitempty | QueueReason / QueueCode mirror OrderStatusSnapshot's, so a projection that arrives for a queued order explains the wait without a second round trip. |
| `queue_code` | string | omitempty | See `queue_reason`. |
| `version` | integer | omitempty | Version is the row's orders.version, as on OrderUpdate: a projection that lands after a newer status was applied is older, and the station keeps what it has. 0 is an older Core. |

<!-- /generated -->

#### DemandOriginState

Sent on `demand.origin`: the demand episodes the Edge owns, one whole episode row per message.

<!-- generated: protocol struct DemandOriginState -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `origin_id` | string |  |  |
| `revision` | integer |  | Revision is monotonic per origin, stamped by the Edge on every change, and it alone decides whether an arriving message is newer than what Core holds: not a timestamp, which two services cannot agree on. |
| `episode_key` | string |  | EpisodeKey is the computed identity. Core keys its partial unique index on it, so both services build it with the constructors in episode_key.go rather than formatting their own. |
| `kind` | string |  |  |
| `direction` | string (`ClaimRole`) | omitempty | Direction carries the cell's ROLE — produce or consume, the claim's own two values (ClaimRole). The JSON key is `direction`; its values are a role, never "supply"/"evacuate" (see protocol/episode_key.go). |
| `trigger` | string | omitempty |  |
| `trigger_ref` | string | omitempty | TriggerRef is the claim key or ProcessChangeoverID behind the mint — forensic, not identity. |
| `process_id` | string | omitempty | ProcessID is the grain of a cell episode (choreography spans nodes, the process does not): the Edge process name ("SNF2"), not its SQLite row id, the same identity as process_styles.process_id and PlantClaimsReport.ProcessID, so Core joins the three (CellEpisodeKey). PIN: TestProcessIdentityHasOneTypeAcrossEveryWire |
| `core_node_name` | string | omitempty | CoreNodeName is the head node. Forensic, not the key. |
| `payload_code` | string | omitempty |  |
| `opened_at` | timestamp |  |  |
| `opened_total` | integer |  | OpenedTotal is the reading at the falling edge — the number the decision was made from, whatever its quality. |
| `threshold` | integer |  |  |
| `expected_orders` | integer | omitempty | ExpectedOrders is the system's own stated intent, stamped once at the falling edge and not recomputed or accumulated per re-fire. For a cell episode it is the orders its swap makes (Engine.sendSwap), not the 1 bin RequestNodeMaterial is asked for. Nullable on purpose: the threshold kind divides by the catalog's UOPCapacity, and Core's sizing (dispatch.BinsToReachThreshold) refuses a capacity at or below 0, so an unknowable denominator is nil, shown as "—", never a 0 or 1 that would read as a real ratio. |
| `expected_unknown_reason` | string | omitempty | ExpectedUnknownReason says WHY the denominator is unknowable, when it is. A NULL with no reason is indistinguishable from a bug. |
| `rerequest_count` | integer | omitempty | RerequestCount is operator pushes that JOINED this episode. |
| `discretionary` | boolean | omitempty | Discretionary marks an operator request with no open episode on a node the system reads as fine. Either the ledger is wrong, or the reorder point is, or the operator knows something the count does not. FLAG, DO NOT CONCLUDE. |
| `closed_at` | timestamp | omitempty | ClosedAt is nil while the episode is open. Its presence IS the close — there is no separate close message to lose. |
| `close_reason` | string | omitempty | CloseReason is one of the CloseReason* constants. Empty while open. |
| `closed_by` | string | omitempty | ClosedBy is "notification" or "sweep" — WHICH MECHANISM ended the episode. Empty means the sender did not say, which is a different fact from "a notification path closed it": an older Edge sends nothing here. It exists because the reconciling sweep uses the same close_reason codes as the notification paths deliberately, so without this a total silent failure of every notification path is indistinguishable from health. |

<!-- /generated -->

#### LinesideBucketLevel

Sent on `inventory.lineside_bucket_level`: a lineside pile row's level after a change. The Edge is its only
writer; Core mirrors it.

<!-- generated: protocol struct LinesideBucketLevel -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `core_node_name` | string |  |  |
| `payload_code` | string |  |  |
| `state` | string (`LinesideBucketState`) |  |  |
| `qty` | integer |  |  |
| `drained` | integer |  |  |
| `sequence_id` | integer |  |  |
| `window_end` | timestamp |  |  |

<!-- /generated -->

##### ActAnswer

The act an `edge.answer` answers and the count for its seat: `count` as of row `as_of` of era `as_of_era`, which is the
act's own row, or a later one where the seat was already told a count as of that. The edge adds its seat's rows after
the row named. No `count`: the act tells its seat no number.

<!-- generated: protocol struct ActAnswer -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `act` | string |  |  |
| `count` | integer | omitempty |  |
| `as_of_era` | integer | omitempty |  |
| `as_of` | integer | omitempty |  |

<!-- /generated -->

#### LogPage

Sent on `log.page`: rows `first`, `first`+1, ... of the sending station's log in era `era`, in id order. The
station is the envelope's `src.station`; the body names none. Each element of `rows` is one row's JSON
(`protocol.LogRow`): `{"id": <integer>, "kind": "<string>", "body": {...}}`, the body being the row's JSON object
as the Edge wrote it. A start row (kind `start`) carries its mark in its body (`{"mark": "..."}`). Core keys each
row by its place in the page and applies a page in one transaction only from the station's applied row plus one
in its era, and the rows of a page at or below the applied row, which Core holds, are skipped; a row it cannot read,
store, judge or count is kept, with the bytes received and why, in `station_log_exceptions`, and the page's other rows
apply. A page whose cutover row Core cannot store writes nothing, and the station's log waits there. A page that leaves
a gap it does not name is refused.

`gone` names the gap: how many rows just below `first` the station no longer holds, since its purge took them or its
file lost them. Core takes such a page where its applied row plus one is one of those rows, and keeps the rows from
there to `first` as one lost range (one row of `station_log_exceptions`, whose `rows` says how many), which Core Health
names. The station sends no more of that era until Core has answered for the page, so an older Core, which refuses it,
gets one a heartbeat.

A row of kind `act` is a person's press
(`protocol.LogAct`): a uuid, the ask kind that says the same and its request body, the node, bin and placement stamp the
person's tile showed, the seat and its count, when it was pressed, and the uuid of a press that still waited there
(`behind`), on whose outcome Core judges it. Core runs it after the earlier presses at its node, on its bin and the one
in `behind`, and waits for no other ([uop-architecture.md](uop-architecture.md#presses-in-the-stations-log)).
The page that carries one carries the list of those that wait (`acts`, `LogActs`). An edge writes one only while Core's
last ack named its kind (`acts`). Before the first ack after its start it writes one to a Core that took any kind in the
run before, or to one it has no word of whose held list names a bin's load. One that waits when an ack does not name its
kind, the edge answers itself (`shingo-edge/engine/acts.go`, `answerUntaken`).

<!-- generated: protocol struct LogPage -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `era` | integer |  |  |
| `first` | integer |  |  |
| `gone` | integer | omitempty |  |
| `rows` | JSON[] |  |  |
| `acts` | [`LogActs`](#logacts) | omitempty |  |

<!-- /generated -->

#### LogCorrection

Sent on `log.correction`, Core to one station: a correction Core kept for a seat of the station (design M8). Core
says only what it owns: which cart is at the seat (`kind` `seat`: `cart`, 0 for none, where the seat's draws named
`seat_cart`), or that cart's count as of the station's row (`kind` `count`: `count` as of row `as_of` of era
`as_of_era`). `id` is Core's, and a correction Core moved in place before it was sent carries the same `id` with
what it says now. The station writes each as a `correction` row of its log: a copy it already took writes nothing;
a count applies to the seat holding the cart open as `count` plus the station's own rows about the cart after
`as_of`, and one older than a count the seat took since applies nothing; a seat correction asks the seat repair
while the seat differs from Core's cart. No correction lifts a stop, and none is applied where the station has more
than one live seat on the node. Core sends none at or above an era it closed, and none it listed.

<!-- generated: protocol struct LogCorrection -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `id` | integer |  |  |
| `kind` | string |  |  |
| `seat` | integer | omitempty |  |
| `node` | string |  |  |
| `cart` | integer |  |  |
| `seat_cart` | integer | omitempty |  |
| `count` | integer | omitempty |  |
| `as_of_era` | integer |  |  |
| `as_of` | integer |  |  |

<!-- /generated -->

#### LinesideLevelReport

Sent on `inventory.lineside_level_report`: the Edge's own view of its lineside levels, for Core's divergence
comparison.

<!-- generated: protocol struct LinesideLevelReport -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `reported_at` | timestamp |  |  |
| `entries` | [`LinesideLevelEntry`](#linesidelevelentry)[] |  |  |

<!-- /generated -->

##### LinesideLevelEntry

<!-- generated: protocol struct LinesideLevelEntry -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `core_node_name` | string |  | CoreNodeName is the seat's Core node name. |
| `payload_code` | string |  | PayloadCode is the bound carrier's part, "" on an empty seat and on a carrier known to be empty; the claim's requested part does not stand in. PIN: TestReportLinesideLevels_ShipsTheCarriersPart |
| `bin_count` | integer |  | BinCount is 1 when the Edge has a carrier bound at the seat, else 0. |
| `bin_uop` | integer |  | BinUOP is the bound carrier's count: on a row with LogEra set, its remaining_uop_cached as of the log head the row names; from an Edge before the log, as of FlushedSeq, less what its accumulator held unflushed for it. One carrier's count, not a sum; 0 when none is bound. PIN: TestReportLinesideLevels_StatesTheCountAsOfTheLogHead, TestReportLinesideLevels_CountIsAtTheLogHeadWithoutFlushing |
| `bucket_qty` | integer |  | BucketQty is the seat's active pile for PayloadCode, as of the last pile level the Edge flushed. |
| `bin_id` | integer | omitempty | BinID and BinEpoch name the bound carrier and its generation (the Edge's active_bin_id and active_bin_epoch). BinID is omitted when none is bound, and BinEpoch then still carries the last carrier's generation, which Core does not read without a BinID. A nil BinID with BinCount 1 is an Edge that predates these keys, and Core compares no carrier for that row. |
| `bin_epoch` | integer | omitempty | See `bin_id`. |
| `flushed_seq` | integer | omitempty | FlushedSeq is the last delta SequenceID the Edge allocated for the carrier's (bin, epoch) scope (inventory_delta_seq.next_seq, despite its name), 0 when nothing was flushed for the generation. The Edge reads it with the counts and enqueues the report under its accumulator's flush lock, so the deltas the count includes are ahead of the report; it overstates by one while an enqueue has just failed, which can hold a divergence back and open none. Core compares the count when its last_seq for the scope equals this, and not at epoch 0 with nothing flushed. |
| `log_era` | integer | omitempty | LogEra and LogID are the Edge's station-log head as the count was read (stationlog.Head), on a row that states BinUOP as of that row rather than FlushedSeq. Core judges the count only when its applied row for the station (station_log_applied) equals them, and reads no FlushedSeq then. Omitted (0) from an Edge before the log, which states the count as of FlushedSeq. PIN: TestLinesideLevelEntry_LogHeadKeysRoundTrip |
| `log_id` | integer | omitempty | See `log_era`. |

<!-- /generated -->

### Order Payloads: Edge -> Core

#### OrderRequest

Submits a new transport order. The `order_uuid` is generated by the edge and used to correlate all subsequent messages about this order.

```json
{
  "order_uuid":       "a1b2c3d4-e5f6-7890-abcd-ef1234567890",
  "order_type":       "retrieve",
  "payload_code":     "BIN-A",
  "payload_desc":     "Small parts bin",
  "quantity":         1,
  "delivery_node":    "line-1-station-a",
  "source_node":      "",
  "priority":         0,
  "retrieve_empty":   false
}
```

<!-- generated: protocol struct OrderRequest -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `order_uuid` | string |  | OrderUUID is the order's id, a UUID v4 the edge generates; every later message about the order carries it. |
| `order_type` | string (`OrderType`) |  | OrderType is one of retrieve, retrieve_empty, move or complex. Intake refuses a type no planner serves (TermUnknownType). |
| `payload_code` | string | omitempty | PayloadCode is the registered payload Core sources material by. |
| `payload_desc` | string | omitempty | PayloadDesc is a human-readable description of the payload. |
| `quantity` | integer |  | Quantity is the number of items or units asked for. |
| `delivery_node` | string | omitempty | DeliveryNode is where to deliver; required for a retrieve and a move. |
| `source_node` | string | omitempty | SourceNode is where to pick up. Required for a move. Optional for a retrieve or retrieve_empty, where it names a supermarket group to pull from; blank is Core's global FIFO search. |
| `priority` | integer | omitempty | Priority: higher is more urgent; 0 by default. |
| `process_node` | string | omitempty | ProcessNode is the press the order serves: the Core node name of the claim whose cell the order is for. It says for whom, not where (on an index press's outside position or a supermarket pull neither SourceNode nor DeliveryNode is the press). Core keys every per-press reading on it: a strict kanban's admission, the futility tuple, the history row's reference and the labels. The Edge sets it once, at creation; blank is an order for no press (a person's move, a loader's, an older Edge's), an outsider at every strict kanban. ComplexOrderRequest carries the same field under the same tag and meaning. |
| `retrieve_empty` | boolean | omitempty | RetrieveEmpty asks for an empty carrier rather than a full one. An older Edge's retrieve with this set is promoted to retrieve_empty at intake. |
| `want` | string (`Height`) | omitzero | Want is the height the empty is wanted at, stated by the asker, on an empty retrieve only. None (the zero value, omitted) lets Core derive it where the carrier is set down; a stated one is taken exactly: that height or wait, not a partial to finish and not the plant-wide scan. SEND BACK's pull states TopsAndBottomsOnly. Additive: an older Core ignores it and takes any empty, so Core deploys first; an older Edge sends none. |
| `remaining_uop` | integer | omitempty | RemainingUOP is the count a person declared for the bin a move lifts: nil claims the bin as it stands, >0 sets its manifest to that count, 0 or less clears it (BinManifestService.ConfirmClaimTx). Core ignores it on an empty retrieve; only a move sends it. |
| `log_era` | integer | omitempty | LogEra and LogID name the row of the Edge's station log RemainingUOP stands at: the count row the Material page's release (door 3) writes in the transaction that creates the move, so the count holds every stroke at or below the row and none above it; zero for none (no count, an older Edge). Core carries them on the order to the bin claim, which applies the count at that row with no generation bump where the station counts from its log there (service.BinManifestService.ConfirmClaimAtLogRowTx). Additive: an older Core ignores them and claims as it does without them. PIN: TestMaterialRelease_TheCountIsARowOfTheLogTheMoveNames PIN: TestPeerWire_AnAddedKeyIsTodaysAndThePeersIgnoreIt |
| `log_id` | integer | omitempty | See `log_era`. |
| `skip_auto_confirm` | boolean | omitempty | SkipAutoConfirm keeps Core's stuck-delivered sweep from confirming this order on arrival: a person confirms it after loading or unloading the bin. Core honours it on any order. No production Edge path sets it here: the side cycles that need it ask through LoaderRetrieveRequest's own SkipAutoConfirm. |
| `origin_id` | string | omitempty | OriginID / OriginClass attribute this order to the demand episode that asked for it, Edge -> Core. Additive omitempty; SiblingOrderUUID on ComplexOrderRequest is the exact template. An order arriving with no OriginID from an Edge that predates this lands as an ORPHAN, not an error — see OriginClass. |
| `origin_class` | string | omitempty | See `origin_id`. |
| `bin_id` | integer | omitempty | BinID names the one bin a move is for: Core's bin id, as the Edge read it on the move's source node. Core lifts that bin and no other, and only while it stands on the source: one not there at intake is refused (order.error, "not at that source"), and once it has left, a born move ends skipped. 0 names no bin, and Core takes whatever stands there. Sent only on a move whose decision read the bin (shingo-edge orders namedBin). Additive: an older Core ignores it and lifts whatever stands there; an older Edge sends none. PIN: TestNamedBin_EveryClaimRefusesTheBinOnceItHasLeft |
| `quality_hold_by` | string | omitempty | QualityHoldBy asks Core to put the named bin (BinID) on quality hold, attributed to this: a station sending the bin to containment. The source check, the hold marker and the move's birth are one transaction, so the move is born with its hold or not at all. Ignored without BinID and on any type but a move. Additive: an older Core ignores it and sets no marker (the move still takes the bin to containment); an older Edge sends none and keeps its own hold call. |
| `quality_release` | boolean | omitempty | QualityRelease asks Core to take the named bin (BinID) off quality hold: a station sending a verified bin out of containment. In the move's birth, as QualityHoldBy is, so a move that is refused leaves the hold on; one that ends before a robot lifts the bin puts it back as it was. Ignored without BinID and on any type but a move. Additive: an older Core ignores it and leaves the hold on (the containment screen's unhold takes it off); an older Edge sends none and asks for the clear by itself. |
| `epoch` | integer | omitempty | Epoch is the load the named bin (BinID) held when the person pressed (bins.delta_epoch): SEND TO QUALITY HOLD, VERIFY GOOD, SEND BACK and a recall send it, and the order may reach Core long after. Core refuses the order once the bin has been loaded or cleared since. 0 names no load, and Core acts on what stands there. Additive: an older Core ignores it. PIN: TestLateButtons_CoreRefusesWhatChangedSinceThePress |
| `hold_at` | timestamp | omitempty | HoldAt is, on a QualityRelease that names its load, when the hold the person saw was put on, nil when they saw none: Core refuses to take off a later one. Additive, as Epoch is. |

<!-- /generated -->

**Order types** (`OrderType`):

<!-- generated: protocol/types.go OrderType -->

| Order type | Constant | Meaning |
|---|---|---|
| `retrieve` | `OrderTypeRetrieve` | pull a loaded bin matching a payload to a destination |
| `retrieve_empty` | `OrderTypeRetrieveEmpty` | pull an empty bin compatible with a payload to a destination |
| `store` | `OrderTypeStore` | never a kind of order (the bin resolver's put mode); nothing mints it, kept unread |
| `move` | `OrderTypeMove` | generic move; no manifest semantics |
| `complex` | `OrderTypeComplex` | multi-step order composed of sub-steps |
| `ingest` | `OrderTypeIngest` | edge-legacy: no longer minted (manifest-only ingest write); kept for historical order rows |
| `reshuffle_restore` | `OrderTypeReshuffleRestore` | OrderTypeReshuffleRestore is the retired restore-blockers housekeeping type: nothing creates one (blockers lie where a dig leaves them), and the constant stays so historical rows and Core's retirement sweep (store/orders.go) match a name rather than a raw string. |

<!-- /generated -->

`store`, `ingest` and `reshuffle_restore` name values nothing mints; intake refuses an order type no planner serves
(`unknown_type`).

#### OrderCancel

Requests cancellation of an in-progress order. With `intent` the cancel asks: the station has not ended its row
and waits for Core's word, which is the terminal write's own `order.update` when Core cancels, or one `order.error`
(`cancel_refused_set_down`, `cancel_refused_ended`) with a sentence for a person when it does not: Core refuses an
order whose cart is set down or that had already ended, and cancels one still on its way. Without it the station
ended its row before it sent, and Core follows the cancel, answering `order.cancelled`. A cancel that Core's
database did not answer for gets no answer: the order is as it was, and the station asks again.

```json
{
  "order_uuid": "a1b2c3d4-e5f6-7890-abcd-ef1234567890",
  "reason":     "Operator cancelled: wrong material"
}
```

<!-- generated: protocol struct OrderCancel -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `order_uuid` | string |  | OrderUUID names the order to cancel. |
| `reason` | string |  | Reason is the human-readable cancellation reason, or CancelReasonAcceptHalfSwap. |
| `actor` | string | omitempty | Actor says who decided the cancel when it was not a person at the station: CancelActorEdge for the Edge's own idle rule. Core codes an empty one (a person, and every older door) operator_cancelled and CancelActorEdge abandoned. Additive: an older Core ignores it and codes every cancel a person's. |
| `intent` | boolean | omitempty | Intent marks a cancel that asks: the station has not ended its row and waits for Core's word, which Core decides by where the order's cart is (shingo-core dispatch.HandleOrderCancel). An order still on its way is cancelled, and the terminal write's own order.update is the answer; one whose cart is set down, or that had already ended, is not, and the answer is one order.error carrying CancelRefusedSetDown or CancelRefusedEnded. False: the station ended its row before it sent (an older Edge, or a raw Kafka Direct envelope), and Core follows it. Additive: an older Core ignores it. PIN: TestHandleOrderCancel_AskingIsDecidedByWhereTheCartIs |

<!-- /generated -->

#### OrderReceipt

Sent by the edge operator to confirm physical receipt of a delivery.

```json
{
  "order_uuid":   "a1b2c3d4-e5f6-7890-abcd-ef1234567890",
  "receipt_type": "confirmed",
  "final_count":  48
}
```

<!-- generated: protocol struct OrderReceipt -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `order_uuid` | string |  | OrderUUID names the delivered order. |
| `receipt_type` | string |  | ReceiptType is "confirmed", the only value an Edge sends. |
| `final_count` | integer |  | FinalCount is the quantity actually received, which may differ from the quantity ordered. |

<!-- /generated -->

#### OrderRedirect

Changes the delivery destination of an in-flight order. Triggers re-dispatch in core.

```json
{
  "order_uuid":        "a1b2c3d4-e5f6-7890-abcd-ef1234567890",
  "new_delivery_node": "line-2-station-b"
}
```

<!-- generated: protocol struct OrderRedirect -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `order_uuid` | string |  | OrderUUID names the order to redirect. |
| `new_delivery_node` | string |  | NewDeliveryNode is the new destination node's name. |

<!-- /generated -->

### Order Payloads: Core -> Edge

#### OrderAck

Confirms that core has accepted the order, located source material, and is proceeding with dispatch.

```json
{
  "order_uuid":      "a1b2c3d4-e5f6-7890-abcd-ef1234567890",
  "shingo_order_id": 1042,
  "source_node":     "storage-rack-7"
}
```

<!-- generated: protocol struct OrderAck -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `order_uuid` | string |  | OrderUUID echoes the edge's order UUID. |
| `shingo_order_id` | integer |  | ShingoOrderID is Core's own id for the order. |
| `source_node` | string | omitempty | SourceNode is the node Core chose as the source, when it has one. |

<!-- /generated -->

#### OrderWaybill

A robot has been assigned and dispatched. The order is now physically in motion.

```json
{
  "order_uuid": "a1b2c3d4-e5f6-7890-abcd-ef1234567890",
  "waybill_id": "sg-1042-a3f8b2c1",
  "robot_id":   "AMR-003",
  "eta":        "2026-02-18T10:15:00Z"
}
```

<!-- generated: protocol struct OrderWaybill -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `order_uuid` | string |  | OrderUUID is the edge's order UUID. |
| `waybill_id` | string |  | WaybillID is the fleet vendor's transport order id. |
| `robot_id` | string | omitempty | RobotID is the assigned robot. |
| `eta` | string | omitempty | ETA is the estimated time of arrival: RFC 3339, or free text. |

<!-- /generated -->

#### OrderUpdate

Status change or ETA update for an in-progress order. May be sent multiple times.

```json
{
  "order_uuid": "a1b2c3d4-e5f6-7890-abcd-ef1234567890",
  "status":     "in_transit",
  "detail":     "Robot en route to destination",
  "eta":        "2026-02-18T10:14:30Z"
}
```

<!-- generated: protocol struct OrderUpdate -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `order_uuid` | string |  | OrderUUID is the edge's order UUID. |
| `status` | string |  | Status is the order's status at Core (a Status value). |
| `detail` | string | omitempty | Detail is a human-readable status detail. |
| `eta` | string | omitempty | ETA is the updated estimated time of arrival, when there is one. |
| `queue_reason` | string | omitempty | QueueReason is Core's orders.queue_reason while Status is "queued", e.g. "no bin of requested payload in node group AMR Supermarket"; Core sends it when the wait changes (dispatch.WriteQueueDetail). The Edge keeps one only while the order waits and clears it on every other status, so the absent field is never read as a clear (an absent and an empty omitempty field look alike). PIN: TestHandleOrderUpdate_ClearsQueueReasonOnceMoving |
| `queue_code` | string | omitempty | QueueCode is the structured category behind QueueReason (protocol.QueueCode), stored beside it by the Edge. Additive: an older Edge ignores it; a new Edge with an older Core sees "" and falls back to the sentence. |
| `error_code` | string | omitempty | ErrorCode is the code Core failed the order with (a TermCode value, as on OrderError), on an update whose Status is "failed": Core's lifecycle writes it with the status (dispatch.LifecycleService.FailWithRef). Absent on every other status, on a failure Core gave no code, and from an older Core. The Edge reads it to clear a changeover drop whose removal found no bin to take (TermNoBin, TermNoSourceBin) rather than show it as an error. Additive: an older Edge ignores it. |
| `robot_id` | string | omitempty | RobotID is the robot Core holds for the order when it sends the update (orders.robot_id, or the fleet's robot on a vendor-status push). The waybill names the robot on its first assignment only, so a robot that changes later reaches the Edge on the next update that carries this. Empty when Core holds none, and an empty one is absent, not a clear: the Edge keeps the robot it has. Additive: an older Edge ignores it. |
| `fault_since` | timestamp | omitempty | FaultSince is when the order faulted: the faulted history row's created_at, not orders.updated_at, which the vendor poll rewrites. The Edge ticks its clock from this. |
| `fault_deadline` | timestamp | omitempty | FaultDeadline is when Core gives up (FaultSince + config fault_grace). A live config change mid-grace drifts it, which is acceptable for a countdown and beats the poller's copy, which does not survive a restart. |
| `fault_notice_after_s` | integer | omitempty | FaultNoticeAfterS is Core's threshold in whole seconds (config rds.fault_notice_after), echoed so the Edge flips its sentence from "Replanning" to "Fault" as its clock passes it, without owning the rule or waiting for another push; no Edge release reads a notice Core decided, and an older Core's fault_notice key is dropped by the decoder. Whole seconds because a browser does millisecond arithmetic on it. |
| `fault_ref` | [`TermRef`](#termref) | omitempty | FaultRef is the fleet's reason, the reference stored on the faulted history row; nil when the fleet gave none, the common case. The reference crosses, not the sentence: Detail is written as the order faults, under the threshold, so it reads "Replanning" and no later push reveals the reason. With the ref the Edge calls FormatFaultSentence, Core's own code, and crosses the threshold on its own clock. |
| `version` | integer | omitempty | Version is the order's version at Core when this was written (orders.version): one counter, bumped in the same statement as every write Core tells the station about (its status, its robot, its wait). A station applies a message only when its version is newer than the one it last applied, so a late or repeated copy cannot move the row back. Every order Core holds is at 1 or more; 0 (absent) is an older Core that does not version, and the station then applies as it always did. Additive: an older Edge ignores it. |
| `steps` | [`OrderSteps`](#ordersteps) | omitempty | Steps is the order's plan, sent when Core changes a live order's plan in a way the station's copy should follow (Core's plan-change door); nil on every other update, and nil is not a clear. The station keeps its own copy of the steps and decides from it, so it is sent the steps, not a destination. Additive: an older Edge ignores it. |

<!-- /generated -->

##### OrderSteps

<!-- generated: protocol struct OrderSteps -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `steps` | [`ComplexOrderStep`](#complexorderstep)[] |  | Steps is the plan with Core's own waits left out (a lane's, a turn's, a vacate's, a settle's): the steps the station built, as Core now holds them. |
| `done` | integer |  | Done is how many of Steps the fleet has finished. The steps still to run are Steps[Done:]. |

<!-- /generated -->

##### TermRef

<!-- generated: protocol struct TermRef -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `node` | string | omitempty | Node is the process / delivery node the reason concerns, dot-named. |
| `payload` | string | omitempty | Payload is the part number that could not be sourced, delivered or found. |
| `peer` | integer | omitempty | Peer is the sibling order whose fate caused this one — swap legs unwound together, reshuffle children abandoned with their parent. |
| `vendor_code` | integer | omitempty | VendorCode is the fleet's own numeric reason, as RDS reported it on the ORDER (OrderDetail.Errors[].Code) — not a robot's standing alarm, which is a different stream and is background rather than cause. Zero means the fleet gave no reason, the common case for a faulted order. A reference, not a category: there is no typed vocabulary for it, and order_history.code stays empty on faulted rows; classify at read time on ref->>'vendor_code'. |
| `vendor_desc` | string | omitempty | VendorDesc is the fleet's text for VendorCode, stored as received, with no translation table. |
| `detail` | string | omitempty | Detail is free text for the cases the fields above do not cover. Deliberately last and deliberately optional: anything that ends up here repeatedly is a missing field, not a place to put prose. |

<!-- /generated -->

#### OrderDelivered

Fleet reports that the robot has completed delivery at the destination node. The edge should prompt the operator for receipt confirmation (or auto-confirm if configured).

```json
{
  "order_uuid":        "a1b2c3d4-e5f6-7890-abcd-ef1234567890",
  "delivered_at":      "2026-02-18T10:13:45Z",
  "bin_id":            4711,
  "delivery_node":     "ALN_001"
}
```

<!-- generated: protocol struct OrderDelivered -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `order_uuid` | string |  | OrderUUID is the edge's order UUID; for a dig's retrieve leg, the leg's parent, the station's order, as on BinPickedUp. The parent never goes to the fleet itself, so the station's order is told delivered once. |
| `delivered_at` | timestamp |  | DeliveredAt is when the fleet reported the physical delivery. |
| `bin_id` | integer | omitempty | BinID is the Core id of the carrier the order delivered: the order's one cart, wherever it rests, or, for an order that carries several, the cart its plan sets down last at the process node. BinDestNode says where it rests. Nil when the order carries no cart at delivery, or when no cart of a multi-bin order rests at the process node. The Edge checks it against the carrier bound at that seat when it rests there. |
| `delivery_node` | string | omitempty | DeliveryNode is the Core dot-name of the destination, set on every order, so the Edge can find the seat to check by name when it holds no row for the order or a row with no process node. An order with no requester goes to every Edge (StationBroadcast). Additive: an older Edge ignores it. |
| `bin_dest_node` | string | omitempty | BinDestNode is the Core dot-name of the node BinID's cart comes to rest at. For a swap it is the authoritative per-bin landing node, unlike DeliveryNode (the last dropoff — the supermarket for the evac leg) or a steps-derived final dropoff. The Edge's check applies when BinDestNode equals its process node's CoreNodeName. Empty from an older Core for a single-cart order, which the Edge then gates on its steps' final dropoff or DeliveryNode. |

<!-- /generated -->

#### OrderError

Core failed the order (it is `failed` at Core), or refused the message it answers: an order request it did not
take in, an ingest it could not book, or a release, cancel or redirect it could not apply to the order. See
[Error Codes](#error-codes).

```json
{
  "order_uuid":  "a1b2c3d4-e5f6-7890-abcd-ef1234567890",
  "error_code":  "invalid_node",
  "detail":      "delivery node \"line-1-station-a\" not found"
}
```

<!-- generated: protocol struct OrderError -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `order_uuid` | string |  | OrderUUID is the edge's order UUID. |
| `error_code` | string |  | ErrorCode is the machine-readable error category: a TermCode value when the order reached a terminal status, or the refusing door's own code (invalid_state, not_found, redirect_failed, ...) when Core refused the message. |
| `detail` | string |  | Detail is the human-readable error description. |
| `rows` | [`NodeBinsRow`](#nodebinsrow)[] | omitempty | Rows is Core's current bins rows for the nodes the refusal is about (a move's source, when its named bin is not there), for the Edge to write into its bins copy before it shows Detail. Absent on every other error; an older Edge ignores it. |

<!-- /generated -->

#### OrderCancelled

Confirms that an order has been successfully cancelled on the core side.

```json
{
  "order_uuid": "a1b2c3d4-e5f6-7890-abcd-ef1234567890",
  "reason":     "Operator cancelled: wrong material"
}
```

<!-- generated: protocol struct OrderCancelled -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `order_uuid` | string |  | OrderUUID is the cancelled order's UUID. |
| `reason` | string |  | Reason is the cancellation reason, echoed from the cancel. |
| `previous_status` | string | omitempty | PreviousStatus is the status Core held when it cancelled the order. No station reads it: a carrier the cancel left on staging is Core's to take home (shingocore's Engine.returnSetDownBins), not the station's to send back. "" from an older Core, and on the cancel reply to a station's own cancel request (the cancellation notice that follows it carries it). Additive. |
| `code` | string (`TermCode`) | omitempty | Code is why: the term code Core wrote on the order's cancelled row, "" when it wrote none. Additive: an older Core sends none. |
| `by_person` | boolean | omitempty | ByPerson is who: true when a person cancelled the order (an operator's cancel at the station, an admin's on Core), false when Core or the system did (a swap partner's unwind, a recovery's own end, a teardown). The station holds a keeper only for a person's cancel. Additive: an older Core sends false. |

<!-- /generated -->

#### OrderSkipped

Sent when the work turned out not to be needed: the order reached the terminal `skipped` status. Its wire shape mirrors `OrderError`; see [order-lifecycle.md](order-lifecycle.md).

<!-- generated: protocol struct OrderSkipped -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `order_uuid` | string |  | OrderUUID is the edge's order UUID. |
| `error_code` | string |  | ErrorCode is the terminal code (a TermCode value) the skip ended with. |
| `detail` | string |  | Detail is the human-readable reason. |

<!-- /generated -->

### Complex Order Payloads: Edge -> Core

#### ComplexOrderRequest

Submits a multi-step transport order. Used wherever one order chains pickup, dropoff and wait steps: the swap modes' legs and the loader and unloader cycles. Core dispatches the steps as a block-based order to the fleet backend.

```json
{
  "order_uuid":   "b2c3d4e5-f6a7-8901-bcde-f12345678901",
  "payload_code": "BIN-A",
  "payload_desc": "Small parts bin",
  "quantity":     1,
  "priority":     0,
  "steps": [
    {"action": "pickup",  "node": "STORAGE-A"},
    {"action": "dropoff", "node": "STG-001"},
    {"action": "wait"},
    {"action": "pickup",  "node": "STG-001"},
    {"action": "dropoff", "node": "LINE1-IN"}
  ]
}
```

<!-- generated: protocol struct ComplexOrderRequest -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `order_uuid` | string |  | OrderUUID is the order's id, a UUID v4 the edge generates. |
| `payload_code` | string | omitempty | PayloadCode is the payload Core sources material by. |
| `payload_desc` | string | omitempty | PayloadDesc is a human-readable description of the payload. |
| `quantity` | integer |  | Quantity is the number of items or units asked for. |
| `priority` | integer | omitempty | Priority: higher is more urgent; 0 by default. |
| `process_node` | string | omitempty | ProcessNode is OrderRequest.ProcessNode, the press the order serves: same tag, same meaning. A multi-step order's steps name its pickups and drops, and the press is what tells Core which of them is the line: it picks the bin claimed there as the order's cart and reads it for the late-bind manifest fallback at release. |
| `steps` | [`ComplexOrderStep`](#complexorderstep)[] |  | Steps are the order's steps, executed in sequence. |
| `sibling_order_uuid` | string | omitempty | SiblingOrderUUID is the edge UUID of the other leg of a coordinated pair. Both legs carry it (the Edge mints both uuids before it creates either), and Core links both rows on ingest (LinkSiblingsByEdgeUUID) and forms the pair from either leg's pointer alone (coordinatedPairLegs); the death rule resolves the survivor (HandleSwapPeerTerminal). Empty for a non-swap order and for a relay, whose second leg collects what the first delivers (shingo-edge stageSteps): a pair at Core would hold the feeder for a collector that cannot source until it has gone. Which leg is created first is not a role; a leg's role comes from its steps (legTakesLineBin in Core's dispatch package). |
| `key_route` | string[] | omitempty | KeyRoute and KeyTask are SEER robot-selection hints Core carries to fleet.CreateOrderRequest (see that type for the vendor semantics). The Edge sends KeyRoute from the claim's routing and sends no KeyTask; both are empty until a claim configures them. Additive: an older Core ignores them. |
| `key_task` | string | omitempty | See `key_route`. |
| `remaining_uop` | integer | omitempty | RemainingUOP has OrderRequest.RemainingUOP's meaning. No Edge sets it on a complex order. |
| `origin_id` | string | omitempty | OriginID / OriginClass attribute this order to the demand episode that asked for it, as on OrderRequest. Both legs of a swap pair carry the same OriginID: one request (Engine.sendSwap) is one demand served by two order rows, and counting two would read every swap-mode episode twice high. |
| `origin_class` | string | omitempty | See `origin_id`. |
| `quality_hold_by` | string | omitempty | QualityHoldBy is OrderRequest.QualityHoldBy for the bin a pickup names (ComplexOrderStep.BinID): a station sending a bin to containment off a line with a light curtain, whose order waits before it lifts. Core refuses the order when that bin no longer stands where the pickup names, as it refuses a move's, and when no pickup names a bin. Additive, as there. |
| `epoch` | integer | omitempty | Epoch is OrderRequest.Epoch for the bin QualityHoldBy holds. |

<!-- /generated -->

##### ComplexOrderStep

<!-- generated: protocol struct ComplexOrderStep -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `action` | string |  | "pickup", "dropoff", "wait" |
| `node` | string | omitempty | node or group name (Core auto-resolves groups) |
| `empty` | boolean | omitempty | Empty marks a pickup that fetches an empty carrier rather than a payload-matching full: the produce node's "bring an empty to fill" leg. On a pickup Core resolves an NGRP source to a slot holding an empty bin and claims an empty carrier; ignored on a dropoff or wait. Absent or false is a full retrieve, which is also what an older Core does. |
| `payload_code` | string | omitempty | PayloadCode is the payload this step's bin selection resolves against, for this leg only; empty is the order's. A changeover swap carries the outgoing payload, so its opening pickup finds the bin that is there, and its refill leg names the incoming payload here, so the carrier it fetches is a bin type that payload may ride on. Deploy Core first: an older Core ignores it and fetches by the order's payload, on a changeover the wrong carrier. PIN: TestComplexOrderStep_PayloadCode_MixedVersion |
| `bin_id` | integer | omitempty | BinID names the one bin a pickup takes: the operator's pick of a held partial to finish, from the list a finish-later claim's REQUEST shows, or the bin a QUALITY HOLD at a curtained line was pressed for. Core lifts that bin where it stood when Core read the order, or the leg waits. 0 for every other pickup, which Core sources as before. |
| `spare_node` | string | omitempty | SpareNode names the kept spot the bin a pickup fetches may already stand on. Core takes it there when a right one stands on it as the robots are sent, waits for one on its way, and otherwise fetches from Node. Ignored on a dropoff or wait. An older Core ignores it: the swap comes from the source, and stages at the spot like any staging. PIN: TestComplexOrderStep_SpareNode_MixedVersion |
| `else_from` | string | omitempty | ElseFrom names where a pickup's bin is fetched from when none is at Node and none is on its way there; Empty and PayloadCode say which bin. An index swap's lift off the back position names it, and so does the lift that brings a tool change's bin back. Ignored on a dropoff or wait. An older Core ignores it: a steady swap's back is fetched for as before, and any other such pickup waits for a bin at Node. PIN: TestComplexOrderStep_ElseFrom_MixedVersion |
| `takes` | string (`Takes`) | omitempty | Takes says which bin this pickup is for, and Core fits the plan to the floor by it. Core makes a clearing lift for a bin in the way, and takes that bin home, whatever set-down follows; it leaves the two out where no bin stands, or the one the order's own fetch takes (SpareNode). On a pickup only. Blank from an older station: Core fills it in. An older Core ignores it: a clearing lift takes the order's part there, or waits for it. PIN: TestComplexOrderStep_Takes_MixedVersion |
| `wait_kind` | string | omitempty | WaitKind declares who may advance a wait step, so a station can tell a wait it owns (one an operator ends) from one only Core advances, and Core's release fence keys on the same stamp. Values are WaitKindStation and, on a plan Core authors, WaitKindLane, WaitKindVacate and WaitKindTurn, all Core's; they are declared once, in waitkind.go. Empty is not another kind: it is an order authored before the field, read as station-owned. |
| `purpose` | string | omitempty | Purpose names the station decision a station wait belongs to: which RELEASE lets the robot past it (the Edge's release.Purpose: swap, ready, tooling_done). The Edge authors it with the wait. Core leaves a swap's wait out when the line holds no bin to swap, and never another's. Absent on a lane wait and on any step that is not a wait. PIN: TestFit_IsTheEdgesPlanOrADifferenceWrittenDown |
| `exclusive_slot` | boolean | omitempty | ExclusiveSlot declares that this dropoff lands on a node that holds one bin at a time, so Core reserves it before the robot is sent. Core gates a dropoff by node role (a storage slot: storageDropoffOf in shingo-core/dispatch/store_slot.go); a staging node is a parentless station, and only the Edge's cell config knows it is staging, so without this flag two orders can take it. Ignored on a pickup or wait; absent leaves the dropoff ungated, as an older Core does. It should not be set on a line node: a two-robot supply leg delivers to a line node its sibling evac clears, and gating that deadlocks the pair. PIN: TestDeclaredStagingDropoffIsReserved |

<!-- /generated -->

Steps are executed in sequence. A `wait` step causes the robot to dwell at its current position until an `order.release` message is received.

#### OrderRelease

Signals that a staged (dwelling) order should resume execution. Sent by the operator when the outgoing bin is ready for pickup.

```json
{
  "order_uuid": "b2c3d4e5-f6a7-8901-bcde-f12345678901"
}
```

<!-- generated: protocol struct OrderRelease -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `order_uuid` | string |  | OrderUUID names the staged order to release. |
| `remaining_uop` | integer | omitempty |  |
| `disposition` | [`UOPDisposition`](#uopdisposition) | omitempty |  |
| `called_by` | string | omitempty |  |
| `station_wait` | integer | omitempty | StationWait is the echo: the station wait this release is for, as OrderStaged.StationWait numbered it. Core applies a release only for the station wait its wait_index points at, parked there or driving to it; any other is a logged no-op. Absent is an Edge that predates it, and Core judges the release by the order's state instead (releasedPastStationWait). |
| `as_of` | [`ReleaseFence`](#releasefence) | omitempty | AsOf fences the bin's count stream at the declaration, from an Edge before the station log: RemainingUOP is the count as of this point in the station's (bin, epoch) delta stream. Core writes the declared count with no generation bump and moves its dedup cursor for the scope to it, so a delta flushed before the release and delivered after it is skipped (its count is in the declaration). An Edge on the log sends none and names its RELEASE row on the disposition, at which Core applies the count with no bump; with neither, Core bumps the generation at the release. |
| `hold_unsettled` | boolean | omitempty | HoldUnsettled marks a release from an Edge that keeps a release Core holds: when the fleet does not answer whether it took the segment, Core takes the release, says so (OrderStaged, WaitKindSettle) and asks the fleet again; with nothing settled five minutes from the press, it hands the release back with invalid_state under this release's envelope id. False (an older Edge): Core answers an outcome not known with invalid_state at once, and the Edge rolls its release back. Additive: an older Core ignores it. |

<!-- /generated -->

##### UOPDisposition

<!-- generated: protocol struct UOPDisposition -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `kind` | string (`UOPDispositionKind`) |  |  |
| `count` | integer | omitempty |  |
| `captures` | object (string → integer) | omitempty |  |
| `count_suggested` | integer | omitempty |  |
| `captures_suggested` | object (string → integer) | omitempty |  |
| `log_era` | integer | omitempty | LogEra and LogID name the RELEASE's row in the Edge's station log, written in the transaction that wrote the count, and Gen the generation the seat held as the count was read; zero for none. Core reads LogEra and LogID as the anchor of the count the release declares (service.ReleaseFence.Log); it reads no Gen. Additive: an older Core ignores them. |
| `log_id` | integer | omitempty | See `log_era`. |
| `gen` | integer | omitempty | See `log_era`. |

<!-- /generated -->

##### ReleaseFence

<!-- generated: protocol struct ReleaseFence -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `bin_id` | integer |  |  |
| `epoch` | integer |  |  |
| `as_of_seq` | integer |  |  |
| `as_of_net` | integer |  |  |
| `as_of_at` | timestamp |  |  |

<!-- /generated -->

#### OrderIngestRequest

Reports a produced (filled) bin so Core records its inventory manifest. This is a **manifest-only** write: Core sets *and confirms* the bin's payload and produced count in one transaction, and dispatches **nothing**: no order is created. It is fire-and-forget: Core processes the request asynchronously and does not reply on success; a failure is logged Core-side and returned as an `order.error`.

Bin identity resolves in this order: a non-zero `bin_id` pins the exact bin (the release-time produce manifest, which names the departing bin by the id Core seeded at delivery); a non-empty `bin_label` is looked up directly (manual ingest — an operator scanned a real tote); otherwise Core resolves the bin from what is parked at `source_node`, preferring the bin whose payload matches.

```json
{
  "order_uuid":   "c3d4e5f6-a7b8-9012-cdef-234567890123",
  "payload_code": "BIN-A",
  "bin_label":    "SHG:0042",
  "source_node":  "LINE1-OUT",
  "quantity":     1,
  "manifest": [
    {"part_number": "RT-100", "quantity": 24, "description": "Rotor assembly"}
  ]
}
```

<!-- generated: protocol struct OrderIngestRequest -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `order_uuid` | string |  | OrderUUID is a UUID v4 per message, a correlation id only: an ingest creates no order. |
| `payload_code` | string |  | PayloadCode is the payload whose manifest the bin is booked under. |
| `bin_label` | string |  | BinLabel is the label of the bin to ingest (a manual ingest: a person scanned a real tote). Blank: Core resolves the bin by SourceNode. |
| `bin_id` | integer | omitempty | BinID pins the exact Core bin (0 = absent → BinLabel/SourceNode resolution). Exists for the release-time produce manifest: by the time Core processes a deferred ingest, a press-index R2 may already have indexed the fresh tote onto the position the manifest's tote occupied, so resolve-by-node would credit the wrong bin. Edge passes the runtime's active bin id, which Core itself seeded at delivery. |
| `bin_epoch` | integer | omitempty | BinEpoch fences the ingest to one life of the bin: Core applies it only while the bin's delta_epoch still equals it, and refuses it with an audit row otherwise. The ingest neither expires nor dead-letters, so a late one must not re-stamp a bin that has since been emptied and refilled. 0 = absent (the manual HTTP door), today's behaviour. |
| `source_node` | string |  | SourceNode is where the filled bin is parked; required when BinLabel is blank, since Core then resolves the bin from what stands there. |
| `quantity` | integer |  | Quantity is the measured count of the bin, in the bin's count (ManifestItem); 0 is an empty bin, and Core refuses a negative. |
| `manifest` | [`IngestManifestItem`](#ingestmanifestitem)[] | omitempty | Manifest lists the bin's items explicitly; absent, Core uses the payload's manifest template. |
| `produced_at` | string | omitempty | RFC3339 timestamp from Edge at cell completion |
| `declared_qty` | integer | omitempty | DeclaredQty is the count a station's RELEASE FULL declared for a bin it counted below its pack; 0 is no declaration (an older Edge, or not a station's FULL). Quantity stays the counted number. With one, Core writes the count and stamps the bin to the pack of the part it books it under (release_declared_full) in one transaction, with a row naming who declared it; a pack at or below the count stamps nothing, and no pack books the count with a no_pack row. An older Core ignores it and books the counted number. |
| `called_by` | string | omitempty | CalledBy names who declared the bin full, for the stamp's row. Meaningful only with DeclaredQty. |
| `order_id` | string | omitempty | OrderID is the Edge UUID of the DEPARTING order (the value Core stores as that order's edge_uuid), not this message's id: OrderUUID above is a fresh uuid per ingest message. Core resolves it to its own order id only when it writes a stamp, and when it cannot, writes the row with no order id and says so in the row's detail. |
| `log_era` | integer | omitempty | LogEra and LogID name the row of the Edge's station log the count was read at: the log's head in the transaction that closes the seat (the RELEASE's row), read under the count lock, so the count should hold every stroke at or below it and none above it; zero for none (the manual door, an older Edge), and Core anchors the count itself, as one made at Core. Core reads them as the anchor of the count the ingest declares (audit.LogAnchor); an older Core ignores them and books the same count. PIN: TestFinalize_TheIngestIsAnchoredAtTheRowThatClosedTheSeat PIN: TestApplyIngestManifest_TheCountIsAnchoredAtTheRowItNames PIN: TestPeerWire_AnAddedKeyIsTodaysAndThePeersIgnoreIt |
| `log_id` | integer | omitempty | See `log_era`. |

<!-- /generated -->

##### IngestManifestItem

<!-- generated: protocol struct IngestManifestItem -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `part_number` | string |  | the part's identifier |
| `quantity` | integer |  | the count of this part |
| `description` | string | omitempty | a human-readable part description |

<!-- /generated -->

### Complex Order Payloads: Core -> Edge

#### OrderStaged

Notifies the edge that an order has entered a dwelling (wait) state at a staging node. The operator should release the order when the physical swap is ready.

```json
{
  "order_uuid": "b2c3d4e5-f6a7-8901-bcde-f12345678901",
  "detail":     "Waiting at STG-001 for operator release"
}
```

<!-- generated: protocol struct OrderStaged -->

| Field | Type | Omitted when zero | Description |
|---|---|---|---|
| `order_uuid` | string |  | OrderUUID is the edge's order UUID. |
| `detail` | string | omitempty | Detail is a human-readable status detail. |
| `station_wait` | integer | omitempty | StationWait is the wait's ordinal among the order's STATION waits (0 is the first). Both sides agree on it, where the raw wait index does not: Core splices lane waits into a plan and the Edge's copy has none. Absent at a lane wait, and from a Core that predates it. |
| `wait_kind` | string | omitempty | WaitKind is the wait's owner: WaitKindStation, or a Core kind — WaitKindLane; WaitKindVacate when the station has released and Core holds the leg until a bin leaves the node it drops on; WaitKindTurn when Core holds it until the robot's table is turned; WaitKindSettle when Core holds a release the fleet did not answer for (IsCoreWaitKind). |

<!-- /generated -->

---

## Error Codes

`error_code` on `order.error` (and on `order.skipped`, and on an `order.update` whose status is `failed`) is not one
closed list. It is one of two things:

- **The terminal code** when the order failed or was skipped at Core: a `TermCode` value — `no_source_bin`,
  `grace_timeout`, `same_node`, `lane_locked`, `not_needed` and the rest. The full set is `protocol.AllTermCodes`,
  each constant's comment its meaning, and the string values are a persisted contract. Two failure paths write
  their own string instead: `fleet_failed` (the fleet refused or failed the transport order) and `bin_taken` (a
  station's move took the bin the order was named for).
- **The refusing door's own code** when Core refused the message without ending the order, or refused an order
  request or ingest before an order existed: `invalid_state` (a release or redirect the order's state does not
  allow), `not_found`, `redirect_failed`, `invalid_node`, `manifest_sync_failed`, the intake and ingest codes
  (`payload_error`, `bin_error`, `stale_epoch`, `internal_error`), and a cancel that asks refused
  (`protocol.CancelRefusedSetDown`, `cancel_refused_set_down`: the cart is set down; `protocol.CancelRefusedEnded`,
  `cancel_refused_ended`: the order had already ended).

A consumer branches on the `TermCode` values it knows and shows `detail` for every code, known or not. On a failed
`order.update` it is the first kind only, and absent when Core's failure has no code and from an older Core; the
Edge reads it there to clear a changeover drop whose removal found no bin to take (`no_bin`, `no_source_bin`).

---

## Order Lifecycle

**There is one status vocabulary, not two.** Core and Edge share the full set, and the canonical state machine is one table: `validTransitions` in `protocol/types.go`. Edge mirrors Core's vocabulary because `(*LifecycleService).ApplyCoreStatus` (in shingo-edge's `orders` package) writes Core's status onto the Edge row, so the operator sees the truth of whichever machine owns the order. The statuses below are the fifteen constants in `protocol/status.go` (`AllStatuses`); one of them, `sourcing`, is history only: no transition enters it, and it stays so old order rows render.

**There is no `completed` status.** Terminal completion is `confirmed`. Terminal is *derived*, never hand-maintained — a status is terminal iff it has no outgoing edges in `validTransitions` (`protocol.IsTerminal`). That makes exactly four terminal statuses: `confirmed`, `failed`, `cancelled`, `skipped`.

See [order-lifecycle.md](order-lifecycle.md) for the per-status table of scope, writer and operator-facing meaning, and [order-state-machine/transitions.md](order-state-machine/transitions.md) for the transition rules. What follows is the wire view: which message drives which transition.

### The spine

The full graph is `validTransitions`; this is the path an order normally walks.

```
  intake       (acquiring)          transport              receipt
  ------       -----------          ---------              -------
  pending  ───────────────────▶  dispatched ──▶ in_transit ──▶ delivered ──▶ confirmed
     │                            ▲    │              └─▶ staged ─┘
     ├──▶ queued (a cause) ───────┘    │        (dwelling at a wait step)
     │       ▲                         │
     │       └──── fleet refusal ──────┘
     └──▶ submitted ──▶ acknowledged    (Edge's own submission words)

  Acquiring is the act between pending and dispatched, never a stored status.
  queued is the one resting place short of the fleet, and always carries a cause.

  off the spine:
    faulted      from acknowledged / dispatched / in_transit / staged — RECOVERABLE
    reshuffling  from pending / queued — a compound digs the source out, then resumes to pending
    skipped      from pending / submitted / queued — terminal
    failed       from any active state — terminal
    cancelled    from any active state — terminal
```

<!-- generated: protocol/status.go AllStatuses -->

| Status | Constant | Terminal | Moves to |
|---|---|---|---|
| `pending` | `StatusPending` | no | `submitted`, `queued`, `dispatched`, `reshuffling`, `cancelled`, `failed`, `skipped` |
| `sourcing` | `StatusSourcing` | no | `acknowledged`, `dispatched`, `in_transit`, `reshuffling`, `cancelled`, `failed`, `skipped` |
| `queued` | `StatusQueued` | no | `acknowledged`, `dispatched`, `in_transit`, `reshuffling`, `cancelled`, `failed`, `skipped` |
| `submitted` | `StatusSubmitted` | no | `acknowledged`, `queued`, `cancelled`, `failed`, `skipped` |
| `dispatched` | `StatusDispatched` | no | `in_transit`, `staged`, `delivered`, `cancelled`, `faulted`, `failed` |
| `acknowledged` | `StatusAcknowledged` | no | `dispatched`, `in_transit`, `staged`, `cancelled`, `faulted`, `failed` |
| `in_transit` | `StatusInTransit` | no | `delivered`, `staged`, `cancelled`, `faulted`, `failed` |
| `staged` | `StatusStaged` | no | `in_transit`, `delivered`, `cancelled`, `faulted`, `failed` |
| `delivered` | `StatusDelivered` | no | `confirmed`, `cancelled`, `failed` |
| `confirmed` | `StatusConfirmed` | **yes** |  |
| `faulted` | `StatusFaulted` | no | `in_transit`, `delivered`, `failed`, `cancelled` |
| `failed` | `StatusFailed` | **yes** |  |
| `cancelled` | `StatusCancelled` | **yes** |  |
| `reshuffling` | `StatusReshuffling` | no | `confirmed`, `pending`, `cancelled`, `failed` |
| `skipped` | `StatusSkipped` | **yes** |  |

<!-- /generated -->

### Message Flow: Successful Retrieve Order

```
Edge                          Broker                         Core
 |                              |                              |
 |-- order.request ----------->|-- shingo.orders ------------>|
 |                              |                              | (create order, find source,
 |                              |                              |  claim payload, dispatch to fleet)
 |<- order.ack ----------------|<- shingo.dispatch ---------- |
 |                              |                              | (fleet assigns robot)
 |<- order.waybill ------------|<- shingo.dispatch ---------- |
 |                              |                              | (fleet poller: robot arrives)
 |<- order.delivered ----------|<- shingo.dispatch ---------- |
 |                              |                              |
 | (operator confirms receipt)  |                              |
 |-- order.receipt ----------->|-- shingo.orders ------------>|
 |                              |                              | (mark confirmed — terminal)
```

### Message Flow: Complex Order with Wait Step

```
Edge                          Broker                         Core
 |                              |                              |
 |-- order.complex_request --->|-- shingo.orders ------------>|
 |                              |                              | (build block chain,
 |                              |                              |  dispatch to fleet)
 |<- order.ack ----------------|<- shingo.dispatch ---------- |
 |                              |                              | (fleet assigns robot,
 |                              |                              |  robot executes steps)
 |<- order.waybill ------------|<- shingo.dispatch ---------- |
 |                              |                              | (robot reaches wait step)
 |<- order.staged -------------|<- shingo.dispatch ---------- |
 |                              |                              |
 | (operator releases order)   |                              |
 |-- order.release ----------->|-- shingo.orders ------------>|
 |                              |                              | (fleet resumes,
 |                              |                              |  robot completes steps)
 |<- order.delivered ----------|<- shingo.dispatch ---------- |
 |                              |                              |
 | (operator confirms receipt) |                              |
 |-- order.receipt ----------->|-- shingo.orders ------------>|
 |                              |                              | (mark confirmed — terminal)
```

---

## Edge Registration and Heartbeat

Edge registration and heartbeat messages are sent via the [Data Channel](#data-channel).

### Registration Flow

1. Edge starts, or its Kafka connection comes back, and sends its boot burst on `shingo.orders`
   (`(*Heartbeater).SendBootBurst`): `edge.register`, the node list and catalog requests, its bins watch list, and
   one `edge.heartbeat`, so the first ack comes one round trip later rather than at the first 60-second tick.
2. Core resolves the station by uid and updates its `edge_registry` row, introducing an unclaimed station first when
   the uid is new (see [EdgeRegister](#edgeregister)); the status becomes `"active"`.
3. Core publishes `edge.registered` on `shingo.dispatch`, with `cor` linking to the register. Its `message` names a
   hostname or instance conflict when the registration found one, so the warning reaches the edge's own log.
4. Core re-derives the station's demand registry from its loader aggregate and re-engages the threshold monitor
   for it.

### Heartbeat Flow

1. Edge publishes `edge.heartbeat` every **60 seconds** on `shingo.orders`.
2. Core updates the station's `edge_registry` row (`registry.UpdateHeartbeat`): `last_heartbeat`, status
   `"active"`, timezone, the tick shipper's lag and the edge's clock offset, as the edge measured it
   (`clock_offset_ms`) and not as the envelope's `ts` reads. A heartbeat never creates a row: from a uid Core holds
   no row for, Core answers with `edge.register_request` instead.
3. Core publishes `edge.heartbeat_ack` on `shingo.dispatch`: its clock, the station's display name as its
   registry row holds it (read back by the heartbeat's own registry write), its digest for each feed the heartbeat
   named, the plant-claims digests, the bins watch digest and the ask kinds it answers. Core sends each feed whose
   digest differs from the edge's; the edge re-publishes its claims or its watch list where Core's copy differs.

### Stale Edge Detection

Core checks every **60 seconds** (`(*CoreHandler).SweepStaleEdges`):
- An `"active"` edge whose `last_heartbeat` is older than `messaging.stale_edge_threshold` (**15 minutes** by
  default, `DefaultStaleEdgeThreshold`) is set to `"stale"` and sent `edge.stale`.
- A new registration or heartbeat resets status to `"active"`.
- Going stale changes nothing else Core holds for the station.

The demand reconciler reads the same threshold to decide when a station's silence counts as evidence.

### Edge Registry Schema

Core records each station in `edge_registry`; the full Core schema is in [baseline.sql](../shingo-core/store/schema/baseline.sql).

<!-- generated: shingo-core/store/schema/baseline.sql edge_registry -->

| Column | Type | Not null | Default | Key | Comment |
|---|---|---|---|---|---|
| `id` | `bigint` | yes | `nextval('edge_registry_id_seq')` | PK |  |
| `station_uid` | `text` | yes | `''` | unique | What Core correlates all history to. Minted once, by the Edge at its first boot or by Core when a person enrolls a station, and it never changes (v188). Opaque on purpose: the moment an identifier is legible it acquires an editor. |
| `display_name` | `text` | yes | `''` |  | The operator's label (PLANT / EDGE-2). Operator-owned, freely mutable, and it never crosses the wire as an identifier. |
| `hostname` | `text` | yes | `''` |  |  |
| `version` | `text` | yes | `''` |  |  |
| `registered_at` | `timestamp with time zone` | yes | `now()` |  |  |
| `last_heartbeat` | `timestamp with time zone` |  |  |  |  |
| `status` | `text` | yes | `'active'` |  |  |
| `bound_hostname` | `text` | yes | `''` |  |  |
| `bound_instance` | `text` | yes | `''` |  |  |
| `prev_instance` | `text` | yes | `''` |  |  |
| `bound_at` | `timestamp with time zone` |  |  |  |  |
| `claimed_at` | `timestamp with time zone` |  |  |  | NULL until a human has said what this station is. It is not status: Register writes status = active on every register, so anything recorded there is erased by the next heartbeat's worth of traffic. The question has anybody acknowledged this box has to survive registration, so it gets its own column and only moves one way. NULL is a real and expected state: an unconfigured Pi mints its own uid and comes up working. What it cannot do is claim to be an existing station: a minted uid is random, so it always makes its own row and can never take over another one. |
| `conflict_hostname` | `text` | yes | `''` |  |  |
| `conflict_count` | `bigint` | yes | `0` |  |  |
| `conflict_at` | `timestamp with time zone` |  |  |  |  |
| `schema_version` | `integer` |  |  |  | The applied schema_migrations version the edge's register payload last reported (protocol.EdgeRegister.SchemaVersion; v137), written only from the wire, never by a human. NULL means no register has carried one. |
| `clock_offset_ms` | `bigint` |  |  |  | The edge's clock minus Core's, as its last heartbeat implied it: the envelope's ts minus Core's clock on receipt, the broker's delay included (v154). Written by the heartbeat's UPDATE; NULL until a heartbeat carried a ts. |
| `timezone` | `text` | yes | `''` |  |  |
| `log_era` | `bigint` |  |  |  |  |
| `log_head` | `bigint` |  |  |  |  |
| `log_core_era` | `bigint` |  |  |  |  |
| `log_applied` | `bigint` |  |  |  |  |
| `log_stood_acks` | `integer` | yes | `0` |  |  |
| `placed_seq_high` | `bigint` |  |  |  | The highest placement stamp the station's heartbeats have named (protocol.EdgeHeartbeat.PlacedSeqHigh; v201), kept by the heartbeat's UPDATE, never lowered. A boot moves the placement sequence above the highest of them before its first move. NULL until a heartbeat named one. |

- The identity table, one row per Edge, keyed by station_uid (total and never blank since v185): what Core correlates all history to, and what an envelope's Address.Station carries. display_name is the operator's label, set on Core. The uid is minted once, by the Edge at its first boot (stn- and 16 hex) or by Core when a person enrolls a station, and never changes: replacement hardware keeps a station's uid by restoring the old Edge's backup (shingoedge --restore) or by an engineer setting it in the Edge's yaml, so history does not move because identity did not move (v188). Not the BIGSERIAL id either: it is real and it is read (registry.List scans it), but it is allocated by an INSERT ... ON CONFLICT driven by an Edge-supplied string, a consequence of the name, not independent of it. bound_hostname and conflict_* are the duplicate-edge detector (v64); bound_instance, prev_instance and bound_at are the binding lease (v66), for the case the hostname detector is blind to: two Pis flashed from one SD image share a hostname. See registry.Register for why recurrence, an instance coming back after being displaced, is the signature a restarting single Pi can never produce. The conflict_* columns are the alarm's persisted state, not a derived view: the question has this ever happened here has to be answerable in SQL months later.
- Check `(station_uid <> '')`

<!-- /generated -->

---

## Data Types Reference

### Primitive Types

| Type | JSON Representation | Notes |
|---|---|---|
| string | `"text"` | UTF-8 encoded. |
| integer | `42` | Signed 64-bit. No fractional part. |
| float | `1.5` | IEEE 754 double-precision. |
| boolean | `true` / `false` | |
| string[] | `["a", "b"]` | JSON array of strings; `T[]` is an array of any type below. |
| object (K → V) | `{"k": "v"}` | JSON object used as a map from K to V. |
| JSON | any JSON value | Raw JSON (`json.RawMessage`), decoded by whatever reads it. |
| string (`Name`) | `"text"` | A string whose values are a named Go type's (a `protocol` enum, or a type that encodes itself as text). |
| timestamp | `"2026-02-18T10:00:00Z"` | ISO 8601 / RFC 3339. Always UTC (trailing `Z`). |
| uuid | `"550e8400-e29b-41d4-a716-446655440000"` | UUID v4, lowercase hex, hyphens. RFC 4122. |

### Null and Missing Fields

- Fields marked `omitempty` (or `omitzero`) in the schemas above may be absent from the JSON when their value is the zero value for that type (`""` for strings, `0` for numbers, `false` for booleans).
- Consumers treat an absent field as its zero value unless the field's description says otherwise. A few fields are optional values where absent means "not sent" and zero is a real answer (`uop_remaining` and `bin_payload_code` on `order.delivered`, `bin_watch` and `feeds` on the heartbeat ack, `net` on the bin delta); each says so in its description.
- The `cor` envelope field is the only envelope-level field that may be absent.
- The `p` (payload) field is always present and always a JSON object (never `null`).

---

## Implementing a Consumer

### Minimal Consumer Algorithm (any language)

```
subscribe to topic ("shingo.orders" or "shingo.dispatch")

on_message(raw_bytes):
    if signing_key:                      # see Signing
        raw_bytes = verify_and_unwrap(raw_bytes, signing_key) or return

    # Phase 1: header parse
    header = json_parse(raw_bytes)       # or parse only needed fields
    if header.v != 1:
        log("unknown protocol version")
        return
    if header.exp != zero AND now_utc() > header.exp:
        return                           # expired, discard silently
    if not passes_filter(header.dst):
        return                           # not for us, discard silently

    # Phase 2: full parse
    envelope = json_parse(raw_bytes)     # full parse (or reuse from phase 1)
    payload = json_parse(envelope.p)     # deserialize based on envelope.type

    # Dispatch
    switch envelope.type:
        case "data":
            data = payload               # {subject, data}
            switch data.subject:
                case "edge.register":    handle_register(envelope, data.data)
                case "edge.heartbeat":   handle_heartbeat(envelope, data.data)
                ...
        case "order.request":    handle_order_request(envelope, payload)
        case "order.ack":        handle_order_ack(envelope, payload)
        ...
```

### Filter Implementation

**For core (listening on `shingo.orders`):**
```
passes_filter(dst) = true  # accept everything
```

**For edge (listening on `shingo.dispatch`):**
```
passes_filter(dst) = (dst.station == MY_STATION_ID) or (dst.station == "*")
```

### Implementing a Producer

```
# For order messages:
envelope = {
    "v":    1,
    "type": message_type,
    "id":   generate_uuid_v4(),
    "src":  {"role": my_role, "station": my_station_id},
    "dst":  {"role": target_role, "station": target_station},
    "ts":   now_utc_iso8601(),
    "exp":  now_utc_iso8601() + ttl_for(message_type),
    "p":    payload_object
}

# For data channel messages:
envelope = {
    "v":    1,
    "type": "data",
    "id":   generate_uuid_v4(),
    "src":  {"role": my_role, "station": my_station_id},
    "dst":  {"role": target_role, "station": target_station},
    "ts":   now_utc_iso8601(),
    "exp":  now_utc_iso8601() + data_ttl_for(subject),
    "p":    {"subject": subject, "data": body_object}
}

# Add correlation ID for reply messages
if is_reply:
    envelope.cor = original_message_id

publish(topic, json_serialize(envelope))
```

---

## Analytics and Stream Processing

### Subscribing for Analytics

An analytics system can subscribe to one or both topics to build a complete picture:

- **`shingo.orders`** -- See all edge activity: order submissions, cancellations, receipts, redirects, and edge health (data channel: registration/heartbeat). Good for measuring order throughput, edge uptime, and operator behavior.

- **`shingo.dispatch`** -- See all core decisions: acknowledgements, robot assignments, delivery notifications, errors. Good for measuring fulfillment latency, error rates, and fleet utilization.

- **Both topics** -- Complete end-to-end visibility. Correlate requests with responses using `order_uuid` (in payloads) and `cor` (in envelope). Calculate round-trip times by comparing `ts` fields.

### Key Fields for Analytics

| Metric | Source Fields |
|---|---|
| Order throughput | Count `order.request` messages per time window |
| Fulfillment latency | Time between `order.request` `ts` and `order.delivered` `ts` for same `order_uuid` |
| Acknowledgement time | Time between `order.request` `ts` and `order.ack` `ts` (use `cor` or match `order_uuid`) |
| Error rate | Count `order.error` / count `order.request` per time window |
| Error breakdown | Group `order.error` by `error_code` |
| Edge uptime | Track `data` messages with subject `edge.heartbeat` gaps per `src.station`; the interval is 60 s, and Core itself calls a station stale after `messaging.stale_edge_threshold` (15 min by default) |
| Active edges | Count distinct `src.station` from `data` messages with subject `edge.heartbeat` in the last few heartbeat intervals |
| Orders per edge | Group `order.request` by `src.station` |
| Material demand | Group `order.request` by `payload_code` and `delivery_node` |
| Robot utilization | Track `waybill_id` and `robot_id` from `order.waybill` messages |
| Redirect frequency | Count `order.redirect` / count `order.request` |
| Receipt confirmation time | Time between `order.delivered` `ts` and `order.receipt` `ts` for same `order_uuid` |
| Clock drift | Compare `server_ts` in `data` with subject `edge.heartbeat_ack` with edge's local clock |

### Correlation

All messages related to a single order share the same `order_uuid` in their payload `p` field. This is the primary join key for analytics.

The envelope `cor` (correlation ID) links a reply to the specific request that triggered it. This can be used for precise request-response pairing when the same `order_uuid` may have multiple updates.

### Stream Processing Topology Example

```
                                    +--> order_throughput (count per window)
                                    |
shingo.orders ---+--> filter(type="order.request") --+--> demand_by_material (group by payload_code)
                 |                                    |
                 +--> filter(type="data", subject="edge.heartbeat") --+--> edge_uptime (gap detection)
                 |
                 +--> filter(type="order.receipt") ---+--> join with delivered --> receipt_latency

                                    +--> fulfillment_latency (join request + delivered on order_uuid)
                                    |
shingo.dispatch -+--> filter(type="order.delivered") -+--> deliveries_per_hour
                 |
                 +--> filter(type="order.error") -----+--> error_rate, error_breakdown
                 |
                 +--> filter(type="order.waybill") ---+--> robot_utilization
```

---

## Wire Format Examples

### Edge Registration (edge -> core, via data channel)

```json
{
  "v": 1,
  "type": "data",
  "id": "f2b0ffe2-420b-42ee-849c-cb7434233cbb",
  "src": {"role": "edge", "station": "stn-4f8a1c02b7e39d15"},
  "dst": {"role": "core", "station": ""},
  "ts": "2026-02-18T10:00:00Z",
  "exp": "2026-02-18T10:05:00Z",
  "p": {
    "subject": "edge.register",
    "data": {
      "hostname": "edge-01.local",
      "version": "1.2.0"
    }
  }
}
```

### Registration Acknowledgement (core -> edge, via data channel)

```json
{
  "v": 1,
  "type": "data",
  "id": "a9c3d8f1-1234-5678-abcd-ef0123456789",
  "src": {"role": "core", "station": "core"},
  "dst": {"role": "edge", "station": "stn-4f8a1c02b7e39d15"},
  "ts": "2026-02-18T10:00:01Z",
  "exp": "2026-02-18T10:05:01Z",
  "cor": "f2b0ffe2-420b-42ee-849c-cb7434233cbb",
  "p": {
    "subject": "edge.registered",
    "data": {
      "message": "registered"
    }
  }
}
```

### Heartbeat (edge -> core, via data channel)

```json
{
  "v": 1,
  "type": "data",
  "id": "b7d4e5f6-7890-1234-abcd-567890abcdef",
  "src": {"role": "edge", "station": "stn-4f8a1c02b7e39d15"},
  "dst": {"role": "core", "station": ""},
  "ts": "2026-02-18T10:01:00Z",
  "exp": "2026-02-18T10:06:00Z",
  "p": {
    "subject": "edge.heartbeat",
    "data": {
      "feeds": {}
    }
  }
}
```

### Order Request (edge -> core)

```json
{
  "v": 1,
  "type": "order.request",
  "id": "c8e5f6a7-8901-2345-bcde-678901abcdef",
  "src": {"role": "edge", "station": "stn-4f8a1c02b7e39d15"},
  "dst": {"role": "core", "station": ""},
  "ts": "2026-02-18T10:05:00Z",
  "exp": "0001-01-01T00:00:00Z",
  "p": {
    "order_uuid": "a1b2c3d4-e5f6-7890-abcd-ef1234567890",
    "order_type": "retrieve",
    "payload_code": "BIN-A",
    "quantity": 1,
    "delivery_node": "line-1-station-a"
  }
}
```

### Order Acknowledgement (core -> edge)

```json
{
  "v": 1,
  "type": "order.ack",
  "id": "d9f6a7b8-9012-3456-cdef-789012abcdef",
  "src": {"role": "core", "station": "core"},
  "dst": {"role": "edge", "station": "stn-4f8a1c02b7e39d15"},
  "ts": "2026-02-18T10:05:02Z",
  "exp": "2026-02-18T10:15:02Z",
  "cor": "c8e5f6a7-8901-2345-bcde-678901abcdef",
  "p": {
    "order_uuid": "a1b2c3d4-e5f6-7890-abcd-ef1234567890",
    "shingo_order_id": 1042,
    "source_node": "storage-rack-7"
  }
}
```

### Order Error (core -> edge)

```json
{
  "v": 1,
  "type": "order.error",
  "id": "e0a7b8c9-0123-4567-def0-890123abcdef",
  "src": {"role": "core", "station": "core"},
  "dst": {"role": "edge", "station": "stn-4f8a1c02b7e39d15"},
  "ts": "2026-02-18T10:05:01Z",
  "exp": "2026-02-18T10:35:01Z",
  "cor": "c8e5f6a7-8901-2345-bcde-678901abcdef",
  "p": {
    "order_uuid": "a1b2c3d4-e5f6-7890-abcd-ef1234567890",
    "error_code": "invalid_node",
    "detail": "delivery node \"line-1-station-a\" not found"
  }
}
```

---

## Versioning

The `v` field in the envelope is an integer protocol version. The current version is `1`.

**Forward compatibility rules:**

- Consumers must ignore unknown fields in both the envelope and payload objects. Do not fail on unexpected keys.
- Consumers must reject envelopes with `v` values they do not recognize. (The reference ingestor does not read `v`: version 1 is the only one.)
- New optional payload fields may be added in a minor update without incrementing `v`.
- New message types (new `type` strings) may be added without incrementing `v`. Consumers should log and ignore unknown types.
- New data channel subjects may be added without incrementing `v`. Handlers should log and ignore unknown subjects.
- A payload key may be removed without incrementing `v` once no peer at or above the floor (below) reads it.
  Consumers ignore unknown keys, so a peer that still sends it loses nothing; one that read it would see the zero
  value, which is why the removal waits for a reader search, of this tree and of the floor's two releases, that
  finds none. A key a peer at the floor reads stays, however little this build uses it. The peer-wire pins
  (`TestPeerWire_APeersBodyDecodesOnTodaysType`, `TestPeerWire_TodaysBodyDecodesOnAPeersType`) hold every other
  key both ways.
- Changes to existing field semantics, or envelope structure changes, require incrementing `v`.

**The peer floor.** `FloorCore` and `FloorEdge` (`protocol/peer_floor.go`) name the oldest Core and Edge releases
this build supports. The floor is reported, never enforced: nothing is refused, and a path kept only for a peer
older than it may be deleted. `CompareToFloor` compares a release by MAJOR, MINOR and PATCH as numbers; a build
past a tag (`v0.19.0-3-gabc1234`) stands at that tag, `-dirty` changes nothing, and a version that names no release
(`dev`, a bare sha) is unknown, neither below nor above. Guard: `TestCompareToFloor_EveryShapeAStampCanTake`.

---

## Appendix: Complete JSON Schemas

### Envelope Schema

```json
{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "required": ["v", "type", "id", "src", "dst", "ts", "exp", "p"],
  "properties": {
    "v":    {"type": "integer", "const": 1},
    "type": {"type": "string", "minLength": 1},
    "id":   {"type": "string", "format": "uuid"},
    "src":  {"$ref": "#/$defs/address"},
    "dst":  {"$ref": "#/$defs/address"},
    "ts":   {"type": "string", "format": "date-time"},
    "exp":  {"type": "string", "format": "date-time"},
    "cor":  {"type": "string"},
    "p":    {"type": "object"}
  },
  "$defs": {
    "address": {
      "type": "object",
      "required": ["role", "station"],
      "properties": {
        "role":    {"type": "string", "enum": ["edge", "core"]},
        "station": {"type": "string"}
      }
    }
  }
}
```

### Data Payload Schema

```json
{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "required": ["subject", "data"],
  "properties": {
    "subject": {"type": "string", "minLength": 1},
    "data":    {"type": "object"}
  }
}
```
