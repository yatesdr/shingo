// composer-boot.js: the changeover modal's own assets (composer-render.js,
// composer.css, flowspec-data.js) and the composer model, loaded when first
// needed rather than at every board's boot: the station is a Pi on plant WiFi,
// the board is the screen an operator reads all shift, and the composer is two
// taps away. Boot keeps composer-glyphs.js and .css (the board's changeover
// card draws the swap-mode glyph) and flow-picture.css (the style chip's flow
// panel). composer-model.js, the station's largest file, loads behind one
// loader, ensureComposerModel, which the flow panel (operator-flow.js
// syncFlowPanel) and the composer both wait on; the Processes page loads it
// with its own tag (processes.html) and fetches nothing here.
// PIN: TestStationTemplate_NoComposerModelTag, TestStationBoot_ComposerModelBehindOneLoader

// HASHED FROM THE PAGE'S IMPORT MAP. The station's import map
// (operator-display.html) lists the three files loaded by tag here as well as
// its modules, each plain URL to its hashed one, and a hashed URL is cached
// for good: a tap after a restart that changed nothing costs no request. The
// map is an element in the DOM, so a browser that ignores import maps reads
// the same table. A page with no map, or a file it does not list, gets the
// plain URL, which revalidates by ETag. composer-render.js is a module and is
// not looked up here: its dynamic import names one literal, which the map
// resolves in a browser that has one and which stays plain in one that has
// not, so it is one URL either way, like every other import.
let hashedURLs = null;

function hashed(url) {
    if (hashedURLs === null) {
        hashedURLs = {};
        try {
            const map = document.querySelector('script[type="importmap"]');
            const imports = map && JSON.parse(map.textContent).imports;
            if (imports) hashedURLs = imports;
        } catch (_) {
            // An unreadable map loads every file by its plain URL.
        }
    }
    return hashedURLs[url] || url;
}

// loading is ensureComposer's one load, held (modelLoading is the model's): a
// second tap during the fetch joins it rather than starting another, and a tap
// after it has loaded resolves at once. PIN: TestJSUnits/composer-boot.test.js
let loading = null;

function loadStyle(href) {
    return new Promise(resolve => {
        if (document.querySelector('link[data-composer-asset="' + href + '"]')) { resolve(); return; }
        const link = document.createElement('link');
        link.rel = 'stylesheet';
        link.href = hashed(href);
        link.dataset.composerAsset = href;
        // RESOLVE EITHER WAY. A stylesheet that 404s must not stop the
        // composer opening: an unstyled sheet an operator can still read beats
        // a button that does nothing.
        link.addEventListener('load', () => resolve());
        link.addEventListener('error', () => resolve());
        document.head.appendChild(link);
    });
}

// loadScript skips a src whose tag is already in <head>, and takes out a tag
// whose load failed, so the next "tap again" appends it anew rather than
// skipping the file the first tap lost. PIN: TestJSUnits/composer-boot.test.js
function loadScript(src) {
    return new Promise((resolve, reject) => {
        if (document.querySelector('script[data-composer-asset="' + src + '"]')) { resolve(); return; }
        const s = document.createElement('script');
        s.src = hashed(src);
        s.dataset.composerAsset = src;
        s.addEventListener('load', () => resolve());
        s.addEventListener('error', () => {
            s.remove();
            reject(new Error('failed to load ' + src));
        });
        document.head.appendChild(s);
    });
}

let modelLoading = null;

// ensureComposerModel resolves window.ComposerModel, or null when
// composer-model.js could not be loaded. It is the model's one loader: the
// flow panel waits on it before it draws, and ensureComposer before the
// render module runs. A failed load resolves null and the caller says so in
// the station's words (the flow panel's toast, the changeover's); clearing the
// held promise lets the next tap try again. Nothing retries on its own, so a
// lost request waits for a tap rather than becoming one per view refresh.
// PIN: TestJSUnits/composer-boot.test.js
export function ensureComposerModel() {
    if (window.ComposerModel) return Promise.resolve(window.ComposerModel);
    if (modelLoading) return modelLoading;
    modelLoading = loadScript('/static/operator-station/composer-model.js')
        .then(() => {
            if (!window.ComposerModel) throw new Error('composer-model.js ran and set no window.ComposerModel');
            return window.ComposerModel;
        })
        .catch(err => {
            modelLoading = null;
            console.error('composer model', err);
            return null;
        });
    return modelLoading;
}

// ensureComposer resolves once window.ComposerUI is ready to be called.
//
// ORDER IS LOAD-BEARING: flowspec-data.js sets window.FLOWSPEC, which
// composer-model.js's init reads for the per-mode rules and every surface
// reads for a field's word. It is awaited before the render module, so a
// composer that opens is a composer that knows what its choreography forbids.
// The model is awaited before it too: composer-render.js draws every screen
// through window.ComposerModel, and a cold #compose= opens one from the
// module's own boot (bootFromHash), with no tap in between.
export function ensureComposer() {
    if (window.ComposerUI) return Promise.resolve(window.ComposerUI);
    if (loading) return loading;
    loading = loadStyle('/static/operator-station/composer.css')
        .then(() => loadScript('/static/operator-station/flowspec-data.js'))
        .then(() => ensureComposerModel())
        .then(model => { if (!model) throw new Error('the composer model did not load'); })
        .then(() => import('/static/operator-station/composer-render.js'))
        .then(() => window.ComposerUI)
        .catch(err => {
            // A failed load resolves null and the caller says "tap again"
            // (operator-render.js openComposerPicker). Clearing `loading` lets
            // the next tap try again, so a Pi that lost one request is not
            // left without a changeover until it is rebooted.
            loading = null;
            console.error('composer assets', err);
            return null;
        });
    return loading;
}

// THE SHOTS HARNESS ARRIVES BY URL, not by tap. scripts/composer-shots.sh
// opens /operator/station/N#compose=<screen>;parts=… cold, and
// composer-render.js's own bootFromHash reads it once the module evaluates —
// so the hash has to pull the module in the same way a tap does.
if (/#compose=/.test((window.location && window.location.hash) || '')) ensureComposer();
