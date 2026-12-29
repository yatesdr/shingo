// Unit tests for bins-lineside.js, the Bins page's Lineside Buckets: a row per
// pile, an active pile untouched 30 days marked stale, a stranded pile read as
// a count anomaly, and the line when there is none. Run under plain Node by
// TestJSUnits (jsunits_test.go). Exit 0 on pass, 1 on any assertion failure.
//
// The renderer is lifted out of the module by name and run in a vm, with the
// count's arithmetic lent by lend-count.js.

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

console.log('the lineside piles on the Bins page');
{
    const rows = liftFrom('bins-lineside.js', 'function', 'bucketRowsHtml');
    const age = liftFrom('bins-lineside.js', 'function', 'bucketAgeMs');
    const numFn = liftFrom('bins-lineside.js', 'function', 'num');
    const pileFn = liftFrom('bins-lineside.js', 'function', 'pileText');
    if (!rows || !age || !numFn || !pileFn) {
        check('bins-lineside.js defines bucketRowsHtml, bucketAgeMs, num and pileText', false);
    } else {
        const now = Date.parse('2026-10-29T12:00:00Z');
        const bctx = { escapeHtml: esc, timeAgo: () => 'ago', formatTime: (t) => 'T(' + t + ')', serverNow: () => now,
            STALE_WARN_MS: 7 * 24 * 3600 * 1000, STALE_BAD_MS: 30 * 24 * 3600 * 1000 };
        vm.createContext(bctx);
        require('./lend-count.js')(bctx);
        vm.runInContext([numFn, age, pileFn, rows].join('\n'), bctx);
        const html = vm.runInContext('bucketRowsHtml(' + JSON.stringify([
            { node_name: 'ALN_001', payload_code: 'P-A', state: 'active', qty: 12, updated_at: '2026-10-29T11:00:00Z' },
            { node_name: 'ALN_002', payload_code: 'P-B', state: 'active', qty: 3, updated_at: '2026-09-01T00:00:00Z' },
            { node_name: 'ALN_003', payload_code: 'P-C', state: 'stranded', qty: 1, updated_at: '2026-08-01T00:00:00Z' },
        ]) + ')', bctx);
        check('buckets: one row per pile, the node not the station', (html.match(/<tr/g) || []).length === 3
            && html.includes('ALN_001') && html.includes('>12<'), html);
        check('buckets: an active pile untouched 30 days is stale; a stranded one is a count anomaly, never stale',
            html.includes('row-stale') && (html.match(/row-stale/g) || []).length === 1 && html.includes('count anomaly at cutover'), html);
        check('buckets: none says so', vm.runInContext('bucketRowsHtml([])', bctx).includes('No lineside buckets'));
    }
}

console.log('bins lineside: ' + (failures ? failures + ' failed' : 'all passed'));
process.exit(failures ? 1 : 0);
