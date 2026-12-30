// operator.js: the Operator Station Display's entry module (a touch-first 10"
// screen). It wires the event stream to loadView, refreshes the view, and boots
// the render, modal, load-bin, release and keypad modules.
//
// The board does not poll. It fetches its view when the stream says something
// it draws changed (an event it takes, or the Edge's coalesced nudge after a
// write: nudgeAfterWrite, EventBoardNudge), on every connect, on every drop
// and failed reconnect of the stream, on a frame it never received (the bus's
// stream-gap), when the screen becomes visible, and after the operator's own
// taps; a stream with no frame for 75 s is treated as dead, and an idle board
// makes no request. PIN: TestJSUnits/operator-refresh.test.js

import { stationID, STATION_TOASTS, SENDS, friendlyOrderError, postAction, el, fetchWithTimeout, takeExitAs, setEdgeAway, keepLostTap } from './operator-util.js';
import {
    getView, setView, getSelectedNodeID,
    getLastViewJSON, setLastViewJSON,
    findNodeByID,
    getCellPicture, setCellPicture, getCellPictureVersion,
    eventConcerns, claimedNodes, getLink, setLink,
} from './operator-state.js';
import {
    renderHeader, renderGrid, renderFooter, setRenderRefs, openComposerPicker, stationSign, cancelChangeoverAt,
} from './operator-render.js';
import { isBoard, RESTARTING } from './operator-board-model.js';
import {
    openModal, closeModal, renderModal, setModalLoadView, modalOpening, closeModalFrom, cellCardAction,
} from './operator-modal.js';
import { openLoadBin, setLoadView, syncLoadDoor } from './operator-load-bin.js';
import { setReleaseRefs, isReleasePromptOpen } from './operator-release.js';
import { wireInstructions } from './operator-instructions.js';
import { syncRobotPanel, robotPanelToggle, robotPanelLinkBack } from './operator-robot-panel.js';
import { serverNow } from '/static/shared/clock.js';
import { onSSE, setSSEReloadOnBuild, setSSEQuery, setSSEWatchdog, sseStatus } from '/static/shared/bus.js';
import { clearLostConnectionBanner, showLostConnectionBanner, toast } from '/static/shared/notice.js';

let refreshTimer = null;
// Wall-clock deadline of the pending refreshTimer, so armRefresh can tell
// whether an incoming request wants the board sooner than what is queued.
let refreshDueAt = 0;
// In-flight view build, or null. Every refresh path funnels through
// loadView, so holding the guard HERE (rather than in scheduleRefresh)
// covers the event refresh, postAction's post-action refresh, and the modal
// callbacks alike.
let inFlightLoad = null;
// A refresh was asked for while a build was already running. Set by the
// joining caller (a tap's postAction, a modal callback), consumed by loadView
// to run one prompt follow-up.
let refreshPending = false;
// An EVENT asked for a refresh while a build was running. Its follow-up keeps
// the cap: it starts no sooner than eventCapMs after the build that was
// running started (scheduleRefresh).
let eventPending = false;
// The debounce applied to event-driven refreshes: at most one build per this.
const eventCapMs = 500;

// The follow-up lives in loadView, not in the timer: a refresh asked for while
// a build runs is recorded (refreshPending, eventPending) and served from
// loadView's finally, whichever path started the build (postAction and the
// modal callbacks call loadView directly). Nothing re-arms otherwise: there is
// no idle chain. armRefresh keeps whichever deadline is sooner, so an event
// landing while one is queued is served at the earlier time.
function armRefresh(delayMs) {
    const dueAt = Date.now() + delayMs;
    if (refreshTimer !== null) {
        if (refreshDueAt <= dueAt) return;
        clearTimeout(refreshTimer);
    }
    refreshDueAt = dueAt;
    refreshTimer = setTimeout(function() {
        refreshTimer = null;
        // No await between clearing the timer and loadView taking the in-flight
        // guard, so a refresh asked for meanwhile joins this build.
        loadView();
    }, delayMs);
}

