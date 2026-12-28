package www

// instructions.go — the operator board's Instructions reader: the repo's
// wiki/Instructions folder, read-only, rendered, served to the station's
// pop-up. The wiki (Core's /wiki) is the same folder's other viewer: one
// source, two surfaces. No write door — the pages change in one place only.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer/html"

	"shingoedge/domain"
)

// instructionsRoot is the folder the reader reads: WIKI_DIR's Instructions
// subfolder — WIKI_DIR is the plant checkout's wiki/, which the installer's
// unit points at — and the repo default beside the module otherwise.
var instructionsRoot = resolveInstructionsRoot()

func resolveInstructionsRoot() string {
	base := os.Getenv("WIKI_DIR")
	if base == "" {
		base = filepath.Join("..", "wiki")
	}
	return filepath.Join(base, "Instructions")
}

// instructionsRenderer renders one page. Safe HTML is the default (goldmark
// escapes raw HTML unless Unsafe is set - it is not); the extensions are the
// ones an instruction page uses: tables and links with sanity. The rules are
// the wiki viewer's (shingo-core/www/wiki.go), so a page renders the same on
// both surfaces.
var instructionsRenderer = goldmark.New(
	goldmark.WithExtensions(extension.Table, extension.Linkify),
	goldmark.WithParserOptions(parser.WithAutoHeadingID()),
	goldmark.WithRendererOptions(html.WithHardWraps()),
)

// instructionTopic is one row of the index: the extensionless name the page's
// URL and the section button both carry, the title the button reads, the
// group the topic belongs to (the screen type's folder the topic sits in),
// and the hint under the title - the group's job in the operator's words,
// so a structural name ("Stage 2") says what the operator does there.
type instructionTopic struct {
	Name  string `json:"name"`
	Title string `json:"title"`
	Group string `json:"group,omitempty"`
	Hint  string `json:"hint,omitempty"`
}

// instructionGroupHints is each screen type's job, in the operator's words,
// under the group's name on the menu's button. The group names are the
// folders' - structural, and right for the repo - but a name like "Stage 2"
// tells the operator nothing about the work, and on a press whose loading
// windows take bare carts it reads like someone else's screen. The hint is
// the job, so the button says both.
var instructionGroupHints = map[string]string{
	instructionGroupPresses: "Running the press or the line",
	instructionGroupStage1:  "Taking bins off",
	instructionGroupStage2:  "Putting bins on bare carts",
	instructionGroupBoards:  "The loading board's windows",
	instructionGroupHomes:   "The press's own loading spots",
}

// instructionGroupGeneral is gone: no folder is every screen's — a screen
// sees only the types it matches. The constant's death is recorded here so
// nobody reintroduces a catch-all by accident.

