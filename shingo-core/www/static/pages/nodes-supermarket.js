import { delegateActions, el, escapeHtml } from '/static/shared/dom.js';
import { hideModal, showModal } from '/static/shared/layer.js';
import { toast } from '/static/shared/notice.js';
import { send } from '/static/shared/http.js';
import { apiPost, enterSubmits } from '/static/app.js';
import { openNodeModal } from '/static/pages/nodes-detail.js';

// Supermarket / node-group hierarchy: the New node group modal, the cards
// (buildHierarchy converts the flat tile grid into one smkt-group card per
// group; redrawGroup draws one again from a read) and their drag, a client of
// the layout door. It reads isAuth from #page-data itself.

var isAuth = document.getElementById('page-data').dataset.authenticated === 'true';

/* --- Node Group modal --- */
function openNgrpModal() {
  document.getElementById('ngrp-name').value = '';
  document.getElementById('ngrp-result').innerHTML = '';
  showModal('ngrp-modal');
  document.getElementById('ngrp-name').focus();
}
function closeNgrpModal() { hideModal('ngrp-modal'); }

function createNodeGroup() {
  var name = document.getElementById('ngrp-name').value.trim();
  if (!name) { document.getElementById('ngrp-name').focus(); return; }
  var result = document.getElementById('ngrp-result');
  result.textContent = 'Creating...';
  apiPost('/api/nodegroup/create', { name: name })
    .then(function(data) {
      if (data.error) { result.innerHTML = '<span style="color:var(--danger)">' + escapeHtml(data.error) + '</span>'; return; }
      result.innerHTML = '<span style="color:var(--success)">Created!</span>';
      setTimeout(function() { location.reload(); }, 800);
    })
    .catch(function(e) { result.innerHTML = '<span style="color:var(--danger)">Error: ' + e + '</span>'; });
}

function closeGroupMap() { hideModal('group-map-modal'); }

/* --- Drag & Drop --- */
var _dragNodeID = null;

// wireTile makes a node's tile a drag source (a group's own tile is not one:
// a group is not a slot).
function wireTile(tile) {
  if (!isAuth || tile.dataset.synthetic === 'true') return;
  tile.setAttribute('draggable', 'true');
  tile.addEventListener('dragstart', onDragStart);
  tile.addEventListener('dragend', onDragEnd);
}

// wireCard wires one card's tiles, its drop targets and its header. Group
// headers are a drag source of their own: a station's place slots ("Fulls
// come from", "Empties go to", ...) take a whole group. They carry
// application/x-node-group alone, no text/plain, so no drop target here takes
// one for a node.
function wireCard(card) {
  if (!isAuth) return;
  card.querySelectorAll('.smkt-lane-slots .node-tile').forEach(wireTile);
  card.querySelectorAll('.smkt-lane-slots').forEach(function(container) {
    container.addEventListener('dragover', onDragOver);
    container.addEventListener('dragleave', onDragLeave);
    container.addEventListener('drop', onDrop);
  });
  var hdr = card.querySelector('.smkt-header');
  if (hdr) {
    hdr.setAttribute('draggable', 'true');
    hdr.addEventListener('dragstart', onGroupDragStart);
  }
}

function initDragAndDrop() {
  if (!isAuth) return;
  var grid = document.getElementById('tile-grid');
  if (!grid) return;
  grid.querySelectorAll('.node-tile').forEach(function(tile) {
    if (!tile.classList.contains('smkt-absorbed')) wireTile(tile);
  });

  var dropArea = document.getElementById('nodes-drop-area');
  if (dropArea) {
    dropArea.addEventListener('dragover', onDragOverArea);
    dropArea.addEventListener('dragleave', onDragLeave);
    dropArea.addEventListener('drop', onDropGrid);
  }
}

function onDragStart(e) {
  _dragNodeID = this.dataset.id;
  this.classList.add('dragging');
  e.dataTransfer.effectAllowed = 'move';
  e.dataTransfer.setData('text/plain', this.dataset.id);
}