// loadView is single-flight: concurrent callers join the running build instead
// of starting another. The Edge serialises its database work on one connection
// (store.Open's SetMaxOpenConns(1)), so concurrent builds queue behind each
// other and the write stream, and each gets slower. Joining rather than
// dropping matters: postAction awaits loadView to show what the operator just
// did, and a joined caller, whose snapshot may predate its own action, sets
// refreshPending to earn one prompt follow-up.
// Scar: edge-www-station-view-build-pileup
async function loadView() {
    if (inFlightLoad) {
        refreshPending = true;
        return inFlightLoad;
    }
    const startedAt = Date.now();
    inFlightLoad = doLoadView();
    try {
        return await inFlightLoad;
    } finally {
        inFlightLoad = null;
        // The one follow-up point, for every build whichever path started it:
        // a tap's refresh asked for mid-build is served at once; an event's
        // waits out the cap from this build's start; nothing asked, nothing
        // armed. PIN: TestJSUnits/operator-refresh.test.js (the debounce cap)
        let delay = -1;
        if (eventPending) delay = Math.max(0, startedAt + eventCapMs - Date.now());
        if (refreshPending) delay = 0;
        refreshPending = false;
        eventPending = false;
        if (delay >= 0) armRefresh(delay);
    }
}

// viewETag is the ETag of the view held (getLastViewJSON), '' before the first.
let viewETag = '';

// ── the link, for the stale sign ──
//
// The server is answering while the event stream is up (the bus's connected /
// disconnected, its watchdog included) and the last view fetch answered. No
// poll refreshes either: a fetch that failed is fetched again on the next
// heartbeat (the server's, every 30 s), and only while it keeps failing. The
// sign is redrawn only when what it says changed: the header, and on the
// board its top band.
//
// The Edge is away while the stream is down and the view has not answered
// since it dropped: what sends is greyed (setEdgeAway) and the sign says
// RESTARTING. The view is what tells an Edge that is gone from a stream that
// alone is broken: each drop, and each reconnect the bus fails, fetches it
// once, so an Edge that answered on its way down is caught at the next one, and
// a station whose stream will not open is not greyed for good.
// PIN: TestJSUnits/operator-refresh.test.js (the Edge away)
let fetchOK = true;
let streamUp = true;
let heard = true;
let shownSign = '';

// linkChanged takes the link's facts to what shows them; the connection's
// banner is redrawn on each drop, and when the Edge goes or answers between.
function linkChanged(change, dropped) {
    const away = !streamUp && !heard;
    const flipped = away !== getLink().away;
    setEdgeAway(away ? RESTARTING : '');
    setLink(Object.assign({ answering: fetchOK && streamUp, away: away }, change));
    if (!streamUp && (dropped || flipped)) {
        showLostConnectionBanner('edge', sseStatus().lastFrameAt, away ? RESTARTING : '');
    }
}

// viewAnswered records one view fetch; the caller redraws.
function viewAnswered(ok) {
    fetchOK = ok;
    if (ok || !streamUp) heard = ok;
    linkChanged(ok ? { dataAt: new Date(serverNow()).toISOString() } : {});
}

function fetchAnswered(ok) {
    viewAnswered(ok);
    redrawSign();
}

function streamChanged(up) {
    if (up !== streamUp) heard = up;
    streamUp = up;
    linkChanged({}, !up);
    redrawSign();
}

function redrawSign() {
    if (!getView()) return;
    const key = JSON.stringify(stationSign());
    if (key === shownSign) return;
    shownSign = key;
    drawHeader();
    renderGrid();
}

// drawHeader is the header and, on a cell screen, the robot panel's ROBOTS
// toggle at the end of its bar: renderHeader empties the bar on every draw.
function drawHeader() {
    renderHeader();
    const toggle = robotPanelToggle(getView());
    if (toggle) document.getElementById('os-header-actions').appendChild(toggle);
}

