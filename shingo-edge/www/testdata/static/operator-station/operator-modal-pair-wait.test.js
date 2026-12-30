// operator-modal-pair-wait.test.js, a case of TestJSUnits: the button a person
// reads while a two-robot pair is stopped (pairWaitAction, operator-modal.js). A
// held pair is two objects at rest, so the button says how many of its two
// robots are parked, and under it every distinct cause of the pair, once. It
// decides nothing: the >=2 guard, the release affordance and the admission gates
// are not its. The real functions run in a vm (lend-card.js).
//
// Scar: the board rendered one leg's cause, so a pair parked for two reasons
// showed one picked by list order, and "WAITING FOR OTHER ROBOT" was the whole
// story for a stopped line.

'use strict';

let passed = 0, failed = 0;
function eq(got, want, label) {
    if (got === want) { passed++; return; }
    failed++;
    console.error('FAIL: ' + label + '\n   got:  ' + JSON.stringify(got) + '\n   want: ' + JSON.stringify(want));
}

const ctx = require('./lend-card.js')({ console });
const cellCardAction = ctx.cellCardAction;
const wait = (pair, entry) => ctx.pairWaitAction(entry || {}, pair);
const words = (pair, entry) => { const b = wait(pair, entry); return b.label + (b.why ? ' | ' + b.why.replace(/\n/g, ' | ') : ''); };

// ── THE INCIDENT SHAPE: two legs, two different causes ─────────────────
// One of these sentences was shown and the other was not, decided by list order.
// The material wait is the actionable one, and it could be the one dropped.
const twoCauses = [
    { id: 3994, status: 'staged', queue_reason: 'Waiting for partner robot' },
    { id: 3993, status: 'queued', queue_reason: 'Waiting for material: SYN-PART07A.06' },
];
eq(words(twoCauses), '1 OF 2 PARKED | Waiting for partner robot | Waiting for material: SYN-PART07A.06',
    'both causes reach the operator, each on its own line, with how many are parked');

// ── One cause, twice: pooled, not doubled ──────────────────────────────
eq(words([
    { id: 10, status: 'queued', queue_reason: 'Waiting for material: PANEL-A' },
    { id: 11, status: 'queued', queue_reason: 'Waiting for material: PANEL-A' },
]), 'IN QUEUE | Waiting for material: PANEL-A', 'a pair waiting for the same reason has one reason, not two identical lines');

// ── How far a pair with none parked is ─────────────────────────────────
eq(words([{ id: 10, status: 'queued' }, { id: 11, status: 'pending' }]), 'IN QUEUE', 'no robot yet: in the queue');
eq(words([{ id: 10, status: 'acknowledged' }, { id: 11, status: 'queued' }]), 'IN QUEUE', 'an order the fleet has accepted has no robot yet');
eq(words([{ id: 10, status: 'dispatched' }, { id: 11, status: 'queued' }]), 'ROBOTS COMING', 'a robot has one of them');

// ── The ordinary live pair: one parked, one on its way ─────────────────
eq(words([{ id: 3994, status: 'staged' }, { id: 3993, status: 'in_transit' }]), '1 OF 2 PARKED', 'one here, the other on its way');
eq(words([{ status: 'staged' }, { status: 'faulted' }]), '1 OF 2 PARKED', 'the other faulted: its own line says so (panelRows)');
eq(words([{ id: 1, status: 'staged' }, { id: 2, status: 'staged' }]), '2 OF 2 PARKED', 'both parked, no cause invented');
eq(words([{ id: 1, status: 'staged', release_sent: true }, { id: 2, status: 'staged' }]), '1 OF 2 PARKED',
    'a leg released here is parked no more, though its robot has not moved yet');
eq(words([{ id: 1, status: 'staged', release_sent: true }, { id: 2, status: 'staged', release_sent: true }]), 'RELEASED · SENT',
    'a pair released, its robots still here: the release went out, not that robots come');
eq(words([{ id: 1, status: 'staged', release_sent: true }, { id: 2, status: 'in_transit' }]), 'RELEASED · SENT', 'and until the last of them leaves');
eq(words([{ id: 1, status: 'in_transit' }, { id: 2, status: 'in_transit' }]), 'ROBOTS COMING', 'both on the move');
// Released here and held: parked no more, and not sent.
const HELD = { id: 1, status: 'staged', release_waits: true };
eq(words([HELD, { id: 2, status: 'staged', release_waits: true }]), 'RELEASED · HELD', 'a pair released, neither gone');
eq(words([HELD, { id: 2, status: 'staged', release_sent: true }]), 'RELEASED · HELD', 'one of them sent: the other is what is left to go');
eq(words([HELD, { id: 2, status: 'in_transit' }]), 'RELEASED · HELD', 'and one on the move');
eq(words([HELD, { id: 2, status: 'staged' }]), '1 OF 2 PARKED', 'the other not released');
eq(words([HELD, { id: 2, status: 'staged', release_waits: true }], { curtain_ok: false }),
    'RELEASED · HELD | The robot goes by itself when the light curtain is clear.', 'at a light curtain it needs no second press');

