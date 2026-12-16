import { delegateActions, escapeHtml } from '/static/shared/dom.js';
import { confirm as uiConfirm } from '/static/shared/layer.js';
import { toast } from '/static/shared/notice.js';
import { apiGet, apiPost } from '/static/app.js';
import { send } from '/static/shared/http.js';
import { nodePicker, nodeRows, nodeSource, nodeWhy } from '/static/shared/node-picker.js';

// Kanban section of the node group settings modal: load, render, stage, save.
// A kanban is a node group that declares a level per bin type and a pool per
// carrier family: Core counts its loop, admits every cart of the loop, fetches
// what the loop has lost. A group with a level is one; there is no switch. NOT
// "buffer" in any string a person reads: a loader window's home_kind=buffer is
// a different thing with opposite behaviour. STAGED, THEN FLUSHED ON SAVE,
// unlike the loaders page's mix editor (which posts on each change) whose rows'
// shape and words it shares: everything else in this modal commits on Save,
// and a section that wrote through would make Cancel mean two things.

var _allStations = JSON.parse(document.getElementById('page-data').dataset.edges || '[]');
var _allBinTypes = JSON.parse(document.getElementById('page-data').dataset.binTypes || '[]');

// One screen's worth of staged state. Rebuilt from the server on every open, so
// nothing survives a modal close — a stale level from the last group you looked
// at is exactly the edit nobody would catch.
var _kanban = null;

function blank(nodeID) {
  return {
    nodeID: nodeID,
    // levels: [{bin_type_id, bin_type_code, want,
    // layer_wants: [{layers, want}]}] as edited. layer_wants are the level's wanted heights, told
    // to the unloader; the one at 0 layers is the type's tops & bottoms row, a cap
    // of its own beside the level (a tote type only).
    levels: [],
    // savedLevels: what the server had, for the remove-diff on save.
    savedLevels: [],
    // pools: {family_id: pool} as edited on the family table, savedPools what the server had.
    // Only a changed pool is posted: an untouched one stands at whatever Core says.
    pools: {},
    savedPools: {},
    // sources: [{id, name}], the groups the keeper may pull from, first to last.
    sources: [],
    // processes: [{process_id, nodes:[{id,name}]}] — the picker's contents.
    processes: [],
    // selected: Set of process_id.
    selected: new Set(),
    // orphans: stored support node ids that belong to no listed process. Kept
    // and re-saved rather than dropped: they usually mean the claim topology
    // moved after somebody saved, and silently deleting a supported position is
    // not a thing a render should do.
    orphans: [],
    // storedSupports: the support positions the read answered, sorted. A save
    // posts them as was_supports, and posts process_node_ids only when a
    // process box was touched (touched): the supports are never re-derived
    // from what is drawn. PIN: TestJSUnits (nodes-group.popup.test.js, "the
    // kanban door posts the supports read and never re-derives them")
    storedSupports: [],
    touched: new Set(),
    // savedDraft: kanbanDraft() as the read left it, what a save diffs against.
    savedDraft: null,
    // loaded: the server's answer is in. Until then the section shows this
    // blank state, and a save would write its empty sources and supports.
    loaded: false
  };
}

// renderKanbanSection loads and draws the section, or hides it, and answers
// the load (resolved once the answer is drawn or refused).
//
// Hidden for anything that is not a node group. The group pop-up's Set up…
// opens it (nodes-group.js); it lives in the auth-only #group-modal.
export function renderKanbanSection(isGroupType, nodeID) {
  var box = document.getElementById('nf-kanban');
  if (!box) return Promise.resolve();
  _kanban = null;
  if (!isGroupType || !nodeID) {
    box.classList.add('hide');
    return Promise.resolve();
  }
  box.classList.remove('hide');
  // mine is this open's state. An answer that finds another in _kanban is for
  // an open no longer on screen, this group's earlier one included, and changes
  // nothing (a late failure would hide the section of the group opened since).
  var mine = blank(Number(nodeID));
  _kanban = mine;
  kanbanNodes.set(pageNodes());

  return Promise.all([
    apiGet('/api/nodes/kanban?id=' + nodeID),
    // The picker's contents are a plant-wide fact, not a per-group one, but it
    // is fetched per open rather than once: a claim set that changed while the
    // page was left open is exactly the case where a cached list offers a
    // process that no longer exists.
    apiGet('/api/nodes/process-options').catch(function (err) {
      // A missing claim mirror must not stop the rest of the section from
      // rendering — the level is editable without it.
      console.warn('kanban: process options', err);
      return { processes: [] };
    })
  ]).then(function (res) {
    var cfg = res[0] || {};
    var opts = (res[1] && res[1].processes) || [];
    if (_kanban !== mine) return; // modal moved on
    _kanban.levels = (cfg.levels || []).map(function (l) {
      return {
        bin_type_id: Number(l.bin_type_id), bin_type_code: l.bin_type_code, want: Number(l.want),
        layer_wants: (cfg.layer_wants || []).filter(function (w) {
          return Number(w.bin_type_id) === Number(l.bin_type_id);
        }).map(function (w) { return { layers: Number(w.layers), want: Number(w.want) }; })
      };
    });
    _kanban.savedLevels = _kanban.levels.map(savedLevel);
    _kanban.sources = (cfg.sources || []).map(function (s) {
      return { id: Number(s.source_node_id), name: s.source_node_name };
    });
    _kanban.processes = opts;

    var storedNodes = new Set((cfg.supports || []).map(function (s) { return Number(s.process_node_id); }));
    var claimed = new Set();
    opts.forEach(function (p) {
      var ids = p.nodes.map(function (n) { return Number(n.id); });
      ids.forEach(function (id) { claimed.add(id); });
      // A process counts as selected when every position it names is stored.
      // Partial overlap reads as not-selected on purpose: ticking the box would
      // claim the operator asked for positions they never saw.
      if (ids.length && ids.every(function (id) { return storedNodes.has(id); })) {
        _kanban.selected.add(p.process_id);
      }
    });
    _kanban.orphans = Array.from(storedNodes).filter(function (id) { return !claimed.has(id); });
    _kanban.storedSupports = Array.from(storedNodes).sort(function (a, b) { return a - b; });

    document.getElementById('nf-kanban-strict').checked = !!cfg.strict_sourcing;
    fillStations(cfg.maintenance_station || '');
    renderLevels();
    renderSources();
    renderSupports();
    _kanban.loaded = true;
    _kanban.savedDraft = kanbanDraft();
  }).catch(function (err) {
    if (_kanban !== mine) return; // modal moved on
    console.error('renderKanbanSection', err);
    // Loud, and the section stays hidden. A section rendered from a failed fetch
    // shows an empty level an operator can save, which turns a read error into a
    // configuration change.
    box.classList.add('hide');
    _kanban = null;
    toast('Could not load the kanban settings for this group.', 'error');
  });
}