async function doLoadView() {
    try {
        // Bounded (fetchWithTimeout, 30 s, above the slowest legitimate view):
        // with loadView single-flight, a hung fetch would hold every later
        // refresh behind it. The request quotes the held view's ETag and skips
        // the cache, and an unchanged view answers 304 with no body
        // (writeConditional), so a refetch that finds nothing new costs nothing.
        const headers = viewETag ? { 'If-None-Match': viewETag } : undefined;
        const res = await fetchWithTimeout('/api/operator-stations/' + stationID + '/view',
            { headers: headers, cache: 'no-store' }, 30000);
        // A failed fetch is said by the stale sign, not a toast
        // (staleSign: "Not answering · data from <time>").
        if (res.status !== 304 && !res.ok) { fetchAnswered(false); return; }
        if (res.status === 304) { fetchAnswered(true); checkPostCutoverFlag(); return; }
        const text = await res.text();
        viewETag = (res.headers && res.headers.get('ETag')) || '';
        if (text === getLastViewJSON()) { fetchAnswered(true); checkPostCutoverFlag(); return; }
        setLastViewJSON(text);
        setView(JSON.parse(text));
        viewAnswered(true);
        shownSign = JSON.stringify(stationSign());
        // The view carries cell_version, not the picture: ensureCellPicture
        // puts the held one back on the view every renderer reads, fetching it
        // only when the version moved. Awaited, so the picture is on the view
        // before renderAll draws it; the wait falls on the session's first
        // fetch and on one that changed the version.
        await ensureCellPicture(getView());
        // The composer holds its own copy of the view for the screens stacked
        // over the board. Handing it the new one keeps an OPEN picker's rows
        // live — a style whose flow was set up from the desktop while the
        // sheet was open stops reading "Set up from the desktop" — and costs
        // nothing when the composer is closed.
        if (window.ComposerUI) window.ComposerUI.setView(getView());
        renderAll();
    } catch (err) {
        console.error('loadView', err);
        fetchAnswered(false);
    }
}

// ensureCellPicture attaches the held picture to this view, fetching a new one
// first when the view's version no longer matches the held picture's. A failed
// fetch keeps the old picture rather than blanking it: one edit out of date
// beats no picture, and the next fetch tries again because the version still
// does not match. A view with no version at all (an Edge older than the page,
// or the reverse) fetches and attaches nothing, which draws the "No positions
// on this station yet" caption, as a station with no positions shows, rather
// than loop requests against a door that is not there.
let cellPictureFetch = null;

async function ensureCellPicture(view) {
    if (!view) return;
    const want = view.cell_version || '';
    if (want && want !== getCellPictureVersion()) {
        // ONE FETCH IN FLIGHT. loadView is single-flight, but a post-action
        // refresh can land while this await is open; two fetches of the same
        // picture is two builds on the one SQLite connection.
        if (!cellPictureFetch) {
            cellPictureFetch = fetchWithTimeout('/api/operator-stations/' + stationID + '/cell', undefined, 30000)
                .then(r => (r.ok ? r.json() : null))
                .then(pic => { if (pic) setCellPicture(pic); })
                .catch(err => { console.error('cell picture', err); })
                .finally(() => { cellPictureFetch = null; });
        }
        await cellPictureFetch;
    }
    view.cell = getCellPicture();
}

function renderAll() {
    if (!getView()) return;
    drawHeader();
    renderGrid();
    renderFooter();
    // The robot panel shows, goes, or takes the new view
    // (operator-robot-panel.js).
    syncRobotPanel(getView());
    // An open load form's CONFIRM LOAD waits on Core or lights with this view
    // (syncLoadDoor).
    syncLoadDoor();
    checkPostCutoverFlag();
    const sid = getSelectedNodeID();
    if (sid !== null) {
        const entry = findNodeByID(sid);
        if (entry) {
            // Skip the modal repaint while the release prompt is up — its
            // step-1/step-2 markup lives in the same node-modal-content
            // container, so renderModal would clobber the operator's
            // in-progress selection on every SSE refresh.
            if (!isReleasePromptOpen()) {
                renderModal(entry);
            }
        } else {
            // The selected node is absent from a successfully loaded view
            // (deleted, unassigned from this station, or its process changed),
            // so the modal closes. A failed or timed-out fetch returns from
            // doLoadView before renderAll, so a network blip does not reach
            // this branch.
            closeModal();
        }
    }
}

