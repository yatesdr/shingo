package www

// wiki.go - the plant wiki's viewer: Core serves the repo's wiki/ folder
// (plain markdown, the same files GitHub shows and Obsidian opens) at /wiki.
//
// THE WIKI IS NOT THE DOCS. docs/ is the developer documentation, held to
// the code by CI (docstamp, repolint). The wiki is the floor's own pages:
// how to run, configure, and live with Core and Edge, written by the people
// who do the work. Its freshness contract is the people, not the pipeline,
// which is why it lives outside docs/ and outside the doc gates.
//
// THE VIEWER IS A READER, NOT A SURFACE. It renders what the files say and
// nothing else: a folder index and one page at a time, markdown to HTML,
// [[wikilinks]] turned into links the viewer can follow. No editing, no
// writes - the wiki is edited in a text editor or Obsidian and committed;
// a write door on the shop floor's viewer would be a second place the
// pages could change, and the whole point of the folder is one source.

import (
	"html/template"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer/html"
)

// wikiRoot is the wiki folder, resolved once at construction. WIKI_DIR env
// wins (the dev container points it at the copied folder); the default is
// the repo's wiki/ beside the module, which is where a build-from-source
// run finds it.
var wikiRoot = resolveWikiRoot()

func resolveWikiRoot() string {
	if z := os.Getenv("WIKI_DIR"); z != "" {
		return z
	}
	return filepath.Join("..", "wiki")
}

// wikiRenderer renders one page. Safe HTML is the default (goldmark escapes
// raw HTML unless Unsafe is set - it is not); the extensions are the ones a
// plant page uses: tables and links with sanity.
var wikiRenderer = goldmark.New(
	goldmark.WithExtensions(extension.Table, extension.Linkify),
	goldmark.WithParserOptions(parser.WithAutoHeadingID()),
	goldmark.WithRendererOptions(html.WithHardWraps()),
)

// wikiPage is one rendered page for the template. Content is template.HTML:
// goldmark escapes raw HTML in the source (Unsafe is not set), so the string
// it hands back is the safe one - the template escaping it again would show
// the page as tags.
type wikiPage struct {
	Name    string
	Title   string
	Content template.HTML
}

// wikiList is the index: every markdown page, folder-grouped, sorted.
type wikiList struct {
	Folders []wikiFolder
}

type wikiFolder struct {
	Name  string
	Pages []string
}

// handleWiki opens the wiki: the Home page, directly - the tab is a door
// into the wiki, not into a table of contents. The all-pages listing lives
// at /wiki/all, linked from every page's header.
func (h *Handlers) handleWiki(w http.ResponseWriter, r *http.Request) {
	h.renderWikiPage(w, r, "Home")
}

// handleWikiIndex renders the all-pages listing.
func (h *Handlers) handleWikiIndex(w http.ResponseWriter, r *http.Request) {
	pages, err := wikiWalk()
	if err != nil {
		http.Error(w, "wiki folder not readable: "+err.Error(), http.StatusInternalServerError)
		return
	}
	h.render(w, r, "wiki.html", map[string]any{
		"Page":    "wiki",
		"Title":   "All pages",
		"Folders": pages.Folders,
	})
}

// handleWikiPage renders one markdown page: /wiki/{name...}, the path under
// the wiki root. The path is cleaned and required to stay under the root -
// a viewer that can be walked out of its folder is a file server, not a
// reader. Extensionless is the canonical form (the links carry no .md);
// a .md URL redirects to it.
func (h *Handlers) handleWikiPage(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "*")
	// chi hands the raw path segment; the viewer's links carry escaped spaces.
	if dec, err := url.PathUnescape(name); err == nil {
		name = dec
	}
	if strings.HasSuffix(name, ".md") {
		http.Redirect(w, r, "/wiki/"+strings.ReplaceAll(strings.TrimSuffix(name, ".md"), " ", "%20"), http.StatusMovedPermanently)
		return
	}
	if name == "" {
		name = "Home"
	}
	h.renderWikiPage(w, r, name)
}

