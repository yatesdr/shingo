import { delegateActions, el, escapeHtml } from '/static/shared/dom.js';
import { confirm as uiConfirm, hideModal, showModal } from '/static/shared/layer.js';
import { toast } from '/static/shared/notice.js';
import { countReading } from '/static/shared/count-words.js';
import { apiGet, apiPost, openFromQuery } from '/static/app.js';
import { confirmAllowedBinsNarrowing, renderKeeperLevels } from '/static/pages/nodes-kanban.js';

// Node detail modal: form fields, the bin-type and station checkbox lists
// (renderChips), and the inventory list with its editable manifest.

// isAuth is read from #page-data here: each page module reads its own.
var isAuth = document.getElementById('page-data').dataset.authenticated === 'true';

// THE POP-UP WRITES NOTHING BEFORE THE DETAIL HAS LOADED. The form opens on
// defaults and the node's stored settings arrive after, so a Save before they
// arrive, or after they failed to, would write those defaults over the stored
// ones. PIN: TestJSUnits/nodes-detail.popup-save.test.js
// What it then writes is NOT only what it loaded: the form posts the name,
// enabled, type and parent from the tile, and the bin types and stations from
// the detail read, which answers 200 with an empty list when one of its reads
// fails (handlers_nodes.go apiNodeDetail logs and goes on). A node group is not
// this pop-up's: it opens its own (nodes-group.js), which writes only the parts
// changed.
//
// _detailOpen counts the opens; a detail answer carries the count it was asked
// under, and one asked under an older open is for a node the pop-up no longer
// shows, so it is dropped. _detailState is the current open's: 'loading' until
// its answer has filled the whole form, then 'loaded', or 'failed'.
var _detailOpen = 0;
var _detailState = 'loading';
// _detailLayer is the pop-up's entry on the overlay stack (layer.js). The
// answer fills the form after it opened, so once it is in the form counts as
// what was drawn: a backdrop click on a pop-up nobody typed in closes it
// without asking to discard (markClean).
var _detailLayer = null;
var DETAIL_FAILED = "Could not load this node's saved settings. Nothing will be saved. Close and reopen.";
var DETAIL_LOADING = "This node's saved settings are still loading. Nothing was saved; press Save again in a moment.";

function showDetailError(text) {
  var box = document.getElementById('nf-load-error');
  if (box) box.textContent = text;
}