// scheduleRefresh asks for the board to be refreshed soon. Safe to call from
// anywhere, any number of times: it starts no second concurrent build and
// drops no request (loadView serves one asked for mid-build). The debounce is
// a cap, at most one event-driven build per eventCapMs: an event on a quiet
// board arms one eventCapMs out (armRefresh keeps the sooner deadline, so a
// later event does not push it back); one landing mid-build waits for the
// build to settle and then for eventCapMs from that build's start. A tap's own
// refresh is not an event and is not delayed (loadView).
// PIN: TestJSUnits/operator-refresh.test.js
function scheduleRefresh() {
    if (inFlightLoad) {
        // A build is already running and will re-arm when it settles. Record the
        // interest so that re-arm comes after the cap instead of a full idle gap.
        eventPending = true;
        return;
    }
    armRefresh(eventCapMs);
}

// onEvent is the station's door for an event from /events: a refresh when the
// event names something this station draws (eventConcerns), else nothing; and
// then, only here, the event's own words (a toast).
function onEvent(type, then) {
    return function (data) {
        if (!eventConcerns(getView(), type, data)) return;
        scheduleRefresh();
        if (then) then(data);
    };
}

function handleOrderFailed(data) {
    const reason = data && (data.reason || data.Reason || data.detail || data.Detail);
    let msg = friendlyOrderError(reason) || 'Order failed';
    if (data && data.order_type) {
        msg = data.order_type + ': ' + msg;
    }
    if (data && data.order_id) {
        msg += ' (#' + data.order_id + ')';
    }
    toast(msg, 'error', Object.assign({ sticky: true }, STATION_TOASTS));
}

// handleOrderCancelled toasts a cancel this station did not ask for, in Core's
// words, which carry the fleet's own code and text when the fleet stopped it
// ("complex cancelled: fleet order stopped — RDS error 60009: Cannot find path
// to new block target [PLN_05] (#3751)"). The Edge emits it only for an order
// still live here, so an operator's own abort is not toasted back at them.
// Sticky and red, like order-failed: the order is gone from the tile either
// way. PIN: TestJSUnits/operator-refresh.test.js (its order-cancelled case)
function handleOrderCancelled(data) {
    const reason = data && (data.reason || data.Reason);
    let msg = (data && data.order_type ? data.order_type + ' ' : '') + 'cancelled';
    msg = msg.charAt(0).toUpperCase() + msg.slice(1);
    if (reason) msg += ': ' + reason;
    if (data && data.order_id) msg += ' (#' + data.order_id + ')';
    toast(msg, 'error', Object.assign({ sticky: true }, STATION_TOASTS));
}

// ─── Alerts: the post-cutover flag and the part-change alerts ───
// One place at the top of the screen (#os-alerts) holds them: the post-cutover
// part-id flag and the three part-change alerts (catid-mismatch,
// catid-change-prompt, catid-auto-cutover). Each is shown when it arrives, on
// the stations of the process it names, and stays until dismissed on that
// screen. Nothing is stored: a screen closed or reloading when an alert arrived
// does not show it. A board of loader tiles (isBoard) draws none of them: it is
// a forklift's screen, not a press's. PIN: TestJSUnits/operator-refresh.test.js

function onBoard() { return isBoard(claimedNodes()); }

// alertsBox is the page's #os-alerts (operator-display.html), under the header;
// a page without one gets one at its end.
function alertsBox() {
    let box = document.getElementById('os-alerts');
    if (!box) {
        box = el('div', { id: 'os-alerts', className: 'os-alerts' });
        document.body.appendChild(box);
    }
    return box;
}

function removeAlert(key) {
    const a = document.getElementById('os-alert-' + key);
    if (a) a.remove();
}

// showAlert draws one alert, in place of any with the same key. tone is red
// (a problem on the press) or plain; buttons are [{label, primary, sends,
// onClick}], each handed its own button; sends is one whose tap posts (SENDS).
function showAlert(key, tone, text, buttons) {
    removeAlert(key);
    const alert = el('div', { id: 'os-alert-' + key, className: 'os-alert os-alert--' + tone });
    alert.appendChild(el('div', { className: 'os-alert-text', textContent: text }));
    const row = el('div', { className: 'os-alert-actions' });
    buttons.forEach(function (b) {
        const btn = el('button', { type: 'button', className: 'os-alert-btn' + (b.primary ? ' os-alert-btn--primary' : ''),
            textContent: b.label, dataset: b.sends ? SENDS : null });
        btn.addEventListener('click', function () { b.onClick(btn); });
        row.appendChild(btn);
    });
    alert.appendChild(row);
    alertsBox().appendChild(alert);
}

