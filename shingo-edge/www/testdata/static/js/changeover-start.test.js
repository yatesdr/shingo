// changeover-start.test.js, a case of TestJSUnits: START's and CANCEL's
// confirm (changeover-start.js). A START Core's look says would send a robot
// home with its bin answers 409 {error, confirm, orders}; the page asks CONFIRM
// or CANCEL, posts again confirmed, and holds each robot sent home, "awaiting
// fleet" until its order's event moves it off the wait ("fleet accepted") or
// ends it ("cancelled"), letting go once every robot is one or the other. A
// CANCEL asks the same, CONFIRM or KEEP CHANGEOVER, and reads done, pending
// (Core not answered yet) or refused. Every surface that posts
// changeover/start or changeover/cancel goes through it.
//
// Scar: the 409 surfaced as an error on every surface, and nothing could start
// a changeover that would send a robot home.

const fs = require('fs');
const path = require('path');
const vm = require('vm');

// The code under test. This file lives in www/testdata, outside the embedded
// static tree, so no binary carries or serves it (TestStaticTree_HoldsNoTestJS);
// the code it reads stays in www/static.
const STATIC = path.join(__dirname, '..', '..', '..', 'static');

let failures = 0;
let passed = 0;

function check(what, cond, expected, actual) {
    if (cond) { passed++; return; }
    failures++;
    console.log(`FAIL: ${what}\n  expected: ${expected}\n  actual:   ${actual}`);
}

// load runs the module with its imports given as globals and its exports
// gathered: the stream's subscribers are kept, so a case delivers an event.
function load() {
    const subs = {};
    const names = [];
    const src = fs.readFileSync(path.join(STATIC, 'js', 'changeover-start.js'), 'utf8')
        .replace(/^import .*$/gm, '')
        .replace(/^export (const|function|async function) (\w+)/gm, (m, kind, name) => {
            names.push(name);
            return kind + ' ' + name;
        });
    const ctx = vm.createContext({
        onSSE: (type, fn) => {
            (subs[type] = subs[type] || new Set()).add(fn);
            return () => subs[type].delete(fn);
        },
        document: {},
        exportsOut: {},
    });
    vm.runInContext(src + '\nexportsOut = {' + names.join(', ') + '};', ctx);
    const emit = (type, data) => { for (const fn of [...(subs[type] || [])]) fn(data); };
    const listening = () => Object.values(subs).reduce((n, s) => n + s.size, 0);
    return { m: ctx.exportsOut, emit, listening };
}

const ORDERS = [
    { order_uuid: 'u-home', node: 'SYN-LINE', robot: 'AMR-1', verdict: 'redirect' },
    { order_uuid: 'u-carry', node: 'SYN-LINE', robot: 'AMR-2', verdict: 'recover' },
    { order_uuid: 'u-none', node: 'SYN-LINE', robot: '', verdict: 'cancel' },
];
const ASKS = { ok: false, status: 409, body: { error: 'confirm the changeover: 2 robots in process.',
    confirm: '2 robots in process. Both will be sent home with their bins.', orders: ORDERS } };
const STARTED = { ok: true, status: 200, body: { id: 7 } };

(function needsConfirm() {
    const { m } = load();
    check('a 409 naming a confirm asks it', m.needsConfirm(ASKS) === true, true, m.needsConfirm(ASKS));
    const stale = { ok: false, status: 409, body: { error: 'the flow changed' } };
    check('a 409 with no confirm (a stale fingerprint) is a refusal', m.needsConfirm(stale) === false, false,
        m.needsConfirm(stale));
    check('a started START asks nothing', m.needsConfirm(STARTED) === false, false, m.needsConfirm(STARTED));
})();