// handleInstructionsIndex lists the folder's pages for THIS station: the
// pages of each screen type's subfolder the station matches, so a press
// screen reads press pages and a stage-2 window reads stage-2 pages. A new
// .md in the repo is a new button with no code change. ?station=<id> names
// the asking station; without one, or for a station that matches no type,
// the answer is an empty list — the menu says so rather than pretending.
// GET /instructions
func (h *Handlers) handleInstructionsIndex(w http.ResponseWriter, r *http.Request) {
	var groups []string
	if qs := r.URL.Query().Get("station"); qs != "" {
		if id, err := strconv.ParseInt(qs, 10, 64); err == nil && id > 0 {
			groups = append(groups, h.instructionGroupsFor(r.Context(), id)...)
		}
	}
	topics, err := instructionsWalk(groups)
	if err != nil {
		http.Error(w, "instructions folder not readable: "+err.Error(), http.StatusInternalServerError)
		return
	}
	// A station that matches no type walks to a nil slice, and nil encodes
	// as JSON null — an empty array is what the menu's side of the wire
	// agreed to.
	if topics == nil {
		topics = []instructionTopic{}
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(topics); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// instructionGroup names the subfolder a screen type reads its pages from,
// as the folder sits under the Instructions root.
const (
	instructionGroupPresses = "Press and Assembly"
	instructionGroupStage1  = "Stage 1"
	instructionGroupStage2  = "Stage 2"
	instructionGroupBoards  = "Loader Boards"
	instructionGroupHomes   = "Dedicated Homes"
)

// instructionGroupsFor classifies one station's screen shape and answers the
// screen types it matches, as folder names. A station the Edge cannot build
// answers nothing: the menu is the General list alone.
func (h *Handlers) instructionGroupsFor(ctx context.Context, stationID int64) []string {
	if h.stationViews == nil || h.engine == nil {
		return nil
	}
	v, err := h.stationViews.do(ctx, stationID, func(ctx context.Context) (*domain.OperatorStationView, error) {
		return h.engine.StationService().BuildView(ctx, stationID)
	})
	if err != nil || v == nil {
		return nil
	}
	return classifyInstructionGroups(v)
}

// classifyInstructionGroups is the screen-type read over a built view, pure
// so the pins can hold it without an engine. The shapes are the render's own:
// every tile a loader's is a board; a dedicated-position loader is a home; a
// TakesBare loader is a stage 2 and a LeavesBare loader its stage 1; claim
// tiles without a loader are a press or line screen. A station matching
// several shapes (a board mixing a stage pair) answers every one of them.
func classifyInstructionGroups(v *domain.OperatorStationView) []string {
	var groups []string
	loaders := 0
	for i := range v.Nodes {
		l := v.Nodes[i].Loader
		if l == nil {
			groups = appendUniqueGroup(groups, instructionGroupPresses)
			continue
		}
		loaders++
		if l.Layout == "dedicated_positions" {
			groups = appendUniqueGroup(groups, instructionGroupHomes)
		}
		if l.TakesBare {
			groups = appendUniqueGroup(groups, instructionGroupStage2)
		}
		if l.LeavesBare {
			groups = appendUniqueGroup(groups, instructionGroupStage1)
		}
	}
	if loaders > 0 && loaders == len(v.Nodes) {
		groups = appendUniqueGroup(groups, instructionGroupBoards)
	}
	return groups
}

// appendUniqueGroup adds a group name once, in order.
func appendUniqueGroup(groups []string, group string) []string {
	for _, g := range groups {
		if g == group {
			return groups
		}
	}
	return append(groups, group)
}

// handleInstructionsPage renders one markdown page: /instructions/{name...},
// the path under the Instructions root. The path is cleaned and required to
// stay under the root - a reader that can be walked out of its folder is a
// file server, not a reader. Extensionless is the canonical form; the .md the
// handler reads from is appended here. The answer is the rendered fragment
// only: the board's pop-up carries the chrome. Render or 404 - no redirect,
// so a bad link misses directly. GET /instructions/*
func (h *Handlers) handleInstructionsPage(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "*")
	// chi hands the raw path segment; the links carry escaped spaces.
	if dec, err := url.PathUnescape(name); err == nil {
		name = dec
	}
	clean := filepath.Clean(filepath.FromSlash(name) + ".md")
	root, err := filepath.Abs(instructionsRoot)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	full := filepath.Join(root, clean)
	if !strings.HasPrefix(full, root+string(filepath.Separator)) {
		http.Error(w, "not an instructions page", http.StatusNotFound)
		return
	}
	raw, err := os.ReadFile(full)
	if err != nil {
		http.Error(w, "not an instructions page", http.StatusNotFound)
		return
	}
	// [[Wikilinks]] become links the reader follows: [[Other Page]] ->
	// [Other Page](/instructions/Other%20Page). Obsidian resolves the same
	// brackets on disk, so the text serves both readers.
	text := instructionsLinkize(string(raw))
	var buf strings.Builder
	if err := instructionsRenderer.Convert([]byte(text), &buf); err != nil {
		http.Error(w, "render failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(buf.String()))
}

// instructionsWalk lists every .md under each named group's subfolder, in
// the order the groups were given. Every group is a subfolder under the
// Instructions root — there is no every-screen folder; a topic's group names
// where it came from, so the menu can label the sections.
func instructionsWalk(groups []string) ([]instructionTopic, error) {
	root, err := filepath.Abs(instructionsRoot)
	if err != nil {
		return nil, err
	}
	var out []instructionTopic
	for _, group := range groups {
		if err := walkGroup(filepath.Join(root, group), group, &out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// walkGroup lists one group's folder's .md files into out. A group with no
// folder yet (the floor has not written its pages) contributes nothing. The
// group's folder is the page's URL prefix, so the same page name in two
// groups answers at two URLs.
func walkGroup(dir, group string, out *[]instructionTopic) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".md")
		*out = append(*out, instructionTopic{
			Name:  group + "/" + name,
			Title: name,
			Group: group,
			Hint:  instructionGroupHints[group],
		})
	}
	return nil
}

// instructionsLinkize replaces [[target]] with a markdown link to the
// reader's page, the wiki viewer's rule (wikiLinkize) at this folder's URLs.
func instructionsLinkize(text string) string {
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
		b.WriteString("[" + label + "](/instructions/" + strings.ReplaceAll(target, " ", "%20") + ")")
		text = text[i+j+2:]
	}
}

// instructionsMediaType is the content type a media file serves as, by its
// extension. The reader's pages embed photographs and screenshots
// (![caption](media/tap.png)); an extension the table does not know serves
// as application/octet-stream, which a browser downloads rather than
// renders — the honest answer for a file the pages never meant to carry.
var instructionsMediaType = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
	".svg":  "image/svg+xml",
}

// handleInstructionsMedia serves one media file the pages embed: the same
// folder the reader renders, the same traversal guard, read-only. A .md
// refused here — the renderer stays the pages' only door, so a typo in a
// media path cannot hand out a page's source with headers that make a
// browser download it. GET /instructions-media/*
func (h *Handlers) handleInstructionsMedia(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "*")
	if dec, err := url.PathUnescape(name); err == nil {
		name = dec
	}
	clean := filepath.Clean(filepath.FromSlash(name))
	root, err := filepath.Abs(instructionsRoot)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	full := filepath.Join(root, clean)
	if !strings.HasPrefix(full, root+string(filepath.Separator)) {
		http.Error(w, "not an instructions page", http.StatusNotFound)
		return
	}
	if strings.EqualFold(filepath.Ext(full), ".md") {
		http.Error(w, "not an instructions page", http.StatusNotFound)
		return
	}
	f, err := os.Open(full)
	if err != nil {
		http.Error(w, "not an instructions page", http.StatusNotFound)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		http.Error(w, "not an instructions page", http.StatusNotFound)
		return
	}
	ct, ok := instructionsMediaType[strings.ToLower(filepath.Ext(full))]
	if !ok {
		// ServeContent sniffs what it is not told; a type the table does not
		// name downloads rather than renders, the honest answer for a file
		// the pages never meant to carry.
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	http.ServeContent(w, r, st.Name(), st.ModTime(), f)
}
