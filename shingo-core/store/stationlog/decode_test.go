package stationlog

import (
	"encoding/json"
	"reflect"
	"testing"

	"shingo/protocol"
)

// TestDecodePage_SetsAsideEachRowItCannotRead: a page from row 10 with one row
// of each kind DecodePage sets aside, between two it keeps (a reading and a
// start row with its mark). Each row is keyed by its place in the page; a key
// the row does not know (station) is ignored, so a station named in a row is
// never read; the page names none either.
func TestDecodePage_SetsAsideEachRowItCannotRead(t *testing.T) {
	t.Parallel()
	p := protocol.LogPage{Era: 3, First: 10, Rows: []json.RawMessage{
		json.RawMessage(`{"id":10,"kind":"reading","body":{"delta":2},"station":"elsewhere"}`),
		json.RawMessage(`[10]`),
		json.RawMessage(`{"id":12,"kind":"","body":{}}`),
		json.RawMessage(`{"id":99,"kind":"draw","body":{}}`),
		json.RawMessage(`{"id":14,"kind":"draw","body":"text"}`),
		json.RawMessage(`{"id":15,"kind":"draw"}`),
		json.RawMessage(`{"id":16,"kind":"start","body":{}}`),
		json.RawMessage(`{"id":17,"kind":"start","body":{"mark":"m-17"}}`),
	}}
	got := DecodePage("edge-decode.line", p)
	type kept struct {
		ID   int64
		Kind string
		Body string
	}
	var keptRows []kept
	for _, r := range got.Rows {
		keptRows = append(keptRows, kept{r.ID, r.Kind, string(r.Body)})
	}
	if want := []kept{{10, "reading", `{"delta":2}`}, {17, "start", `{"mark":"m-17"}`}}; !reflect.DeepEqual(keptRows, want) {
		t.Errorf("rows kept = %+v, want %+v", keptRows, want)
	}
	type aside struct {
		ID     int64
		Kind   string
		Reason string
	}
	var asideRows []aside
	for _, a := range got.Aside {
		asideRows = append(asideRows, aside{a.ID, a.Kind, a.Reason})
		if !reflect.DeepEqual([]byte(a.Raw), []byte(p.Rows[a.ID-10])) {
			t.Errorf("row %d set aside with %s, want the bytes received %s", a.ID, a.Raw, p.Rows[a.ID-10])
		}
	}
	want := []aside{
		{11, "", "the row is not a log row: json: cannot unmarshal array into Go value of type protocol.LogRow"},
		{12, "", "the row names no kind"},
		{13, "draw", "its id is 99, its place in the page is 13"},
		{14, "draw", "the body is not a JSON object"},
		{15, "draw", "the body is not a JSON object"},
		{16, "start", "a start row with no mark"},
	}
	if !reflect.DeepEqual(asideRows, want) {
		t.Errorf("rows set aside =\n%+v\nwant\n%+v", asideRows, want)
	}
	if got.Station != "edge-decode.line" || got.Era != 3 || got.First != 10 || got.Len() != 8 {
		t.Errorf("the page = %s era %d from %d, %d rows; want edge-decode.line era 3 from 10, 8 rows",
			got.Station, got.Era, got.First, got.Len())
	}
}

// TestPersonsCount_IsACountRowByAPersonNamingACartAndACount: of a page's rows,
// a person's count is a count row naming a cart and a count of 0 or more by
// a person, as the Material page's RELEASE writes one (personsMaterialCount),
// whatever its reason but the three the Edge writes for Core's number: its
// count door's reply (core_count), a fenced count and Core's adjustment
// (core). The seat's own count names no one; "core" is a lifecycle actor.
func TestPersonsCount_IsACountRowByAPersonNamingACartAndACount(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, kind, body string
		want             bool
	}{
		{"the Material page's typed count", "count", `{"seat":1,"cart":7,"count":12,"reason":"material_page","by":"operator"}`, true},
		{"a count of 0", "count", `{"seat":1,"cart":7,"count":0,"reason":"material_page","by":"operator"}`, true},
		{"the seat's own count", "count", `{"seat":1,"cart":7,"count":12,"reason":"material_page"}`, false},
		{"Core's lifecycle", "count", `{"seat":1,"cart":7,"count":12,"reason":"material_page","by":"core"}`, false},
		{"no cart", "count", `{"seat":1,"count":12,"reason":"material_page","by":"operator"}`, false},
		{"no count", "count", `{"seat":1,"cart":7,"reason":"material_page","by":"operator"}`, false},
		{"a count below 0", "count", `{"seat":1,"cart":7,"count":-1,"reason":"material_page","by":"operator"}`, false},
		{"the count door's reply", "count", `{"seat":1,"cart":7,"count":12,"reason":"core_count","by":"operator"}`, false},
		{"a fenced count", "count", `{"seat":1,"cart":7,"count":12,"reason":"fenced","by":"operator"}`, false},
		{"Core's adjustment by a person", "count", `{"seat":1,"cart":7,"count":12,"reason":"core","by":"operator"}`, false},
		{"a bind by count", "bind", `{"seat":1,"cart":7,"count":12,"reason":"count","by":"operator"}`, false},
	} {
		got, ok, err := personsCount("edge-persons.line", 2, Row{ID: 9, Kind: c.kind, Body: []byte(c.body)})
		if ok != c.want || err != nil {
			t.Errorf("%s: a person's count %t (%v), want %t", c.name, ok, err, c.want)
			continue
		}
		want := PersonsCount{Station: "edge-persons.line", Era: 2, ID: 9, Cart: 7, Count: 12, By: "operator"}
		if c.name == "a count of 0" {
			want.Count = 0
		}
		if ok && got != want {
			t.Errorf("%s: read %+v, want %+v", c.name, got, want)
		}
	}
}