// renderWikiPage reads and renders one page by its extensionless name.
func (h *Handlers) renderWikiPage(w http.ResponseWriter, r *http.Request, name string) {
	clean := filepath.Clean(filepath.FromSlash(name) + ".md")
	root, err := filepath.Abs(wikiRoot)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	full := filepath.Join(root, clean)
	if !strings.HasPrefix(full, root+string(filepath.Separator)) {
		http.Error(w, "not a wiki page", http.StatusNotFound)
		return
	}
	raw, err := os.ReadFile(full)
	if err != nil {
		http.Error(w, "not a wiki page", http.StatusNotFound)
		return
	}
	// [[Wikilinks]] become links the viewer follows: [[Folder/Page]] ->
	// [Folder/Page](/wiki/Folder/Page.md). Obsidian resolves the same
	// brackets on disk, so the text serves both readers.
	text := wikiLinkize(string(raw))
	var buf strings.Builder
	if err := wikiRenderer.Convert([]byte(text), &buf); err != nil {
		http.Error(w, "render failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	title := strings.TrimSuffix(filepath.Base(clean), ".md")
	h.render(w, r, "wiki.html", map[string]any{
		"Page":    "wiki",
		"Title":   title,
		"Current": strings.TrimSuffix(filepath.ToSlash(clean), ".md"),
		// template.HTML, deliberately: goldmark escapes raw HTML in the source
		// (Unsafe is not set), so the string it hands back is the safe one -
		// letting the template escape it again would show the page as tags.
		"Doc": wikiPage{Name: strings.TrimSuffix(filepath.ToSlash(clean), ".md"), Title: title, Content: template.HTML(buf.String())},
	})
}

// wikiLinkize replaces [[target]] with a markdown link to the viewer's page.
func wikiLinkize(text string) string {
	var b strings.Builder
	for {
		i := strings.Index(text, "[[")
		if i < 0 {
			b.WriteString(text)
			return b.String()
		}
		j := strings.Index(text[i:], "]]")
		if j < 0 {
			b.WriteString(text)
			return b.String()
		}
		target := text[i+2 : i+j]
		b.WriteString(text[:i])
		label := target
		if k := strings.LastIndex(label, "/"); k >= 0 {
			label = label[k+1:]
		}
		// Extensionless links: spaces escape, the path's own separators stay
		// path separators, and the handler appends the .md it reads from.
		b.WriteString("[" + label + "](/wiki/" + strings.ReplaceAll(target, " ", "%20") + ")")
		text = text[i+j+2:]
	}
}

// wikiWalk lists every .md under the root, folder-grouped. The root itself
// is the folder "" (Home.md lives there).
func wikiWalk() (*wikiList, error) {
	root, err := filepath.Abs(wikiRoot)
	if err != nil {
		return nil, err
	}
	list := &wikiList{}
	byFolder := map[string][]string{}
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".md") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		// The viewer's names are extensionless - the display and the href
		// both read clean; the handler appends the .md it reads from.
		rel = strings.TrimSuffix(rel, ".md")
		folder := ""
		page := filepath.ToSlash(rel)
		if k := strings.LastIndex(page, "/"); k >= 0 {
			folder, page = page[:k], page[k+1:]
		}
		byFolder[folder] = append(byFolder[folder], page)
		return nil
	})
	if err != nil {
		return nil, err
	}
	folders := make([]string, 0, len(byFolder))
	for f := range byFolder {
		folders = append(folders, f)
	}
	sort.Strings(folders)
	for _, f := range folders {
		pages := byFolder[f]
		sort.Strings(pages)
		list.Folders = append(list.Folders, wikiFolder{Name: f, Pages: pages})
	}
	return list, nil
}

// wikiPagePath is the viewer's URL for a page name, encoded.
func wikiPagePath(name string) string {
	return "/wiki/" + url.PathEscape(name)
}
