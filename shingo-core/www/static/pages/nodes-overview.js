import { delegateActions } from '/static/shared/dom.js';
import { confirm as uiConfirm } from '/static/shared/layer.js';
// SIDE-EFFECT IMPORT, the page's declaration that it needs the detail modal:
// nothing here calls into it, but the node tiles this file filters carry
// data-action="openNodeModal" and nodes-detail.js's delegated handlers answer
// it. An import, not a second <script> tag, which would instantiate the module
// twice whenever the two URLs differ; declared here, not left to
// nodes-supermarket.js's own import, so the tiles do not hang on that one.
import '/static/pages/nodes-detail.js';

// Page-level helpers for the nodes overview: fleet sync, accordion
// toggle, search/filter. Sibling modules (nodes-detail.js,
// nodes-supermarket.js) read isAuth from #page-data independently
// under ES module scoping.

// ── THE PAGE COMES BACK WHERE YOU LEFT IT ───────────────────────────────────
// Saving a node POSTs to /nodes/update, which answers 303 and navigates the
// whole page, and nodes-supermarket.js's location.reload() calls do the same;
// each would land the operator at the top, a scroll away from the node they
// were on. ONE beforeunload hook covers every navigation off the page, so the
// next reload cannot forget it. KEYED BY PATH AND FENCED BY TIME: a return to
// the same page within 30 s restores, the save-and-come-back round trip, which
// browsers do not restore after a POST-redirect-GET. try/catch because
// sessionStorage throws in some privacy modes, and a scroll convenience
// should not stop the page loading.
var SCROLL_KEY = 'nodes:scroll:' + location.pathname;

window.addEventListener('beforeunload', function() {
  try {
    sessionStorage.setItem(SCROLL_KEY, JSON.stringify({ y: window.scrollY, at: Date.now() }));
  } catch (e) { /* storage unavailable: the page simply lands at the top */ }
});

(function restoreScroll() {
  var saved;
  try {
    saved = JSON.parse(sessionStorage.getItem(SCROLL_KEY) || 'null');
    sessionStorage.removeItem(SCROLL_KEY);
  } catch (e) { return; }
  if (!saved || !saved.y || Date.now() - saved.at > 30000) return;
  // After paint, or the document is still short and the scroll goes nowhere.
  window.requestAnimationFrame(function() {
    window.requestAnimationFrame(function() { window.scrollTo(0, saved.y); });
  });
})();

async function syncFromFleet() {
  if (!await uiConfirm('Sync all nodes and scene data from fleet?')) return;
  var form = document.createElement('form');
  form.method = 'POST';
  form.action = '/nodes/sync-fleet';
  document.body.appendChild(form);
  form.submit();
}

function toggleAccordion(id) {
  document.getElementById(id).classList.toggle('open');
}

function filterNodes() {
  var q = document.getElementById('node-search').value.toLowerCase();
  var z = document.getElementById('node-zone-filter').value;
  var tiles = document.querySelectorAll('.node-tile');
  var shown = 0;
  tiles.forEach(function(tile) {
    if (tile.classList.contains('smkt-absorbed') || tile.classList.contains('smkt-add-tile')) return;
    var matchName = !q || (tile.dataset.name || '').toLowerCase().indexOf(q) >= 0 || (tile.dataset.label && tile.dataset.label.toLowerCase().indexOf(q) >= 0);
    var matchZone = !z || (tile.dataset.zone || '') === z;
    var vis = matchName && matchZone;
    tile.style.display = vis ? '' : 'none';
    if (vis) shown++;
  });
  // Update supermarket group visibility based on visible slots
  document.querySelectorAll('.smkt-group').forEach(function(group) {
    var laneSections = group.querySelectorAll('.smkt-lane, .smkt-shuffle');
    var groupHasVisible = false;
    laneSections.forEach(function(section) {
      var slots = section.querySelectorAll('.node-tile:not(.smkt-add-tile)');
      var sectionVisible = false;
      slots.forEach(function(slot) {
        if (slot.style.display !== 'none') sectionVisible = true;
      });
      section.style.display = sectionVisible ? '' : 'none';
      if (sectionVisible) groupHasVisible = true;
    });
    group.style.display = groupHasVisible ? '' : 'none';
  });
  document.getElementById('node-count').textContent = shown + ' nodes';
}

// Escape closes the page's modals through the layer (shared/layer.js); their
// close* handlers live in their owning modules (nodes-detail.js,
// nodes-supermarket.js).

// ─── delegated event handlers ─────────────────────────
// The page's data-action verbs route through one delegateActions map on
// document.body, bound across every event type its attributes use
// (data-action-change, data-action-input, ...), so the wiring is one list.
delegateActions(document.body, {
    filterNodes,
    syncFromFleet,
    toggleAccordion
}, { events: ['click', 'change', 'input', 'blur', 'keydown', 'submit'] });
