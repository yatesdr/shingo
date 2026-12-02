// esc.js is the HTML escape the station's renderers use for markup built by
// string concatenation, as text or inside a double-quoted attribute, where a
// quote left alone would close the attribute:
//
//     '<button data-val="' + esc(name) + '">'
//
// It imports nothing and touches no DOM, so it runs in a browser, under node
// and inside the vm sandbox the render tests use, and a renderer that escapes
// a string pulls in nothing else. It is not dom.js's escapeHtml, which also
// escapes `'` (&#39;); dom.js's header says why the two stay two.

const ESCAPES = { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' };

// esc escapes a value for either a text node or a double-quoted attribute.
// null and undefined are the empty string, not the words "null" and
// "undefined" — a missing value renders as nothing, which is what every
// caller means by it.
export function esc(s) {
    return String(s === null || s === undefined ? '' : s).replace(/[&<>"]/g, c => ESCAPES[c]);
}
