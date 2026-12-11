package www

import (
	"compress/gzip"
	"html/template"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"shingo/protocol/testutil"
)

// TestRenderTemplateIsCompressed pins that renderTemplate sets Content-Type
// before the first write (shared.SetHTMLContentType): chi's Compress reads it
// at WriteHeader and skips compression when it is empty, and net/http's sniff
// then stamps text/html, so an uncompressed page still looks right. Every
// full page takes this path; the partials set the header themselves, and a
// render path that skips renderTemplate is not held here.
//
// Scar: at Springfield /orders went out at 347,495 B where 16,874 B would do,
// over WiFi, with nothing erroring.
func TestRenderTemplateIsCompressed(t *testing.T) {
	t.Parallel()
	// Long enough that gzip has something to work with; the real pages are
	// tens to hundreds of KB.
	body := strings.Repeat("<tr><td>row</td></tr>", 2000)
	h := &Handlers{
		tmpl:     template.Must(template.New("page").Parse(body)),
		sessions: newSessionStore("render-compression-test"),
	}

	r := chi.NewRouter()
	r.Group(func(r chi.Router) {
		r.Use(middleware.Compress(5))
		r.Get("/", func(w http.ResponseWriter, req *http.Request) {
			h.renderTemplate(w, req, "page", map[string]any{})
		})
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	resp := rec.Result()
	defer resp.Body.Close()

	if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip — renderTemplate wrote before "+
			"setting Content-Type, so the compression middleware skipped this response", got)
	}

	zr, err := gzip.NewReader(resp.Body)
	testutil.MustNoErr(t, err, "response is not valid gzip")
	defer zr.Close()
	plain, err := io.ReadAll(zr)
	testutil.MustNoErr(t, err, "read gzip body")
	if len(plain) != len(body) {
		t.Fatalf("decompressed %d bytes, want %d — the template did not render fully",
			len(plain), len(body))
	}
}