// ── A PAIR CORE HOLDS FOR A BIN ON ITS SPOT ────────────────────────────
// The bin has a line of its own that says who must move it, so what waits for
// the spot is not said again under the button; any other cause is. Keyed on the
// queue code, never the sentence.
const blocked = { spot_blocked: { bin: 'BIN-9', spot: 'SPOT-1', why: 'It is locked.' } };
const onSpot = [
    { id: 20, status: 'queued', queue_code: 'waiting_for_outside', queue_reason: 'Bin BIN-9 on SPOT-1 is locked. Move it by hand.' },
    { id: 21, status: 'queued', queue_code: 'waiting_for_material', queue_reason: 'Waiting for material: PANEL-A' },
];
eq(words(onSpot, blocked), 'IN QUEUE | Waiting for material: PANEL-A', 'the spot\'s reason is said once, on its own line');
eq(words(onSpot), 'IN QUEUE | Bin BIN-9 on SPOT-1 is locked. Move it by hand. | Waiting for material: PANEL-A',
    'and with no such line it stands here');

// ── What the line's tile reads of it (operator-tile.js) ────────────────
eq(JSON.stringify(wait(twoCauses).pair), JSON.stringify({ parked: 1, moving: twoCauses[1] }), 'one parked, and which is still to come');
eq(wait([{ status: 'queued' }, { status: 'queued' }]).pair.moving, null, 'two to come: neither is the one');

// ── WHICH ARM THE CARD TAKES ────────────────────────────────────────────
//
// cellCardAction decides whether a pair gets this label at all, and the pair
// arm sits ABOVE the per-order RELEASE / CONFIRM / in-flight arms, so the arm
// chosen is what a person can or cannot act on. It keys on two linked live
// legs and on releases_as_pair, the server's answer to "is this pair released
// together", not on the swap mode. Each case compares the whole button, so it
// holds the arm, not only the words on it.

const CELL = { id: 7, name: 'CELL-7' };
function cardFor(orders, releasesAsPair, claim) {
    return cellCardAction({ node: CELL, orders: orders, swap_ready: false, releases_as_pair: releasesAsPair },
        claim, 40);
}
function pairArm(pair) { return JSON.stringify(wait(pair)); }

// A pair held on two different causes: one leg waiting for its partner, the
// partner digging its own bin out. Neither leg is parked.
const digPair = [
    { id: 601, status: 'queued', sibling_order_id: 602,
        queue_reason: 'Waiting for partner order 4023cd47 to dig out its bin — the two legs go together' },
    { id: 602, status: 'reshuffling', sibling_order_id: 601,
        queue_reason: 'Rearranging lane L12 to reach SYN-PART07A.06' },
];

// 18. two_robot: the card takes the PAIR arm, with the whole pair on it. The
// in-flight arm beneath it shows one leg's cause.
const TWO_ROBOT = { swap_mode: 'two_robot', role: 'consume', payload_code: 'SYN-PART07A.06' };
eq(JSON.stringify(cardFor(digPair, true, TWO_ROBOT)), pairArm(digPair),
    'census 18: a held two_robot pair takes the pair arm — disabled, both causes on it');

// And the arm's reason to exist: a leg parked while its partner is still on the
// way gets no RELEASE of its own. That is the per-order button, and it would
// send one leg of a pair released as one without the other.
const parkedLeg = [
    { id: 611, status: 'staged', sibling_order_id: 612 },
    { id: 612, status: 'in_transit', sibling_order_id: 611 },
];
eq(JSON.stringify(cardFor(parkedLeg, true, TWO_ROBOT)), pairArm(parkedLeg),
    'census 18: a parked leg of a pair released as one does not get a RELEASE of its own');

// 19. two_robot_press_index: released as one just the same, so the same arm.
// Keyed on the mode name, this pair fell to the in-flight arm and read as a
// single leg's wait.
const PRESS_INDEX = { swap_mode: 'two_robot_press_index', role: 'produce', payload_code: 'WIDGET-A' };
eq(JSON.stringify(cardFor(digPair, true, PRESS_INDEX)), pairArm(digPair),
    'census 19: a held press-index pair renders as one wait');

// Two linked legs is NOT the test on its own. sequential and single_robot link
// their legs and release them one at a time; a staged leg there keeps its own
// RELEASE, and the pair arm must not take it.
const SEQUENTIAL = { swap_mode: 'sequential', role: 'consume', payload_code: 'PANEL-A' };
const seqPair = [
    { id: 621, status: 'staged', sibling_order_id: 622, lane_held: false },
    { id: 622, status: 'queued', sibling_order_id: 621 },
];
const seqBtn = cardFor(seqPair, false, SEQUENTIAL);
eq(seqBtn.label, 'RELEASE', 'sequential: a staged leg of a linked pair keeps its own RELEASE');
eq(seqBtn.action, 'release-prompt:/api/orders/621/release|621', 'and it releases that leg alone');

const SINGLE = { swap_mode: 'single_robot', role: 'consume', payload_code: 'PANEL-A' };
const relay = [
    { id: 631, status: 'delivered', sibling_order_id: 632, auto_confirm: true },
    { id: 632, status: 'staged', sibling_order_id: 631, lane_held: false },
];
const relayBtn = cardFor(relay, false, SINGLE);
eq(relayBtn.label, 'RELEASE', 'single_robot relay: the swap leg keeps its own RELEASE beside its stage leg');
eq(relayBtn.action, 'release-prompt:/api/orders/632/release|632', 'and it releases the swap leg');

console.log('operator-modal pairWaitAction: ' + passed + ' passed, ' + failed + ' failed');
process.exit(failed === 0 ? 0 : 1);
