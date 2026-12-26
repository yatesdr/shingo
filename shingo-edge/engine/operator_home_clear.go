package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"

	"shingo/protocol"
	"shingoedge/store/processes"
)

// operator_home_clear.go — the station's clear of a dedicated loader's home.
// The Edge asks once, a press, and Core does the rest (shingo-core/engine/clear_home.go):
// the checks, the orders (a compound parent and its plain moves, pushed back
// here as rows) and the zero of the home's carrier. The Edge creates no order
// and arms no intent; it records the zero, as every CLEAR does
// (carrierClearedInPlace), so the home reads known-empty under the carrier's
// new generation stamp at once. The home's runtime order pointer is not
// written: Core authored the orders, and the loader board draws a home's
// orders from their rows.
// PIN: TestClearLoaderHome_OneRequestRecordsTheZeroAndCreatesNothing

// HomeClearRefused is Core's one-sentence refusal of a home clear (409): the one
// live clear per home, a held partial there, or a bin that is no longer the one
// the person saw. The confirm shows it in place of its buttons.
type HomeClearRefused struct{ Sentence string }

func (r *HomeClearRefused) Error() string { return r.Sentence }

// HomeClearInvalid is Core's answer that the node is no home it can clear
// (400): not a dedicated loader's pinned home, no carrier with parts, no
// partial of its part that no other order holds, or no open spot and windows
// that cannot take the trade. Core is the one validator; the Edge does not
// pre-check.
type HomeClearInvalid struct{ Sentence string }

func (r *HomeClearInvalid) Error() string { return r.Sentence }

// The board's sentences for a recorded clear, one per arm Core answers. They
// share their opening; an arm this Edge does not know is told the opening
// alone, which is true whatever Core is doing (the zero is recorded).
const (
	homeClearSaid     = "Full recorded"
	homeClearRecorded = homeClearSaid + " · "
	homeClearSpot     = homeClearRecorded + "Shingo takes the empty to a buffer spot and brings the partial home"
	homeClearDemand   = homeClearRecorded + "a waiting empty pull takes the bin and Shingo brings the partial home"
	// HomeClearTrade is the trade's: no pull and no open spot, so two robots
	// each lift one bin and set it where the other lifted.
	HomeClearTrade = homeClearRecorded + "two robots trade the empty and the partial"
)

// homeClearSentence is the board's sentence for the arm Core chose.
func homeClearSentence(arm string) string {
	switch arm {
	case protocol.ClearArmSpot:
		return homeClearSpot
	case protocol.ClearArmDemand:
		return homeClearDemand
	case protocol.ClearArmTrade:
		return HomeClearTrade
	}
	return homeClearSaid
}

// ClearLoaderHome sends the clear of the home at nodeID (askPress), naming the
// bin the tile shows and its load, and returns the board's one sentence for what
// Core did.
func (e *Engine) ClearLoaderHome(nodeID int64) (string, error) {
	node, _, _, err := e.loadActiveNode(nodeID)
	if err != nil {
		return "", err
	}
	binID := e.boardBinID(node.CoreNodeName)
	row, err := e.pressRow(nil)
	if err != nil {
		return "", fmt.Errorf("clear home %s: %w", node.Name, err)
	}
	a, p, err := e.askPress(node.ID, protocol.AskClearHome, protocol.ClearHomeRequest{HomeNode: node.CoreNodeName,
		BinID: binID, Epoch: e.boardEpoch(node.CoreNodeName, binID), PressRow: row})
	var out *PressOut
	switch {
	case errors.As(err, &out):
		return "", out
	case err != nil:
		return "", fmt.Errorf("clear home %s: %w", node.Name, err)
	case a.Status == http.StatusConflict:
		return "", &HomeClearRefused{Sentence: a.Sentence}
	case a.Status == http.StatusBadRequest:
		return "", &HomeClearInvalid{Sentence: a.Sentence}
	case !a.OK():
		return "", fmt.Errorf("clear home %s: %w", node.Name, refusalOf(a))
	case p.said != nil:
		return "", fmt.Errorf("clear home %s: %w", node.Name, p.said)
	}
	ans, err := askInto[protocol.ClearHomeResponse](a)
	if err != nil {
		return "", fmt.Errorf("clear home %s: %w", node.Name, err)
	}
	return homeClearSentence(ans.Arm), nil
}

// applyHomeClear is the applier of a home's clear: the zero is recorded on the
// seat whenever Core made it, on a refusal past it too (the answer names the new
// load), while the seat may take it (takesAnswer).
// PIN: TestHomeClear_IsKeptUntilCoreAnswers
func applyHomeClear(e *Engine, a *protocol.EdgeAnswer, _ *seatAsk, p *press) {
	if p == nil || len(a.Body) == 0 {
		return
	}
	var ans protocol.ClearHomeResponse
	if err := json.Unmarshal(a.Body, &ans); err != nil {
		p.said = fmt.Errorf("decode clear_home answer: %w", err)
		return
	}
	if ans.DeltaEpoch == 0 {
		return
	}
	at, err := e.whereTapped(p)
	if err != nil {
		p.said = fmt.Errorf("Core cleared it, and the station has no node for %s: %w", p.NodeName, err)
		return
	}
	log.Printf("home_clear: node %s cleared by Core (%s arm, job %s)", at.node.Name, ans.Arm, ans.ParentUUID)
	if !e.takesAnswer(at, ans.BinID, ans.DeltaEpoch) {
		e.logRefusedCartWrite("the home clear's zero", at.node.ID, at.node.CoreNodeName, fmt.Sprintf("bin %d", ans.BinID), "")
		return
	}
	if err := e.carrierClearedInPlace(processes.CarrierOf(at.seat), at.node.CoreNodeName, persistedClaimID(at.claim), ans.BinID, ans.DeltaEpoch, byHomeClear); err != nil {
		log.Printf("home_clear: record the zero at node %d: %v", at.node.ID, err)
	}
}
