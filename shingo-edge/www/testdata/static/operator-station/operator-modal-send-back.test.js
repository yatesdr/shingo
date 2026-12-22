// Unit tests for sendBackCard (operator-modal.js): the tote press's SEND BACK
// line as the board renders the server's decision. It decides nothing: every
// state, word and flag comes from the view's send_back object, and whether the
// doors wait on Core from the panel (binsActable).
//
// A case of TestJSUnits; the shipping functions of operator-modal.js run in a
// vm.

'use strict';

const fs = require('fs');
const path = require('path');
const vm = require('vm');

// The page code under test. This file lives in www/testdata, outside the
// embedded static tree, so no binary carries or serves it
// (TestStaticTree_HoldsNoTestJS); the code it reads stays in www/static.
const SRC_DIR = path.join(__dirname, '..', '..', '..', 'static', 'operator-station');

let passed = 0, failed = 0;
function ok(cond, label) {
    if (cond) { passed++; return; }
    failed++;
    console.error('FAIL: ' + label);
}

function extractFn(src, name) {
    const start = src.indexOf('function ' + name + '(');
    if (start < 0) throw new Error('function ' + name + ' not found');
    const open = src.indexOf('{', start);
    let depth = 0;
    for (let j = open; j < src.length; j++) {
        if (src[j] === '{') depth++;
        else if (src[j] === '}') {
            depth--;
            if (depth === 0) return src.slice(start, j + 1);
        }
    }
    throw new Error('unbalanced braces in ' + name);
}

const modalSrc = fs.readFileSync(path.join(SRC_DIR, 'operator-modal.js'), 'utf8');
// The words a door says while Core is not answering, as the board model ships them.
const said = /export const CORE_NOT_ANSWERED = '([^']*)';/.exec(
    fs.readFileSync(path.join(SRC_DIR, 'operator-board-model.js'), 'utf8'));
const ctx = vm.createContext({ posting: new Set(), esc: (s) => String(s), CORE_NOT_ANSWERED: said ? said[1] : '' });
for (const fn of ['actionBtn', 'sendsAtTap', 'sendBackCard']) {
    vm.runInContext(extractFn(modalSrc, fn), ctx);
}
vm.runInContext('this.sendBackCard = sendBackCard;', ctx);
const card = ctx.sendBackCard;

const enabled = card({ state: 'enabled', outside: 'P7-OUT', bin: 'CART-12', outbound: 'UNLOAD-A' }, 41);
ok(enabled.includes('Outside bin · P7-OUT · CART-12'), 'enabled names the outside and the cart');
ok(enabled.includes('Sends it to UNLOAD-A and brings tops &amp; bottoms'), 'enabled says where it goes');
ok(enabled.includes('data-action="/api/process-nodes/41/send-back"') && !enabled.includes(' disabled'), 'enabled acts on the route');

const disabled = card({ state: 'disabled', outside: 'P7-OUT', bin: 'CART-12', outbound: 'UNLOAD-A' }, 41);
ok(disabled.includes(' disabled'), 'disabled greys the button');

const waiting = card({ state: 'waiting', outside: 'P7-OUT', can_cancel: true,
    queue_reason: 'Waiting for tops & bottoms in SUPER-A' }, 41);
ok(waiting.includes('Waiting for tops & bottoms in SUPER-A'), "waiting shows the pull's own sentence");
ok(waiting.includes('data-action="/api/process-nodes/41/send-back/cancel"'), 'waiting offers CANCEL while it can act');
ok(!waiting.includes('/send-back"'), 'waiting offers no second SEND BACK');

const moving = card({ state: 'waiting', outside: 'P7-OUT', can_cancel: false }, 41);
ok(!moving.includes('/cancel'), 'no CANCEL when nothing unmoved is left');

// While the doors wait on Core (binsActable false) the Edge refuses SEND BACK
// (engine SendBack, BinsNotCurrent): an enabled one is drawn disabled with
// "Core has not answered" under it. A disabled one keeps its own reason, and a SEND
// BACK in progress keeps its CANCEL, which reads no bins. Changed: it was
// pressable and refused.
ok(said !== null && said[1] === 'Core has not answered', 'the board model ships CORE_NOT_ANSWERED');
const waits = card({ state: 'enabled', outside: 'P7-OUT', bin: 'CART-12', outbound: 'UNLOAD-A' }, 41, true);
ok(waits.includes(' disabled') && waits.includes('os-action-why">Core has not answered<'),
    'Core not answering: SEND BACK disabled, "Core has not answered" under it');
const blocked = card({ state: 'disabled', outside: 'P7-OUT', bin: 'CART-12', outbound: 'UNLOAD-A' }, 41, true);
ok(blocked.includes('A swap or another delivery') && !blocked.includes('Core has not answered'),
    'Core not answering, SEND BACK already disabled: its own reason');
const cancelling = card({ state: 'waiting', outside: 'P7-OUT', can_cancel: true }, 41, true);
ok(cancelling.includes('data-action="/api/process-nodes/41/send-back/cancel"') && !cancelling.includes(' disabled'),
    'Core not answering: CANCEL SEND BACK stays live');

console.log(passed + ' passed, ' + failed + ' failed');
process.exit(failed ? 1 : 0);
