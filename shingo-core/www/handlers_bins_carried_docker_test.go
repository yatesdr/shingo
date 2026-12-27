//go:build docker

package www

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingocore/domain"
	"shingocore/fleet"
	"shingocore/internal/testdb"
	"shingocore/store/bins"
	"shingocore/store/nodes"
)

// The bins page is the only surface that can offer recover_carried_bin.
// RecoverCarriedBin accepts exactly the bins on a `_ROBOT:*` node, and
// ListAnomalousTransitBins excludes those by name — so the diagnostics
// anomalies table cannot list one, and the action had no handle anywhere. Zero
// rows have ever been recorded at Springfield.

// loginCookie performs a real login and returns the session cookie, so a page
// render sees .Authenticated true the way a browser does.
func loginCookie(t *testing.T, h *Handlers) *http.Cookie {
	t.Helper()
	h.ensureDefaultAdmin() // admin/admin
	form := url.Values{}
	form.Set("username", "admin")
	form.Set("password", "admin")
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.handleLogin(rec, req)
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionName {
			return c
		}
	}
	t.Fatal("login did not set a session cookie")
	return nil
}

func binsPage(t *testing.T, h *Handlers, cookie *http.Cookie) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/bins", nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	h.handleBins(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("bins page status %d", rec.Code)
	}
	return rec.Body.String()
}

// THE BUTTON IS FOR CARRIED BINS AND NOTHING ELSE. A bin at a real node is not
// on anybody's deck, and offering to return it would be
// offering an action that can only be refused.
func TestBinsPage_ReturnButtonRendersOnlyForCarriedBins(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	loadTestTemplates(t, h)

	bt := &bins.BinType{Code: "CARRIED-UI", Description: "tote"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "create bin type")

	carrier := &nodes.Node{Name: "_ROBOT:AMR-09", IsSynthetic: true, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(carrier), "create carrier node")
	riding := &bins.Bin{BinTypeID: bt.ID, Label: "RIDING-1", NodeID: &carrier.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(riding), "create carried bin")

	parked := &nodes.Node{Name: "SMN_007", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(parked), "create station")
	settled := &bins.Bin{BinTypeID: bt.ID, Label: "SETTLED-1", NodeID: &parked.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(settled), "create settled bin")

	body := binsPage(t, h, loginCookie(t, h))

	if got := strings.Count(body, "askRobotToSetDown"); got != 1 {
		t.Errorf("%d rows carry the button, want exactly 1 — only the bin on a deck can "+
			"be returned by a robot", got)
	}
	at := strings.Index(body, "askRobotToSetDown:"+strconv.FormatInt(riding.ID, 10)+":AMR-09")
	if at < 0 {
		t.Fatalf("the button does not name bin %d and AMR-09", riding.ID)
	}
	// IN THE ACTIONS CELL, NOT THE LOCATION CELL: the nearest cell opened
	// before the button is the row's flags cell.
	if cell := body[strings.LastIndex(body[:at], "<td"):at]; !strings.HasPrefix(cell, `<td class="bin-flags">`) {
		t.Errorf("the Return button is not in the actions cell; it sits in %.60q", cell)
	}
	if !strings.Contains(body[at:], ">Return</button>") {
		t.Error(`the button is not labelled "Return"`)
	}
}

// A READER IS NOT AN OPERATOR. Every other write affordance on this page is
// behind .Authenticated and this one dispatches a robot, so it is too.
func TestBinsPage_ReturnButtonIsHiddenFromAnAnonymousReader(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	loadTestTemplates(t, h)

	bt := &bins.BinType{Code: "CARRIED-ANON", Description: "tote"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "create bin type")
	carrier := &nodes.Node{Name: "_ROBOT:AMR-10", IsSynthetic: true, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(carrier), "create carrier node")
	riding := &bins.Bin{BinTypeID: bt.ID, Label: "RIDING-2", NodeID: &carrier.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(riding), "create carried bin")

	body := binsPage(t, h, nil)

	if strings.Contains(body, "askRobotToSetDown") {
		t.Error("an unauthenticated reader is offered a button that dispatches a robot")
	}
	if !strings.Contains(body, "on AMR-10") {
		t.Fatal("setup: the carried bin's row did not render at all")
	}
}

