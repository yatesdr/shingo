// operator-modal-clear-running.test.js, a case of TestJSUnits: the node
// modal's header status line (renderModal, operator-modal.js) while a loader
// home's clear runs. Core authors the clear: the Edge writes no runtime order
// pointer (engine/operator_home_clear.go), and the board draws the clear's
// moves from the order rows Core pushes onto the tile (entry.orders), so the
// header reads those live orders as well as the pointer (isReplenishing). The
// real renderModal runs in a vm, its collaborators stubbed as the other
// operator-modal tests stub them.
//
// Scar: the header read only the pointer and said "No active orders" over a
// queue that listed the clear's move driving off the home.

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
    // The home's runtime carries no order pointer while Core's clear runs.
    isReplenishing: () => false,
    getView: () => ({ process: { id: 1 } }),
    handleModalAction: () => {},
    REFUSE_LABEL: 'NO PARTS AVAILABLE',
    UNDO_LABEL: 'UNDO',
});

// status is the header's status line, as rendered.
function status(orders) {
    ctx.renderModal({
        node: { id: 7, name: 'DLH_1', core_node_name: 'DLH_1' },
        loader: { role: 'produce', layout: 'dedicated_positions', parts: [{ code: 'PART-A1' }] },
        bin_state: { occupied: true, payload_code: 'PART-A1', bin_label: 'KD-7', stocked: false },
        runtime: {},
        orders: orders,
    });
    const m = content.innerHTML.match(/<div class="modal-status">(?:<span[^>]*>)?([^<]*)/);
    return m ? m[1] : '(no status line)';
}

// The clear's move of the emptied carrier off the home, driving.
const clearMove = { id: 41, status: 'in_transit', order_type: 'move', payload_code: '', source_node: 'DLH_1', delivery_node: 'DLB_2' };

(function () {
    const got = status([clearMove]);
    eq(got, 'Robot on its way', 'a clear running at the home: the header says what its robot does, not "No active orders"');
})();

(function () {
    eq(status([]), 'No active orders', 'nothing running at the home: "No active orders"');
})();

(function () {
    eq(status([Object.assign({}, clearMove, { status: 'confirmed' })]), 'No active orders',
        'the clear finished: "No active orders"');
})();

console.log('operator-modal clear running: ' + passed + ' passed, ' + failed + ' failed');
process.exit(failed === 0 ? 0 : 1);


