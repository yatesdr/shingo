package main

// datamodel.go — the generated blocks of docs/data-model.md, the protocol
// vocabularies the tables store (order types, swap modes; statuses are
// wire.go's table), and a named Core table's columns for a doc that shows one
// in place (wire-protocol.md's edge_registry), read from Core's committed
// baseline.
//
// The baseline is pg_dump of a migrated Postgres (`make schema-baseline`), so a
// column the generator shows is one a new database is born with. It carries
// the COMMENT ON statements migration 185 applies
// (shingo-core/store/schema/comments.sql): a column's becomes its Comment, a
// table's its first note. Its seed rows are not shape, and are read past.

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"shingo/protocol"
)

func init() {
	register(Generator{Name: coreBaseline, Emit: func(root string, args []string) (string, error) {
		return emitSchema(root, coreBaseline, args)
	}})
	register(Generator{Name: "protocol/types.go OrderType", Emit: emitOrderTypes})
	register(Generator{Name: "protocol/swap_mode.go ConfigurableSwapModes", Emit: emitSwapModes})
}

const coreBaseline = "shingo-core/store/schema/baseline.sql"

// sqlColumn is one column of a table.
type sqlColumn struct {
	name, typ, def, key, comment string
	notNull                      bool
}

// sqlTable is one table: its columns and the constraints that span them.
type sqlTable struct {
	name  string
	cols  []sqlColumn
	notes []string // table-level keys, unique indexes and checks, rendered
}

func (t *sqlTable) col(name string) *sqlColumn {
	for i := range t.cols {
		if t.cols[i].name == name {
			return &t.cols[i]
		}
	}
	return nil
}

func (t *sqlTable) addRef(col, target string) {
	if c := t.col(col); c != nil {
		c.key = joinNote(c.key, "→ `"+target+"`")
	} else {
		t.notes = append(t.notes, fmt.Sprintf("Foreign key (%s) → `%s`", col, target))
	}
}

func (t *sqlTable) setPK(cols []string) {
	if len(cols) == 1 {
		if c := t.col(cols[0]); c != nil {
			c.key = joinNote("PK", c.key)
			return
		}
	}
	t.notes = append(t.notes, "Primary key ("+strings.Join(cols, ", ")+")")
}

func (t *sqlTable) addUnique(cols []string, where string) {
	if len(cols) == 1 && where == "" {
		if c := t.col(cols[0]); c != nil {
			c.key = joinNote(c.key, "unique")
			return
		}
	}
	note := "Unique (" + strings.Join(cols, ", ") + ")"
	if where != "" {
		note += " where `" + where + "`"
	}
	t.notes = append(t.notes, note)
}

func joinNote(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + ", " + b
}

var schemaCache sync.Map // root+path → []*sqlTable

func loadSchema(root, path string) ([]*sqlTable, error) {
	key := root + "\x00" + path
	if v, ok := schemaCache.Load(key); ok {
		return v.([]*sqlTable), nil
	}
	raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(path)))
	if err != nil {
		return nil, err
	}
	src := strings.ReplaceAll(string(raw), "\r\n", "\n")
	tables, err := parsePgDump(src)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(tables) == 0 {
		return nil, fmt.Errorf("%s: no CREATE TABLE found", path)
	}
	schemaCache.Store(key, tables)
	return tables, nil
}

// ---------------------------------------------------------------------------
// Core's baseline: pg_dump output.

var (
	pgCreateRe  = regexp.MustCompile(`(?ms)^CREATE TABLE public\.(\w+) \(\n(.*?)\n\)(?:\n(PARTITION BY [^;]*))?;`)
	pgAlterRe   = regexp.MustCompile(`(?m)^ALTER TABLE (?:ONLY )?public\.(\w+)\n\s+ADD CONSTRAINT \w+ (.*);$`)
	pgSerialRe  = regexp.MustCompile(`(?m)^ALTER TABLE ONLY public\.(\w+) ALTER COLUMN (\w+) SET DEFAULT (.*);$`)
	pgUniqIdxRe = regexp.MustCompile(`(?m)^CREATE UNIQUE INDEX \w+ ON public\.(\w+) USING \w+ \((.*?)\)(?: WHERE (.*))?;$`)
	pgPKRe      = regexp.MustCompile(`^PRIMARY KEY \((.*)\)$`)
	pgUniqueRe  = regexp.MustCompile(`^UNIQUE \((.*)\)$`)
	pgFKRe      = regexp.MustCompile(`^FOREIGN KEY \((.*?)\) REFERENCES public\.(\w+\(.*?\))(.*)$`)
	pgCheckRe   = regexp.MustCompile(`^CHECK \((.*)\)( NOT VALID)?$`)

	pgColCommentRe = regexp.MustCompile(`(?m)^COMMENT ON COLUMN public\.(\w+)\.(\w+) IS '((?:[^']|'')*)';$`)
	pgTabCommentRe = regexp.MustCompile(`(?m)^COMMENT ON TABLE public\.(\w+) IS '((?:[^']|'')*)';$`)
)