// THE REFUSAL IS SHOWN VERBATIM. Every refusal from this door is a sentence
// somebody wrote for a person; the handler must not wrap it, and must not
// flatten it to "could not repair" — the reason is the only useful part.
func TestApiRepairAnomaly_CarriedBinRefusalIsTheReasonVerbatim(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)

	bt := &bins.BinType{Code: "REFUSE-UI", Description: "tote"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "create bin type")
	node := &nodes.Node{Name: "SMN_008", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(node), "create station")
	settled := &bins.Bin{BinTypeID: bt.ID, Label: "NOT-RIDING", NodeID: &node.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(settled), "create bin")

	rec := postJSON(t, h.apiRepairAnomaly, "/api/recovery/repair",
		map[string]any{"action": "recover_carried_bin", "bin_id": settled.ID})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	// The Reason itself, in the words carried_bin_recovery.go wrote.
	if !strings.Contains(body, "not on a robot's deck") {
		t.Errorf("body %q does not carry the reason", body)
	}
	// And NOT wrapped in Error()'s prefix, which repeats what the row the
	// operator is looking at already says.
	if strings.Contains(body, "cannot be recovered by order right now") {
		t.Errorf("body %q wraps the reason instead of showing it", body)
	}
}

// A home Core could not read is no refusal: the button says what Core could not do
// and to press again, and 500, never that the bin has nowhere to go.
func TestApiRepairAnomaly_AHomeThatDoesNotReadIsNotARefusal(t *testing.T) {
	t.Parallel()
	h, db, robots := testHandlersWithRobotFleet(t)
	sd := testdb.SetupStandardData(t, db)
	deck := &nodes.Node{Name: bins.CarrierNodePrefix + "AMR-RU", IsSynthetic: true, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(deck), "the robot's deck")
	riding := testdb.CreateBinAtNode(t, db, sd.Payload.Code, deck.ID, "RIDING-RU")
	_, err := db.Exec(`ALTER TABLE style_claims RENAME TO style_claims_hidden`)
	testutil.MustNoErr(t, err, "hide where the claims send it")
	robots.mu.Lock()
	robots.robots = []fleet.RobotStatus{{VehicleID: "AMR-RU", Connected: true, Available: true, JackState: 1, JackIsFull: true, IsLoaded: true, LiftHeight: 0.0601}}
	robots.mu.Unlock()
	testutil.Eventually(t, 20*time.Second, func() bool { _, ok := h.engine.GetCachedRobotStatus("AMR-RU"); return ok })
	rec := postJSON(t, h.apiRepairAnomaly, "/api/recovery/repair", map[string]any{"action": "recover_carried_bin", "bin_id": riding.ID})
	if want := "Core could not read where the bin goes. Press again."; rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), want) {
		t.Errorf("%d %s, want 500 %q", rec.Code, rec.Body.String(), want)
	}
}

// THE BIN-TYPE ALLOW-LIST IS EVERY PAYLOAD'S, SORTED BY CODE. The page's
// bin editor reads PAGE_PAYLOAD_BIN_TYPES to offer only the types a payload
// allows; a payload with none is unrestricted and must read [], not null.
func TestBinsPage_PayloadBinTypesAreOneRead(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	loadTestTemplates(t, h)

	// Created out of code order, so id order and code order differ.
	z := &bins.BinType{Code: "PIN-BT-Z", Description: "tote"}
	testutil.MustNoErr(t, db.CreateBinType(z), "create bin type Z")
	a := &bins.BinType{Code: "PIN-BT-A", Description: "tote"}
	testutil.MustNoErr(t, db.CreateBinType(a), "create bin type A")
	_, err := db.Exec(`INSERT INTO payloads (code) VALUES ('PIN-BINS-A'), ('PIN-BINS-B')`)
	testutil.MustNoErr(t, err, "payloads")
	_, err = db.Exec(`INSERT INTO payload_bin_types (payload_id, bin_type_id)
		SELECT p.id, b.id FROM payloads p, bin_types b WHERE p.code = 'PIN-BINS-A' AND b.code LIKE 'PIN-BT-%'`)
	testutil.MustNoErr(t, err, "payload bin types")

	body := binsPage(t, h, loginCookie(t, h))

	at := strings.Index(body, "var PAGE_PAYLOAD_BIN_TYPES = ")
	if at < 0 {
		t.Fatal("the page does not carry PAGE_PAYLOAD_BIN_TYPES")
	}
	line := body[at : at+strings.Index(body[at:], "\n")]
	for _, want := range []string{
		`"PIN-BINS-A":[` + strconv.FormatInt(a.ID, 10) + `,` + strconv.FormatInt(z.ID, 10) + `]`,
		`"PIN-BINS-B":[]`,
	} {
		if !strings.Contains(line, want) {
			t.Errorf("allow-list missing %s:\n%s", want, line)
		}
	}
}