(function heldRobotsAndTheirStates() {
    const { m } = load();
    const held = m.heldRobots(ORDERS.concat([{ order_uuid: 'u-f', node: 'SYN-LINE', robot: 'AMR-3', verdict: 'faulted' }]));
    check('every robot sent home is held, a plain cancel is not',
        held.map(r => r.uuid).join(',') === 'u-home,u-carry,u-f', 'u-home,u-carry,u-f', held.map(r => r.uuid).join(','));
    check('each starts awaiting the fleet', held.every(r => r.state === 'awaiting fleet'), 'all awaiting fleet',
        held.map(r => r.state).join(','));
    const lines = held.map(m.robotLine);
    check('the lines name the robot, its node and its state', lines[0] === 'Robot AMR-1 at SYN-LINE: awaiting fleet',
        'Robot AMR-1 at SYN-LINE: awaiting fleet', lines[0]);
    check('a faulted robot is called out', lines[2] === 'Robot AMR-3 at SYN-LINE: awaiting fleet (faulted: get the team lead)',
        'Robot AMR-3 at SYN-LINE: awaiting fleet (faulted: get the team lead)', lines[2]);
    for (const [why, state, type, data, want] of [
        ['still at its wait', 'awaiting fleet', 'order-update', { new_status: 'staged' }, 'awaiting fleet'],
        ['moved off the wait', 'awaiting fleet', 'order-update', { new_status: 'in_transit' }, 'fleet accepted'],
        ['ended cancelled', 'awaiting fleet', 'order-update', { new_status: 'cancelled' }, 'cancelled'],
        ['Core cancelled it', 'awaiting fleet', 'order-cancelled', {}, 'cancelled'],
        ['failed', 'fleet accepted', 'order-failed', {}, 'cancelled'],
        ['a cancelled one stays cancelled', 'cancelled', 'order-update', { new_status: 'in_transit' }, 'cancelled'],
    ]) {
        const got = m.stateAfter(state, type, data);
        check('stateAfter: ' + why, got === want, want, got);
    }
})();

// drive runs startChangeover against a post that answers answers in turn and
// a ui that records what it was asked; between the two posts, beat runs.
async function drive(answers, yes, beat) {
    const l = load();
    const posted = [];
    const seen = { confirms: [], holds: 0, draws: [], released: 0 };
    let n = 0;
    const post = async (body) => {
        posted.push(body);
        if (n === 1 && beat) beat(l);
        return answers[n++];
    };
    const ui = {
        confirm: async (sentence) => { seen.confirms.push(sentence); return yes; },
        hold: () => { seen.holds++; return (robots) => seen.draws.push(robots.map(r => r.state).join(',')); },
        release: () => { seen.released++; },
    };
    const out = await l.m.startChangeover(post, { to_style_id: 9 }, ui);
    return { l, out, posted, seen };
}

