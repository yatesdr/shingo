// Unit tests for nodes-kanban.js, the Nodes page's kanban: the keeper's levels
// row by row, the note naming what the picture could not read, the carrier
// family table, and the Sources list's order and add row. Run under plain Node
// by TestJSUnits (jsunits_test.go). Exit 0 on pass, 1 on any assertion failure.
//
// The renderers are lifted out of the module by name and run in a vm, because
// the module's top level wires the page on load.

'use strict';

const fs = require('fs');
const path = require('path');
const vm = require('vm');

// The page code under test. This file lives in www/testdata, outside the
// embedded static tree, so no binary carries or serves it
// (TestStaticTree_HoldsNoTestJS); the code it reads stays in www/static.
const SRC_DIR = path.join(__dirname, '..', '..', '..', 'static', 'pages');

let failures = 0;
function check(name, cond, detail) {
    if (cond) {
        console.log('  ok  ' + name);
    } else {
        failures++;
        console.log('  FAIL ' + name + (detail ? ' — ' + detail : ''));
    }
}

// liftFrom returns the source of one top-level declaration of a page module,
// by its keyword and name, brace-matched.
const liftFrom = (file, kind, name) => {
    const text = fs.readFileSync(path.join(SRC_DIR, file), 'utf8');
    const at = text.search(new RegExp('^' + kind + '\\s+' + name + '\\b', 'm'));
    if (at < 0) return null;
    for (let i = text.indexOf('{', at), depth = 0; i < text.length; i++) {
        if (text[i] === '{') depth++;
        else if (text[i] === '}' && --depth === 0) return text.slice(at, i + 1);
    }
    return null;
};
const esc = (s) => String(s == null ? '' : s).replace(/&/g, '&amp;').replace(/</g, '&lt;')
    .replace(/>/g, '&gt;').replace(/"/g, '&quot;');

console.log('the kanban on the Nodes page');
{
    // The keeper's levels, on the Nodes page's kanban.
    const keeper = liftFrom('nodes-kanban.js', 'export function', 'keeperRowHtml');
    if (!keeper) {
        check('nodes-kanban.js defines keeperRowHtml', false);
    } else {
        const kctx = { escapeHtml: esc };
        vm.createContext(kctx);
        vm.runInContext(keeper.replace(/^export /, ''), kctx);
        const short = vm.runInContext('keeperRowHtml(' + JSON.stringify({ group_node: 'SYN_PRESS_EMPTIES', bin_type_code: 'STANDARD',
            want: 4, resident: 1, asked: 1, coming: 0, gap: 2, oldest_ask_cause: 'no_source', oldest_ask_reason: 'Waiting for an empty',
            oldest_ask_age: '12m' }) + ')', kctx);
        check('keeper: the level printed term by term, short marked', short.includes('>4<') && short.includes('>1<')
            && short.includes('kanban-short') && short.includes('>2<') && short.includes('Waiting for an empty &middot; 12m'), short);
        const covered = vm.runInContext('keeperRowHtml(' + JSON.stringify({ bin_type_code: 'STANDARD', want: 4, resident: 4, gap: 0 }) + ')', kctx);
        check('keeper: a covered level is a quiet 0 and a dash', !covered.includes('kanban-short') && covered.includes('&mdash;'), covered);
        const driven = vm.runInContext('keeperRowHtml(' + JSON.stringify({ bin_type_code: 'SMALL', want: 5, base: 1,
            running_processes: ['PRESS-6', 'WELD-2'], resident: 1, gap: 4, held_by: 'no empty SMALL at any source' }) + ')', kctx);
        check('keeper: the want beside its base and the processes driving it', driven.includes('>5<') && driven.includes('>1<')
            && driven.includes('PRESS-6, WELD-2'), driven);
        check('keeper: why nothing was asked stands beside the gap', driven.indexOf('kanban-short') < driven.indexOf('no empty SMALL at any source')
            && !driven.includes('&mdash;'), driven);
        const both = vm.runInContext('keeperRowHtml(' + JSON.stringify({ bin_type_code: 'SMALL', want: 5, gap: 2, held_by: 'no free slot',
            oldest_ask_cause: 'c', oldest_ask_reason: 'Waiting for an empty', oldest_ask_age: '12m' }) + ')', kctx);
        check('keeper: a parked ask and a held reason both show', both.includes('Waiting for an empty') && both.includes('no free slot'), both);
        const above = vm.runInContext('keeperRowHtml(' + JSON.stringify({ bin_type_code: 'SMALL', want: 1, resident: 3, gap: -2, running_processes: ['PRESS-6'],
            held_by: 'no free slot', surplus_cause: 'above its want, and no source of K has room for it' }) + ')', kctx);
        check('keeper: why a surplus waits stands beside why nothing was asked', above.includes('no free slot<')
            && above.includes('no source of K has room for it') && !above.includes('&mdash;'), above);
        const note = liftFrom('nodes-kanban.js', 'export function', 'keeperNoteHtml');
        if (!note) {
            check('nodes-kanban.js defines keeperNoteHtml', false);
        } else {
            vm.runInContext(note.replace(/^export /, ''), kctx);
            const over = vm.runInContext('keeperNoteHtml(' + JSON.stringify([{ nothing_processes: ['PRESS-6'], fallback_processes: ['WELD-2'] }]) + ')', kctx);
            check('keeper: the processes the picture could not read are named', over.includes('PRESS-6 runs a part') && over.includes('WELD-2 is changing over'), over);
            const quiet = vm.runInContext('keeperNoteHtml(' + JSON.stringify([{ want: 3 }]) + ')', kctx);
            check('keeper: a kanban with nothing to say says nothing', quiet === '', quiet);
            const merge = liftFrom('nodes-kanban.js', 'export function', 'mergeFamilies');
            const fRow = liftFrom('nodes-kanban.js', 'export function', 'familyRowHtml');
            const fNote = liftFrom('nodes-kanban.js', 'export function', 'familyNoteHtml');
            if (!merge || !fRow || !fNote) {
                check('nodes-kanban.js defines the family table', false);
            } else {
                [merge, fRow, fNote].forEach(function (src) { vm.runInContext(src.replace(/^export /, ''), kctx); });
                const said = JSON.stringify({ family_id: 1, family: '45x48', pool: 10, minimum: 10, room: 8, cannot_cover: 2, dips: 4, pool_declared: true });
                const tick = JSON.stringify({ family_id: 1, family: '45x48', found: 9, slot: 5, line: 3, window: 0, flight: 1, floaters: 2, lost: 1 });
                const row = vm.runInContext('familyRowHtml(mergeFamilies([' + said + '], [' + tick + '])[0], false)', kctx);
                check('family: pool, minimum, found by place, room and floaters in that order',
                    /45x48.*>10<.*>10<.*>9<.*>5<.*>3<.*>0<.*>1<.*>8<.*>2</.test(row), row);
                check('family: found under the pool is marked', row.includes('kanban-short'), row);
                const words = vm.runInContext('familyNoteHtml(mergeFamilies([' + said + '], [' + tick + ']))', kctx);
                check('family: the lost, the uncovered and the dip are in words', words.includes('1 of 45x48 left the loop')
                    && words.includes('2 of 45x48 cannot be covered: 10 carts on 8 slots') && words.includes('running level dips by 4 during unloads'), words);
                const stranger = vm.runInContext('familyNoteHtml(mergeFamilies([], [' + JSON.stringify({ family_id: 2, family: 'CART-32', found: 1, strangers: ['KB-C7 stands at PKB_007'] }) + ']))', kctx);
                check('family: a cart past the pool is named where it stands', stranger.includes('KB-C7 stands at PKB_007'), stranger);
            }
        }
    }
    // The kanban's Sources list on the same module: ordered, one group at a time.
    const srcRows = liftFrom('nodes-kanban.js', 'function', 'sourceRowsHtml');
    const moveIn = liftFrom('nodes-kanban.js', 'function', 'moveInList');
    if (!srcRows || !moveIn) {
        check('nodes-kanban.js defines sourceRowsHtml and moveInList', false);
    } else {
        const sctx = { escapeHtml: esc };
        vm.createContext(sctx);
        vm.runInContext(srcRows + '\n' + moveIn, sctx);
        const list = [{ id: 1, name: 'Z45' }, { id: 2, name: 'Z32' }];
        const groups = list.concat([{ id: 3, name: 'SM' }]);
        const html = vm.runInContext('sourceRowsHtml(' + JSON.stringify(list) + ',' + JSON.stringify(groups) + ')', sctx);
        check('sources: in order, numbered from 1', html.indexOf('1.') < html.indexOf('Z45') && html.indexOf('Z45') < html.indexOf('2.')
            && html.indexOf('2.') < html.indexOf('Z32'), html);
        check('sources: the first has no up, the last has no down', /data-index="0" data-delta="-1" disabled/.test(html)
            && /data-index="1" data-delta="1" disabled/.test(html) && !/data-index="0" data-delta="1" disabled/.test(html), html);
        // What the add row offers is the shared node picker's (a listed group
        // greyed "already a source": core-pickers/kanban-page.txt); the row is
        // here while a group is left to add, and gone when none is.
        const full = vm.runInContext('sourceRowsHtml(' + JSON.stringify(groups) + ',' + JSON.stringify(groups) + ')', sctx);
        check('sources: the add row is there while a group is left to add', html.includes('id="nf-kanban-add-source"')
            && !full.includes('nf-kanban-add-source'), html);
        check('sources: one group at a time, nothing selects several', !/multiple|select.?all/i.test(html), html);
        const empty = vm.runInContext('sourceRowsHtml([],' + JSON.stringify(groups) + ')', sctx);
        check('sources: none says the keeper searches the plant', empty.includes('searches the plant'), empty);
        const moved = (from, delta) => JSON.stringify(vm.runInContext(
            'moveInList(' + JSON.stringify(list) + ',' + from + ',' + delta + ').map(function (s) { return s.name; })', sctx));
        check('sources: down moves it later', moved(0, 1) === '["Z32","Z45"]', moved(0, 1));
        check('sources: up past the top stays', moved(0, -1) === '["Z45","Z32"]', moved(0, -1));
        check('sources: down past the bottom stays', moved(1, 1) === '["Z45","Z32"]', moved(1, 1));
    }
    const moduleSrc = fs.readFileSync(path.join(SRC_DIR, 'nodes-kanban.js'), 'utf8');
    check('modal: the enabled toggle is gone', !moduleSrc.includes('nf-kanban-enabled'));
}

console.log('nodes kanban: ' + (failures ? failures + ' failed' : 'all passed'));
process.exit(failures ? 1 : 0);