function onGroupDragStart(e) {
  var group = this.closest('.smkt-group');
  var nameEl = this.querySelector('.smkt-name');
  if (!group || !nameEl) return;
  e.dataTransfer.effectAllowed = 'link';
  e.dataTransfer.setData('application/x-node-group', nameEl.textContent);
}

// isGroupDrag: a group header is being dragged. The grid and the lane slots
// ignore it — a group is placed only by naming it on a station's box.
function isGroupDrag(e) {
  var types = (e.dataTransfer && e.dataTransfer.types) || [];
  return Array.prototype.indexOf.call(types, 'application/x-node-group') >= 0;
}

function onDragEnd(e) {
  this.classList.remove('dragging');
  document.querySelectorAll('.drop-target').forEach(function(el) { el.classList.remove('drop-target'); });
}

function onDragOver(e) {
  if (isGroupDrag(e)) return;
  e.preventDefault();
  e.dataTransfer.dropEffect = 'move';
  this.classList.add('drop-target');
}

function onDragOverArea(e) {
  if (e.target.closest('.smkt-lane-slots') || isGroupDrag(e)) return;
  e.preventDefault();
  e.dataTransfer.dropEffect = 'move';
  document.getElementById('tile-grid').classList.add('drop-target');
}

function onDragLeave(e) {
  this.classList.remove('drop-target');
}

function onDrop(e) {
  e.preventDefault();
  e.stopPropagation();
  this.classList.remove('drop-target');
  if (isGroupDrag(e)) return;
  var nodeID = parseInt(e.dataTransfer.getData('text/plain'));
  if (!nodeID) return;

  var laneSection = this.closest('.smkt-lane');
  if (!laneSection) return;
  var isDirectSection = laneSection.classList.contains('ngrp-direct');
  var targetID = parseInt(laneSection.dataset.laneId);
  var groupID = parseInt(laneSection.dataset.groupId);
  if (!targetID || !groupID) return;

  var tiles = this.querySelectorAll('.node-tile[draggable="true"]');
  var insertIdx = 0;
  var placed = false;
  for (var i = 0; i < tiles.length; i++) {
    if (parseInt(tiles[i].dataset.id) === nodeID) continue;
    var rect = tiles[i].getBoundingClientRect();
    if (!placed && e.clientX < rect.left + rect.width / 2) { placed = true; break; }
    insertIdx++;
  }
  moveInLayout(nodeID, groupID, isDirectSection ? 0 : targetID, insertIdx);
}

function onDropGrid(e) {
  if (e.target.closest('.smkt-lane-slots')) return;
  e.preventDefault();
  document.getElementById('tile-grid').classList.remove('drop-target');
  this.classList.remove('drop-target');
  if (isGroupDrag(e)) return;
  var nodeID = parseInt(e.dataTransfer.getData('text/plain'));
  if (!nodeID) return;
  var from = _groupOf[nodeID];
  if (!from) return;
  moveInLayout(nodeID, from, -1, 0);
}

// moveInLayout is the card's drag, as a client of the layout door (POST
// /api/nodegroup/layout): it reads the group the node is dropped into, puts
// the node there (laneID 0: the group's separate spots, at the end; a lane:
// at index, front to back; -1: out of the group), and posts that group's whole
// layout against the version read. A node from another group is taken out of
// it in the same write (the door's), and one dropped out of a group is posted
// as that group's layout without it. A refusal is the door's sentence; nothing
// on the page moved, so nothing is put back. Once written, both groups' cards
// are drawn again from a fresh read: no reload. A save that names an order
// issued to a changed slot while it saved (the door's issued) says it once, on
// a notice that stays.
// PIN: TestCorePickerPins (core-pickers/supermarket-page.txt)
function moveInLayout(nodeID, groupID, laneID, index) {
  var from = _groupOf[nodeID] || 0;
  send('GET', '/api/nodegroup/layout?id=' + groupID, null, { notice: false }).then(function(res) {
    if (!res.ok || !res.body) { toast('Could not read the group: ' + res.error, 'error'); return null; }
    var read = res.body;
    var direct = (read.direct || []).map(function(n) { return Number(n.id); }).filter(function(id) { return id !== nodeID; });
    var lanes = (read.lanes || []).map(function(l) {
      return { id: Number(l.id), name: l.name, slots: (l.slots || []).map(function(s) { return Number(s.id); }).filter(function(id) { return id !== nodeID; }) };
    });
    if (laneID === 0) direct.push(nodeID);
    else if (laneID > 0) {
      var lane = lanes.filter(function(l) { return l.id === laneID; })[0];
      if (!lane) { toast('That lane is no longer in the group.', 'error'); return null; }
      lane.slots.splice(Math.min(index, lane.slots.length), 0, nodeID);
    }
    return send('POST', '/api/nodegroup/layout', {
      group_id: groupID, was: read.version, direct: direct, lanes: lanes, wait_points: read.wait_points || []
    }, { notice: false });
  }).then(function(res) {
    if (!res) return;
    if (!res.ok) { toast(res.error, 'error'); return; }
    if (res.body && res.body.issued) toast(res.body.issued, 'warning', { sticky: true });
    refreshGroup(groupID);
    if (from && from !== groupID) refreshGroup(from);
  });
}

