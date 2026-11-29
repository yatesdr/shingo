import { delegateActions, el, escapeHtml } from '/static/shared/dom.js';
import { confirm as uiConfirm, hideModal, showModal } from '/static/shared/layer.js';
import { toast } from '/static/shared/notice.js';
import { countReading } from '/static/shared/count-words.js';
import { apiGet, apiPost, openFromQuery } from '/static/app.js';
import { confirmAllowedBinsNarrowing, kanbanLoading, renderKeeperLevels, renderKanbanSection, saveKanban } from '/static/pages/nodes-kanban.js';

// Node detail modal: form fields, chip pickers (bin types & stations),
// inventory list with editable manifest, occupancy comparison modal.
//
// Each per-page module reads isAuth from #page-data directly — the
// previous "Requires isAuth from nodes-overview.js" comment described
// pre-module behavior that no longer works under ES module scoping.

var isAuth = document.getElementById('page-data').dataset.authenticated === 'true';

// THE POP-UP SAVES ONLY WHAT IT LOADED. The form opens on defaults and the
// node's stored settings arrive after, so a Save before they arrive, or after
// they failed to, would write those defaults over the stored ones. It did, from
// 2026-10-08 to 2026-11-10: the load died on a ReferenceError and every Save on a
// group wrote FIFO, LKND, ASRS on and resolve-around off.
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

