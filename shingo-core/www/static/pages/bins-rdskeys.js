// bins-rdskeys.js — the RDS keys adapter over the picker's shell
// (docs/ui-style-guide/34-picker.md), for the Lift and Wait fields of each
// family tab's key strip (bins-keystrip.js mounts it on Change). One pick each.
// The server hands each field whole (bins_family_keys.go keyField, in the
// host's data-field): its form name, its first view's label and operations,
// and its rows: the default first (value '', the key it sends), a saved key
// the scene copy no longer lists ("not in RDS"), then every listed key with
// RDS's operation as its note. Two views, the field's own first, then All: a
// view keeps a key by its operation, not its name (seerrds.BinTaskForAction,
// read by the server); a key with no operation is under All alone.
// PIN: TestJSUnits/bins.rdskeys.test.js

import { mountPicker } from '/static/shared/node-picker.js';

// rdsKeyRows is the shell's rows for one field: each option as a row, its note
// the operation (or "not in RDS"), searchable by its operations too.
export function rdsKeyRows(field) {
    const options = (field && Array.isArray(field.options)) ? field.options : [];
    return options.map((o) => {
        const ops = Array.isArray(o.ops) ? o.ops.map(String) : [];
        const row = { value: String(o.value || ''), label: String(o.label || o.value || ''), ops, pinned: !!o.pinned };
        if (o.note) row.note = String(o.note);
        if (ops.length) row.search = ops.join(' ');
        return row;
    });
}

// rdsKeyViews is the field's two views: its own (kept by operation) and All.
export function rdsKeyViews(field) {
    const keepOps = new Set(((field && field.viewOps) || []).map(String));
    return [
        { key: 'kind', label: (field && field.view) || 'Keys',
            keep: (row) => !!row.pinned || (row.ops || []).some((op) => keepOps.has(op)) },
        { key: 'all', label: 'All', keep: () => true },
    ];
}

// rdsKeySelected is the field's saved value: '' for the default.
export function rdsKeySelected(field) {
    const options = (field && Array.isArray(field.options)) ? field.options : [];
    const saved = options.find((o) => o.selected);
    return saved ? [String(saved.value || '')] : [''];
}

// rdsKeyPicker draws one field's picker into host, opening on its first view.
// The key strip (bins-keystrip.js) mounts it when Change is pressed and owns the
// field's value: opts are the shell's own (selected, the value to open on;
// chips: false, as the strip shows the value; onChange, the pick). label names
// the box for a screen reader.
export function rdsKeyPicker(host, field, label, opts) {
    const rows = rdsKeyRows(field);
    const picker = mountPicker(host, null, () => rows, Object.assign({
        selected: rdsKeySelected(field),
        views: rdsKeyViews(field),
        placeholder: 'Search the RDS keys',
        empty: (q) => (q ? 'No key is called that' : 'No keys'),
    }, opts));
    if (label) picker.input.setAttribute('aria-label', label);
    return picker;
}