// groupSummary is the count on a group's header, in plant words, naming only
// what the group has: "11 nodes", "4 lanes · 12 slots", not "0 lanes, 0
// slots". An empty group returns '' and its body says so instead.
function groupSummary(laneCount, slotCount, nodeCount) {
  function n(count, word) { return count + ' ' + word + (count === 1 ? '' : 's'); }
  var parts = [];
  if (laneCount > 0) parts.push(n(laneCount, 'lane'), n(slotCount, 'slot'));
  if (nodeCount > 0) parts.push(n(nodeCount, 'node'));
  return parts.join(' · ');
}

// sectionHead draws the page's one section title (the shared .section-head
// h2) with its count beside it, for the sections this module builds.
function sectionHead(title, count) {
  var head = document.createElement('div');
  head.className = 'section-head node-section-head';
  var h2 = document.createElement('h2');
  h2.textContent = title + ' ';
  var c = document.createElement('span');
  c.className = 'node-section-count';
  c.textContent = String(count);
  h2.appendChild(c);
  head.appendChild(h2);
  return head;
}

// byLaneName orders lane tiles by name in natural order, so Lane_2 sorts
// before Lane_10 whether or not the names are zero-padded.
function byLaneName(a, b) {
  return (a.dataset.name || '').localeCompare(b.dataset.name || '', undefined, { numeric: true, sensitivity: 'base' });
}

/* --- The group cards --- */

// _groupOf is each grouped node's group id, as the cards were last drawn: the
// group a drag out of a card takes the node from.
var _groupOf = {};

// MAP_MARKS is a card's badge, drawn only for an exception: the worst of what
// the map says about the group, as Core works it out (the page's
// GroupMapMarks, data-map-mark on the group's tile; after a save, the layout
// read's map.mark). The screen keeps no copy of the rule. A badge whose words
// turn on the card's lanes is a function of how many (markWords): the lane, or
// a lane of several, as the pop-up's Lanes title says it. Every mark Core can
// send has a key here.
// PIN: TestJSUnits (nodes-group.popup.test.js, "a waiting spot with no route to the lane"),
// TestMark_EveryKindHasACardBadge (scenerow)
var MAP_MARKS = {
  'row': 'Map shows a row', 'differs': 'Map differs', 'spot-missing': 'Waiting spot not on map',
  'spot-no-route': function(lanes) { return 'Waiting spot has no route to ' + (lanes > 1 ? 'a lane' : 'the lane'); }
};

// markWords is the badge for Core's mark on a card of this many lanes, or
// undefined when the mark has none.
function markWords(mark, lanes) {
  var w = Object.prototype.hasOwnProperty.call(MAP_MARKS, mark) ? MAP_MARKS[mark] : undefined;
  return typeof w === 'function' ? w(lanes) : w;
}

function tileByID(id) { return document.querySelector('.node-tile[data-id="' + id + '"]'); }