func parsePgDump(src string) ([]*sqlTable, error) {
	byName := map[string]*sqlTable{}
	var out []*sqlTable
	for _, m := range pgCreateRe.FindAllStringSubmatch(src, -1) {
		t := &sqlTable{name: m[1]}
		for _, item := range splitTop(m[2]) {
			item = strings.TrimSpace(item)
			if rest, ok := strings.CutPrefix(item, "CONSTRAINT "); ok {
				_, body, _ := strings.Cut(rest, " ")
				if c := pgCheckRe.FindStringSubmatch(body); c != nil {
					t.notes = append(t.notes, "Check `"+sqlText(c[1])+"`")
					continue
				}
				return nil, fmt.Errorf("%s: unread table constraint %q", t.name, item)
			}
			t.cols = append(t.cols, parsePgColumn(item))
		}
		if m[3] != "" {
			t.notes = append(t.notes, "Partitioned: `"+strings.TrimPrefix(m[3], "PARTITION BY ")+"`")
		}
		byName[t.name] = t
		out = append(out, t)
	}
	for _, m := range pgSerialRe.FindAllStringSubmatch(src, -1) {
		if t := byName[m[1]]; t != nil {
			if c := t.col(m[2]); c != nil {
				c.def = sqlText(m[3])
			}
		}
	}
	for _, m := range pgAlterRe.FindAllStringSubmatch(src, -1) {
		t := byName[m[1]]
		if t == nil {
			return nil, fmt.Errorf("a constraint on unknown table %s", m[1])
		}
		body := m[2]
		switch {
		case pgPKRe.MatchString(body):
			t.setPK(splitList(pgPKRe.FindStringSubmatch(body)[1]))
		case pgUniqueRe.MatchString(body):
			t.addUnique(splitList(pgUniqueRe.FindStringSubmatch(body)[1]), "")
		case pgFKRe.MatchString(body):
			f := pgFKRe.FindStringSubmatch(body)
			target := f[2]
			if tail := strings.TrimSpace(f[3]); tail != "" {
				target += " " + tail
			}
			t.addRef(f[1], target)
		case pgCheckRe.MatchString(body):
			t.notes = append(t.notes, "Check `"+sqlText(pgCheckRe.FindStringSubmatch(body)[1])+"`")
		default:
			return nil, fmt.Errorf("%s: unread constraint %q", t.name, body)
		}
	}
	for _, m := range pgUniqIdxRe.FindAllStringSubmatch(src, -1) {
		if t := byName[m[1]]; t != nil {
			t.addUnique(splitList(m[2]), sqlText(strings.TrimSuffix(strings.TrimPrefix(m[3], "("), ")")))
		}
	}
	for _, m := range pgColCommentRe.FindAllStringSubmatch(src, -1) {
		if t := byName[m[1]]; t != nil {
			if c := t.col(m[2]); c != nil {
				c.comment = strings.ReplaceAll(m[3], "''", "'")
			}
		}
	}
	for _, m := range pgTabCommentRe.FindAllStringSubmatch(src, -1) {
		if t := byName[m[1]]; t != nil {
			t.notes = append([]string{strings.ReplaceAll(m[2], "''", "'")}, t.notes...)
		}
	}
	return out, nil
}

func parsePgColumn(item string) sqlColumn {
	name, rest, _ := strings.Cut(item, " ")
	c := sqlColumn{name: strings.Trim(name, `"`)}
	if r, ok := strings.CutSuffix(rest, " NOT NULL"); ok {
		c.notNull, rest = true, r
	}
	if typ, gen, ok := strings.Cut(rest, " GENERATED ALWAYS AS "); ok {
		c.typ, c.def = typ, "generated: "+sqlText(strings.TrimSuffix(gen, " STORED"))
		return c
	}
	if typ, def, ok := strings.Cut(rest, " DEFAULT "); ok {
		c.typ, c.def = typ, sqlText(def)
		return c
	}
	c.typ = rest
	return c
}

// sqlText drops the dump's noise from an expression: the schema prefix and
// the casts a reader does not need (a text literal on a text column, the
// regclass of a sequence name).
func sqlText(s string) string {
	s = strings.ReplaceAll(s, "public.", "")
	s = strings.ReplaceAll(s, "::text", "")
	s = strings.ReplaceAll(s, "::regclass", "")
	return strings.TrimSpace(s)
}