(async function theFlow() {
    let r = await drive([STARTED], true);
    check('nothing to confirm: one post, no confirm', r.posted.length === 1 && r.seen.confirms.length === 0 && r.out === STARTED,
        '1 post, 0 confirms', r.posted.length + ' posts, ' + r.seen.confirms.length + ' confirms');

    r = await drive([ASKS], false);
    check('CANCEL: no second post, cancelled', r.posted.length === 1 && r.out.cancelled === true, '1 post, cancelled',
        r.posted.length + ' posts, cancelled ' + r.out.cancelled);
    check('CANCEL: the confirm showed Core\'s sentence', r.seen.confirms[0] === ASKS.body.confirm, ASKS.body.confirm,
        r.seen.confirms[0]);
    check('CANCEL: nothing is watched', r.l.listening() === 0, 0, r.l.listening());

    // The carrying robot's cancel beats the confirmed START's answer.
    r = await drive([ASKS, STARTED], true, (l) => l.emit('order-cancelled', { order_uuid: 'u-carry' }));
    check('CONFIRM: posted again confirmed', r.posted.length === 2 && r.posted[1].confirm === true && r.posted[1].to_style_id === 9,
        'second post {to_style_id: 9, confirm: true}', JSON.stringify(r.posted[1]));
    check('CONFIRM: the held page shows the robots, an update before the answer counted',
        r.seen.holds === 1 && r.seen.draws[0] === 'awaiting fleet,cancelled', 'awaiting fleet,cancelled', r.seen.draws[0]);
    check('CONFIRM: held while a robot awaits the fleet', r.seen.released === 0, 0, r.seen.released);
    r.l.emit('order-update', { order_uuid: 'u-other', new_status: 'in_transit' });
    r.l.emit('order-update', { order_uuid: 'u-home', new_status: 'staged' });
    check('another order\'s update, or one still at its wait, changes nothing', r.seen.draws.length === 1, 1,
        r.seen.draws.length);
    r.l.emit('order-update', { order_uuid: 'u-home', new_status: 'in_transit' });
    check('the last robot accepted: drawn, let go, nothing more watched',
        r.seen.draws[1] === 'fleet accepted,cancelled' && r.seen.released === 1 && r.l.listening() === 0,
        'fleet accepted,cancelled; released once; 0 listening',
        r.seen.draws[1] + '; released ' + r.seen.released + '; ' + r.l.listening() + ' listening');

    const refused = { ok: false, status: 400, body: { error: 'cannot start changeover — Core must be updated, nothing was done' } };
    r = await drive([ASKS, refused], true);
    check('a refusal after CONFIRM holds nothing and is returned', r.out === refused && r.seen.holds === 0 && r.l.listening() === 0,
        'refused, no hold, 0 listening', 'hold ' + r.seen.holds + ', ' + r.l.listening() + ' listening');

    // CANCEL: the confirm, then what came of it.
    const CANCEL_ASKS = { ok: false, status: 409, body: { error: 'confirm the cancel', confirm: '1 robot in process. It ' +
        'will be sent home with its bin.', orders: [ORDERS[0]] } };
    const PENDING = { ok: true, status: 202, body: { status: 'pending', pending: true,
        notice: 'Cancel sent — the changeover is cancelled once its robots in process are clear' } };
    const REFUSED = { ok: false, status: 400, body: { error: 'cannot cancel changeover — Core refused it (Core is ' +
        'busy); nothing was changed' } };
    const cancelDrive = async (answers, yes) => {
        const { m } = load();
        const posted = [];
        const asked = [];
        let n = 0;
        const out = await m.cancelChangeover(async (body) => { posted.push(body); return answers[n++]; }, {},
            async (sentence) => { asked.push(sentence); return yes; });
        return { m, out, posted, asked, said: m.cancelOutcome(out) };
    };
    let c = await cancelDrive([{ ok: true, status: 200, body: { status: 'ok' } }], true);
    check('CANCEL, nothing to confirm: one post, done', c.posted.length === 1 && c.asked.length === 0 &&
        c.said.kind === 'done' && c.said.say === 'Changeover cancelled', '1 post, done: Changeover cancelled',
        c.posted.length + ' posts, ' + JSON.stringify(c.said));
    c = await cancelDrive([CANCEL_ASKS], false);
    check('CANCEL kept: Core\'s sentence asked, nothing more posted, nothing said', c.asked[0] === CANCEL_ASKS.body.confirm &&
        c.posted.length === 1 && c.said.kind === 'kept' && c.said.say === '', 'asked, 1 post, kept',
        JSON.stringify([c.asked, c.posted.length, c.said]));
    c = await cancelDrive([CANCEL_ASKS, PENDING], true);
    check('CANCEL confirmed: posted again confirmed', c.posted.length === 2 && c.posted[1].confirm === true, '{confirm: true}',
        JSON.stringify(c.posted[1]));
    check('Core not answered yet: pending, with the door\'s sentence', c.said.kind === 'pending' &&
        c.said.say === PENDING.body.notice, 'pending: ' + PENDING.body.notice, JSON.stringify(c.said));
    c = await cancelDrive([REFUSED], true);
    check('CANCEL refused: the door\'s sentence', c.said.kind === 'refused' && c.said.say === REFUSED.body.error,
        'refused: ' + REFUSED.body.error, JSON.stringify(c.said));

    // Every surface that posts changeover/start or changeover/cancel goes
    // through startChangeover or cancelChangeover; a refused request's CANCEL
    // exit (cancel_changeover) is taken by the station's own CANCEL.
    const walk = (dir) => fs.readdirSync(dir, { withFileTypes: true }).flatMap((e) =>
        e.isDirectory() ? walk(path.join(dir, e.name)) : e.name.endsWith('.js') ? [path.join(dir, e.name)] : []);
    for (const [door, flow, want] of [['start', 'startChangeover', 3], ['cancel', 'cancelChangeover', 2]]) {
        let surfaces = 0;
        for (const file of walk(STATIC)) {
            const src = fs.readFileSync(file, 'utf8');
            const posts = (src.match(new RegExp('changeover\\/' + door + "'", 'g')) || []).length;
            if (posts === 0) continue;
            surfaces++;
            const through = (src.match(new RegExp('await ' + flow + '\\(', 'g')) || []).length;
            check(path.relative(STATIC, file) + ': each changeover/' + door + ' post asks the confirm', through === posts,
                posts + ' ' + flow, through);
        }
        check('the surfaces that ' + door + ' a changeover are found', surfaces === want, want, surfaces);
    }
    const boot = fs.readFileSync(path.join(STATIC, 'operator-station', 'operator.js'), 'utf8');
    check('the cancel_changeover exit is taken by the station\'s CANCEL',
        /takeExitAs\('cancel_changeover', cancelChangeoverAt\)/.test(boot), "takeExitAs('cancel_changeover', ...)", 'absent');

    console.log(`changeover-start.test.js: ${passed} passed, ${failures} failed`);
    if (failures > 0) process.exit(1);
})();