// binRowHTML is one bin's <tr> out of the rendered bins page.
func binRowHTML(t *testing.T, body string, id int64) string {
	t.Helper()
	at := strings.Index(body, `<tr data-id="`+strconv.FormatInt(id, 10)+`"`)
	if at < 0 {
		t.Fatalf("bin %d has no row on the page", id)
	}
	end := strings.Index(body[at:], "</tr>")
	if end < 0 {
		t.Fatalf("bin %d row is not closed", id)
	}
	return body[at : at+end]
}

// uopCell is the text of a bin row's UoP cell, the one sorted by the count.
func uopCell(t *testing.T, row string, uop int) string {
	t.Helper()
	open := `<td data-sort-value="` + strconv.Itoa(uop) + `">`
	at := strings.Index(row, open)
	if at < 0 {
		t.Fatalf("no UoP cell sorted by %d in row:\n%s", uop, row)
	}
	rest := row[at+len(open):]
	return strings.TrimSpace(rest[:strings.Index(rest, "</td>")])
}

// binsAt makes a bin of the given type on its own fresh node.
func binsAt(t *testing.T, db interface {
	CreateNode(*nodes.Node) error
	CreateBin(*bins.Bin) error
}, bt *bins.BinType, label string) *bins.Bin {
	t.Helper()
	n := &nodes.Node{Name: "NODE-" + label, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(n), "create node "+label)
	b := &bins.Bin{BinTypeID: bt.ID, Label: label, NodeID: &n.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(b), "create bin "+label)
	return b
}

// THE NOTES FLAG MEANS A PERSON WROTE A NOTE. A note is an audit row whose
// action is "note:<type>" (the add_note door, store.AddBinNote); every other bin
// audit row is the system's own record of a move, a count, a status change.
func TestBinsPage_NotesFlagIsAPersonsNote(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	loadTestTemplates(t, h)

	bt := &bins.BinType{Code: "NOTES-UI", Description: "tote"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "create bin type")
	moved := binsAt(t, db, bt, "MOVED-ONLY")
	testutil.MustNoErr(t, db.AppendAudit("bin", moved.ID, "moved", "A", "B", "system"), "system audit row")
	noted := binsAt(t, db, bt, "NOTED")
	testutil.MustNoErr(t, db.AddBinNote(noted.ID, "damage", "cracked corner", "op-1"), "note")

	body := binsPage(t, h, loginCookie(t, h))

	// Was: the system-only bin rendered the flag too (the query read every
	// audit row), which put it on every bin at Springfield.
	if strings.Contains(binRowHTML(t, body, moved.ID), `title="Has notes"`) {
		t.Error("a bin with only a system audit row renders the notes flag")
	}
	if !strings.Contains(binRowHTML(t, body, noted.ID), `title="Has notes">notes</span>`) {
		t.Error("a bin a person wrote a note on lost its labelled notes flag")
	}
}

