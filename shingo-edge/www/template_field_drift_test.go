package www

import (
	"io/fs"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/domain"
)

// TestTemplateRuntimeFieldsExistOnDomainType pins that every .Runtime.<Name>
// in every template names a field or method of domain.RuntimeState. A
// template's field reference is resolved by reflection at execute time, so a
// Go-side rename compiles, vets and tests green while the page dies at the
// first row that reaches it, half-rendered behind a 200.
//
// Scar: RemainingUOP became RemainingUOPCached and
// partials/production-body.html kept the old name at three sites, so the
// Production page died mid-row on any node with a runtime state, losing its
// UOP and actions columns, its modals and footer; opening the page found it.
func TestTemplateRuntimeFieldsExistOnDomainType(t *testing.T) {
	t.Parallel()
	ref := regexp.MustCompile(`\.Runtime\.([A-Za-z_][A-Za-z0-9_]*)`)

	rt := reflect.TypeFor[domain.RuntimeState]()
	ptr := reflect.PointerTo(rt)
	known := func(name string) bool {
		if _, ok := rt.FieldByName(name); ok {
			return true
		}
		if _, ok := ptr.MethodByName(name); ok {
			return true
		}
		_, ok := rt.MethodByName(name)
		return ok
	}

	seen := map[string]map[string]bool{} // field name -> set of templates referencing it

	err := fs.WalkDir(templatesFS, "templates", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(p) != ".html" {
			return err
		}
		body, err := fs.ReadFile(templatesFS, p)
		if err != nil {
			return err
		}
		for _, m := range ref.FindAllStringSubmatch(string(body), -1) {
			if seen[m[1]] == nil {
				seen[m[1]] = map[string]bool{}
			}
			seen[m[1]][p] = true
		}
		return nil
	})
	testutil.MustNoErr(t, err, "walk templates")

	// A check must know whether it had the input to check: if the regex stops
	// matching (the templates move, or the accessor changes shape), this test
	// would go green while checking nothing.
	if len(seen) == 0 {
		t.Fatal("no .Runtime.<Field> references found in any template — " +
			"either the templates moved out of templatesFS or this guard has " +
			"stopped recognising the reference it exists to check")
	}

	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		if known(name) {
			continue
		}
		files := make([]string, 0, len(seen[name]))
		for f := range seen[name] {
			files = append(files, f)
		}
		sort.Strings(files)
		t.Errorf("%s references .Runtime.%s, which is not a field or method on domain.RuntimeState.\n"+
			"  The page renders 200 and then dies mid-element the first time a row reaches it.\n"+
			"  Rename the reference in the template to the current field name (see shingoedge/domain.RuntimeState).",
			strings.Join(files, ", "), name)
	}
}
