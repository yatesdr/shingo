// surface.js — the shared components as a hub hands them to a page: what
// cases.js runs the helper pins' case lists against.
//
// installBackdropClose is a no-op: the modal case list calls it, and the layer
// needs no install (an overlay marked data-backdrop-close is read when
// showModal opens it).

export { showModal, hideModal, confirm, prompt, confirmWithInput } from '/static/shared/layer.js';
export { toast } from '/static/shared/notice.js';
export { send, http } from '/static/shared/http.js';

export function installBackdropClose() {}