function dismissButton(key) {
    return { label: 'Dismiss', onClick: function () { removeAlert(key); } };
}

// forThisStation reports whether an alert naming a process is this station's
// to draw: its own process, and not a board of loader tiles.
function forThisStation(data) {
    const view = getView();
    return !!view && !!view.process && !!data && data.process_id === view.process.id && !onBoard();
}

// A part the open changeover's target runs is the program changing ahead of a
// planned cutover: a plain notice of what the cutover waits on, not the red
// wrong-part alert.
function handleCatidMismatch(data) {
    if (!forThisStation(data)) return;
    const name = data.process_name || 'the process';
    if (data.changeover_to_style) {
        const waiting = data.waiting_on || [];
        showAlert('catid-mismatch', 'plain', name + ' is on ' + data.changeover_to_style +
            (waiting.length ? ', waiting on ' + waiting.join('; ') : '') + '.', [dismissButton('catid-mismatch')]);
        return;
    }
    showAlert('catid-mismatch', 'red', 'Wrong part on ' + name + ': the process reports ' +
        data.live_catid + '; ' + data.style_name + ' runs ' + data.expected_catid + '.', [dismissButton('catid-mismatch')]);
}

function handleCatidChangePrompt(data) {
    if (!forThisStation(data)) return;
    showAlert('catid-change-prompt', 'plain', 'The process\'s part changed.', [
        // The style the new part maps to, when exactly one does, opens on the
        // picker; none or several open the list.
        { label: 'Start changeover', primary: true, onClick: function () {
            removeAlert('catid-change-prompt');
            openComposerPicker(data.has_target ? data.target_style_id : 0);
        } },
        dismissButton('catid-change-prompt'),
    ]);
}

// autoCutoverWords is the automatic cutover's notice, from the event's own
// fields: which changeover, on what part, and, when it completed past its
// gate, what it left running. Pure. PIN: TestCATIDAutoCutoverEvent_FieldsAreRead
// (operator-auto-cutover.test.js, which reads the Go event's JSON)
function autoCutoverWords(data) {
    const name = data.process_name || 'the process';
    let s = 'Changeover ' + (data.changeover_id ? '#' + data.changeover_id + ' ' : '') + 'on ' + name +
        ' was cut over automatically: the process is on CATID ' + (data.new_catid || 'unknown') + '.';
    if (data.forced) {
        const left = (data.blockers || []).map(function (b) { return b.reason; }).filter(Boolean);
        s += ' It completed past its gate' + (left.length ? '; still running: ' + left.join('; ') : '') + '.';
    }
    return s;
}

function handleCatidAutoCutover(data) {
    if (!forThisStation(data)) return;
    showAlert('catid-auto-cutover', 'plain', autoCutoverWords(data), [dismissButton('catid-auto-cutover')]);
}

// ── the post-cutover part-id flag ──
// After a cutover, if the press's live part id still disagrees with the style
// it was set to, the Edge flags the changeover. The banner offers Changeover
// (the picker, on the style the part maps to when exactly one does), Update
// CATID (the part joins the style the changeover set, when no other style runs
// it, as the Edge would refuse it) and Dismiss. The last two clear the flag on
// the Edge, which takes it down on every station (changeover-verify-cleared),
// as does the press reporting a part of its style; a changeover started takes
// it down while it stands, and one Core refused puts it back, its state being
// part of the key. The flag is an HTTP fetch, made
// when the changeover state moved (postCutoverKey) or its event names this
// process, and the key is recorded once a fetch answered, so a failed one is
// tried again on the next view fetch. PIN: TestJSUnits/operator-refresh.test.js
let lastPostCutoverKey = null;

function postCutoverKey(view) {
    const co = view.active_changeover;
    return [
        view.process ? view.process.id : 0,
        view.process ? view.process.active_style_id : 0,
        co ? co.id : 0,
        co ? co.state : '',
    ].join(':');
}

let postCutoverFetch = null;

