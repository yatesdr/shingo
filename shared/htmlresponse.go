package shared

import "net/http"

// HTMLContentType is the value both services stamp on a rendered page.
const HTMLContentType = "text/html; charset=utf-8"

// SetHTMLContentType declares a response as HTML, before its first write.
// chi's Compress decides at WriteHeader from Content-Type; with none set it
// skips compression, and net/http then sniffs and stamps text/html, so the
// page arrives correctly labelled and many times its compressed size, with
// no error. Not for the SSE endpoints, registered outside the compression
// group because a compressing writer buffers and defeats the streaming flush.
// PIN: TestRenderPathsAreCompressed, TestRenderTemplateIsCompressed
func SetHTMLContentType(w http.ResponseWriter) {
	w.Header().Set("Content-Type", HTMLContentType)
}