// savedLevel is what a save diffs a level line against.
function savedLevel(l) {
  return { bin_type_id: l.bin_type_id, want: l.want };
}

// THE PAGE'S NODES, as nodes.html drew them (every node but _TRANSIT), read
// off the tiles once per open of the section (the page redraws tiles as it
// edits them): the one list the section's two group fields draw from, through
// the shared node adapter. NGRP is the one group code (nodes-detail.js).
var kanbanNodes = nodeSource(function () { return pageNodes(); });

function pageNodes() {
  var seen = {};
  var out = [];
  document.querySelectorAll('.node-tile').forEach(function (t) {
    var name = t.dataset.name;
    if (!name || seen[name]) return;
    seen[name] = true;
    out.push({
      id: Number(t.dataset.id), name: name, node_type_code: t.dataset.typeCode || '',
      is_synthetic: t.dataset.synthetic === 'true', enabled: t.dataset.enabled !== 'false',
      parent_id: t.dataset.parentId ? Number(t.dataset.parentId) : null,
    });
  });
  return out;
}

// groupField is what the Overflow and a Source may be: a node group, not this
// one, not a disabled one; `listed` greys one the field already holds.
function groupField(value, listed) {
  return {
    value: value, sections: false,
    only: function (n) { return n.type === 'NGRP'; },
    rule: nodeWhy.any(
      function (n) { return _kanban && String(n.id) === String(_kanban.nodeID) ? 'this group' : ''; },
      nodeWhy.disabled,
      function (n) { return listed && listed(n) ? 'already a source' : ''; }),
  };
}

// otherGroups is the node groups on the page, this one left out: [{id,
// name}], in the adapter's order.
function otherGroups() {
  return (kanbanNodes.rows() || []).filter(function (n) {
    return n.type === 'NGRP' && !(_kanban && String(n.id) === String(_kanban.nodeID));
  }).map(function (n) { return { id: Number(n.id), name: n.name }; })
    .sort(function (a, b) { return a.name < b.name ? -1 : a.name > b.name ? 1 : 0; });
}

function fillStations(current) {
  var sel = document.getElementById('nf-kanban-station');
  if (!sel) return;
  var html = '<option value="">— none —</option>';
  _allStations.forEach(function (e) {
    var id = e.station_uid || '';
    if (!id) return;
    html += '<option value="' + escapeHtml(id) + '">' + escapeHtml(e.display_name || id) + '</option>';
  });
  sel.innerHTML = html;
  // A station that is configured but no longer enrolled must still show. Losing
  // it on render would let the next Save silently clear it.
  if (current && !Array.prototype.some.call(sel.options, function (o) { return o.value === current; })) {
    sel.insertAdjacentHTML('beforeend',
      '<option value="' + escapeHtml(current) + '">' + escapeHtml(current) + ' (not enrolled)</option>');
  }
  sel.value = current;
}

// overflowRows is the groups a plain group's Overflow may name, as the node
// adapter's rows (a row's value is the group's name) over the page's node
// groups, this group and a disabled one greyed. The group pop-up's General
// offers them under its Overflow button, in the picker its Stations and Bin
// types open (nodes-group.js pickOverflow); a kanban has none.
export function overflowRows(groupID) {
  kanbanNodes.set(pageNodes());
  var self = String(groupID);
  return nodeRows(kanbanNodes.rows(), {
    value: 'name', sections: false,
    only: function (n) { return n.type === 'NGRP'; },
    rule: nodeWhy.any(function (n) { return String(n.id) === self ? 'this group' : ''; }, nodeWhy.disabled),
  });
}