function checkPostCutoverFlag() {
    const view = getView();
    if (!view || !view.process || onBoard()) { removeAlert('postcutover'); lastPostCutoverKey = null; return; }
    const key = postCutoverKey(view);
    if (key === lastPostCutoverKey || postCutoverFetch) return;
    const pid = view.process.id;
    postCutoverFetch = (async function () {
        try {
            const res = await fetch('/api/processes/' + pid + '/post-cutover-flag');
            if (!res.ok) return;
            const body = await res.json();
            lastPostCutoverKey = key;
            if (!body || !body.flagged || !body.flag) { removeAlert('postcutover'); return; }
            renderPostCutoverFlag(pid, body.flag);
        } catch (err) {
            console.error('checkPostCutoverFlag', err);
        } finally {
            postCutoverFetch = null;
        }
    })();
}

// recheckPostCutoverFlag: the flag was raised (changeover-verify-mismatch
// names this process) though the changeover state did not move; the next view
// fetch asks again.
function recheckPostCutoverFlag() { lastPostCutoverKey = null; }

// clearPostCutoverFlag: changeover-verify-cleared, a confirm made on any
// screen; every board of the process takes its banner down.
function clearPostCutoverFlag(data) {
    const view = getView();
    if (!view || !view.process || (data && data.process_id != null && data.process_id !== view.process.id)) return;
    removeAlert('postcutover');
}

// clearFlagButton is a banner answer that POSTs to the flag's route (confirm,
// dismiss) and takes the banner down when it lands. A refused or unanswered
// POST gives the button back.
function clearFlagButton(pid, label, route) {
    return { label: label, sends: true, onClick: async function (btn) {
        btn.disabled = true;
        const ok = await postAction('/api/processes/' + pid + '/post-cutover-flag/' + route, {}, loadView);
        if (!ok) { btn.disabled = false; return; }
        removeAlert('postcutover');
        // The flag moved without the changeover state moving, so the key has
        // to be cleared or the next view would skip the re-check.
        lastPostCutoverKey = null;
    } };
}

function renderPostCutoverFlag(pid, flag) {
    const buttons = [];
    // Changeover: the picker, not a one-tap start (a start sends robots).
    // The banner stays until a changeover is started.
    buttons.push({ label: 'Changeover', onClick: function () {
        openComposerPicker(flag.has_mapped ? flag.mapped_style_id : 0);
    } });
    // Update CATID: the live part joins the style the changeover set, shown
    // when no other style runs that part (the Edge refuses it then).
    if (flag.can_update_catid) buttons.push(clearFlagButton(pid, 'Update CATID', 'confirm'));
    buttons.push(clearFlagButton(pid, 'Dismiss', 'dismiss'));
    showAlert('postcutover', 'red', flag.message, buttons);
}

// ─── Wire sub-module callbacks (one-way, breaks the import cycle) ───

setRenderRefs({ openModal, openLoadBin, loadView, cardAction: cellCardAction });
// A request refused by an open changeover offers CANCEL as its exit, which
// asks Core's confirm as the header's CANCEL does.
takeExitAs('cancel_changeover', cancelChangeoverAt);
setModalLoadView(loadView);
setLoadView(loadView);
setReleaseRefs({ renderModal, modalOpening, closeModalFrom, loadView });
wireInstructions();

// ─── SSE ───
// The station takes its events from the shared bus (shared/bus.js onSSE): one
// EventSource for every type, reconnecting after 1 s and doubling to 10 s,
// back to 1 s on each connect, and reloading the kiosk when a connect or a
// heartbeat names another start of the Edge, a new build or the same one
// (setSSEReloadOnBuild). Every type is subscribed
// here, before the bus's first connect, so the stream opens once. The stream
// names this station (the Edge marks its screen online on connect and on every
// heartbeat), asks only for the types below (?topics=), and is treated as dead
// after 75 s with no frame (streamWatchdogMs). An event refreshes this station
// only when it names something the station draws (onEvent, eventConcerns).
// PIN: TestJSUnits/operator-refresh.test.js