// A COUNT IS SHOWN ON A BIN WITH A PART, AND ON NO OTHER. A bin released empty
// keeps the strokes made before its robot took it, a count below zero of a part
// it no longer holds; its row shows the dash every other empty bin shows, and
// the stored count is left as it is.
func TestBinsPage_OnlyABinWithAPartShowsACount(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	loadTestTemplates(t, h)
	testdb.SetupStandardData(t, db) // payload PART-A

	bt := &bins.BinType{Code: "COUNT-UI", Description: "tote"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "create bin type")
	negative := binsAt(t, db, bt, "NEG-NO-PAYLOAD")
	loaded := binsAt(t, db, bt, "LOADED")
	overdrawn := binsAt(t, db, bt, "OVERDRAWN")
	empty := binsAt(t, db, bt, "EMPTY-ZERO")
	_, err := db.Exec(`UPDATE bins SET uop_remaining = -3 WHERE id = $1`, negative.ID)
	testutil.MustNoErr(t, err, "negative count, no payload")
	_, err = db.Exec(`UPDATE bins SET payload_code = 'PART-A', uop_remaining = 7, manifest_confirmed = true WHERE id = $1`, loaded.ID)
	testutil.MustNoErr(t, err, "loaded bin")
	_, err = db.Exec(`UPDATE bins SET payload_code = 'PART-A', uop_remaining = -4, manifest_confirmed = true WHERE id = $1`, overdrawn.ID)
	testutil.MustNoErr(t, err, "a bin with a part, below zero")

	body := binsPage(t, h, loginCookie(t, h))

	// uopCell finds the cell by its sort value: 0, with the other empty bins.
	if got := uopCell(t, binRowHTML(t, body, negative.ID), 0); got != `<span class="text-muted">-</span>` {
		t.Errorf("a bin with no part at -3 shows %q, want the dash", got)
	}
	var stored int
	testutil.MustNoErr(t, db.QueryRow(`SELECT uop_remaining FROM bins WHERE id = $1`, negative.ID).Scan(&stored), "read the stored count")
	if stored != -3 {
		t.Errorf("the stored count is %d after the page, want -3", stored)
	}
	if got := uopCell(t, binRowHTML(t, body, overdrawn.ID), -4); got != "-4" {
		t.Errorf("a bin with a part at -4 shows %q, want -4", got)
	}
	if got := uopCell(t, binRowHTML(t, body, loaded.ID), 7); got != "7" {
		t.Errorf("a loaded bin's count shows %q, want 7", got)
	}
	if got := uopCell(t, binRowHTML(t, body, empty.ID), 0); got != `<span class="text-muted">-</span>` {
		t.Errorf("an empty bin with no count shows %q, want the not-applicable dash", got)
	}
}

// THE FLAGS SAY WHAT THEY ARE. Each flag was an emoji with its meaning only in a
// hover title. The anomaly stamp puts the count in doubt on a bin on the floor
// alone: on one lost at _TRANSIT, or on a robot's deck, it says the bin went
// missing, and the location cell says so with its note.
func TestBinsPage_FlagsAreLabelled(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	loadTestTemplates(t, h)
	testdb.SetupStandardData(t, db)

	bt := &bins.BinType{Code: "FLAGS-UI", Description: "tote"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "create bin type")
	b := binsAt(t, db, bt, "FLAGGED")
	_, err := db.Exec(`UPDATE bins SET locked = true, locked_by = 'op-2', payload_code = 'PART-A',
		manifest_confirmed = false, anomaly_at = NOW() WHERE id = $1`, b.ID)
	testutil.MustNoErr(t, err, "flag the bin")
	transit, err := db.GetNodeByName(domain.TransitNodeName)
	testutil.MustNoErr(t, err, "find _TRANSIT")
	deck := &nodes.Node{Name: "_ROBOT:AMR-12", IsSynthetic: true, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(deck), "a robot's deck")
	lost, carried := binsAt(t, db, bt, "LOST"), binsAt(t, db, bt, "CARRIED")
	for id, node := range map[int64]int64{lost.ID: transit.ID, carried.ID: deck.ID} {
		_, err = db.Exec(`UPDATE bins SET node_id = $2, anomaly_at = NOW(), anomaly_note = 'went missing' WHERE id = $1`, id, node)
		testutil.MustNoErr(t, err, "lose the bin")
	}

	page := binsPage(t, h, loginCookie(t, h))
	for _, away := range []*bins.Bin{lost, carried} {
		row := binRowHTML(t, page, away.ID)
		if strings.Contains(row, "needs a count") {
			t.Errorf("%s is not on the floor and is flagged for its count:\n%s", away.Label, row)
		}
		if !strings.Contains(row, "went missing") {
			t.Errorf("%s does not say it went missing:\n%s", away.Label, row)
		}
	}
	row := binRowHTML(t, page, b.ID)
	// Was: &#128274; &#9888; &#9940;, meaning in the title only.
	for _, want := range []string{
		`title="Locked by op-2">locked</span>`,
		`title="Manifest unconfirmed">unconfirmed</span>`,
		`title="Its count may be wrong: a line made another part into it while it still held parts, or its station counted parts that Core could not add. A count clears this.">needs a count</span>`,
	} {
		if !strings.Contains(row, want) {
			t.Errorf("labelled flag %s missing from the row:\n%s", want, row)
		}
	}
	if strings.Contains(row, "&#") {
		t.Errorf("a flag is still a glyph entity:\n%s", row)
	}
}