// renderLevels draws the declared level, one row per carrier type with its
// wanted heights under it, plus the add row. Same controls and the same vocabulary as the loaders page's carrier mix —
// but the two are not the same promise: a mix is a preference bounded by the
// loader's windows, a level is the number Core holds.
function renderLevels() {
  var host = document.getElementById('nf-kanban-levels');
  if (!host || !_kanban) return;
  var declared = {};
  _kanban.levels.forEach(function (l) { declared[l.bin_type_id] = true; });

  var rows = _kanban.levels.map(function (l) {
    return '<div class="loader-mix-line">'
      + '<span class="loader-chip">' + escapeHtml(l.bin_type_code) + '</span>'
      + '<input type="number" class="form-input loader-mix-want" min="0" value="' + Number(l.want) + '"'
      + ' aria-label="How many ' + escapeHtml(l.bin_type_code) + ' to keep on hand"'
      + ' data-action-change="setKanbanWant" data-bin-type-id="' + l.bin_type_id + '">'
      + '<button type="button" class="btn btn-sm" title="Remove"'
      + ' data-action="removeKanbanLevel" data-bin-type-id="' + l.bin_type_id + '">&times;</button>'
      + '</div>'
      + renderLayerWants(l);
  }).join('');

  var rest = _allBinTypes.filter(function (t) { return !declared[Number(t.id)]; });
  var add = '';
  if (rest.length) {
    add = '<div class="loader-mix-add">'
      + '<select id="nf-kanban-add-type" class="form-input" aria-label="Carrier type">'
      + rest.map(function (t) {
        return '<option value="' + Number(t.id) + '">' + escapeHtml(t.code || t.label || '') + '</option>';
      }).join('')
      + '</select>'
      + '<input type="number" id="nf-kanban-add-want" class="form-input loader-mix-want" min="0" value="1" aria-label="How many">'
      + '<button type="button" class="btn btn-sm" data-action="addKanbanLevel">Add</button>'
      + '</div>';
  }
  host.innerHTML = (rows || '<div class="text-muted" style="font-size:0.75rem">No level declared.</div>') + add;
}

// isToteType says whether a carrier type states its totes per layer: only such
// a type can be wanted at a height, tops & bottoms included.
function isToteType(id) {
  var t = _allBinTypes.find(function (x) { return Number(x.id) === Number(id); });
  return !!(t && Number(t.totes_per_layer) > 0);
}

// renderLayerWants draws one level's wanted heights, for a tote type only. The
// fixed "Tops & bottoms" row is the type's row at 0 layers: how many carts at 0
// the group keeps, a cap of its own beside the level (0 keeps none, and the
// group then refuses one). The heights of 1 or more under it tell the unloader
// what to send a cart back as; they are not added up against the level, and
// the level stays the number Core holds.
function renderLayerWants(l) {
  var id = l.bin_type_id;
  var code = escapeHtml(l.bin_type_code);
  if (!isToteType(id)) return '';
  var tb = (l.layer_wants || []).find(function (w) { return w.layers === 0; });
  var tbRow = '<div class="loader-mix-line" style="margin-left:1.5rem">'
    + '<span class="text-sm">Tops &amp; bottoms</span>'
    + '<input type="number" class="form-input loader-mix-want" min="0" value="' + (tb ? Number(tb.want) : 0) + '"'
    + ' aria-label="How many ' + code + ' tops &amp; bottoms to keep"'
    + ' data-action-change="setKanbanTopsAndBottoms" data-bin-type-id="' + id + '">'
    + '</div>';
  var rows = (l.layer_wants || []).filter(function (w) { return w.layers > 0; }).map(function (w) {
    return '<div class="loader-mix-line" style="margin-left:1.5rem">'
      + '<span class="text-sm">' + Number(w.layers) + ' high</span>'
      + '<input type="number" class="form-input loader-mix-want" min="0" value="' + Number(w.want) + '"'
      + ' aria-label="How many ' + code + ' carts ' + Number(w.layers) + ' high"'
      + ' data-action-change="setKanbanLayerWant" data-bin-type-id="' + id + '"'
      + ' data-layers="' + Number(w.layers) + '">'
      + '<button type="button" class="btn btn-sm" title="Remove this height"'
      + ' data-action="removeKanbanLayerWant" data-bin-type-id="' + id + '"'
      + ' data-layers="' + Number(w.layers) + '">&times;</button>'
      + '</div>';
  }).join('');
  return tbRow + rows
    + '<div class="loader-mix-add" style="margin-left:1.5rem">'
    + '<input type="number" class="form-input loader-mix-want" min="1" placeholder="Layers"'
    + ' id="nf-kanban-add-layers-' + id + '" aria-label="' + code + ' height in layers">'
    + '<span class="text-sm">high, want</span>'
    + '<input type="number" class="form-input loader-mix-want" min="0" value="1"'
    + ' id="nf-kanban-add-layer-want-' + id + '" aria-label="How many ' + code + ' carts at that height">'
    + '<button type="button" class="btn btn-sm" data-action="addKanbanLayerWant"'
    + ' data-bin-type-id="' + id + '">Add height</button>'
    + '</div>';
}

function levelByID(id) {
  return _kanban && _kanban.levels.find(function (l) { return l.bin_type_id === id; });
}

export function addKanbanLayerWant(el) {
  var id = Number(el.getAttribute('data-bin-type-id'));
  var l = levelByID(id);
  if (!l) return;
  var layers = Number((document.getElementById('nf-kanban-add-layers-' + id) || {}).value);
  var n = Number((document.getElementById('nf-kanban-add-layer-want-' + id) || {}).value);
  if (!(layers >= 1) || Math.floor(layers) !== layers) {
    toast('A height is a whole number of layers, 1 or more.', 'warning');
    return;
  }
  if (!(n >= 0)) n = 0;
  var have = l.layer_wants.find(function (w) { return w.layers === layers; });
  if (have) have.want = n;
  else l.layer_wants.push({ layers: layers, want: n });
  l.layer_wants.sort(function (a, b) { return a.layers - b.layers; });
  renderLevels();
}