setSSEReloadOnBuild(true);
setSSEQuery({ station: stationID });
const streamWatchdogMs = 75000;
setSSEWatchdog(streamWatchdogMs);
const stationEvents = {
    'order-update': onEvent('order-update'),
    'counter-update': onEvent('counter-update'),
    'changeover-update': onEvent('changeover-update'),
    // The Edge's coalesced nudge after any write, and the engine's doors with
    // no scoped event (EventHub.Nudge): every station.
    'material-refresh': onEvent('material-refresh'),
    // Core's node list applied (the loaders and the catalog ride the same
    // apply, and nudge too).
    'core-nodes': onEvent('core-nodes'),
    // The Edge's copy of Core's node bins changed at the nodes it names.
    'bins': onEvent('bins'),
    // A faulted order on one of this station's tiles.
    'order-faulted': onEvent('order-faulted'),
    // The Edge's copies of Core's containment and refusal state, and a
    // sourcing report, each changed.
    'containment': onEvent('containment'),
    'supply-refusal': onEvent('supply-refusal'),
    'sourcing': onEvent('sourcing'),
    // order-failed also fires a sticky error toast so the operator sees the
    // failure even if they have looked away (fleet failure, admin terminate,
    // a structural resolver error), not only on the next view refresh.
    'order-failed': onEvent('order-failed', handleOrderFailed),
    // order-cancelled is Core ending an order this station did not cancel (the
    // fleet stopped it, an admin terminated it, its swap partner died): the same
    // sticky toast, with Core's reason.
    'order-cancelled': onEvent('order-cancelled', handleOrderCancelled),
    // A post-cutover part-id disagreement was flagged: refresh so
    // checkPostCutoverFlag fetches and shows the prompt.
    'changeover-verify-mismatch': onEvent('changeover-verify-mismatch', recheckPostCutoverFlag),
    // The part-change alerts and the flag's clearing: drawn, not rebuilt.
    'catid-mismatch': handleCatidMismatch,
    'catid-change-prompt': handleCatidChangePrompt,
    'catid-auto-cutover': handleCatidAutoCutover,
    'changeover-verify-cleared': clearPostCutoverFlag,
};
Object.keys(stationEvents).forEach(function (type) { onSSE(type, stationEvents[type]); });
// EVERY connect fetches, the first included: what changed before the stream
// was up (or while it was down) was announced to nobody on this screen.
onSSE('connected', function () {
    scheduleRefresh();
    streamChanged(true);
    clearLostConnectionBanner();
    // A robot panel its stream's {available: false} hid is tried again.
    robotPanelLinkBack();
});
// The stream dropped, its watchdog found it silent, or a reconnect failed (the
// bus reconnects by itself): the sign says so until it is back, the notice's
// banner says when the Edge last answered (linkChanged), and the view is asked
// whether the Edge is there. The station shows this banner and no new-build
// one: it reloads when the Edge has started again.
onSSE('disconnected', function () {
    streamChanged(false);
    loadView();
});
// A frame the server queued never arrived (the heartbeat's number is ahead of
// the last one seen): fetch what it would have said.
onSSE('stream-gap', function () { scheduleRefresh(); });
// A failed fetch is tried again on the server's heartbeat, and not otherwise.
onSSE('heartbeat', function () { if (!fetchOK) scheduleRefresh(); });
// A screen that comes back into view fetches: a browser may have throttled or
// frozen the tab while it was hidden.
document.addEventListener('visibilitychange', function () {
    if (document.visibilityState === 'visible') scheduleRefresh();
});

// ─── Init ───

keepLostTap();
loadView();

// Re-layout on resize (orientation change, window resize).
window.addEventListener('resize', function() { if (getView()) renderGrid(); });

// The minute tick: the time-relative words (the node grid's ETA pills, an open
// node modal's waiting line) are computed at render from the held view, and an
// unchanged view answers 304 and draws nothing, so this redraws them once a
// minute from the held view and fetches nothing. On the board (every tile a
// loader's) the band diff keeps every band: it draws no relative time.
// PIN: TestJSUnits/operator-refresh.test.js
const minuteMs = 60000;
setInterval(function () {
    if (!getView()) return;
    renderGrid();
    const sid = getSelectedNodeID();
    const entry = sid !== null ? findNodeByID(sid) : null;
    if (entry && !isReleasePromptOpen()) renderModal(entry);
}, minuteMs);

// Tells operator-display.html's boot watchdog the module graph linked and ran
// to the end. Last statement in the file on purpose: anything earlier could be
// set by a module that later threw. If a link error means this never runs, the
// watchdog arms and reloads the board once a fixed build is deployed.
window.__osBooted = true;
