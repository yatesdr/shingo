package www

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/engine"
)

// TestOperatorActionsAnswerWithAnAcknowledgement pins that the operator
// actions below answer {"status":"ok"} and the HX-Trigger (writeActionOK),
// never the order they made: the station re-renders from the orders list, and
// a body nobody reads is still a contract a future reader comes to depend on.
// Nothing else sees the difference: the order put back compiles and passes
// every other test.
//
// Not listed: /request and /finalize answer NodeOrderResult (the
// swap's order_a and order_b) for the API's callers, and
// changeover.js reads the changeover /start and /preview bodies.
func TestOperatorActionsAnswerWithAnAcknowledgement(t *testing.T) {
	t.Parallel()
	// handler name -> the file it lives in.
	handlers := map[string]string{
		"apiReleaseNodeEmpty":     "handlers_operator_actions.go",
		"apiRequestEmptyBin":      "handlers_operator_bins.go",
		"apiRequestFullBin":       "handlers_operator_bins.go",
		"apiReplanChangeoverNode": "handlers_operator_changeover.go",
	}

	bodies := map[string]string{}
	for _, file := range []string{
		"handlers_operator_actions.go", "handlers_operator_bins.go", "handlers_operator_changeover.go",
	} {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		bodies[file] = string(b)
	}

	var offenders []string
	for name, file := range handlers {
		src := bodies[file]
		start := strings.Index(src, "func (h *Handlers) "+name+"(")
		if start < 0 {
			t.Errorf("handler %s not found in %s — if it was renamed, move this guard with it", name, file)
			continue
		}
		// The function body: to the next top-level func, or end of file.
		end := strings.Index(src[start+1:], "\nfunc ")
		body := src[start:]
		if end >= 0 {
			body = src[start : start+1+end]
		}
		if !strings.Contains(body, "writeActionOK(") {
			offenders = append(offenders, name+": does not answer with writeActionOK")
		}
		// The specific regression: handing back the created order again.
		if regexp.MustCompile(`writeJSONWithTrigger\(w, r, (order|result)\b`).MatchString(body) {
			offenders = append(offenders, name+": serialises the order it just created")
		}
	}
	if len(offenders) > 0 {
		sort.Strings(offenders)
		t.Errorf("%d operator action(s) went back to shipping a body nobody reads:\n  %s\n\n"+
			"These endpoints acknowledge and trigger a refresh; order state is read from the orders "+
			"list, which is the single place it comes from. If a caller genuinely needs data back, say "+
			"so here and give it a reader in the same change.",
			len(offenders), strings.Join(offenders, "\n  "))
	}
}

// cycle_mode is gone from NodeOrderResult and must not come back: it read
// "simple" for two different rounds, so the discrimination it looks like it
// offers is one it cannot make: a reader keys on the swap legs instead.
func TestNodeOrderResultHasNoCycleMode(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile("../engine/operator_stations.go")
	testutil.MustNoErr(t, err, "read operator_stations.go")
	if strings.Contains(string(b), `json:"cycle_mode"`) {
		t.Error(`cycle_mode is back on NodeOrderResult. It has no reader, and it cannot serve the ` +
			`one it would attract. ` +
			`Discriminate on the swap legs, not on this.`)
	}
}

// TestWriteAskPending_SaysSentNotFailed: an action whose ask is still out with
// Core answers 202 with pending true and the notice, never an error; any other
// error is left to the caller.
func TestWriteAskPending_SaysSentNotFailed(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	if !writeAskPending(rec, httptest.NewRequest(http.MethodPost, "/x", nil), fmt.Errorf("record count: %w", engine.ErrAskPending)) {
		t.Fatal("a wrapped ErrAskPending was not answered as pending")
	}
	if rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), `"pending":true`) ||
		!strings.Contains(rec.Body.String(), askPendingNotice) {
		t.Errorf("pending answer = %d %s", rec.Code, rec.Body.String())
	}
	if writeAskPending(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/x", nil), errors.New("refused")) {
		t.Error("an ordinary error was answered as pending")
	}
}

// TestWriteRefusal_WaitingOnCoreIsANotice: a door's refusal that ends when
// Core answers (engine.WaitsOnCore) is written in its own sentence with the
// notice flag, which the station shows as a notice; any other keeps the
// caller's status and no flag.
func TestWriteRefusal_WaitingOnCoreIsANotice(t *testing.T) {
	t.Parallel()
	waiting := fmt.Errorf("push: %w", &engine.BinsNotCurrent{Node: "PUSH-NODE", Why: engine.NotActableNoAck})
	rec := httptest.NewRecorder()
	writeRefusal(rec, http.StatusConflict, waiting)
	var body struct {
		Error  string `json:"error"`
		Notice bool   `json:"notice"`
	}
	testutil.MustNoErr(t, json.NewDecoder(rec.Body).Decode(&body), "decode")
	if rec.Code != http.StatusBadRequest || !body.Notice || body.Error != waiting.Error() {
		t.Errorf("waiting on Core = %d %+v, want 400, the notice flag and %q", rec.Code, body, waiting.Error())
	}
	rec = httptest.NewRecorder()
	writeRefusal(rec, http.StatusConflict, errors.New("refused"))
	if rec.Code != http.StatusConflict || strings.Contains(rec.Body.String(), "notice") {
		t.Errorf("an ordinary refusal = %d %s, want 409 and no notice", rec.Code, rec.Body.String())
	}
}