export function setKanbanLayerWant(el) {
  var l = levelByID(Number(el.getAttribute('data-bin-type-id')));
  if (!l) return;
  var layers = Number(el.getAttribute('data-layers'));
  var n = Number(el.value);
  if (!(n >= 0)) { n = 0; el.value = '0'; }
  l.layer_wants.forEach(function (w) { if (w.layers === layers) w.want = n; });
}

// setKanbanTopsAndBottoms sets the type's tops & bottoms row; 0 removes it,
// so the card offers tops & bottoms only where a group keeps some.
export function setKanbanTopsAndBottoms(el) {
  var l = levelByID(Number(el.getAttribute('data-bin-type-id')));
  if (!l) return;
  var n = Number(el.value);
  if (!(n >= 0) || Math.floor(n) !== n) { n = 0; el.value = '0'; }
  l.layer_wants = l.layer_wants.filter(function (w) { return w.layers !== 0; });
  if (n > 0) l.layer_wants.unshift({ layers: 0, want: n });
}

export function removeKanbanLayerWant(el) {
  var l = levelByID(Number(el.getAttribute('data-bin-type-id')));
  if (!l) return;
  var layers = Number(el.getAttribute('data-layers'));
  l.layer_wants = l.layer_wants.filter(function (w) { return w.layers !== layers; });
  renderLevels();
}

export function addKanbanLevel() {
  if (!_kanban) return;
  var sel = document.getElementById('nf-kanban-add-type');
  var want = document.getElementById('nf-kanban-add-want');
  var id = Number(sel && sel.value);
  if (!id) return;
  var n = Number(want && want.value);
  if (!(n >= 0)) n = 0;
  var t = _allBinTypes.find(function (x) { return Number(x.id) === id; });
  _kanban.levels.push({ bin_type_id: id, bin_type_code: (t && (t.code || t.label)) || String(id), want: n, layer_wants: [] });
  _kanban.levels.sort(function (a, b) { return a.bin_type_code.localeCompare(b.bin_type_code); });
  renderLevels();
}

export function setKanbanWant(el) {
  if (!_kanban) return;
  var id = Number(el.getAttribute('data-bin-type-id'));
  var n = Number(el.value);
  // Zero is a real declared value — "none of this type, on purpose" — so it is
  // kept rather than treated as a removal. Negative is not a smaller level, it
  // is a number nothing can act on.
  if (!(n >= 0)) { n = 0; el.value = '0'; }
  _kanban.levels.forEach(function (l) { if (l.bin_type_id === id) l.want = n; });
}

export function removeKanbanLevel(el) {
  if (!_kanban) return;
  var id = Number(el.getAttribute('data-bin-type-id'));
  _kanban.levels = _kanban.levels.filter(function (l) { return l.bin_type_id !== id; });
  renderLevels();
}

// moveInList returns list with the entry at index i moved by delta, a copy; the
// same list when that would leave the ends. The sources' up and down buttons.
function moveInList(list, i, delta) {
  var to = i + delta;
  if (i < 0 || i >= list.length || to < 0 || to >= list.length) return list;
  var out = list.slice();
  var moved = out.splice(i, 1)[0];
  out.splice(to, 0, moved);
  return out;
}

// sourceRowsHtml draws the sources in order, each with its own up, down and
// remove, and the add row: one group picked and added at a time, the groups
// already listed left out. Nothing here selects more than one.
function sourceRowsHtml(sources, groups) {
  var rows = sources.map(function (s, i) {
    return '<div class="loader-mix-line">'
      + '<span class="text-sm tnum">' + (i + 1) + '.</span>'
      + '<span class="loader-chip">' + escapeHtml(s.name) + '</span>'
      + '<button type="button" class="btn btn-sm" title="Earlier" data-action="moveKanbanSource" data-index="' + i + '" data-delta="-1"'
      + (i === 0 ? ' disabled' : '') + '>&uarr;</button>'
      + '<button type="button" class="btn btn-sm" title="Later" data-action="moveKanbanSource" data-index="' + i + '" data-delta="1"'
      + (i === sources.length - 1 ? ' disabled' : '') + '>&darr;</button>'
      + '<button type="button" class="btn btn-sm" title="Remove" data-action="removeKanbanSource" data-index="' + i + '">&times;</button>'
      + '</div>';
  }).join('');
  var listed = {};
  sources.forEach(function (s) { listed[s.id] = true; });
  var rest = groups.filter(function (g) { return !listed[g.id]; });
  var add = '';
  if (rest.length) {
    add = '<div class="loader-mix-add">'
      + '<div id="nf-kanban-add-source" aria-label="Source group"></div>'
      + '<button type="button" class="btn btn-sm" data-action="addKanbanSource">Add</button>'
      + '</div>';
  }
  return (rows || '<div class="text-muted" style="font-size:0.75rem">No sources: the keeper searches the plant.</div>') + add;
}

// addSourcePicker is the add row's one pick: a group not yet listed.
var addSourcePicker = null;
function renderSources() {
  var host = document.getElementById('nf-kanban-sources');
  if (!host || !_kanban) return;
  host.innerHTML = sourceRowsHtml(_kanban.sources, otherGroups());
  addSourcePicker = null;
  var add = document.getElementById('nf-kanban-add-source');
  if (!add || host.innerHTML.indexOf('nf-kanban-add-source') < 0) return;
  var listed = {};
  _kanban.sources.forEach(function (x) { listed[x.id] = true; });
  addSourcePicker = nodePicker(add, kanbanNodes, groupField('id', function (n) { return listed[Number(n.id)]; }),
    { placeholder: 'Source group' });
}

