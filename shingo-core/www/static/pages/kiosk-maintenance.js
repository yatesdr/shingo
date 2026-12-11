// kiosk-maintenance.js — the Maintenance kiosk's page: the Robots page's
// Maintenance tab at its own URL, for a shop-floor monitor. The panel is the
// component's (robot-maintenance-tab.js), the acts are the component's, and
// the only thing this page adds is the wall: a clock and a refresh every
// 20 s, because a kiosk sits where nobody switches tabs.
import { delegateActions, } from '/static/shared/dom.js';
import { installLiveDurations } from '/static/shared/clock.js';
import { formatClockSeconds } from '/static/components/plantclock.js';
import { addMaintenancePoint, callOver, KIOSK_KEY_STORAGE, loadMaintenance, release, removeMaintenancePoint, suggestPoints } from '/static/components/robot-maintenance-tab.js';

delegateActions(document.body, {
    addMaintenancePoint,
    callOver,
    removeMaintenancePoint,
    release,
    suggestPoints,
}, { events: ['click', 'change', 'input', 'blur', 'keydown', 'submit'] });

// The Kiosk link hands the wall its write credential once (?key=): stash it
// and strip it from the address bar, so the key lives in the monitor's
// browser and nowhere visible. A wall with a key writes signed out — the
// doors accept the key as a session's alternative — so the edit controls arm
// on it. A wall handed nothing stays read-only.
(function () {
  try {
    const params = new URLSearchParams(location.search);
    const key = params.get('key');
    if (key) {
      localStorage.setItem(KIOSK_KEY_STORAGE, key);
      params.delete('key');
      const rest = params.toString();
      history.replaceState(null, '', location.pathname + (rest ? '?' + rest : ''));
    }
  } catch (e) { /* storage off: the wall stays read-only */ }
  try {
    if (localStorage.getItem(KIOSK_KEY_STORAGE)) {
      const form = document.getElementById('maintenance-call');
      const rows = document.getElementById('maintenance-robots');
      if (form) form.dataset.canEdit = '1';
      if (rows) rows.dataset.canEdit = '1';
    }
  } catch (e) {}
})();

// The clock, wall-readable, in the plant's zone (plantclock, never the
// browser's calendar).
function drawClock() {
  const el = document.getElementById('mk-clock');
  if (el) el.textContent = formatClockSeconds(new Date().toISOString());
}
setInterval(drawClock, 1000);
drawClock();

// The refresh: the tab loads on every visit; the kiosk has no visits, so it
// loads now and again every 20 s. A failed load says so on the notice (the
// door's own words) and the next tick tries again.
function tick() { loadMaintenance().catch(function () {}); }
tick();
setInterval(tick, 20000);

// The log's and the in-maintenance line's relative times keep ticking.
installLiveDurations(document);
