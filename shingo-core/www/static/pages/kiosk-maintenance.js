// kiosk-maintenance.js — the Maintenance kiosk's page: the Robots page's
// Maintenance tab at its own URL, for a shop-floor monitor. The panel is the
// component's (robot-maintenance-tab.js), the acts are the component's, and
// the only thing this page adds is the wall: a clock and a refresh every
// 20 s, because a kiosk sits where nobody switches tabs.
import { delegateActions, } from '/static/shared/dom.js';
import { installLiveDurations } from '/static/shared/clock.js';
import { addMaintenancePoint, callOver, loadMaintenance, release, removeMaintenancePoint, suggestPoints } from '/static/components/robot-maintenance-tab.js';

delegateActions(document.body, {
    addMaintenancePoint,
    callOver,
    removeMaintenancePoint,
    release,
    suggestPoints,
}, { events: ['click', 'change', 'input', 'blur', 'keydown', 'submit'] });

// The clock, wall-readable.
function drawClock() {
  const el = document.getElementById('mk-clock');
  if (el) el.textContent = new Date().toLocaleTimeString();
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