export function addKanbanSource() {
  if (!_kanban) return;
  var id = Number(addSourcePicker && addSourcePicker.value());
  if (!id) return;
  var g = otherGroups().find(function (x) { return x.id === id; });
  if (g) _kanban.sources.push(g);
  renderSources();
}

export function removeKanbanSource(el) {
  if (!_kanban) return;
  var i = Number(el.getAttribute('data-index'));
  _kanban.sources = _kanban.sources.filter(function (_, at) { return at !== i; });
  renderSources();
}

export function moveKanbanSource(el) {
  if (!_kanban) return;
  _kanban.sources = moveInList(_kanban.sources, Number(el.getAttribute('data-index')), Number(el.getAttribute('data-delta')));
  renderSources();
}

// renderSupports lists PROCESSES, with the positions each one resolves to shown
// underneath. The operator picks a process because that is the thing they can
// point at on the floor; what gets stored is the positions, because a claim
// lives on the Edge and Core cannot read one when it has to decide anything.
function renderSupports() {
  var host = document.getElementById('nf-kanban-supports');
  if (!host || !_kanban) return;
  if (!_kanban.processes.length) {
    host.innerHTML = '<div class="text-muted" style="font-size:0.75rem">'
      + 'No processes have reported claims yet.</div>';
    return;
  }
  var stored = new Set(_kanban.storedSupports);
  var html = _kanban.processes.map(function (p) {
    var names = p.nodes.map(function (n) { return n.name; }).join(', ');
    // A partly covered process is drawn unticked, and says what is stored:
    // its positions stay as read until its box is touched (kanbanDraft).
    // PIN: TestJSUnits (nodes-group.popup.test.js, "a partly covered process
    // says what is stored")
    var have = p.nodes.filter(function (n) { return stored.has(Number(n.id)); }).length;
    if (have && have < p.nodes.length) names += ' \u00b7 ' + have + ' of ' + p.nodes.length + ' saved';
    return '<label class="text-sm" style="display:flex;align-items:flex-start;gap:8px;margin-bottom:6px;cursor:pointer">'
      + '<input type="checkbox" data-action-change="toggleKanbanSupport"'
      + ' data-process-id="' + escapeHtml(p.process_id) + '"'
      + (_kanban.selected.has(p.process_id) ? ' checked' : '') + '>'
      + '<span><strong>' + escapeHtml(p.process_id) + '</strong>'
      + '<span class="text-muted" style="display:block;font-size:0.72rem">' + escapeHtml(names) + '</span>'
      + '</span></label>';
  }).join('');
  if (_kanban.orphans.length) {
    html += '<div class="text-muted" style="font-size:0.72rem;margin-top:6px">'
      + _kanban.orphans.length + ' saved position'
      + (_kanban.orphans.length === 1 ? ' matches' : 's match')
      + ' no known process. Kept as-is — clear them in the claims.</div>';
  }
  host.innerHTML = html;
}

export function toggleKanbanSupport(el) {
  if (!_kanban) return;
  var pid = el.getAttribute('data-process-id');
  _kanban.touched.add(pid);
  if (el.checked) _kanban.selected.add(pid);
  else _kanban.selected.delete(pid);
}

// postConfirmable posts, and when the server answers "carriers are standing
// there" it ASKS and re-posts with force. The ask comes after the request: the
// server alone knows what stands in the group at the save, and asking first
// would mean asking every time or a second copy of the guard here. The
// holds-bins guard is the confirmable one: a rule refusal carries no
// needs_force and throws, since "this group is already a loader's staging
// group" does not become untrue when somebody clicks again.
//
// It posts through shared/http.js's send, notice off: the answer keeps the
// refusal's body (needs_force and drain beside the sentence), and a refusal
// with no sentence of its own reads as send words it (Signed out, Server error
// (502), No answer from the server), never as the proxy's page.
async function postConfirmable(url, body) {
  var res = await send('POST', url, body, { notice: false });
  if (res.ok) return res.body;

  var b = res.body || {};
  if (!b.needs_force) throw res.error;

  var msg = b.error || 'This change affects carriers standing in the group.';
  if (b.drain && b.drain.length) {
    msg += '\n\nAlso already on their way: ' + b.drain.join('; ');
  }
  if (!await uiConfirm(msg + '\n\nSave anyway?')) {
    // Not an error — the operator answered. Nothing further is posted for this
    // step and the rest of the flush carries on, which is the point of flushing
    // per-thing rather than all at once.
    return null;
  }
  var forced = {};
  Object.keys(body).forEach(function (k) { forced[k] = body[k]; });
  forced.force = true;
  var again = await send('POST', url, forced, { notice: false });
  if (!again.ok) throw again.error;
  return again.body;
}