// openNodeModal opens a node's pop-up. A node group opens its own pop-up
// (#group-modal, nodes-group.js) for an operator who can edit; a viewer
// without a session sees this one's read-only half. The group's pop-up and
// the map drawing it uses load the first time a group is opened, so they are
// not on the page's cold boot (page_static_set_test.go, corePageBudgets).
export function openNodeModal(el) {
  if (!el || !el.dataset) return;
  if (isAuth && el.dataset.typeCode === 'NGRP') {
    import('/static/pages/nodes-group.js').then(function (m) { m.openGroupModal(el); },
      function () { toast('Could not load the group screen. Reload the page.', 'error'); });
    return;
  }
  var inv = document.getElementById('modal-inventory');

  var d = el.dataset;
  _detailOpen++;
  _detailState = 'loading';
  showDetailError('');
  document.getElementById('modal-title').textContent = d.name;

  // Parent info
  var typeInfo = document.getElementById('modal-type-info');
  var tiParent = d.parentName || '-';
  document.getElementById('ti-parent').textContent = tiParent;
  typeInfo.classList.toggle('hide', !d.parentId);

  // Inventory
  inv.classList.toggle('hide', d.synthetic === 'true');
  document.getElementById('inv-count').textContent = d.count;
  if (d.synthetic !== 'true') {
    loadInventory(d.id);
  }

  // Load extended detail (stations, payload types, children)
  var isLeafChild = !!d.parentId && d.synthetic !== 'true';
  var isSyntheticChild = !!d.parentId && d.synthetic === 'true';
  var parentTypeCode = '';
  if (d.parentId) {
    var parentTile = document.querySelector('.node-tile[data-id="' + d.parentId + '"]');
    if (parentTile) parentTypeCode = parentTile.dataset.typeCode || '';
  }
  var isDirectChildOfGroup = isLeafChild && parentTypeCode === 'NGRP';
  var isLaneSlot = isLeafChild && parentTypeCode === 'LANE';
  loadNodeDetail(d.id, d.synthetic === 'true', _detailOpen);

  // Hide associations for lane slots (inherit from lane), show for direct children of NGRP
  var assocDiv = document.getElementById('modal-associations');
  if (assocDiv && isLaneSlot) assocDiv.classList.add('hide');

  var isGroupType = d.typeCode === 'NGRP';
  // The table turn: a physical spot, not a group, lane or lane slot.
  renderTableTurn(isAuth && d.synthetic !== 'true' && !isLaneSlot);
  // The keeper's last tick for a kanban, in the read-only half for a viewer
  // without a session (a session opens a group's own pop-up).
  renderKeeperLevels(isGroupType ? d.name : '', d.id);

  if (isAuth) {
    var assocSection = document.getElementById('nf-assoc-section');
    var stationsGroup = document.getElementById('cp-stations');
    if (assocSection) assocSection.style.display = isLaneSlot ? 'none' : '';
    if (stationsGroup) stationsGroup.closest('.form-group').style.display = (isSyntheticChild || isLaneSlot) ? 'none' : '';
    var hasParent = !!d.parentId;
    toggleInheritOption('nf-bt-mode', hasParent);
    toggleInheritOption('nf-st-mode', hasParent);
    clearChipPicker('bin-types');
    clearChipPicker('stations');
    document.getElementById('nf-id').value = d.id;
    document.getElementById('nf-node-type-id').value = d.nodeTypeId || '';
    document.getElementById('nf-parent-id').value = d.parentId || '';
    document.getElementById('nf-name').value = d.name;
    document.getElementById('nf-display-name').value = d.displayName || '';
    // The hint says what the tile will show, so an empty display name is
    // visibly "still named" rather than "unnamed".
    var dnHint = document.getElementById('nf-display-name-hint');
    if (dnHint) dnHint.textContent = 'Shows now: ' + (d.displayName || d.name) + (d.displayName ? ' \u00b7 fleet name: ' + d.name : '');
    document.getElementById('nf-enabled').checked = d.enabled === 'true';
  } else {
    document.getElementById('ro-enabled').textContent = d.enabled === 'true' ? 'Yes' : 'No';
  }

  _detailLayer = showModal('node-modal');
}

// loadNodeDetail fills the pop-up from the node's detail. open is the
// _detailOpen this load was asked under. The form counts as loaded
// once the whole answer is in it; anything that throws on the way leaves it
// failed, with the reason on screen. PIN: TestJSUnits/nodes-detail.popup-save.test.js
function loadNodeDetail(nodeID, isSynthetic, open) {
  var assocDiv = document.getElementById('modal-associations');

  if (assocDiv) assocDiv.classList.add('hide');

  apiGet('/api/nodes/detail?id=' + nodeID)
    .then(function(data) {
      if (open !== _detailOpen) return;
      var btMode = data.bin_type_mode || '';
      var stMode = data.station_mode || '';
      var stations = data.stations || [];
      var effStations = data.effective_stations || [];
      var bts = data.bin_types || [];
      var effBts = data.effective_bin_types || [];

      if (!isAuth) {
        var stLabel = stMode === 'all' ? 'Any' : stMode === 'none' ? 'None (Core only)' : stMode === 'specific' ? (stations.length > 0 ? stations.join(', ') : 'None') : (effStations && effStations.length > 0 ? effStations.join(', ') + ' (inherited)' : 'Any');
        document.getElementById('assoc-stations').textContent = stLabel;
        var btLabel = btMode === 'all' ? 'Any' : btMode === 'specific' ? (bts.length > 0 ? bts.map(function(b) { return b.code; }).join(', ') : 'None') : (effBts && effBts.length > 0 ? effBts.map(function(b) { return b.code; }).join(', ') + ' (inherited)' : 'Any');
        document.getElementById('assoc-bt').textContent = btLabel;
        if (assocDiv) assocDiv.classList.remove('hide');
      }

      if (isAuth) {
        // Before the onModeChange calls below, which render the inherit hint
        // from these.
        _effectiveLabels['bin-types'] = effBts.map(function(b) { return b.code; });
        _effectiveLabels['stations'] = effStations.slice();

        var btSelect = document.getElementById('nf-bt-mode');
        btSelect.value = btMode || (data.node && data.node.parent_id ? 'inherit' : 'all');
        populateChipPicker('bin-types', bts.map(function(b) { return { id: String(b.id), label: b.code }; }));
        onModeChange('bin-types');

        var stSelect = document.getElementById('nf-st-mode');
        stSelect.value = stMode || (data.node && data.node.parent_id ? 'none' : 'all');
        populateChipPicker('stations', stations.map(function(s) { return { id: s, label: s }; }));
        onModeChange('stations');
      }

      var props = data.properties || [];
      props.forEach(function(p) {
        if (p.key === 'table_turn_rad' || p.key === 'table_turn_side') {
          loadTableTurnProperty(p.key, p.value);
        }
      });
      _detailState = 'loaded';
      if (_detailLayer && _detailLayer.open) _detailLayer.markClean();
    })
    .catch(function(err) {
      if (open !== _detailOpen) return;
      console.error('loadNodeDetail', err);
      _detailState = 'failed';
      showDetailError(DETAIL_FAILED);
    });
}

