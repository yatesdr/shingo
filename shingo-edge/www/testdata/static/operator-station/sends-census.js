// sends-census.js watches the taps of a station test that builds its own page
// (operator-safe-taps, operator-loader-station): every request that is not a
// GET must leave after a tap on a button marked data-sends, the mark that greys
// it while the Edge is away (operator-util.js setEdgeAway). It is not a test
// itself.
//   const census = require('./sends-census.js')();
//   census.tapped(btn)          // at each tap, before its handler runs
//   census.sent(method, url)    // at each request
//   census.fresh()              // a new page: a request a test makes itself is nobody's tap
//   census.unmarked()           // ["<label> -> <url>"], each once

'use strict';

module.exports = function sendsCensus() {
    let last = null;
    const unmarked = new Set();
    return {
        tapped(btn) { last = btn; },
        sent(method, url) {
            if (method === 'GET' || !last || last.dataset.sends) return;
            unmarked.add((last.textContent || last.dataset.action || last.id || last.tagName) + ' -> ' + url.replace(/\d+/g, 'N'));
        },
        fresh() { last = null; },
        unmarked() { return [...unmarked].sort(); },
    };
};
