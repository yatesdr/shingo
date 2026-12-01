// dom.js is the HTML escape and the DOM helpers Core and Edge share:
// escapeHtml and the h`` template, the el() builder, delegated actions, the
// one tab handler, and debounce (a timing helper with no better home). It
// imports nothing, and loading it only defines. h`` is for new HTML;
// escapeHtml is for the string-concatenation sites that predate it.
//
// escapeHtml is not esc.js's esc, and the two stay in two files: escapeHtml
// escapes `'` as &#39; and esc leaves it, each is held to its own outputs, and
// a merge would change one. esc.js is the station renderers' file with no
// imports; escapeHtml sits beside h, which runs every interpolation through it.

// ─── String / DOM safety ────────────────────────────────────────────────

// escapeHtml escapes s for text between tags and inside a quoted attribute,
// either quote; null, undefined and '' are ''. h`` runs every interpolation
// through it; prefer h`` in new code. This is its one definition in either
// server's pages.
// PIN: TestJSUnits (utils.escape.test.js), TestEscapeHtmlDefinedOnce (Core's www)
const HTML_ESCAPES = { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' };
export function escapeHtml(s) {
    if (s === null || s === undefined || s === '') return '';
    return String(s).replace(/[&<>"']/g, (c) => HTML_ESCAPES[c]);
}

// h is the tagged-template HTML builder. Static parts pass through;
// interpolations are escaped, arrays joined unescaped (for
// `${rows.map(r => h`...`)}`), null/undefined/false dropped, and pre-built
// safe HTML opts out as `${ { __html: true, value: precomputed } }`.
//
//   container.innerHTML = h`<div class="x">${name}</div>${rows.map(r => h`<p>${r}</p>`)}`;
export function h(strings, ...values) {
    let out = strings[0];
    for (let i = 0; i < values.length; i++) {
        const v = values[i];
        if (Array.isArray(v)) {
            out += v.join('');
        } else if (v === null || v === undefined || v === false) {
            // skip — lets `${cond && h`...`}` work
        } else if (typeof v === 'object' && v.__html === true) {
            out += v.value; // pre-built safe HTML opt-out
        } else {
            out += escapeHtml(String(v));
        }
        out += strings[i + 1];
    }
    return out;
}

// el is the DOM element builder: el(tag, props, children).
//   props: any HTML attribute name (lowercased), className, dataset
//          (object of data-* keys), style (object of CSS properties),
//          onclick / onchange / etc. (camelCased → addEventListener).
//   children: string, Node, array (recursively), or null/undefined/false (skipped).
export function el(tag, props, children) {
    const node = document.createElement(tag);
    if (props) {
        for (const key in props) {
            if (!Object.prototype.hasOwnProperty.call(props, key)) continue;
            const val = props[key];
            if (val === null || val === undefined || val === false) continue;
            if (key === 'className') {
                node.className = val;
            } else if (key === 'dataset') {
                for (const dk in val) node.dataset[dk] = val[dk];
            } else if (key === 'style' && typeof val === 'object') {
                for (const sk in val) node.style[sk] = val[sk];
            } else if (key.length > 2 && key.indexOf('on') === 0 && typeof val === 'function') {
                node.addEventListener(key.substring(2).toLowerCase(), val);
            } else {
                node.setAttribute(key, val);
            }
        }
    }
    if (children !== undefined && children !== null) {
        appendChildren(node, children);
    }
    return node;
}

function appendChildren(node, children) {
    const list = Array.isArray(children) ? children : [children];
    for (let i = 0; i < list.length; i++) {
        const c = list[i];
        if (c === null || c === undefined || c === false) continue;
        if (Array.isArray(c)) { appendChildren(node, c); continue; }
        node.appendChild(c instanceof Node ? c : document.createTextNode(String(c)));
    }
}

// ─── Event delegation ───────────────────────────────────────────────────

// delegateActions wires event listeners on `root` that dispatch to
// entries in `handlerMap` based on the event target's nearest
// `[data-action]` (or `[data-action-<event>]`) ancestor. The event is
// 'click' unless opts.event names another or opts.events lists several:
//
//   click     → data-action
//   change    → data-action-change
//   input     → data-action-input
//   blur      → data-action-blur     (listened to as focusout, which bubbles)
//   keydown   → data-action-keydown
//   submit    → data-action-submit
//
// data-action="verb:a:b" calls handlerMap.verb(a, b, matchedElement, event)
// with `this` the matched element. Calls on one root and event bind one
// listener (a dataset sentinel), so a listener on document.body serves the
// subtrees htmx swaps in.
// PIN: TestJSUnits (utils.delegateactions.test.js)
export function delegateActions(root, handlerMap, opts) {
    opts = opts || {};
    if (Array.isArray(opts.events)) {
        opts.events.forEach((ev) => {
            delegateActions(root, handlerMap, { event: ev, sentinel: opts.sentinel });
        });
        return;
    }
    const event = opts.event || 'click';
    const attrName = event === 'click'
        ? 'data-action'
        : 'data-action-' + event;
    const datasetKey = event === 'click'
        ? 'action'
        : 'action' + event.charAt(0).toUpperCase() + event.slice(1);
    const sentinel = opts.sentinel
        || 'delegated' + (event === 'click' ? '' : '_' + event);

    // One map per (root, sentinel), merged across calls: sibling modules on
    // document.body each register their own verbs, and the listener the
    // first call binds serves them all.
    // PIN: TestJSUnits (utils.delegateactions.test.js, "two calls on one root: the second map's verbs fire too")
    const mapKey = '__delegateActionsMap_' + sentinel;
    let mergedMap = root[mapKey];
    if (!mergedMap) {
        mergedMap = {};
        root[mapKey] = mergedMap;
    }
    Object.assign(mergedMap, handlerMap);

    if (root.dataset && root.dataset[sentinel] === '1') return;
    if (root.dataset) root.dataset[sentinel] = '1';

    // blur doesn't bubble; focusout does and reaches the same elements.
    const domEvent = event === 'blur' ? 'focusout' : event;

    root.addEventListener(domEvent, (evt) => {
        const target = evt.target;
        if (!target || !target.closest) return;
        const el = target.closest('[' + attrName + ']');
        if (!el || !root.contains(el)) return;
        const action = el.dataset[datasetKey];
        if (!action) return;

        // Click-only conventions:
        //   data-skip-on-checkbox="1" — row-level click that should
        //     ignore clicks originating inside a checkbox cell so the
        //     checkbox's own change handler can run cleanly.
        if (event === 'click' && el.dataset.skipOnCheckbox === '1' &&
            target.closest('input[type=checkbox]')) {
            return;
        }

        // verb:arg1:arg2 passes its args ahead of the element and event; a
        // bare verb passes none.
        const parts = String(action).split(':');
        const verb = parts[0];

        // Built-in stopPropagation verb — exists so a child cell with
        // its own action doesn't trigger a parent row handler.
        if (verb === 'stopPropagation') {
            evt.stopPropagation();
            return;
        }

        // data-prevent-default="1" — flips preventDefault before
        // dispatch. Used for <a href="#"> click handlers that
        // shouldn't navigate, and form submits handled by a page
        // script via fetch().
        if (el.dataset.preventDefault === '1') {
            evt.preventDefault();
        }

        const fn = mergedMap[verb];
        if (typeof fn !== 'function') return;
        const args = parts.slice(1);
        args.push(el, evt);
        try {
            fn.apply(el, args);
        } catch (err) {
            console.error('action handler', event, verb, err);
        }
    });
}

// switchTab is the one tab handler (docs/ui-style-guide/22-tabs.md). Bound as
// a delegated action, data-action="switchTab:<key>" on a .tab inside a .tabs
// bar: it marks the bar's tab whose data-tab is key active, and shows the
// .tab-panel sibling of the bar whose id is "tab-<key>", hiding the others. A
// page that loads a panel on first view wraps it rather than copying it:
//     switchTab: (key, el) => { switchTab(key, el); if (key === 'fleet') loadFleet(); }
// Returns key.
export function switchTab(key, el) {
    const bar = el && el.closest ? el.closest('.tabs') : null;
    if (!bar) return key;
    bar.querySelectorAll('.tab').forEach((t) => t.classList.toggle('active', t.dataset.tab === key));
    const kids = bar.parentNode ? bar.parentNode.children : [];
    for (let i = 0; i < kids.length; i++) {
        if (kids[i].classList.contains('tab-panel')) kids[i].classList.toggle('active', kids[i].id === 'tab-' + key);
    }
    return key;
}

// debounce returns fn delayed until ms after the last call.
export function debounce(fn, ms) {
    let timer;
    return function(...args) {
        clearTimeout(timer);
        timer = setTimeout(() => fn.apply(this, args), ms);
    };
}
