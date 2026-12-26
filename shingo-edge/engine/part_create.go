package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"

	"shingo/protocol"
	"shingoedge/corelink"
	"shingoedge/store/catalog"
	"shingoedge/store/processes"
)

// part_create.go — a part Core does not have, made at a station's changeover
// picker (protocol.AskPartCreate): the Edge's half of the door, and the
// answer's applier.
//
// CORE MAKES THE PART; THE EDGE ONLY ASKS AND APPLIES. The Edge refuses what
// it can see is wrong before anything is sent (checkNewPart); Core runs the
// desktop's checks and its own, writes the part, and answers with the part's
// catalog row and carrier rows as its feeds build them. The answer is applied
// by its kind (applyPartCreate), waiter or none, so a tap that stopped
// waiting, or an Edge that restarted, still gets the part on its picker.

// partCreateWait is how long Add part waits for Core's answer: the ask's whole
// life (protocol.AskTTL) and the slack its pending entry is kept past it
// (askForgetSlack), so the form ends on Core's word, early or late, and only an
// ask Core never answered ends ErrPartCreateNoAnswer. It is the one ask that
// waits past AskWait: every other tap's screen goes on without its answer, but
// Add part's next screen is the new part, which only the answer can open. The
// waiter that already receives every answer does this with no new state; a memo
// of late outcomes the form polls would need a store, an endpoint and a poll
// loop. The cost is one held request per open form for at most this long (the
// Edge's HTTP server sets no write timeout).
// PIN: TestCreatePart_AYesAfterAskWaitCarriesOn.
const partCreateWait = protocol.AskTTL + askForgetSlack

// ErrPartCreateNoAnswer is Add part with no answer from Core in the ask's
// whole life and its slack (partCreateWait): Core never took the ask, or took
// it and its answer is lost. So it does not say nothing was done: Core may
// have made the part. A resend of a part Core did make is answered as a
// repeat and lands it, so the sentence says the form is safe to send, and
// does not tell anyone to send it.
var ErrPartCreateNoAnswer = errors.New("Core did not answer, so the part may not have been made. " +
	"A part Core did make is not made twice if the form is sent.")

// PartCreateInvalid is a new part the Edge refused before anything was sent:
// the sentence says what the form must change. Nothing was asked of Core.
type PartCreateInvalid struct{ Sentence string }

func (e *PartCreateInvalid) Error() string { return e.Sentence }

// CreatePart asks Core to make a new part for processID, submitted at one of
// its stations' changeover pickers. Refused before anything is sent: a process
// whose HMI setup is off (ErrFlowComposerDisabled, the mint's gate), a request
// checkNewPart refuses (*PartCreateInvalid), and a Core that does not get the
// ask (corelink.Link.Takes). Otherwise the ask goes out and the tap waits for
// Core's word for the ask's whole life (partCreateWait):
//
//   - Core made it, or this cell had already made it (Repeat): the answer, its
//     part already in the catalog and on the process's part set
//     (applyPartCreate runs before the waiter wakes);
//   - Core refused: a *CoreRefusal with Core's sentence; nothing applied;
//   - no answer in that life: ErrPartCreateNoAnswer. An answer that still
//     comes is applied by its kind, as one after a restart is.
func (e *Engine) CreatePart(processID int64, req protocol.PartCreateRequest) (*protocol.PartCreateResponse, error) {
	process, err := e.db.GetProcess(processID)
	if err != nil {
		return nil, err
	}
	if !process.FlowComposerEnabled {
		return nil, ErrFlowComposerDisabled
	}
	req.ProcessID = processID
	if err := checkNewPart(&req, e.BinTypeFamilies()); err != nil {
		return nil, err
	}
	if why := e.link.Takes(protocol.AskPartCreate); why != nil {
		return nil, corelink.Cannot("add part", why)
	}
	made, err := askOrRefuseWithin[protocol.PartCreateResponse](e, protocol.AskPartCreate, req, partCreateWait)
	if errors.Is(err, ErrAskPending) {
		return nil, ErrPartCreateNoAnswer
	}
	return made, err
}

// checkNewPart trims the request's words and refuses what the form cannot have
// meant: no part number, a standard pack below 1, no carrier or one Core did
// not send, a tote number below 1. families is the carrier types Core sent
// with its node list (BinTypeFamilies), which are every type but the bare
// markers; none heard refuses every carrier. Core checks all of it again.
func checkNewPart(req *protocol.PartCreateRequest, families map[string]string) error {
	req.PartNumber = strings.TrimSpace(req.PartNumber)
	req.BinTypeCode = strings.TrimSpace(req.BinTypeCode)
	req.CATID = strings.TrimSpace(req.CATID)
	refuse := func(sentence string) error { return &PartCreateInvalid{Sentence: sentence} }
	_, known := families[req.BinTypeCode]
	switch {
	case req.PartNumber == "":
		return refuse("Type the part number.")
	case req.StandardPack < 1:
		return refuse("The standard pack is the parts in a full bin: a whole number, 1 or more.")
	case req.BinTypeCode == "":
		return refuse("Choose the carrier the part rides in.")
	case !known:
		return refuse(fmt.Sprintf("Core has not sent a carrier type called %s. Choose one from the list.", req.BinTypeCode))
	case req.ToteLayers != nil && *req.ToteLayers < 1:
		return refuse("Tote layers is a whole number, 1 or more, or blank.")
	case req.UOPPerTote != nil && *req.UOPPerTote < 1:
		return refuse("Parts per tote is a whole number, 1 or more, or blank.")
	}
	return nil
}

// applyPartCreate is the part.create answer's applier, run on arrival whether
// or not the tap still waits (HandleEdgeAnswer): a yes, made or a repeat, puts
// the part on this Edge (applyNewPart); a refusal applies nothing.
func applyPartCreate(e *Engine, a *protocol.EdgeAnswer, _ *seatAsk, _ *press) {
	r, err := askInto[protocol.PartCreateResponse](a)
	if err != nil {
		log.Printf("new part: Core refused it: %v — nothing applied", err)
		return
	}
	if err := e.applyNewPart(r); err != nil {
		log.Printf("new part %q for process %d: %v — nothing applied", r.Payload.Code, r.ProcessID, err)
		return
	}
	log.Printf("new part %q for process %d applied (repeat %v)", r.Payload.Code, r.ProcessID, r.Repeat)
}

// applyNewPart writes Core's yes in one transaction: the part's catalog row
// (catalog.UpsertCatalogWith, the catalog feed's conditional upsert) and its
// row on the answer's process's part set (processes.AddProcessPayload, only
// while that process exists), both or neither. Then the carrier rows join the
// held part-to-carrier rule (addPayloadBinTypes) and the boards are nudged.
// It holds no feed digest: Core's next ack names its new ones, and a digest
// held from here could quote one Core does not hold yet, against which the
// older catalog Core sends back would prune the row. A second apply changes
// nothing (the upsert writes nothing, INSERT OR IGNORE, the carriers held).
func (e *Engine) applyNewPart(r *protocol.PartCreateResponse) error {
	if r.Payload.ID == 0 || r.Payload.Code == "" {
		return fmt.Errorf("the answer names no part")
	}
	if err := catalog.UpsertCatalogWith(e.db.DB, catalogEntryOf(r.Payload), func(tx *sql.Tx) error {
		return processes.AddProcessPayload(tx, r.ProcessID, r.Payload.Code)
	}); err != nil {
		return err
	}
	e.addPayloadBinTypes(r.BinTypes)
	// The part rows and a tile's carriers read what was just written, and
	// nothing else says it moved.
	e.nudgeBoards()
	return nil
}