// modelFromTiles is a group's card as the page's tiles hold it: its lanes in
// name order with their slots front to back, its separate spots, and the
// other synthetic children the card absorbs.
function modelFromTiles(grpTile, tilesByID) {
  var grpId = grpTile.dataset.id;
  var lanes = [], direct = [], others = [];
  Object.keys(tilesByID).forEach(function(id) {
    var tile = tilesByID[id];
    if (tile.dataset.parentId !== grpId) return;
    if (tile.dataset.typeCode === 'LANE') lanes.push(tile);
    else if (tile.dataset.synthetic !== 'true') direct.push(tile);
    else others.push(tile);
  });
  // Lanes in name order, numbers counted as numbers (Lane_01, 02 … 15, 16),
  // not the id order an id-keyed map's keys would give.
  lanes.sort(byLaneName);
  return {
    direct: direct, others: others,
    lanes: lanes.map(function(lane) {
      var slots = [];
      Object.keys(tilesByID).forEach(function(id) {
        if (tilesByID[id].dataset.parentId === lane.dataset.id) slots.push(tilesByID[id]);
      });
      slots.sort(function(a, b) { return (parseInt(a.dataset.depth) || 0) - (parseInt(b.dataset.depth) || 0); });
      return { id: lane.dataset.id, name: lane.dataset.name, tile: lane, slots: slots };
    })
  };
}

// modelFromRead is a group's card as a layout read holds it (GET
// /api/nodegroup/layout): a lane made since the page loaded has no tile.
function modelFromRead(read) {
  var lanes = (read.lanes || []).map(function(l) {
    return { id: String(l.id), name: l.name, tile: tileByID(l.id),
      slots: (l.slots || []).map(function(s) { return tileByID(s.id); }).filter(Boolean) };
  });
  lanes.sort(function(a, b) { return byLaneName({ dataset: a }, { dataset: b }); });
  return { lanes: lanes, others: [],
    direct: (read.direct || []).map(function(n) { return tileByID(n.id); }).filter(Boolean) };
}

function endWord(text) {
  var s = document.createElement('span');
  s.className = 'text-muted smkt-end';
  s.textContent = text;
  return s;
}

