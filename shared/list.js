// list.js is lists on a page, shared by Core and Edge: click-to-sort tables
// (installTableSort), keyed reconciling for lists a live stream updates
// (reconcileList), and the small store behind a filter bar (createStore). It
// imports nothing, and loading it only defines.

// ─── Table sort ─────────────────────────────────────────────────────────

// installTableSort(root) wires click-to-sort onto any <table data-sortable>
// under root (default: document). One column at a time, client-side, not
// kept: the first click on a header sorts ascending, a repeat toggles. A cell
// sorts by its data-sort-value (for a time whose text is localized), else its
// trimmed text, through Intl.Collator with numeric: true, so "Order #2" comes
// before "Order #10" with no per-column type.
//
//   <table data-sortable>                      — opt in for the table
//     <thead>
//       <tr><th data-sort>Col</th>             — sortable column
//           <th>Actions</th></tr>               — not sortable (no data-sort)
//     </thead>
//     <tbody>
//       <tr><td>foo</td><td>…</td></tr>
//       <tr data-no-sort>…</tr>                 — kept at the bottom (a
//                                                 "no rows" placeholder)
//     </tbody>
//   </table>
// PIN: TestJSUnits (utils.tablesort.test.js)
export function installTableSort(root) {
    root = root || document;
    const tables = root.querySelectorAll('table[data-sortable]');
    for (const table of tables) wireSortableTable(table);
}

function wireSortableTable(table) {
    if (table.__tableSortInstalled) return;
    table.__tableSortInstalled = true;

    const headers = Array.from(table.querySelectorAll('thead th[data-sort]'));
    let activeIdx = -1;
    let activeDir = 'asc';

    for (const th of headers) {
        th.style.cursor = 'pointer';
        th.style.userSelect = 'none';
        // Reserve space for the indicator so the header doesn't jump
        // width when it activates. The space is non-breaking: a plain one
        // let a narrow column wrap the empty indicator onto a second line,
        // and that two-line header sat higher than its neighbours.
        if (!th.querySelector('.sort-indicator')) {
            th.appendChild(document.createTextNode(' '));
            const span = document.createElement('span');
            span.className = 'sort-indicator';
            span.setAttribute('aria-hidden', 'true');
            th.appendChild(span);
        }
        th.addEventListener('click', () => {
            const idx = Array.prototype.indexOf.call(th.parentNode.children, th);
            if (idx === activeIdx) {
                activeDir = activeDir === 'asc' ? 'desc' : 'asc';
            } else {
                activeIdx = idx;
                activeDir = 'asc';
            }
            for (const h of headers) {
                const ind = h.querySelector('.sort-indicator');
                if (ind) ind.textContent = '';
            }
            const ai = th.querySelector('.sort-indicator');
            if (ai) ai.textContent = activeDir === 'asc' ? '▲' : '▼';
            sortTbodyRows(table, idx, activeDir);
        });
    }
}

function sortTbodyRows(table, columnIndex, dir) {
    const tbody = table.querySelector('tbody');
    if (!tbody) return;
    const all = Array.from(tbody.children).filter(n => n.tagName === 'TR');
    const sortable = [];
    const fixed = [];
    for (const r of all) {
        if (r.hasAttribute('data-no-sort')) fixed.push(r);
        else sortable.push(r);
    }
    const collator = new Intl.Collator(undefined, { numeric: true, sensitivity: 'base' });
    const sign = dir === 'desc' ? -1 : 1;
    sortable.sort((a, b) => sign * collator.compare(
        cellSortValue(a, columnIndex),
        cellSortValue(b, columnIndex)
    ));
    for (const r of sortable) tbody.appendChild(r);
    for (const r of fixed) tbody.appendChild(r);
}

function cellSortValue(row, columnIndex) {
    const td = row.children[columnIndex];
    if (!td) return '';
    if (td.hasAttribute('data-sort-value')) return td.getAttribute('data-sort-value');
    return (td.textContent || '').trim();
}

// ─── Live lists ─────────────────────────────────────────────────────────

// reconcileList is keyed create-or-update-or-remove for the lists a live
// stream updates. Every direct child of container is a managed item, so give
// it a container of its own. For each item in order it updates the node under
// the item's key, or creates one, and moves the nodes into the items' order;
// a node whose key is gone is passed to destroy first (to free a chart, an
// interval, an onSSE unsubscribe) and removed. nodeKey, optional, lets the
// first reconcile adopt server-rendered children in place (no flash).
//
//   reconcileList(grid, robots, {
//     key:     r => r.vehicle_id,
//     create:  r => createRobotTile(r),
//     update:  (node, r) => updateRobotTile(node, r),
//     destroy: node => { if (node.__chart) node.__chart.destroy(); },
//     nodeKey: node => node.dataset.name,   // optional: adopt server DOM
//   });
// PIN: TestJSUnits (utils.dashboard.test.js, the reconcileList cases)
export function reconcileList(container, items, opts) {
    if (!container || !opts) return;
    const key = opts.key;
    const create = opts.create;
    const update = opts.update;
    const destroy = opts.destroy;
    let map = container.__reconcileMap;
    if (!map) {
        map = new Map();
        container.__reconcileMap = map;
        if (typeof opts.nodeKey === 'function') {
            const kids = Array.prototype.slice.call(container.children);
            for (let i = 0; i < kids.length; i++) {
                const k = opts.nodeKey(kids[i]);
                if (k !== null && k !== undefined) map.set(String(k), kids[i]);
            }
        }
    }
    const seen = new Set();
    let prev = null;
    const list = items || [];
    for (let i = 0; i < list.length; i++) {
        const item = list[i];
        const k = String(key(item));
        if (seen.has(k)) continue; // defensive de-dupe on duplicate keys
        seen.add(k);
        let node = map.get(k);
        if (!node) {
            node = create(item, k);
            if (!node) continue;
            map.set(k, node);
        } else if (update) {
            update(node, item, k);
        }
        const ref = prev ? prev.nextSibling : container.firstChild;
        if (node !== ref) container.insertBefore(node, ref);
        prev = node;
    }
    map.forEach((node, k) => {
        if (seen.has(k)) return;
        map.delete(k);
        if (destroy) {
            try { destroy(node, k); } catch (e) { console.error('reconcileList destroy', e); }
        }
        if (node.parentNode) node.parentNode.removeChild(node);
    });
}

// createStore is a minimal observable, the store behind a page's filter bar.
//
//   const store = createStore({ range: 'today', station: '', robot: '' });
//   const off = store.subscribe(s => rerender(s));   // returns unsubscribe
//   store.set({ station: 'STN-A' });                 // shallow-merge + notify
//   store.get();                                     // current snapshot
//
// set() shallow-merges the patch and notifies every subscriber with the new
// state. A section should call subscribe's unsubscribe on teardown or
// re-render, or the subscriber set grows with every filter change; wrap a
// subscriber that refetches in debounce(), so one toggle is one request.
export function createStore(initial) {
    let state = Object.assign({}, initial || {});
    const subs = new Set();
    return {
        get() { return state; },
        set(patch) {
            state = Object.assign({}, state, patch);
            const snapshot = state;
            Array.prototype.forEach.call(Array.from(subs), (fn) => {
                try { fn(snapshot); } catch (e) { console.error('store subscriber', e); }
            });
        },
        subscribe(fn) {
            subs.add(fn);
            return () => { subs.delete(fn); };
        },
    };
}