// confirmAllowedBinsNarrowing asks before the node form posts a narrower Allowed
// Bins set at a kanban, and returns whether to go ahead.
//
// The form navigates, so the server cannot ask — a 409 there replaces the page
// with an error document. It answers the question here and carries the answer in
// as `force`; the form handler runs the same guard regardless, so a caller that
// skips this is still refused.
//
// Returns true when there is nothing to ask about, which is the overwhelmingly
// common case: any non-group node, any widening, any group holding nothing.
export async function confirmAllowedBinsNarrowing(nodeID, binTypeIDs, form) {
  if (!nodeID) return true;
  var res;
  try {
    res = await apiPost('/api/nodes/kanban/check-types',
      { node_id: Number(nodeID), bin_type_ids: binTypeIDs.map(Number) });
  } catch (err) {
    // A check that could not run must not silently become a pass — but it also
    // must not block an ordinary save on an ordinary node. The server-side
    // guard is the authority either way; this one only buys the dialog.
    console.warn('allowed bins: holds-bins check', err);
    return true;
  }
  if (!res || !res.blocked) return true;
  if (!await uiConfirm(res.blocked + '\n\nSave anyway?')) return false;
  if (form) {
    var inp = document.createElement('input');
    inp.type = 'hidden';
    inp.name = 'force';
    inp.value = 'on';
    form.appendChild(inp);
  }
  return true;
}

// kanbanDraft is the open group's editor as it stands, for the pop-up's dirty
// test and for kanbanSaveBody: null until its read is in. supports is what a
// save would leave stored: the positions read, with every position of a
// process box touched added (ticked) or taken out (unticked); an untouched
// box changes nothing, a partly covered process included. pools lists only
// the family pools edited.
export function kanbanDraft() {
  if (!_kanban || !_kanban.loaded) return null;
  var ids = new Set(_kanban.storedSupports);
  _kanban.processes.forEach(function (p) {
    if (!_kanban.touched.has(p.process_id)) return;
    var on = _kanban.selected.has(p.process_id);
    p.nodes.forEach(function (n) { if (on) ids.add(Number(n.id)); else ids.delete(Number(n.id)); });
  });
  var strict = document.getElementById('nf-kanban-strict');
  var station = document.getElementById('nf-kanban-station');
  return {
    strict: !!(strict && strict.checked),
    station: station ? station.value : '',
    levels: _kanban.levels.map(function (l) {
      return { bin_type_id: l.bin_type_id, want: l.want,
        layer_wants: l.layer_wants.map(function (w) { return { layers: w.layers, want: w.want }; }) };
    }),
    sources: _kanban.sources.map(function (x) { return x.id; }),
    supports: Array.from(ids).sort(function (x, y) { return x - y; }),
    pools: Object.keys(_kanban.pools).filter(function (id) { return _kanban.pools[id] !== _kanban.savedPools[id]; })
      .map(function (id) { return { family_id: Number(id), pool: _kanban.pools[id] }; }),
  };
}

// kanbanSaveBody is the one KanbanSave POST /api/nodes/kanban/save takes: the
// group, was_supports (the positions read, so a save over a change made since
// is refused), and only the parts that differ from the read. null when the
// editor is not loaded; a body with nothing but those two keys changes nothing.
function kanbanSaveBody() {
  var now = kanbanDraft();
  if (!now) return null;
  var was = _kanban.savedDraft;
  var body = { group_node_id: _kanban.nodeID, was_supports: _kanban.storedSupports.slice() };
  if (now.strict !== was.strict) body.strict_sourcing = now.strict;
  if (now.station !== was.station) body.maintenance_station = now.station;
  var before = {};
  was.levels.forEach(function (l) { before[l.bin_type_id] = JSON.stringify(l); });
  var lines = now.levels.filter(function (l) { return before[l.bin_type_id] !== JSON.stringify(l); });
  if (lines.length) body.levels = lines;
  var still = {};
  now.levels.forEach(function (l) { still[l.bin_type_id] = true; });
  var gone = was.levels.filter(function (l) { return !still[l.bin_type_id]; }).map(function (l) { return l.bin_type_id; });
  if (gone.length) body.remove_levels = gone;
  if (JSON.stringify(now.supports) !== JSON.stringify(was.supports)) body.process_node_ids = now.supports;
  if (JSON.stringify(now.sources) !== JSON.stringify(was.sources)) body.source_node_ids = now.sources;
  if (now.pools.length) body.pools = now.pools;
  return body;
}

// saveKanban writes the open group's editor in one post, all or nothing
// (POST /api/nodes/kanban/save, service.KanbanSave), and only when something in
// it changed. It answers true once saved or with nothing to save; false when the
// post was refused or failed, with the reason on the notice; and null when the
// person answered no to "Save anyway?": nothing was written, and the editor
// keeps its changes. Once saved, what it wrote is the read the next save diffs
// against. PIN: TestJSUnits (nodes-group.popup.test.js, "answered no")
export async function saveKanban() {
  var box = document.getElementById('nf-kanban');
  if (!box || box.classList.contains('hide') || !_kanban || !_kanban.loaded) return true;
  var mine = _kanban;
  var body = kanbanSaveBody();
  if (Object.keys(body).length <= 2) return true;
  var now = kanbanDraft();
  var res;
  try {
    res = await postConfirmable('/api/nodes/kanban/save', body);
  } catch (err) {
    // A refusal arrives as the server's sentence alone, shown as-is: it
    // already names the setting ("GRP-A is already the staging group for
    // loader CT-L" is the whole message).
    toast('' + err, 'error', { sticky: true });
    return false;
  }
  if (res === null) return null;
  var warnings = (res && res.warnings) || [];
  if (res && res.drain && res.drain.length) {
    warnings.push(res.drain.length + ' order' + (res.drain.length === 1 ? '' : 's')
      + ' already sourcing here will still be served: ' + res.drain.join('; '));
  }
  // Sticky: a warning is a sentence about the plant's configuration, and the
  // default toast is gone in three seconds.
  warnings.forEach(function (m) { toast(m, 'warning', { sticky: true }); });
  if (_kanban === mine) {
    mine.storedSupports = now.supports.slice();
    mine.touched.clear();
    mine.savedLevels = mine.levels.map(savedLevel);
    mine.savedPools = Object.assign({}, mine.pools);
    mine.savedDraft = kanbanDraft();
  }
  return true;
}