// buildCard draws one group's card from its model. A lane's slots run Front to
// Back with their depth; the badge is drawn only when the map disagrees.
function buildCard(grpTile, model) {
  var grpId = grpTile.dataset.id;
  var lanes = model.lanes, directChildren = model.direct;
  var totalSlots = lanes.reduce(function(n, l) { return n + l.slots.length; }, 0);
  var hasWaitingSpots = grpTile.dataset.waitingSpots === 'true';

  var group = document.createElement('div');
  group.className = 'smkt-group';
  group.dataset.smktId = grpId;

  var summary = groupSummary(lanes.length, totalSlots, directChildren.length);
  var isEmpty = lanes.length === 0 && directChildren.length === 0;
  var mark = markWords(grpTile.dataset.mapMark || '', lanes.length);

  var header = document.createElement('div');
  header.className = 'smkt-header';
  header.innerHTML = '<span class="smkt-arrow">&#9660;</span>'
    + '<span class="smkt-name">' + escapeHtml(grpTile.dataset.name) + '</span>'
    + (mark ? '<span class="badge badge-flagged">' + escapeHtml(mark) + '</span>' : '')
    + '<span class="smkt-summary">' + escapeHtml(summary) + '</span>';
  header.addEventListener('click', function(e) {
    if (e.target.classList.contains('smkt-name')) return;
    group.classList.toggle('smkt-collapsed');
  });
  header.querySelector('.smkt-name').addEventListener('click', function(e) {
    e.stopPropagation();
    openNodeModal(grpTile);
  });
  group.appendChild(header);

  var body = document.createElement('div');
  body.className = 'smkt-body';

  if (directChildren.length > 0 || isAuth) {
    var directSection = document.createElement('div');
    directSection.className = 'smkt-lane ngrp-direct';
    directSection.dataset.laneId = grpId;
    directSection.dataset.groupId = grpId;
    // The caption only earns its place beside lanes: in a group with no
    // lanes every node is "not in a lane", and the header already counts
    // them.
    if (lanes.length > 0) {
      var directHeader = document.createElement('div');
      directHeader.className = 'smkt-lane-header';
      directHeader.dataset.laneName = 'Not in a lane';
      directHeader.textContent = 'Not in a lane (' + directChildren.length + ')';
      directSection.appendChild(directHeader);
    }
    var directContainer = document.createElement('div');
    directContainer.className = 'smkt-lane-slots';
    directContainer.dataset.laneId = grpId;
    directChildren.forEach(function(child) {
      child.querySelectorAll('.slot-depth').forEach(function(b) { b.remove(); });
      _groupOf[child.dataset.id] = Number(grpId);
      directContainer.appendChild(child);
    });
    if (isEmpty) {
      var hint = document.createElement('span');
      hint.className = 'node-group-empty';
      hint.textContent = hasWaitingSpots
        ? 'No nodes yet. Drag a node here, or add a lane.'
        : 'No nodes yet. Drag a node here.';
      directContainer.appendChild(hint);
    }
    directSection.appendChild(directContainer);
    body.appendChild(directSection);
  } else if (isEmpty) {
    var empty = document.createElement('p');
    empty.className = 'node-group-empty';
    empty.textContent = 'No nodes in this group yet.';
    body.appendChild(empty);
  }

  lanes.forEach(function(item) {
    var section = document.createElement('div');
    section.className = 'smkt-lane';
    section.dataset.laneId = item.id;
    section.dataset.groupId = grpId;
    var laneHeader = document.createElement('div');
    laneHeader.className = 'smkt-lane-header';
    laneHeader.dataset.laneName = item.name;
    laneHeader.textContent = item.name + ' (' + item.slots.length + ')';
    if (item.tile) laneHeader.addEventListener('click', function() { openNodeModal(item.tile); });
    section.appendChild(laneHeader);

    var slotContainer = document.createElement('div');
    slotContainer.className = 'smkt-lane-slots';
    slotContainer.dataset.laneId = item.id;
    slotContainer.appendChild(endWord('Front'));
    item.slots.forEach(function(slot, i) {
      slot.querySelectorAll('.slot-depth').forEach(function(b) { b.remove(); });
      var badge = document.createElement('span');
      badge.className = 'slot-depth';
      badge.textContent = parseInt(slot.dataset.depth) || (i + 1);
      slot.appendChild(badge);
      _groupOf[slot.dataset.id] = Number(grpId);
      slotContainer.appendChild(slot);
    });
    slotContainer.appendChild(endWord('Back'));
    section.appendChild(slotContainer);
    body.appendChild(section);
  });

  // + Add lane opens Make it a lane over the group as it is read now.
  if (isAuth) {
    var addLane = document.createElement('div');
    addLane.className = 'smkt-add-lane';
    addLane.textContent = '+ Add lane';
    addLane.addEventListener('click', function() { addLaneFor(Number(grpId)); });
    body.appendChild(addLane);
  }

  group.appendChild(body);
  if (model.lanes) model.lanes.forEach(function(l) { if (l.tile) l.tile.classList.add('smkt-absorbed'); });
  model.others.forEach(function(c) { c.classList.add('smkt-absorbed'); });
  grpTile.classList.add('smkt-absorbed');
  wireCard(group);
  return group;
}

// Make it a lane (nodes-group-map.js) loads the first time it is asked for, so
// it and the map drawing are not on the page's cold boot.
function addLaneFor(grpId) {
  send('GET', '/api/nodegroup/layout?id=' + grpId, null, { notice: false }).then(function(res) {
    if (!res.ok || !res.body) { toast('Could not read the group: ' + res.error, 'error'); return; }
    return import('/static/pages/nodes-group-map.js').then(function(m) {
      m.openLaneForm(grpId, res.body, function() { refreshGroup(grpId); });
    });
  }).catch(function() { toast('Could not load the lane screen. Reload the page.', 'error'); });
}

// refreshGroup reads a group again and draws its card from the read, so the
// card after a write shows what Core holds, not what was dropped.
function refreshGroup(groupID) {
  return send('GET', '/api/nodegroup/layout?id=' + groupID, null, { notice: false }).then(function(res) {
    if (!res.ok || !res.body) { toast('Could not read the group back: ' + res.error, 'error'); return null; }
    redrawGroup(Number(groupID), res.body);
    return res.body;
  });
}