/* --- Chip Picker --- */

// pageList reads a #page-data list, normalised at the source for the lists
// below, which speak {id, label}: a bin type {id, code} keeps its id as a
// STRING, matching the assigned mapping's String(b.id) (serializeChipPickers
// writes it, NodeService.ApplyAssignments parses it); an edge {station_uid,
// display_name} takes its station_uid as its id, since node_stations stores the
// uid, not the registry id. A list can arrive as null (handlers_nodes.go
// handleNodes marshals a nil list on a fresh Core, or a failed read): read as
// none, so the page loads. PIN: TestJSUnits/nodes.escape-layer.test.js
// Scar: www-node-station-picker-registry-id
function pageList(raw) {
  return JSON.parse(raw || '[]') || [];
}
var _allBinTypes = pageList(document.getElementById('page-data').dataset.binTypes)
  .map(function(b) { return { id: String(b.id), label: b.code, family: b.family_code || '', bare: !!b.bare }; });
var _allStations = pageList(document.getElementById('page-data').dataset.edges)
  .map(function(e) { return { id: e.station_uid, label: e.display_name || e.station_uid }; });
var _chipSelections = { 'bin-types': [], 'stations': [] };

// What "Inherit" currently resolves to, per picker, so the mode hint can say it,
// as the read-only view does ("TOTE-2415 (inherited)"): the person deciding
// sees what the shop floor sees.
var _effectiveLabels = { 'bin-types': [], 'stations': [] };

function getPickerConfig(name) {
  if (name === 'bin-types') return { all: _allBinTypes, inputName: 'bin_type_ids', modeId: 'nf-bt-mode' };
  return { all: _allStations, inputName: 'stations', modeId: 'nf-st-mode' };
}

function onModeChange(name) {
  var cfg = getPickerConfig(name);
  var mode = document.getElementById(cfg.modeId).value;
  var spec = document.getElementById('cp-' + name + '-specific');
  spec.classList.toggle('hide', mode !== 'specific');
  renderModeHint(name, mode);
}

// "INHERIT" ALONE GETS A HINT. It is the one mode whose name does not say what it
// does — inherit from WHAT, and resolving to what today — and it is the default
// a child node opens on, so it is what an operator sees before they touch
// anything. "Any" and "Only selected" describe themselves, and a line under
// every mode is noise that trains people to stop reading it.
function renderModeHint(name, mode) {
  var hint = document.getElementById('cp-' + name + '-hint');
  if (!hint) return;
  if (mode !== 'inherit') {
    hint.textContent = '';
    return;
  }
  var eff = _effectiveLabels[name] || [];
  // An empty effective list means no ancestor declared anything, which reads as
  // unrestricted everywhere it is consulted. Saying so is the difference between
  // a person believing this node is fenced and knowing it is not.
  hint.textContent = eff.length
    ? 'Currently inheriting: ' + eff.join(', ')
    : 'Nothing declared on any parent, so this node accepts any.';
}

function toggleInheritOption(selectId, hasParent) {
  var sel = document.getElementById(selectId);
  var opt = sel.querySelector('option[value="inherit"]');
  if (opt) opt.disabled = !hasParent;
  if (!hasParent && sel.value === 'inherit') sel.value = 'all';
}