delegateActions(document.body, {
  addKanbanLayerWant,
  addKanbanLevel,
  addKanbanSource,
  moveKanbanSource,
  removeKanbanLayerWant,
  removeKanbanLevel,
  removeKanbanSource,
  setKanbanLayerWant,
  setKanbanPool,
  setKanbanTopsAndBottoms,
  setKanbanWant,
  toggleKanbanSupport
}, { events: ['click', 'change'] });

// ── The keeper's levels ─────────────────────────────────────────────────────
// The keeper's last tick for one kanban. Per family: pool, minimum, where its
// carts are, the room that admits it, and the floaters. Per type: want − here −
// on the line − asked − coming − at the windows = short, term by term, since a
// group short and quiet has opposite explanations a single pill would hide.
// HIDDEN with nothing to say (no tick yet, or not a kanban); read without a
// session too. "WAITING ON" prints the ask's own queue sentence, with the
// engineer's queue cause in the title, then held_by beside the gap it explains,
// then surplus_cause; an ask with no sentence prints its cause as itself.
var _keeperFor = '';

export function renderKeeperLevels(groupName, nodeID) {
  var box = document.getElementById('keeper-levels');
  var body = document.getElementById('keeper-levels-body');
  var note = document.getElementById('keeper-levels-note');
  var families = document.getElementById('keeper-families-body');
  var familyNote = document.getElementById('keeper-families-note');
  if (!box || !body) return;
  box.classList.add('hide');
  body.innerHTML = '';
  if (note) note.innerHTML = '';
  if (families) families.innerHTML = '';
  if (familyNote) familyNote.innerHTML = '';
  _keeperFor = groupName || '';
  if (!groupName) return;
  apiGet('/api/nodes/kanban/levels').then(function (all) {
    if (_keeperFor !== groupName) return; // the modal moved on
    var rows = (Array.isArray(all) ? all : []).filter(function (r) { return r.group_node === groupName; });
    if (!rows.length) return;
    rows.sort(function (a, b) {
      return (b.gap || 0) - (a.gap || 0) || String(a.bin_type_code).localeCompare(String(b.bin_type_code));
    });
    body.innerHTML = rows.map(keeperRowHtml).join('');
    if (note) note.innerHTML = keeperNoteHtml(rows);
    box.classList.remove('hide');
    if (nodeID) renderKanbanFamilies(groupName, nodeID);
  }).catch(function (err) {
    // A failed read leaves the block hidden: the level editor above still works.
    console.warn('keeper levels', err);
  });
}

// renderKanbanFamilies draws the family table beside the type table: the keeper's last tick
// for where the carts are, the page's read for pool, minimum and room, joined on the family.
function renderKanbanFamilies(groupName, nodeID) {
  var body = document.getElementById('keeper-families-body');
  var note = document.getElementById('keeper-families-note');
  if (!body) return;
  apiGet('/api/nodes/kanban/families?group_node_id=' + nodeID).then(function (res) {
    if (_keeperFor !== groupName) return; // the modal moved on
    var rows = mergeFamilies((res && res.families) || [], (res && res.found) || []);
    if (_kanban && _kanban.nodeID === Number(nodeID)) {
      rows.forEach(function (r) {
        _kanban.pools[r.family_id] = r.pool;
        _kanban.savedPools[r.family_id] = r.pool;
      });
    }
    var editable = !!(_kanban && _kanban.nodeID === Number(nodeID));
    body.innerHTML = rows.map(function (r) { return familyRowHtml(r, editable); }).join('');
    if (note) note.innerHTML = familyNoteHtml(rows);
  }).catch(function (err) {
    // The type table above stands without it.
    console.warn('kanban families', err);
  });
}

// mergeFamilies joins the two reads on the family: rows from the save's arithmetic, and found
// from the tick. A family standing in the loop that the kanban does not level comes from the
// tick alone, with a pool of 0: every cart of it is a stranger.
export function mergeFamilies(rows, found) {
  var out = [];
  var seen = {};
  rows.forEach(function (r) {
    var f = found.find(function (x) { return x.family_id === r.family_id; }) || {};
    seen[r.family_id] = true;
    out.push(Object.assign({}, f, r));
  });
  found.forEach(function (f) {
    if (!seen[f.family_id]) out.push(Object.assign({ room: 0, minimum: 0, pool: 0 }, f));
  });
  return out;
}