/* --- Build supermarket hierarchy from flat tiles --- */
function buildHierarchy() {
  var grid = document.getElementById('tile-grid');
  if (!grid) return;

  var tilesByID = {};
  grid.querySelectorAll('.node-tile').forEach(function(tile) {
    tilesByID[tile.dataset.id] = tile;
  });

  var grpTiles = [];
  Object.keys(tilesByID).forEach(function(id) {
    var tile = tilesByID[id];
    if (tile.dataset.synthetic === 'true' && tile.dataset.typeCode === 'NGRP') grpTiles.push(tile);
  });
  if (grpTiles.length === 0) return;

  var dropArea = document.getElementById('nodes-drop-area');
  dropArea.insertBefore(sectionHead('Node groups', grpTiles.length), grid);
  grpTiles.forEach(function(grpTile) {
    dropArea.insertBefore(buildCard(grpTile, modelFromTiles(grpTile, tilesByID)), grid);
  });

  // The grid stays in place (it is the drop target that takes a node out of
  // its group); with nothing left in it, it drops its card so an empty panel
  // does not sit at the foot of the page.
  var remaining = Array.prototype.filter.call(grid.querySelectorAll('.node-tile'), function(t) { return !t.classList.contains('smkt-absorbed'); });
  if (remaining.length > 0) {
    dropArea.insertBefore(sectionHead('Ungrouped nodes', remaining.length), grid);
  } else {
    grid.classList.remove('node-panel');
  }
}

// redrawGroup draws a group's card again from a read (after a save, a drag or
// a new lane): its tiles take the read's parents and depths, a node the read
// no longer holds goes back to the ungrouped grid, and the card is replaced
// in place, collapsed if it was. No reload.
// PIN: TestJSUnits (nodes-group.popup.test.js, "the card is drawn again")
function redrawGroup(id, read) {
  var grpTile = tileByID(id);
  var old = document.querySelector('.smkt-group[data-smkt-id="' + id + '"]');
  if (!grpTile || !old || !read) return;
  var g = read.group || {};
  grpTile.dataset.displayName = g.display_name || '';
  grpTile.dataset.enabled = String(g.enabled !== false);
  grpTile.dataset.mapMark = (read.map && read.map.mark) || '';
  var model = modelFromRead(read);
  var keep = {};
  model.direct.forEach(function(t) { t.dataset.parentId = String(id); t.dataset.depth = ''; keep[t.dataset.id] = true; });
  model.lanes.forEach(function(l) {
    l.slots.forEach(function(t, i) { t.dataset.parentId = String(l.id); t.dataset.depth = String(i + 1); keep[t.dataset.id] = true; });
  });
  var grid = document.getElementById('tile-grid');
  old.querySelectorAll('.smkt-lane-slots .node-tile').forEach(function(t) {
    if (keep[t.dataset.id]) return;
    t.dataset.parentId = '';
    t.dataset.depth = '';
    t.querySelectorAll('.slot-depth').forEach(function(b) { b.remove(); });
    delete _groupOf[t.dataset.id];
    if (grid) { grid.appendChild(t); grid.classList.add('node-panel'); }
  });
  var card = buildCard(grpTile, model);
  if (old.classList.contains('smkt-collapsed')) card.classList.add('smkt-collapsed');
  old.parentNode.insertBefore(card, old);
  old.remove();
}

document.addEventListener('nodegroup:changed', function(e) {
  if (e.detail) redrawGroup(e.detail.id, e.detail.read);
});

// ─── delegated event handlers ─────────────────────────
// The page's data-action verbs route through one delegateActions map on
// document.body, bound across every event type its attributes use
// (data-action-change, data-action-input, ...), so the wiring is one list.
delegateActions(document.body, {
    closeGroupMap,
    closeNgrpModal,
    createNodeGroup,
    enterSubmits,
    openNgrpModal
}, { events: ['click', 'change', 'input', 'blur', 'keydown', 'submit'] });

document.addEventListener('DOMContentLoaded', function() {
  buildHierarchy();
  initDragAndDrop();
});

// Escape closes either modal through the layer (shared/layer.js), innermost
// first, asking before it discards what was typed.
