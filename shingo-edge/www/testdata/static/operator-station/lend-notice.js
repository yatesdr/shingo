// lend-notice.js lends the notice (shared/notice.js), real, to a station test
// that builds its vm context by hand: the toasts and banners the station
// shows, drawn by the code the kiosk runs. It is not a test itself.
//   require('./lend-notice.js')(ctx);             // ctx: the station's vm context
//   require('./lend-notice.js')(ctx, { timers }); // the lifetimes on other timers
// dom.js, clock.js and notice.js run in a context of their own that shares
// only the page (document, timers, window), as the station's operator-util.js
// exports an el of its own; the station's scope gets notice.js's exports. A
// fake element is given isConnected, which notice.js asks of its region to
// make it again once a test empties the body.

'use strict';

const fs = require('fs');
const path = require('path');
const vm = require('vm');

const SHARED = path.join(__dirname, '..', '..', '..', '..', '..', 'shared');

// load runs one shared module in into: imports dropped (into holds the names
// they bind), exports published on into.
function load(into, name) {
    let src = fs.readFileSync(path.join(SHARED, name), 'utf8');
    src = src.replace(/^import\s[\s\S]*?from\s+['"][^'"]+['"];?[ \t]*$/gm, '');
    const exported = [];
    src = src.replace(/^export\s+(async\s+function|function|const|let)\s+(\w+)/gm, function (_, kw, n) {
        exported.push(n);
        return kw + ' ' + n;
    });
    const wrapped = '(function () {\n' + src + '\nreturn {' + exported.map(n => n + ': ' + n).join(', ') + '};\n})()';
    const out = vm.runInContext(wrapped, into, { filename: name });
    Object.assign(into, out);
    return out;
}

module.exports = function lendNotice(ctx, opts) {
    const timers = (opts && opts.timers) || ctx;
    const doc = ctx.document;
    const Element = doc.createElement('div').constructor;
    if (!('isConnected' in Element.prototype)) {
        Object.defineProperty(Element.prototype, 'isConnected', {
            get() {
                for (let n = this; n; n = n.parentNode) {
                    if (n === doc.body) return true;
                    if (n.parentNode && n.parentNode.children.indexOf(n) < 0) return false;
                }
                return false;
            },
        });
    }
    const own = vm.createContext({
        console, JSON, Math, Number, Array, Object, String, Promise, Error, RegExp, Map, Set, WeakMap, Intl,
        Date: ctx.Date || Date,
        document: doc,
        window: ctx.window || {},
        // The page's timers, read at each call (a test that swaps its clock
        // still runs the toasts' lifetimes on it), or opts.timers.
        setTimeout: function (fn, ms) { return timers.setTimeout(fn, ms); },
        clearTimeout: function (id) { return timers.clearTimeout(id); },
        Node: Element,
    });
    load(own, 'dom.js');
    load(own, 'clock.js');
    const notice = load(own, 'notice.js');
    Object.assign(ctx, notice);
    return notice;
};
