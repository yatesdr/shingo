package www

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"shingoedge/engine"
)

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// writeJSONWithTrigger writes JSON and adds an HX-Trigger header for htmx callers.
func writeJSONWithTrigger(w http.ResponseWriter, r *http.Request, v any, trigger string) {
	if r.Header.Get("HX-Request") == "true" && trigger != "" {
		w.Header().Set("HX-Trigger", trigger)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// writeActionOK acknowledges an operator action that changed state the client
// will re-read: {"status":"ok"} and the HX-Trigger. It answers no order: the
// station re-renders from the orders list, the one place order state is read,
// and a body nobody reads is still a contract a future reader can come to
// depend on.
// PIN: TestOperatorActionsAnswerWithAnAcknowledgement
func writeActionOK(w http.ResponseWriter, r *http.Request, trigger string) {
	writeJSONWithTrigger(w, r, map[string]string{"status": "ok"}, trigger)
}

// writeAdvisoryRefusal declines a request that was declined for a GOOD reason —
// the work it asked for is already under way. Same status and same `error` key
// as any other refusal, so nothing that reads this endpoint today changes; the
// additive `notice` flag is what lets a client pick a colour that does not say
// "something is broken". kept says an earlier press waits there for Core and
// this one was not taken (engine.PressOut).
func writeAdvisoryRefusal(w http.ResponseWriter, err error) {
	body := map[string]any{"error": err.Error(), "notice": true}
	if _, ok := errors.AsType[*engine.PressOut](err); ok {
		body["kept"] = true
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	json.NewEncoder(w).Encode(body)
}

// advisory reports whether err is a refusal that is the system working and not
// a fault: what was asked for is already under way, or wants nothing of anyone
// (an engine error whose Advisory answers true).
func advisory(err error) bool {
	var a interface{ Advisory() bool }
	return errors.As(err, &a) && a.Advisory()
}

// writeRefusal writes an engine refusal: one that ends when Core answers
// (engine.WaitsOnCore: Core has not answered this Edge, in the type's own
// sentence) or that is advisory as a notice, which the station shows as a
// notice and not an error (operator-util.js postAction); any other as
// writeError with status.
// PIN: TestWriteRefusal_WaitingOnCoreIsANotice, TestOperatorStations_AlreadySentIsANoticeFromEveryButton
func writeRefusal(w http.ResponseWriter, status int, err error) {
	if engine.WaitsOnCore(err) || advisory(err) {
		writeAdvisoryRefusal(w, err)
		return
	}
	writeError(w, status, err.Error())
}

// actionExit is an inline recovery action attached to a refusal so the client
// can offer it — and then retry the original request — instead of dead-ending.
// Kind identifies the action for the client; URL is POSTed with an empty body
// to take it; Label is the button text.
type actionExit struct {
	Kind  string `json:"kind"`
	URL   string `json:"url"`
	Label string `json:"label"`
}

// writeErrorWithExit writes an error body that also carries an inline exit
// action, so a refusal the operator can recover from renders a button rather
// than a plain toast.
func writeErrorWithExit(w http.ResponseWriter, status int, msg string, exit actionExit) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"error": msg, "exit": exit})
}

func parseID(r *http.Request, param string) (int64, error) {
	s := chi.URLParam(r, param)
	return strconv.ParseInt(s, 10, 64)
}

// askPendingNotice is what a station shows when its tap went to Core as an ask
// and Core had not answered within the tap's wait (engine.AskWait). It should not
// say "failed": the request is out and the answer, when it comes, redraws the
// tile. The station holds that action's button while the answer is out. The
// same two words are the tile's, the panel's and the loader card's. A press the
// station keeps until Core answers says its own sentence instead
// (engine.PressOut), which its tile says too.
const askPendingNotice = "Request sent"

// writeAskPending answers an operator action whose ask is still out (err is
// engine.ErrAskPending): 202 with pending true and the
// notice, which the station shows as a notice and not an error
// (operator-util.js postAction); kept says the station keeps the press until
// Core answers, so the page holds no button for it: the station decides what
// the window takes meanwhile, and says so. false, writing nothing, for any other error.
func writeAskPending(w http.ResponseWriter, r *http.Request, err error) bool {
	if !errors.Is(err, engine.ErrAskPending) {
		return false
	}
	if r.Header.Get("HX-Request") == "true" {
		w.Header().Set("HX-Trigger", "refreshMaterial")
	}
	body := map[string]any{"status": "pending", "pending": true, "notice": askPendingNotice}
	if out, ok := errors.AsType[*engine.PressOut](err); ok {
		body["notice"], body["kept"] = out.Error(), true
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(body)
	return true
}
