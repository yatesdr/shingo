package main

import (
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// A pg_dump fragment in the shapes Core's baseline carries: a column list
// with defaults, a generated column and an inline check; the sequence default,
// primary key, unique and foreign key added by ALTER TABLE; a partial unique
// index; a partitioned table; and a function body whose semicolons must not
// end anything.
const pgFixture = `CREATE FUNCTION public.f() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
		 BEGIN
		   RETURN NEW;
		 END
		 $$;

CREATE TABLE public.bins (
    id bigint NOT NULL,
    label text DEFAULT ''::text NOT NULL,
    node_id bigint,
    status text DEFAULT 'available'::text NOT NULL,
    bare boolean GENERATED ALWAYS AS ((bare_of IS NOT NULL)) STORED NOT NULL,
    CONSTRAINT bins_status_check CHECK ((status = ANY (ARRAY['available'::text, 'retired'::text])))
);

CREATE TABLE public.events (
    id bigint NOT NULL,
    at timestamp with time zone NOT NULL
)
PARTITION BY RANGE (at);

CREATE TABLE public.nodes (
    id bigint NOT NULL,
    name text NOT NULL
);

ALTER TABLE ONLY public.bins ALTER COLUMN id SET DEFAULT nextval('public.bins_id_seq'::regclass);

ALTER TABLE ONLY public.bins
    ADD CONSTRAINT bins_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.nodes
    ADD CONSTRAINT nodes_name_key UNIQUE (name);

ALTER TABLE ONLY public.bins
    ADD CONSTRAINT bins_node_id_fkey FOREIGN KEY (node_id) REFERENCES public.nodes(id) ON DELETE SET NULL;

CREATE UNIQUE INDEX bins_label_key ON public.bins USING btree (label) WHERE (label <> ''::text);
`

func TestParsePgDump_ReadsEachShape(t *testing.T) {
	tables, err := parsePgDump(pgFixture)
	testutil.MustNoErr(t, err, "")
	by := map[string]*sqlTable{}
	for _, tb := range tables {
		by[tb.name] = tb
	}
	if len(by) != 3 {
		t.Fatalf("tables = %v, want bins, events, nodes", tables)
	}
	bins := by["bins"]
	cols := map[string]sqlColumn{}
	for _, c := range bins.cols {
		cols[c.name] = c
	}
	cases := []struct {
		col           string
		typ, def, key string
		notNull       bool
	}{
		{"id", "bigint", "nextval('bins_id_seq')", "PK", true},
		{"label", "text", "''", "", true},
		{"node_id", "bigint", "", "→ `nodes(id) ON DELETE SET NULL`", false},
		{"status", "text", "'available'", "", true},
		{"bare", "boolean", "generated: ((bare_of IS NOT NULL))", "", true},
	}
	for _, c := range cases {
		got, ok := cols[c.col]
		if !ok {
			t.Errorf("bins.%s not read", c.col)
			continue
		}
		if got.typ != c.typ || got.def != c.def || got.key != c.key || got.notNull != c.notNull {
			t.Errorf("bins.%s = %+v, want type %q default %q key %q notNull %v", c.col, got, c.typ, c.def, c.key, c.notNull)
		}
	}
	notes := strings.Join(bins.notes, "\n")
	for _, want := range []string{"Check `(status = ANY (ARRAY['available', 'retired']))`", "Unique (label) where `label <> ''`"} {
		if !strings.Contains(notes, want) {
			t.Errorf("bins notes miss %q:\n%s", want, notes)
		}
	}
	if c := by["nodes"].col("name"); c == nil || c.key != "unique" {
		t.Errorf("nodes.name = %+v, want unique", c)
	}
	if n := strings.Join(by["events"].notes, ""); !strings.Contains(n, "Partitioned: `RANGE (at)`") {
		t.Errorf("events notes = %q, want the partitioning", n)
	}
	if _, err := parsePgDump("CREATE TABLE public.t (\n    CONSTRAINT x EXCLUDE (a WITH =)\n);\n"); err == nil {
		t.Error("an unread table constraint parsed without error")
	}
}

// TestEmitSchema_TheRealBaseline: Core's baseline parses, every table has
// columns, and one named table renders alone — so a baseline shape the parser
// does not know fails here.
func TestEmitSchema_TheRealBaseline(t *testing.T) {
	tables, err := loadSchema(repoRoot, coreBaseline)
	testutil.MustNoErr(t, err, "")
	for _, tb := range tables {
		if len(tb.cols) == 0 {
			t.Errorf("%s: %s has no columns", coreBaseline, tb.name)
		}
	}
	one, err := emitSchema(repoRoot, coreBaseline, []string{"edge_registry"})
	testutil.MustNoErr(t, err, "")
	if !strings.Contains(one, "| `station_uid` |") || strings.Contains(one, "####") {
		t.Errorf("%s edge_registry alone:\n%s", coreBaseline, one)
	}
	if _, err := emitSchema(repoRoot, coreBaseline, []string{"no_such_table"}); err == nil {
		t.Errorf("%s: an unknown table emitted without error", coreBaseline)
	}
	if _, err := emitSchema(repoRoot, coreBaseline, nil); err == nil {
		t.Errorf("%s: no table named emitted without error", coreBaseline)
	}
}

// TestEmitVocabularies_RealTree pins the two enum tables on the real
// protocol package: every OrderType constant is a row, and swap modes split
// into configurable rows and the rest.
func TestEmitVocabularies_RealTree(t *testing.T) {
	types, err := emitOrderTypes(repoRoot, nil)
	testutil.MustNoErr(t, err, "")
	for _, want := range []string{"| `retrieve` | `OrderTypeRetrieve` |", "| `complex` | `OrderTypeComplex` |"} {
		if !strings.Contains(types, want) {
			t.Errorf("order types miss %q:\n%s", want, types)
		}
	}
	modes, err := emitSwapModes(repoRoot, nil)
	testutil.MustNoErr(t, err, "")
	if !strings.Contains(modes, "| `two_robot` | `SwapModeTwoRobot` | yes |") || !strings.Contains(modes, "`manual_swap` (`SwapModeManualSwap`)") {
		t.Errorf("swap modes:\n%s", modes)
	}
}