function clearChipPicker(name) {
  _chipSelections[name] = [];
  var host = document.getElementById('cp-' + name + '-chips');
  if (host) host.innerHTML = '';
}

function populateChipPicker(name, items) {
  _chipSelections[name] = items.slice();
  renderChips(name);
}

// ── A CHECKBOX LIST, NOT A TYPE-AHEAD ───────────────────────────────────────
// renderChips draws every option with its state on it. A type-ahead is for
// picking a few things out of hundreds; a plant has a few carrier types and
// stations, and "which types does this node accept" is answered at a glance.
function renderChips(name) {
  var cfg = getPickerConfig(name);
  var host = document.getElementById('cp-' + name + '-chips');
  if (!host) return;
  host.innerHTML = '';
  if (cfg.all.length === 0) {
    var none = document.createElement('div');
    none.className = 'text-muted';
    none.style.fontSize = '0.75rem';
    none.textContent = name === 'bin-types'
      ? 'No bin types are defined yet — add them on the Bins page.'
      : 'No stations are enrolled yet.';
    host.appendChild(none);
    return;
  }
  if (name === 'bin-types') appendFamilyShortcut(host);
  var selectedIds = _chipSelections[name].map(function(i) { return i.id; });
  cfg.all.forEach(function(item) {
    var row = document.createElement('label');
    row.className = 'tag-check';
    var box = document.createElement('input');
    box.type = 'checkbox';
    box.value = item.id;
    box.checked = selectedIds.indexOf(item.id) >= 0;
    box.onchange = function() { toggleChip(name, item, box.checked); };
    row.appendChild(box);
    row.appendChild(document.createTextNode(' ' + item.label));
    host.appendChild(row);
  });
}

// A family shortcut: every type of one carrier family at a tap, written as per-type rows like any
// other tick, so a slot under a mezzanine can still drop one. Only a family of more than one type
// has anything to shorten.
function appendFamilyShortcut(host) {
  var byFamily = {};
  _allBinTypes.forEach(function(b) {
    if (!b.family || b.bare) return;
    (byFamily[b.family] = byFamily[b.family] || []).push(b);
  });
  var codes = Object.keys(byFamily).filter(function(f) { return byFamily[f].length > 1; }).sort();
  if (!codes.length) return;
  var sel = document.createElement('select');
  sel.className = 'mode-select text-sm';
  sel.setAttribute('aria-label', 'Add every type of a family');
  var first = document.createElement('option');
  first.value = '';
  first.textContent = 'Add a family';
  sel.appendChild(first);
  codes.forEach(function(f) {
    var o = document.createElement('option');
    o.value = f;
    o.textContent = f + ' (' + byFamily[f].length + ' types)';
    sel.appendChild(o);
  });
  sel.onchange = function() {
    (byFamily[sel.value] || []).forEach(function(b) { toggleChip('bin-types', b, true); });
    renderChips('bin-types');
  };
  host.appendChild(sel);
}

function toggleChip(name, item, on) {
  var rest = _chipSelections[name].filter(function(i) { return i.id !== item.id; });
  // Rebuilt rather than spliced so a selection carrying a stale duplicate (or an
  // id no longer in the list) cannot survive a toggle.
  _chipSelections[name] = on ? rest.concat([item]) : rest;
}

function serializeChipPickers() {
  document.querySelectorAll('input.tag-hidden').forEach(function(el) { el.remove(); });
  var form = document.getElementById('node-form');
  ['bin-types', 'stations'].forEach(function(name) {
    var cfg = getPickerConfig(name);
    var mode = document.getElementById(cfg.modeId).value;
    if (mode !== 'specific') return;
    _chipSelections[name].forEach(function(item) {
      var inp = document.createElement('input');
      inp.type = 'hidden'; inp.name = cfg.inputName; inp.value = item.id;
      inp.className = 'tag-hidden';
      form.appendChild(inp);
    });
  });
}

function closeNodeModal() {
  hideModal('node-modal');
}

async function deleteNode() {
  var id = document.getElementById('nf-id').value;
  var name = document.getElementById('nf-name').value;
  if (!await uiConfirm('Delete node "' + name + '"? This cannot be undone.')) return;
  var form = document.createElement('form');
  form.method = 'POST';
  form.action = '/nodes/delete';
  form.style.display = 'none';
  var inp = document.createElement('input');
  inp.type = 'hidden';
  inp.name = 'id';
  inp.value = id;
  form.appendChild(inp);
  document.body.appendChild(form);
  form.submit();
}

