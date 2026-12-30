// ran-to-end.js: each TestJSUnits runner preloads it (node --require) to tell
// a unit file that ran to its end from one that drained. A file whose await
// never returns empties the event loop, and node exits 0 as for a pass. A file
// ends by calling process.exit, or by draining with nothing left waiting; a
// drain with a promise still unsettled fails, saying how many. A file whose
// fakes never answer ends with process.exit.
// PIN: TestRanToEnd_TellsAHangFromAnEnd
'use strict';

const { promiseHooks } = require('v8');

// Without the hooks a hang reads as a pass: refuse to run instead.
if (!promiseHooks) throw new Error('ran-to-end.js: this node has no v8.promiseHooks, so a hang cannot be told from a pass');

const open = new Set();
promiseHooks.onInit((p) => { open.add(p); });
promiseHooks.onSettled((p) => { open.delete(p); });

process.on('beforeExit', () => {
    if (open.size === 0) return;
    console.error('FAIL: drained with ' + open.size + ' promise(s) unsettled: an await never returned, so the file ' +
        'did not run to its end (a file whose fakes never answer ends with process.exit)');
    process.exit(1);
});
