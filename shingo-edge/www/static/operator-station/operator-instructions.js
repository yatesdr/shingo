// operator-instructions.js — the board's Instructions reader. The header's
// Instructions button opens the section menu (the index of the repo's
// wiki/Instructions folder, from GET /instructions), and a section opens a
// small scrollable pop-up with that page (GET /instructions/{name}, the
// server's rendered fragment). The pop-up's chrome is the page's own modal
// vocabulary; this module fills and drives it.
//
// The X is a BACK: closing a page returns to the section menu, and the menu's
// Close is the only way out to the board — an operator who opened the reader
// mid-task lands back where they can pick the next page, not back at zero.

const menuOverlay = document.getElementById('instructions-menu');
const readerOverlay = document.getElementById('instructions-reader');
const sectionsBox = document.getElementById('instructions-sections');
const readerTitle = document.getElementById('instructions-reader-title');
const readerBody = document.getElementById('instructions-reader-body');

// The board's modals show by carrying .active (.modal-overlay.modal--touch
// .active, operator.css) — the same class the node modal and the keypad use.
function show(overlay) { if (overlay) overlay.classList.add('active'); }
function hide(overlay) { if (overlay) overlay.classList.remove('active'); }

// openInstructions fetches the index for THIS station and opens the section
// menu. The station id rides the query, and the answer is grouped: General
// first, then the screen types this station matches. A failed read tells the
// operator so in the menu's own hint line: a folder the Edge cannot read is
// a setup problem, not a button that does nothing.
export async function openInstructions() {
    if (!sectionsBox || !menuOverlay) return;
    const station = document.body.getAttribute('data-station-id') || '';
    let topics;
    try {
        const res = await fetch('/instructions?station=' + encodeURIComponent(station), { signal: AbortSignal.timeout(5000) });
        if (!res.ok) throw new Error(res.status);
        topics = (await res.json()) || [];
    } catch (err) {
        sectionsBox.innerHTML = '';
        const note = document.createElement('div');
        note.className = 'instructions-note';
        note.textContent = 'The instructions list could not be read. Tell maintenance — the Edge is not serving it.';
        sectionsBox.appendChild(note);
        show(menuOverlay);
        return;
    }
    sectionsBox.innerHTML = '';
    if (topics.length === 0) {
        const note = document.createElement('div');
        note.className = 'instructions-note';
        note.textContent = 'No instructions for this screen yet.';
        sectionsBox.appendChild(note);
        show(menuOverlay);
        return;
    }
    let lastGroup = '';
    for (const t of topics) {
        if (t.group && t.group !== lastGroup) {
            lastGroup = t.group;
            const head = document.createElement('div');
            head.className = 'instructions-group';
            head.textContent = t.group;
            sectionsBox.appendChild(head);
        }
        const b = document.createElement('button');
        b.type = 'button';
        b.className = 'section-btn';
        const label = document.createElement('span');
        label.textContent = t.title || t.name;
        const hint = document.createElement('small');
        hint.textContent = t.hint || '';
        b.appendChild(label);
        b.appendChild(hint);
        b.addEventListener('click', () => openReader(t.name));
        sectionsBox.appendChild(b);
    }
    show(menuOverlay);
}

function closeMenu() { hide(menuOverlay); }

// openReader fetches one page's rendered fragment and shows it. The fetch is
// the extensionless name; the handler appends the .md it reads from.
async function openReader(name) {
    closeMenu();
    let html;
    try {
        const res = await fetch('/instructions/' + encodeURIComponent(name).replace(/%2F/g, '/'), { signal: AbortSignal.timeout(5000) });
        if (!res.ok) throw new Error(res.status);
        html = await res.text();
    } catch (err) {
        html = '<p class="instructions-note">The page could not be read. Tell maintenance — the Edge is not serving it.</p>';
    }
    readerTitle.textContent = name;
    readerBody.innerHTML = html;
    readerBody.scrollTop = 0;
    show(readerOverlay);
}

// backToMenu: the reader's back button returns to the section menu.
function backToMenu() {
    hide(readerOverlay);
    openInstructions();
}

function closeAll() {
    hide(readerOverlay);
    hide(menuOverlay);
}

// The wiring: the page's buttons carry their acts at boot, like the other
// overlays (event-handling is delegated, but these overlays are this
// module's alone, so the module owns its listeners). Every element is
// optional-checked: a template missing one must not take the module graph
// down at boot (the watchdog would sit on "Loading..." for the whole board).
export function wireInstructions() {
    document.getElementById('instructions-close')?.addEventListener('click', closeAll);
    document.getElementById('instructions-back')?.addEventListener('click', backToMenu);
    readerOverlay?.addEventListener('click', (e) => { if (e.target === readerOverlay) backToMenu(); });
    menuOverlay?.addEventListener('click', (e) => { if (e.target === menuOverlay) closeAll(); });
    document.addEventListener('keydown', (e) => {
        if (e.key !== 'Escape') return;
        if (readerOverlay?.classList.contains('active')) backToMenu();
        else closeAll();
    });
}