// opts.focus 'waiting-spots' opens a group with its waiting spots in view: the
// problem line a group without any shows in place of "+ Add lane" lands here.
export function openNodeModal(el, opts) {
  if (!el || !el.dataset) return;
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
  loadNodeDetail(d.id, d.synthetic === 'true', opts, _detailOpen);

  // Hide associations for lane slots (inherit from lane), show for direct children of NGRP
  var assocDiv = document.getElementById('modal-associations');
  if (assocDiv && isLaneSlot) assocDiv.classList.add('hide');

  // Show algorithm dropdowns only for NGRP nodes. Toggle the `hide`
  // class — `style="display:none"` was swapped for `class="hide"` in
  // the UI-consistency refactor, but the inline style.display toggle
  // here wasn't updated, so .hide kept the wrapper invisible for every
  // node type.
  // NGRP is the only group type code. The legacy SMKT / SUP codes are renamed
  // to NGRP by Core's v6 migration (migrateNodeTypes), which every database
  // has run, so there is no legacy-coded group left to match.
  var isGroupType = d.typeCode === 'NGRP';
  var algoDiv = document.getElementById('ngrp-algorithms');
  if (algoDiv) {
    algoDiv.classList.toggle('hide', !isGroupType);
    if (isGroupType) {
      document.getElementById('nf-retrieve-algo').value = 'FIFO';
      document.getElementById('nf-store-algo').value = 'LKND';
      // "Enable ASRS" defaults ON (controls shown); loadNodeDetail flips it
      // off below if the group has asrs_enabled=off persisted.
      var asrsBox = document.getElementById('nf-asrs-enabled');
      if (asrsBox) asrsBox.checked = true;
      var asrsControls = document.getElementById('nf-asrs-controls');
      if (asrsControls) asrsControls.classList.remove('hide');
      // Resolve-around defaults OFF; loadNodeDetail ticks it for a group with
      // resolve_around=on stored. Without this the box kept the last group's.
      var raBox = document.getElementById('nf-resolve-around');
      if (raBox) raBox.checked = false;
    }
  }

  // Kanban — the same group-type test the algorithms use, and only
  // for an operator who can edit: the section lives in the auth-only half of
  // the modal and has no read-only twin.
  renderKanbanSection(isAuth && isGroupType, d.id);
  // The table turn: a physical spot only, never a group, lane or lane slot.
  renderTableTurn(isAuth && d.synthetic !== 'true' && !isLaneSlot);
  // The keeper's last tick for a kanban, for every viewer: inside
  // the kanban section with a session, in the read-only half without.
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

// opts is openNodeModal's (its focus is read when the group's waiting spots
// are drawn). It was read here without being passed from 2026-10-08, and the
// ReferenceError stopped the detail before any stored property reached the
// form: the pop-up showed defaults, and Save wrote them back.
//
// open is the _detailOpen this load was asked under. The form counts as loaded
// only once the whole answer is in it; anything that throws on the way, as that
// ReferenceError did, leaves it failed, with the reason on screen.
function loadNodeDetail(nodeID, isSynthetic, opts, open) {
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

      // The waiting-points section is built from the group's LANE children.
      renderLaneGate(
        data.node && data.node.node_type_code === 'NGRP',
        data.node ? data.node.id : 0,
        !!(opts && opts.focus === 'waiting-spots'),
        open);

      var props = data.properties || [];
      props.forEach(function(p) {
        if (p.key === 'retrieve_algorithm') {
          var sel = document.getElementById('nf-retrieve-algo');
          if (sel) sel.value = p.value;
        } else if (p.key === 'store_algorithm') {
          var sel = document.getElementById('nf-store-algo');
          if (sel) sel.value = p.value;
        } else if (p.key === 'asrs_enabled') {
          var abox = document.getElementById('nf-asrs-enabled');
          if (abox) abox.checked = (p.value !== 'off');
          var actrls = document.getElementById('nf-asrs-controls');
          if (actrls) actrls.classList.toggle('hide', p.value === 'off');
        } else if (p.key === 'resolve_around') {
          var rabox = document.getElementById('nf-resolve-around');
          if (rabox) rabox.checked = (p.value === 'on');
        } else if (p.key === 'table_turn_rad' || p.key === 'table_turn_side') {
          loadTableTurnProperty(p.key, p.value);
        }
      });
      rememberAlgorithms();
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

// NORMALISED AT THE SOURCE, because the picker below speaks {id, label} and the
// page hands over raw domain rows: bin types as {id, code, ...} with a NUMERIC
// id, edges as {station_uid, display_name, ...}. Feeding those in raw is what
// the picker did, and all three consequences were live:
//
//   - every dropdown row rendered the literal text "undefined" (item.label),
//   - the filter box threw on item.label.toLowerCase() and killed the dropdown,
//   - selectedIds holds String(id) while a raw id is a number, so an already-
//     assigned type never dropped out of the list and could be added twice.
//
// The station picker also SAVED wrong: it serialized item.id, which on a raw
// edge row is the numeric registry id, into a field that stores station_uid
// strings (node_stations.station_uid, e.g. "plant-a.line-1"). Bin types were
// saved correctly only by luck — bin_type_ids genuinely wants the id.
//
// Bin types keep their id as a STRING here so it matches the String(b.id) the
// assigned-chips mapping produces; serializeChipPickers writes it into a form
// field either way, and ApplyAssignments parses it.
//
// A LIST CAN ARRIVE AS null: the handler marshals a nil list (handlers_nodes.go
// handleNodes), which is what a fresh Core with no Edge enrolled, no bin type,
// or a failed read of either hands it. Read as none, so the page still loads
// (nodes.escape-layer.test.js; the owner's eighth answers).
function pageList(raw) {
  return JSON.parse(raw || '[]') || [];
}
var _allBinTypes = pageList(document.getElementById('page-data').dataset.binTypes)
  .map(function(b) { return { id: String(b.id), label: b.code, family: b.family_code || '', bare: !!b.bare }; });
var _allStations = pageList(document.getElementById('page-data').dataset.edges)
  .map(function(e) { return { id: e.station_uid, label: e.display_name || e.station_uid }; });
var _chipSelections = { 'bin-types': [], 'stations': [] };

// What "Inherit" currently resolves to, per picker, so the mode hint can say it.
// The read-only view has always rendered this ("TOTE-2415 (inherited)"); the
// editing form fetched the same field and discarded it, leaving the person
// making the decision with strictly less than the shop floor sees.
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

// ONLY "INHERIT" GETS A HINT. It is the one mode whose name does not say what it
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
//
// This was a chip field: a filter input, a dropdown that opened on focus and
// closed on a blur timer, and chips with remove buttons. That shape is for
// picking a few things out of hundreds. A plant has THREE carrier types and two
// stations, so the filter box could never filter anything, the dropdown hid the
// options behind a click, and "which types does this node accept" — the actual
// question — could not be answered without opening it.
//
// Every option visible with its state on it answers that at a glance, and the
// whole apparatus it replaces (renderChipDropdown, addChip, removeChip,
// filter/show/hideChipDropdown and the blur setTimeout that kept the dropdown
// alive long enough to receive a click) is gone with it.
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

// onAsrsToggle shows/hides the algorithm decision controls when the operator
// flips the "Enable ASRS" checkbox. The actual persistence happens on save.
function onAsrsToggle() {
  var box = document.getElementById('nf-asrs-enabled');
  var ctrls = document.getElementById('nf-asrs-controls');
  if (box && ctrls) ctrls.classList.toggle('hide', !box.checked);
}

// A group's four resolver settings, each with the form control that shows it.
// asrs_enabled 'off' makes the resolver use the default algorithms;
// resolve_around is the per-group lane-preference arm (default off).
var ALGORITHM_SETTINGS = [
  { id: 'nf-asrs-enabled', key: 'asrs_enabled', what: 'the ASRS switch' },
  { id: 'nf-resolve-around', key: 'resolve_around', what: 'resolve-around' },
  { id: 'nf-retrieve-algo', key: 'retrieve_algorithm', what: 'the retrieval algorithm' },
  { id: 'nf-store-algo', key: 'store_algorithm', what: 'the storage algorithm' }
];

// shownAlgorithm is the value a control shows, as the property stores it.
function shownAlgorithm(input) {
  return input.type === 'checkbox' ? (input.checked ? 'on' : 'off') : input.value;
}

// rememberAlgorithms records what each control shows once the detail has
// filled it: the stored value, or the default a group with none stored shows.
// What the control SHOWS, not the stored text, so a stored value the form
// cannot show is not "changed" into the one it does.
function rememberAlgorithms() {
  ALGORITHM_SETTINGS.forEach(function(s) {
    var input = document.getElementById(s.id);
    if (input) input.dataset.saved = shownAlgorithm(input);
  });
}

// saveAlgorithmProperties writes the settings the person changed, one at a
// time, and stops the save at the first that fails: the form would reload the
// page and take the reason with it.
async function saveAlgorithmProperties() {
  var algoDiv = document.getElementById('ngrp-algorithms');
  if (!algoDiv || algoDiv.classList.contains('hide')) return true;
  var nodeID = parseInt(document.getElementById('nf-id').value, 10);
  if (!nodeID) return true;
  for (var i = 0; i < ALGORITHM_SETTINGS.length; i++) {
    var s = ALGORITHM_SETTINGS[i];
    var input = document.getElementById(s.id);
    if (!input) continue;
    var value = shownAlgorithm(input);
    if (value === input.dataset.saved) continue; // untouched: no write, no audit row
    try {
      await apiPost('/api/nodes/properties/set', {node_id: nodeID, key: s.key, value: value});
      input.dataset.saved = value;
    } catch (err) {
      toast('Could not save ' + s.what + ': ' + err, 'error');
      return false;
    }
  }
  return true;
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
// PayloadService.UOPRatios); {} at a ratio-1 plant, where every count reads as
// it did.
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
// posts the form.
//
// preventDefault IS THE FIRST STATEMENT, AND HAS TO BE. delegateActions ignores
// what a handler returns and only calls preventDefault itself for
// data-prevent-default, so a preventDefault reached after the first `await`
// arrives once the browser has already begun navigating — the awaited work is
// abandoned mid-flight and, worse, any question it wanted to ask is asked of a
// page that is on its way out. That was already true of the waiting-point save
// (whose confirm could not be seen) and it is load-bearing now: the
// kanban save can be REFUSED, and a refusal nobody sees is a refusal
// that did not happen.
//
// form.submit() at the end does not fire a submit event, so this cannot re-enter.
//
// NOTHING IS WRITTEN UNTIL THE DETAIL HAS LOADED, the form post included: until
// then the pickers and the group settings hold defaults, not this node's values.
// A group's kanban section has a load of its own, and is waited for the same way.
async function handleNodeSave(el, evt) {
  if (evt) evt.preventDefault();
  if (_detailState !== 'loaded' || kanbanLoading()) {
    if (_detailState === 'failed') toast(DETAIL_FAILED, 'error');
    else toast(DETAIL_LOADING, 'warning');
    return;
  }
  var form = document.getElementById('node-form');

  serializeChipPickers();

  // Clear any force from a PREVIOUS save. The modal's form is one long-lived
  // element, so a hidden input added when the operator confirmed a narrowing
  // would otherwise still be there the next time they pressed Save — on a
  // different node, with the guard silently overridden and nobody asked.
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

  // A group's changed settings; a write that fails stops here, the reason shown.
  if (await saveAlgorithmProperties() === false) return;
  // Refused when the turn cannot work at this spot; the reason is shown.
  if (await saveTableTurn() === false) return;
  // This one can ask the human a question (a mark the map does not know).
  if (await saveLaneGatePoints() === false) return;
  // A refusal (a group already a loader's staging group, say) stops here.
  if (await saveKanban() === false) return;

  form.submit();
}

// The "Check Occupancy" block was removed here: it depended on RDS/SEER bin
// tracking (GET /binDetails) that was never provisioned in production, so it
// errored on live plants (and the UI swallowed the real error). Its toolbar
// button had already been hidden. If RDS bin tracking ever ships, restore it
// from git history.

// ─── delegated event handlers ─────────────────────────
// All page-level data-action verbs route through delegateActions
// on document.body. Multiple event types share the same handler
// map — most handlers are click-only but a few (e.g. updatePreview)
// are referenced via data-action-change / data-action-input too,
// so binding the map across every event type keeps the page wiring
// single-source.
delegateActions(document.body, {
    closeNodeModal,
    deleteNode,
    handleNodeSave,
    onAsrsToggle,
    onModeChange,
    openNodeModal,
    clearGatePoint,
    clearGroupWaitPoints,
    onGatePointSearch,
    pickGatePoint
}, { events: ['click', 'change', 'input', 'blur', 'keydown', 'submit'] });

// Escape closes the pop-up through the layer (shared/layer.js), innermost
// first, asking before it discards what was typed.

// ── Waiting points ─────────────────────────────────────────────────────────
//
// ON THE GROUP, and now the PROPERTY is the group's too. One field lists the
// spots a robot with work anywhere in this block may stand at; the per-lane rows
// below it are the legacy override, kept working while plants migrate and
// scheduled for deletion.
//
// The place a human goes to configure a supermarket was always the group — you
// want the aisles side by side, so which are gated is one glance rather than five
// modals. What changed is that the answer is now one field instead of five,
// because a robot at a waiting spot owns nothing and never needed a spot of its
// lane's own.
//
// There is no enable switch. A block with spots stages robots at them; a block
// without any holds its orders before dispatch. A switch and a spot could
// disagree, and only one of them can be right.

var _gateGroupID = 0;          // the group whose section is open, 0 when none
var _gateMarks = [];           // last search result, for round-trip validation
var _gateMarksLoaded = false;  // false until a search has answered at least once
var _gateSearchTimer = null;
var _gateRowSeq = 0;

// renderLaneGate builds the section for a GROUP. Shown for every group, with or
// without lanes: a lane cannot be added until the group has a waiting spot, so
// a new group's spots are set here first. Hidden for anything that is not a
// group. focus puts the waiting spots in view and the cursor in them.
//
// open is the _detailOpen the detail was loaded under. An answer that comes
// back after another open is for a node no longer on screen, and is dropped.
// Drawn, it added that group's rows to this one's section, and Save saves the
// first group row it finds, against the group that row names.
function renderLaneGate(isGroup, groupID, focus, open) {
  var box = document.getElementById('lane-gate');
  var list = document.getElementById('lane-gate-list');
  if (!box || !list) return;

  list.innerHTML = '';
  _gateMarks = [];
  _gateMarksLoaded = false;
  _gateGroupID = 0;
  if (!isGroup) { box.classList.add('hide'); return; }

  // ONE call for the whole section — the group's spots and its lanes' overrides
  // together. Two calls would let the overrides render before the thing they
  // override.
  apiGet('/api/nodes/lane-gate-points?group_id=' + groupID)
    .then(function(data) {
      if (open !== _detailOpen) return;
      var lanes = (data && data.lanes) || [];
      box.classList.remove('hide');
      _gateGroupID = groupID;
      var row = groupWaitRow(groupID, (data && data.group_wait_points) || '', lanes.length);
      list.appendChild(row);
      lanes.forEach(function(lane) { list.appendChild(gateRow(lane)); });
      if (focus) {
        var input = row.querySelector('.group-wait-input');
        if (input) { input.scrollIntoView({ block: 'center' }); input.focus(); }
      }
    })
    .catch(function(err) {
      if (open !== _detailOpen) return;
      console.warn('lane gate: list lanes', err);
      box.classList.add('hide');
    });
}

// groupWaitRow is the PRIMARY control: the block's waiting spots, comma
// separated. It carries data-group-id rather than data-lane-id so the save walk
// can tell the two rows apart and post each against the right node.
//
// A plain text field rather than the lane rows' mark picker. The picker searches
// one name at a time and this is a list; a multi-select widget for a value an
// engineer types once at commissioning is machinery nobody asked for. The save
// still round-trips against the known marks, one entry at a time.
function groupWaitRow(groupID, value, laneCount) {
  var row = document.createElement('div');
  row.className = 'form-group';
  row.style.marginBottom = '14px';
  row.dataset.groupId = groupID;
  row.dataset.saved = value || '';
  row.innerHTML =
    '<label class="text-sm" style="font-weight:600">Waiting spots for this group</label>' +
    '<input type="text" class="text-sm group-wait-input" style="width:100%"' +
    ' value="' + escapeHtml(value || '') + '"' +
    ' placeholder="Comma-separated map points, e.g. AISLE-A-WAIT, AISLE-B-WAIT" autocomplete="off">' +
    '<div class="flex flex-between" style="margin-top:4px;align-items:center">' +
      '<span class="text-muted group-wait-state" style="font-size:0.75rem"></span>' +
      // A group with lanes always keeps a spot (the store refuses the last one
      // going), so Clear is offered only where it can succeed.
      (laneCount ? '' : '<button type="button" class="btn btn-sm" data-action="clearGroupWaitPoints">Clear</button>') +
    '</div>';
  renderGroupWaitState(row, value || '');
  return row;
}

// renderGroupWaitState says what the value MEANS. The count matters on its own:
// a robot that arrives when every spot is taken queues on the floor, and that is
// the fleet's business rather than Core's — but a person choosing the number
// should be told that is the trade they are making.
function renderGroupWaitState(row, value) {
  var s = row.querySelector('.group-wait-state');
  if (!s) return;
  var pts = String(value || '').split(',').map(function(p) { return p.trim(); })
              .filter(function(p) { return p.length > 0; });
  s.textContent = pts.length
    ? pts.length + ' spot' + (pts.length === 1 ? '' : 's') + ' for every lane in this group. ' +
      'A robot waits here until its lane is clear, and its slot is chosen when it goes in.'
    : 'Required before this group can have a lane.';
}

// clearGroupWaitPoints empties the field. It is offered only for a group with
// no lanes, so no robot can be waiting at the spots it clears.
function clearGroupWaitPoints(el) {
  var row = el.closest('[data-group-id]');
  if (!row) return;
  var input = row.querySelector('.group-wait-input');
  input.value = '';
  renderGroupWaitState(row, '');
}

function gateRow(lane) {
  var id = 'gp-' + (++_gateRowSeq);
  var row = document.createElement('div');
  row.className = 'form-group';
  row.style.marginBottom = '10px';
  row.dataset.laneId = lane.lane_id;
  row.dataset.laneName = lane.name;
  row.dataset.saved = lane.point || '';
  row.innerHTML =
    '<label class="text-sm" style="font-weight:600">' + escapeHtml(lane.name) +
      ' <span class="text-muted" style="font-weight:400">— legacy override</span></label>' +
    '<div class="tag-field" style="position:relative">' +
      '<input type="text" class="text-sm gate-point-input" id="' + id + '" style="width:100%"' +
      ' value="' + escapeHtml(lane.point || '') + '"' +
      ' placeholder="Search location marks, or type a name…" autocomplete="off"' +
      ' data-action-input="onGatePointSearch" data-action-focus="onGatePointSearch">' +
      '<div class="tag-dropdown hide gate-point-dropdown"></div>' +
    '</div>' +
    '<div class="flex flex-between" style="margin-top:4px;align-items:center">' +
      '<span class="text-muted gate-point-state" style="font-size:0.75rem"></span>' +
      '<button type="button" class="btn btn-sm" data-action="clearGatePoint">Clear</button>' +
    '</div>';
  renderGateState(row, lane.point || '');
  return row;
}

// renderGateState says what the value MEANS, not what it is. The field already
// shows the name; what a human needs is which of the two behaviours they have
// just chosen for that aisle.
function renderGateState(row, value) {
  var s = row.querySelector('.gate-point-state');
  if (!s) return;
  s.textContent = value
    ? 'Gated — robots wait at ' + value + '.'
    : 'Not gated — orders wait before a robot is sent.';
}

function gateRowOf(el) { return el && el.closest ? el.closest('[data-lane-id]') : null; }

export function onGatePointSearch(el) {
  var row = gateRowOf(el);
  if (!row) return;
  var input = row.querySelector('.gate-point-input');
  renderGateState(row, input.value.trim());
  clearTimeout(_gateSearchTimer);
  // Debounced: a plant scene carries a lot of marks and every keystroke would
  // otherwise be a query.
  _gateSearchTimer = setTimeout(function() { fetchGateMarks(row, input.value.trim()); }, 150);
}

function fetchGateMarks(row, q) {
  apiGet('/api/map/marks?q=' + encodeURIComponent(q))
    .then(function(data) {
      _gateMarks = (data && data.marks) || [];
      _gateMarksLoaded = true;
      renderGateDropdown(row, data && data.truncated, (data && data.matched) || 0);
    })
    .catch(function(err) {
      // A scene that cannot be read must not block configuration: the field still
      // accepts a typed name, which is the sim and emergency path.
      console.warn('lane gate: mark search', err);
      _gateMarks = [];
      _gateMarksLoaded = false;
      renderGateDropdown(row, false, 0);
    });
}

function renderGateDropdown(row, truncated, matched) {
  var dd = row.querySelector('.gate-point-dropdown');
  if (!dd) return;
  if (!_gateMarks.length) {
    dd.innerHTML = '<div class="text-muted" style="padding:6px 8px;font-size:0.75rem">' +
      (_gateMarksLoaded
        ? 'No matching marks in the current map — type a name to use it anyway.'
        : 'Map not available — type a mark name.') +
      '</div>';
    dd.classList.remove('hide');
    return;
  }
  var html = _gateMarks.map(function(m) {
    var sub = [m.label, m.class, m.area].filter(Boolean).join(' · ');
    return '<div class="tag-option" data-action="pickGatePoint" data-mark="' + escapeHtml(m.name) + '">' +
      '<strong>' + escapeHtml(m.name) + '</strong>' +
      (sub ? '<span class="text-muted" style="margin-left:8px;font-size:0.75rem">' + escapeHtml(sub) + '</span>' : '') +
      '</div>';
  }).join('');
  if (truncated) {
    html += '<div class="text-muted" style="padding:6px 8px;font-size:0.75rem">' +
      matched + ' marks match — keep typing to narrow.</div>';
  }
  dd.innerHTML = html;
  dd.classList.remove('hide');
}

export function pickGatePoint(el) {
  var row = gateRowOf(el);
  if (!row || !el.dataset.mark) return;
  row.querySelector('.gate-point-input').value = el.dataset.mark;
  row.querySelector('.gate-point-dropdown').classList.add('hide');
  renderGateState(row, el.dataset.mark);
}

// clearGatePoint takes a lane out of staging, and asks first when robots are
// standing at the point it is about to remove.
export async function clearGatePoint(el) {
  var row = gateRowOf(el);
  if (!row) return;
  var input = row.querySelector('.gate-point-input');
  if (!input.value.trim()) { renderGateState(row, ''); return; }

  var waiting = 0;
  try {
    var data = await apiGet('/api/nodes/lane-waiting?lane_id=' + row.dataset.laneId);
    waiting = (data && data.waiting) || 0;
  } catch (e) {
    console.warn('lane gate: waiting count', e);
  }
  if (waiting > 0) {
    var ok = await uiConfirm(waiting + ' robot' + (waiting === 1 ? ' is' : 's are') +
      ' waiting at ' + row.dataset.laneName + '. ' + (waiting === 1 ? 'It' : 'They') +
      ' will complete under the old rules; new orders will wait before dispatch instead. Clear it?');
    if (!ok) return;
  }
  input.value = '';
  renderGateState(row, '');
}

// saveLaneGatePoints writes every row whose value CHANGED, and is the last place a
// typo is cheap to catch. The value goes to the fleet verbatim as a block
// location: a point that is not on the map kills the waybill at issue time, on the
// floor, with a robot already committed. A confirm here costs a click.
async function saveLaneGatePoints() {
  var box = document.getElementById('lane-gate');
  if (!box || box.classList.contains('hide')) return;

  // THE GROUP ROW FIRST, and against the GROUP's node id. The per-lane rows post
  // against laneId; posting the block's spots against a lane id would write the
  // list onto one lane as a legacy override — which reads as saved, gates that
  // one aisle, and leaves the rest of the block ungated with nothing to say so.
  var groupRow = box.querySelector('[data-group-id]');
  if (groupRow) {
    var groupInput = groupRow.querySelector('.group-wait-input');
    var groupValue = groupInput.value.trim();
    if (groupValue !== (groupRow.dataset.saved || '')) {
      var unknown = [];
      if (_gateMarksLoaded && _gateMarks.length) {
        groupValue.split(',').forEach(function(p) {
          var v = p.trim();
          if (v && !_gateMarks.some(function(m) { return m.name === v; })) unknown.push(v);
        });
      }
      var proceed = true;
      if (unknown.length) {
        proceed = await uiConfirm(unknown.join(', ') + (unknown.length === 1 ? ' is' : ' are') +
          ' not a location mark on the current map. A point the fleet cannot find kills the ' +
          'waybill when the robot is already committed. Save anyway?');
      }
      if (proceed) {
        try {
          await apiPost('/api/nodes/properties/set',
            {node_id: parseInt(groupRow.dataset.groupId, 10), key: 'group_wait_points', value: groupValue});
          groupRow.dataset.saved = groupValue;
        } catch (err) {
          // Stops the save: the form would reload the page and take the reason
          // with it.
          toast('Could not save the waiting spots: ' + err, 'error');
          return false;
        }
      }
    }
  }

  var rows = box.querySelectorAll('[data-lane-id]');
  for (var i = 0; i < rows.length; i++) {
    var row = rows[i];
    var value = row.querySelector('.gate-point-input').value.trim();
    if (value === (row.dataset.saved || '')) continue; // untouched: no write, no audit row

    if (value && _gateMarksLoaded && _gateMarks.length) {
      var known = _gateMarks.some(function(m) { return m.name === value; });
      if (!known) {
        var ok = await uiConfirm('"' + value + '" is not in the current map. Robots sent to a point ' +
          'the fleet does not know will fail at dispatch. Save it for ' + row.dataset.laneName + ' anyway?');
        if (!ok) continue;
      }
    }
    try {
      await apiPost('/api/nodes/properties/set',
        {node_id: parseInt(row.dataset.laneId, 10), key: 'lane_gate_point', value: value});
      row.dataset.saved = value;
    } catch (err) {
      toast('Could not save the waiting point for ' + row.dataset.laneName + ': ' + err, 'error');
    }
  }
}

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