// _uopRatios is each part's UOP ratio above 1 (#page-data data-uop-ratios,
// PayloadService.UOPRatios); {} at a ratio-1 plant, where every count reads
// as parts.
var _uopRatios = JSON.parse(document.getElementById('page-data').dataset.uopRatios || '{}');

// invCount is a bin's UoP cell in the node's inventory: its count, and above
// its part's ratio of 1 the whole UoP with its parts small beside it
// (count-words.js countReading).
function invCount(b) {
  var n = b.uop_remaining || 0;
  var r = countReading(n, _uopRatios[b.payload_code]);
  return r.split ? r.big + ' <span class="text-muted">' + escapeHtml(r.small) + '</span>' : String(n);
}

function loadInventory(nodeID) {
  var list = document.getElementById('inv-list');
  var countEl = document.getElementById('inv-count');
  list.innerHTML = '<span class="text-muted" style="font-size:0.8rem">Loading...</span>';
  apiGet('/api/nodes/inventory?id=' + nodeID)
    .then(function(items) {
      if (!items || items.length === 0) {
        countEl.textContent = '0';
        list.innerHTML = '<span class="text-muted" style="font-size:0.8rem">Empty</span>';
        return;
      }
      countEl.textContent = items.length;
      var html = '<table style="font-size:0.8rem"><thead><tr><th>Bin</th><th>Type</th><th>Status</th><th>Contents</th><th>UoP</th></tr></thead><tbody>';
      items.forEach(function(b) {
        var binBadges = '<span class="badge badge-' + escapeHtml(b.status) + '">' + escapeHtml(b.status) + '</span>';
        // claimed_by is the order holding the bin; the badge links to it.
        if (b.claimed_by) binBadges += ' <a class="badge badge-claimed" href="/orders?open=' + encodeURIComponent(b.claimed_by) + '">claimed · #' + escapeHtml(String(b.claimed_by)) + '</a>';
        if (b.locked) binBadges += ' <span class="badge badge-locked">locked</span>';
        var contents = b.payload_code
          ? '<strong>' + escapeHtml(b.payload_code) + '</strong>' + (b.manifest_confirmed ? ' \u2714' : '')
          : '<span class="text-muted">empty</span>';
        html += '<tr>' +
          '<td><strong>' + escapeHtml(b.label || 'Bin #' + b.id) + '</strong></td>' +
          '<td>' + escapeHtml(b.bin_type_code || '-') + '</td>' +
          '<td>' + binBadges + '</td>' +
          '<td>' + contents + '</td>' +
          '<td>' + invCount(b) + '</td>' +
          '</tr>';
      });
      html += '</tbody></table>';
      list.innerHTML = html;
    })
    .catch(function(err) {
      console.error('loadInventory', err);
      list.innerHTML = '<span class="text-muted" style="font-size:0.8rem">Error loading</span>';
    });
}

// handleNodeSave runs everything the modal saves OUTSIDE the form post, then
// posts the form. preventDefault IS THE FIRST STATEMENT: delegateActions
// ignores what a handler returns, so a preventDefault after the first `await`
// comes once the browser is navigating, abandoning the awaited work and asking
// its questions (a refused table turn) of a page on its way out. form.submit()
// fires no submit event, so this cannot re-enter. NOTHING IS WRITTEN UNTIL THE
// DETAIL HAS LOADED, the form post included.
// PIN: TestJSUnits/nodes-detail.popup-save.test.js
async function handleNodeSave(el, evt) {
  if (evt) evt.preventDefault();
  if (_detailState !== 'loaded') {
    if (_detailState === 'failed') toast(DETAIL_FAILED, 'error');
    else toast(DETAIL_LOADING, 'warning');
    return;
  }
  var form = document.getElementById('node-form');

  serializeChipPickers();

  // Clear any force from a PREVIOUS save: the form is one long-lived element,
  // so a hidden input added when the operator confirmed a narrowing would stay
  // for the next Save, on another node, overriding the guard unasked.
  form.querySelectorAll('input[name="force"]').forEach(function(i) { i.remove(); });

  // Asked before anything is written, because it is a question about what the
  // FORM is carrying — the narrower Allowed Bins set the post is about to apply.
  var btMode = document.getElementById('nf-bt-mode');
  if (btMode && btMode.value === 'specific') {
    var ok = await confirmAllowedBinsNarrowing(
      document.getElementById('nf-id').value,
      _chipSelections['bin-types'].map(function(i) { return i.id; }),
      form);
    if (!ok) return;
  }

  // Refused when the turn cannot work at this spot; the reason is shown.
  if (await saveTableTurn() === false) return;

  form.submit();
}