export function familyRowHtml(r, editable) {
  var pool = editable
    ? '<input type="number" class="form-input loader-mix-want" min="0" value="' + (r.pool || 0) + '"'
      + ' aria-label="Pool of ' + escapeHtml(r.family || '') + '"'
      + ' data-action-change="setKanbanPool" data-family-id="' + Number(r.family_id) + '">'
    : String(r.pool || 0);
  var found = r.found || 0;
  var foundCell = found === (r.pool || 0)
    ? '<td class="rh-num">' + found + '</td>'
    : '<td class="rh-num kanban-short">' + found + '</td>';
  return '<tr>'
    + '<td>' + escapeHtml(r.family || '') + '</td>'
    + '<td class="rh-num">' + pool + '</td>'
    + '<td class="rh-num">' + (r.minimum || 0) + '</td>'
    + foundCell
    + '<td class="rh-num">' + (r.slot || 0) + '</td>'
    + '<td class="rh-num">' + (r.line || 0) + '</td>'
    + '<td class="rh-num">' + (r.window || 0) + '</td>'
    + '<td class="rh-num">' + (r.flight || 0) + '</td>'
    + '<td class="rh-num">' + (r.room || 0) + '</td>'
    + '<td class="rh-num">' + (r.floaters || 0) + '</td>'
    + '</tr>';
}

// familyNoteHtml is what the numbers cannot say: which cart to send home, what has left the loop,
// what a return will not fit, and what the plant accepted by standing at its minimum.
export function familyNoteHtml(rows) {
  var lines = [];
  rows.forEach(function (r) {
    var name = escapeHtml(r.family || '');
    (r.strangers || []).forEach(function (s) { lines.push(escapeHtml(s) + ': past the pool of ' + name); });
    if (r.lost) lines.push(r.lost + ' of ' + name + ' left the loop');
    if (r.unowned) lines.push(r.unowned + ' of ' + name + ' in flight, unowned');
    if (r.cannot_cover) lines.push(r.cannot_cover + ' of ' + name + ' cannot be covered: ' + (r.pool || 0) + ' carts on ' + (r.room || 0) + ' slots');
    if (r.pool < r.minimum) lines.push(name + ' is under its minimum: the line eats the mix');
    if (!r.pool_declared && r.pool) lines.push(name + ' stands at its minimum: nobody has typed a pool');
    if (r.dips) lines.push(name + ': running level dips by ' + r.dips + ' during unloads');
  });
  return lines.map(function (l) { return '<div>' + l + '</div>'; }).join('');
}

export function keeperRowHtml(r) {
  var gap = r.gap || 0;
  // Short is the only coloured number on the row. A gap of 0 or less is not
  // "good" needing a green tick, it is nothing happening.
  var shortTitle = r.held_by
    ? 'Core is short ' + gap + ' and is held: ' + escapeHtml(r.held_by)
    : 'Core is short ' + gap + ' and has asks out or is placing them';
  var gapCell = gap > 0
    ? '<td class="rh-num kanban-short" title="' + shortTitle + '">' + gap + '</td>'
    : '<td class="rh-num text-muted" title="the level is covered">0</td>';
  var parked = r.oldest_ask_cause
    ? '<span class="tnum" title="the longest-waiting ask against this level has been parked '
      + escapeHtml(r.oldest_ask_age || '') + ' (' + escapeHtml(r.oldest_ask_cause) + ')">'
      + escapeHtml(r.oldest_ask_reason || r.oldest_ask_cause) + ' &middot; ' + escapeHtml(r.oldest_ask_age || '') + '</span>'
    : '';
  var held = r.held_by ? '<span>' + escapeHtml(r.held_by) + '</span>' : '';
  var surplus = r.surplus_cause ? '<span>' + escapeHtml(r.surplus_cause) + '</span>' : '';
  var says = [parked, held, surplus].filter(Boolean).join('<br>');
  var waiting = says
    || '<span class="text-muted" title="nothing parked — every ask this level made is moving">&mdash;</span>';
  var driving = (r.running_processes || []).length
    ? escapeHtml(r.running_processes.join(', '))
    : '<span class="text-muted">&mdash;</span>';
  return '<tr>'
    + '<td>' + escapeHtml(r.bin_type_code || '') + '</td>'
    + '<td class="rh-num">' + (r.want || 0) + '</td>'
    + '<td class="rh-num">' + (r.base || 0) + '</td>'
    + '<td>' + driving + '</td>'
    + '<td class="rh-num">' + (r.resident || 0) + '</td>'
    + '<td class="rh-num">' + (r.held || 0) + '</td>'
    + '<td class="rh-num">' + (r.asked || 0) + '</td>'
    + '<td class="rh-num">' + (r.coming || 0) + '</td>'
    + '<td class="rh-num">' + (r.lit || 0) + '</td>'
    + gapCell
    + '<td>' + waiting + '</td>'
    + '</tr>';
}

// keeperNoteHtml is what is true of the kanban and of no one row: the processes the want cannot
// read a type for. Every row carries the same values.
export function keeperNoteHtml(rows) {
  var r = rows[0];
  if (!r) return '';
  var lines = [];
  if ((r.nothing_processes || []).length) {
    lines.push(escapeHtml(r.nothing_processes.join(', ')) + ' runs a part with no one carrier type, which counts for nothing');
  }
  if ((r.fallback_processes || []).length) {
    lines.push(escapeHtml(r.fallback_processes.join(', ')) + ' is changing over to a style with no carrier type, so it counts on its active style');
  }
  return lines.map(function (l) { return '<div>' + l + '</div>'; }).join('');
}

// setKanbanPool stages a family's pool. Flushed on Save, as the rest of the section is.
export function setKanbanPool(el) {
  if (!_kanban) return;
  var pool = Number(el.value);
  if (!(pool >= 0) || Math.floor(pool) !== pool) {
    el.value = String(_kanban.pools[el.dataset.familyId] || 0);
    return;
  }
  _kanban.pools[el.dataset.familyId] = pool;
}
