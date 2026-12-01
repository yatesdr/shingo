//go:build docker

package www

import (
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// static_assets_served_test.go checks that every /static asset a served Core
// page names is an asset the Core server serves, compressed: the twin of
// shingo-edge/www/static_assets_served_test.go, over the real router
// (NewRouter) and the real embedded templates, with no browser. A <script src>
// that 404s is silent until the first call into the global it was meant to
// set throws far from its cause; a file whose Content-Type falls outside the
// static handler's compression table ships every byte uncompressed. Core's
// layout pins /static/app.js, /static/theme.js and /static/shared/*.css on
// every page; /static/shared/* is served from shingo/shared's embedded FS
// (static_assets.go), so a stylesheet renamed there is in scope.

// assetRefRe reads the /static tags out of a served page.
var assetRefRe = regexp.MustCompile(`(?:src|href)="(/static/[^"]+)"`)

func TestStaticAssets_EveryTagThePagesNameIsServedAndCompressed(t *testing.T) {
	h, _ := testHandlersForPages(t)
	router := realRouterFor(t, h)

	// The admin pages are gated. NewRouter seeds admin/admin on a fresh DB
	// (ensureDefaultAdmin, auth.go), so the session cookie from a real POST
	// /login against this router rides every request, and /diagnostics
	// renders under the real requireAuth middleware rather than answering the
	// login page, whose asset list is much shorter.
	var adminCookie *http.Cookie
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if adminCookie != nil && r.URL.Path != "/login" {
			r.AddCookie(adminCookie)
		}
		router.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	// A client that does NOT follow redirects: handleLogin answers 303 and
	// sets the session on THAT response, so following it reads the last hop
	// and comes back empty.
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := noFollow.PostForm(srv.URL+"/login", url.Values{
		"username": {"admin"}, "password": {"admin"},
	})
	testutil.MustNoErr(t, err, "login")
	for _, c := range resp.Cookies() {
		adminCookie = c
	}
	resp.Body.Close()
	if adminCookie == nil {
		t.Fatal("no session cookie from /login — /diagnostics would serve the login page")
	}

	// One public page and one gated page, so the scan covers both middleware
	// branches: the layout every page shares (favicon, tokens.css, app.js)
	// plus a gated page's own pinning.
	for _, page := range []struct {
		label string
		path  string
	}{
		{"the public /overview page", "/overview"},
		{"the gated /diagnostics page", "/diagnostics"},
	} {
		t.Run(page.label, func(t *testing.T) {
			assertAssetsServed(t, srv.URL, page.label, page.path)
		})
	}
}

func assertAssetsServed(t *testing.T, base, label, path string) {
	t.Helper()

	resp, err := http.Get(base + path)
	if err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("%s: read the page: %v", label, err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: the page itself answered %d", label, resp.StatusCode)
	}

	refs := assetRefRe.FindAllStringSubmatch(string(body), -1)
	if len(refs) == 0 {
		t.Fatalf("%s: the page names no /static asset at all — either it did not render or the "+
			"tag pattern has drifted, and this test would pass on both", label)
	}

	seen := map[string]bool{}
	checked := 0
	for _, m := range refs {
		ref := html.UnescapeString(m[1])
		if seen[ref] {
			continue
		}
		seen[ref] = true
		checked++

		// THE SUFFIX TEST IS ON THE PATH, NOT THE REF: a ref may carry a
		// query (`…/style.css?v=…`, as the tags once did), and a suffix test
		// on the raw ref would never fire. Same burn as Edge's twin.
		refPath := ref
		if i := strings.IndexByte(refPath, '?'); i >= 0 {
			refPath = refPath[:i]
		}

		req, err := http.NewRequest(http.MethodGet, base+ref, nil)
		if err != nil {
			t.Fatalf("%s %s: %v", label, ref, err)
		}
		// ASKED FOR EXPLICITLY so the answer can be read: the default
		// transport transparently decompresses and strips Content-Encoding,
		// so a test that does not ask by hand cannot tell compressed from
		// uncompressed.
		req.Header.Set("Accept-Encoding", "gzip")
		ar, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatalf("%s %s: %v", label, ref, err)
		}
		n, copyErr := io.Copy(io.Discard, ar.Body)
		ar.Body.Close()
		if copyErr != nil {
			// A SHORT READ IS NOT A SMALL FILE: n feeds the 1 kB floor below,
			// so a body that died mid-transfer would read as "below the
			// floor, not a finding" — the one way this test can go green on a
			// broken asset.
			t.Fatalf("%s %s: read the asset: %v", label, ref, copyErr)
		}

		if ar.StatusCode != http.StatusOK || n == 0 {
			t.Errorf("%s: %s answered %d with %d bytes — the tag is on the page and the file is "+
				"not on the server", label, ref, ar.StatusCode, n)
			continue
		}
		// Small files are below the compressor's floor and are not a finding.
		if n > 1024 && (strings.HasSuffix(refPath, ".js") || strings.HasSuffix(refPath, ".css")) &&
			ar.Header.Get("Content-Encoding") != "gzip" {
			t.Errorf("%s: %s came back uncompressed (%d bytes, Content-Type %q) — the static handler "+
				"gzips by Content-Type, and every shop-floor display fetches this over the plant network",
				label, ref, n, ar.Header.Get("Content-Type"))
		}
	}
	if t.Failed() {
		// NOT "all served and compressed" UNDER A FAILURE: the summary is the
		// line a passing run leaves behind; printed after an error it reads
		// as a second verdict contradicting the first.
		return
	}
	t.Logf("%s: %d assets, all served and compressed", label, checked)
}

var _ = fmt.Sprintf // keep fmt import honest if the page list above changes shape