// No "Check Occupancy" here: it needs RDS bin tracking (GET /binDetails), which plants do not provision.

// ─── delegated event handlers ─────────────────────────
// The page's data-action verbs route through one delegateActions map on
// document.body, bound across every event type its attributes use
// (data-action-change, data-action-input, ...), so the wiring is one list.
delegateActions(document.body, {
    closeNodeModal,
    deleteNode,
    handleNodeSave,
    onModeChange,
    openNodeModal
}, { events: ['click', 'change', 'input', 'blur', 'keydown', 'submit'] });

// Escape closes the pop-up through the layer (shared/layer.js), innermost
// first, asking before it discards what was typed.

// ── Table turn ─────────────────────────────────────────────────────────────
//
// The person types DEGREES and Core stores RADIANS (table_turn_rad). The saved
// value is remembered as the degrees shown, so a save that changed nothing
// writes nothing: re-deriving radians from a rounded display would rewrite the
// property, and leave an audit row, on every save.

// renderTableTurn shows the section, empty, for a node that can carry a turn.
function renderTableTurn(show) {
  var box = document.getElementById('nf-table-turn');
  if (!box) return;
  box.classList.toggle('hide', !show);
  var deg = document.getElementById('nf-turn-deg');
  var side = document.getElementById('nf-turn-side');
  if (deg) { deg.value = ''; deg.dataset.saved = ''; }
  if (side) { side.value = 'lift'; side.dataset.saved = ''; }
}

// loadTableTurnProperty fills the section from one stored property.
function loadTableTurnProperty(key, value) {
  if (key === 'table_turn_rad') {
    var deg = document.getElementById('nf-turn-deg');
    var rad = parseFloat(value);
    if (!deg || !isFinite(rad)) return;
    deg.value = String(Math.round(rad * 180 / Math.PI * 10) / 10);
    deg.dataset.saved = deg.value;
  } else if (key === 'table_turn_side') {
    var side = document.getElementById('nf-turn-side');
    if (!side) return;
    side.value = value || 'lift';
    side.dataset.saved = value || '';
  }
}

// saveTableTurn writes what changed. Core refuses a turn that cannot work at
// this spot (a Wait key that does not recognize the cart, a fleet that cannot
// turn a table); the refusal stops the save, so the reason stays on screen.
async function saveTableTurn() {
  var box = document.getElementById('nf-table-turn');
  if (!box || box.classList.contains('hide')) return true;
  var nodeID = parseInt(document.getElementById('nf-id').value, 10);
  if (!nodeID) return true;
  var side = document.getElementById('nf-turn-side');
  var deg = document.getElementById('nf-turn-deg');
  try {
    if (side && side.value !== (side.dataset.saved || 'lift')) {
      await apiPost('/api/nodes/properties/set', {node_id: nodeID, key: 'table_turn_side', value: side.value});
      side.dataset.saved = side.value;
    }
    var typed = deg ? deg.value.trim() : '';
    if (deg && typed !== (deg.dataset.saved || '')) {
      var value = '';
      if (typed !== '') {
        var d = parseFloat(typed);
        if (!isFinite(d)) { toast('The table angle must be a number of degrees.', 'warning'); return false; }
        value = String(d * Math.PI / 180);
      }
      await apiPost('/api/nodes/properties/set', {node_id: nodeID, key: 'table_turn_rad', value: value});
      deg.dataset.saved = typed;
    }
  } catch (err) {
    toast('Could not save the table turn: ' + err, 'error');
    return false;
  }
  return true;
}

// /nodes?open=ALN_003 opens that node's pop-up — the order pop-up links every
// node it names here (app.js openFromQuery).
openFromQuery(function(name) {
  var tile = document.querySelector('.node-tile[data-name="' + CSS.escape(name) + '"]');
  if (tile) openNodeModal(tile);
});
