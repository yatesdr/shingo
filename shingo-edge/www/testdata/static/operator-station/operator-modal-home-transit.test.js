// operator-modal-home-transit.test.js, a case of TestJSUnits: the per-payload
// label renderModal (operator-modal.js) prints in a loader's demand queue
// while a consume node's own empty-out (U2) leaves. The U2 names no part
// (the engine's createUnloaderEmptyOut), so the modal counts it by
// source_node (isOwnEmptyOut, shared with cardModel), and only when the node
// has exactly one row: with several, lighting every row would be a false IN
// TRANSIT. A produce home receiving a blank L1, and a blank move arriving
// from elsewhere, do not move. The real renderModal runs in a vm, its
// loader-path collaborators stubbed.

'use strict';

let passed = 0, failed = 0;
function eq(got, want, label) {
    if (got === want) { passed++; return; }
    failed++;
    console.error('FAIL: ' + label + '\n   got:  ' + JSON.stringify(got) + '\n   want: ' + JSON.stringify(want));
}

const content = { innerHTML: '', querySelectorAll: () => [] };
const ctx = require('./lend-card.js')({
    console, JSON, Number, Array, Math, Date,
    nodeModalContent: content,
    isReplenishing: () => false,
    getView: () => ({ process: { id: 1 } }),
    handleModalAction: () => {},
    REFUSE_LABEL: 'NO PARTS AVAILABLE',
    UNDO_LABEL: 'UNDO',
});

// labelFor returns the status word the demand queue printed for one payload row.
function labelFor(html, code) {
    const re = new RegExp('>' + code + '</span></div><div style="font-size:12px;color:[^"]*">([^<]*)</div>');
    const m = html.match(re);
    return m ? m[1] : '(no row for ' + code + ')';
}

function render(role, coreNode, allowed, orders) {
    ctx.renderModal({
        node: { id: 7, name: coreNode, core_node_name: coreNode },
        loader: { role: role, layout: 'dedicated_positions', parts: allowed.map(c => ({ code: c })) },
        bin_state: null,
        orders: orders,
    });
    return content.innerHTML;
}

// A U2 still tagged with the part, as an older Edge filed it.
(function () {
    const html = render('consume', 'UNL-H1', ['ASSY'], [
        { id: 1, status: 'in_transit', order_type: 'move', payload_code: 'ASSY', source_node: 'UNL-H1', delivery_node: 'EMPTIES' },
    ]);
    eq(labelFor(html, 'ASSY'), 'IN TRANSIT', 'U2 tagged with the part: row is IN TRANSIT');
})();

// The blank U2 at a one-row node lights that row.
(function () {
    const html = render('consume', 'UNL-H1', ['ASSY'], [
        { id: 1, status: 'in_transit', order_type: 'move', payload_code: '', source_node: 'UNL-H1', delivery_node: 'EMPTIES' },
    ]);
    eq(labelFor(html, 'ASSY'), 'IN TRANSIT', 'blank U2, one row: IN TRANSIT');
})();

// The blank U2 at a node with SEVERAL rows lights none of them.
(function () {
    const html = render('consume', 'UNL-W1', ['ASSY', 'BRKT'], [
        { id: 1, status: 'in_transit', order_type: 'move', payload_code: '', source_node: 'UNL-W1', delivery_node: 'EMPTIES' },
    ]);
    eq(labelFor(html, 'ASSY'), 'no demand', 'blank U2, two rows: ASSY not lit');
    eq(labelFor(html, 'BRKT'), 'no demand', 'blank U2, two rows: BRKT not lit');
})();

// MUST STAY: a blank L1 arriving at a produce home is not this node's move out.
(function () {
    const html = render('produce', 'LDR-H1', ['BRKT'], [
        { id: 1, status: 'in_transit', order_type: 'retrieve', retrieve_empty: true, payload_code: '', source_node: 'EMPTY-MKT', delivery_node: 'LDR-H1' },
    ]);
    eq(labelFor(html, 'BRKT'), 'no demand', 'blank L1 to a produce home: no demand');
})();

// MUST STAY: a blank move arriving at a consume node from elsewhere lights no row.
(function () {
    const html = render('consume', 'UNL-H1', ['ASSY'], [
        { id: 1, status: 'in_transit', order_type: 'move', payload_code: '', source_node: 'STAGE-A', delivery_node: 'UNL-H1' },
    ]);
    eq(labelFor(html, 'ASSY'), 'no demand', 'blank move arriving at a consume node: no demand');
})();

console.log('operator-modal home transit: ' + passed + ' passed, ' + failed + ' failed');
process.exit(failed === 0 ? 0 : 1);