// splitTop splits on commas outside parentheses and quotes.
func splitTop(s string) []string {
	var out []string
	depth, in, start := 0, false, 0
	for i, r := range s {
		switch {
		case r == '\'':
			in = !in
		case !in && r == '(':
			depth++
		case !in && r == ')':
			depth--
		case !in && depth == 0 && r == ',':
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}

func splitList(s string) []string {
	var out []string
	for _, p := range splitTop(s) {
		out = append(out, strings.Trim(strings.TrimSpace(p), `"`))
	}
	return out
}

// ---------------------------------------------------------------------------
// Rendering.

func code(s string) string {
	if s == "" {
		return ""
	}
	return "`" + strings.ReplaceAll(s, "|", `\|`) + "`"
}

func renderColumns(b *strings.Builder, t *sqlTable) {
	withComment := false
	for _, c := range t.cols {
		if c.comment != "" {
			withComment = true
		}
	}
	if withComment {
		b.WriteString("| Column | Type | Not null | Default | Key | Comment |\n|---|---|---|---|---|---|\n")
	} else {
		b.WriteString("| Column | Type | Not null | Default | Key |\n|---|---|---|---|---|\n")
	}
	for _, c := range t.cols {
		nn := ""
		if c.notNull {
			nn = "yes"
		}
		fmt.Fprintf(b, "| `%s` | %s | %s | %s | %s |", c.name, code(c.typ), nn, code(c.def), cell(c.key))
		if withComment {
			fmt.Fprintf(b, " %s |", cell(c.comment))
		}
		b.WriteString("\n")
	}
	if len(t.notes) > 0 {
		b.WriteString("\n")
		for _, n := range t.notes {
			fmt.Fprintf(b, "- %s\n", strings.ReplaceAll(n, "|", `\|`))
		}
	}
}

// emitSchema renders the named tables' column tables, for a doc that shows a
// table in place. It takes at least one name.
func emitSchema(root, path string, args []string) (string, error) {
	if len(args) == 0 {
		return "", fmt.Errorf("name the tables to render")
	}
	tables, err := loadSchema(root, path)
	if err != nil {
		return "", err
	}
	byName := map[string]*sqlTable{}
	for _, t := range tables {
		byName[t.name] = t
	}
	var b strings.Builder
	for i, a := range args {
		t := byName[a]
		if t == nil {
			return "", fmt.Errorf("%s has no table %s", path, a)
		}
		if i > 0 {
			fmt.Fprintf(&b, "\n`%s`:\n\n", a)
		}
		renderColumns(&b, t)
	}
	return b.String(), nil
}

// ---------------------------------------------------------------------------
// Protocol vocabularies stored in the tables.

func emitOrderTypes(root string, args []string) (string, error) {
	if len(args) > 0 {
		return "", fmt.Errorf("takes no arguments")
	}
	p, err := loadProto(root)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("| Order type | Constant | Meaning |\n|---|---|---|\n")
	n := 0
	for _, c := range p.consts {
		if c.typ != "OrderType" {
			continue
		}
		n++
		fmt.Fprintf(&b, "| `%s` | `%s` | %s |\n", c.value, c.name, cell(c.doc))
	}
	if n == 0 {
		return "", fmt.Errorf("protocol declares no OrderType constants")
	}
	return b.String(), nil
}

func emitSwapModes(root string, args []string) (string, error) {
	if len(args) > 0 {
		return "", fmt.Errorf("takes no arguments")
	}
	p, err := loadProto(root)
	if err != nil {
		return "", err
	}
	name := func(m protocol.SwapMode) (string, error) {
		c, ok := p.constFor("SwapMode", string(m))
		if !ok {
			return "", fmt.Errorf("no SwapMode constant holds %q", m)
		}
		return c.name, nil
	}
	configurable := map[protocol.SwapMode]bool{}
	var b strings.Builder
	b.WriteString("| Swap mode | Constant | Two robots |\n|---|---|---|\n")
	for _, m := range protocol.ConfigurableSwapModes() {
		configurable[m] = true
		n, err := name(m)
		if err != nil {
			return "", err
		}
		two := "no"
		if m.IsTwoRobot() {
			two = "yes"
		}
		fmt.Fprintf(&b, "| `%s` | `%s` | %s |\n", m, n, two)
	}
	var rest []string
	for _, m := range protocol.AllSwapModes() {
		if !configurable[m] {
			n, err := name(m)
			if err != nil {
				return "", err
			}
			rest = append(rest, fmt.Sprintf("`%s` (`%s`)", m, n))
		}
	}
	if len(rest) > 0 {
		fmt.Fprintf(&b, "\nIn `AllSwapModes` but not configurable (never stored on a claim): %s.\n", strings.Join(rest, ", "))
	}
	return b.String(), nil
}
