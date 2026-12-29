package messaging

import (
	"database/sql"
	"log"

	"shingo/protocol"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/stationlog"
)

// stationLogRetentionDays is how long Core keeps a station's log rows and its
// set-aside rows (store.DB.PurgeOldStationLog), and what it computed from
// them: verdicts and corrections (store.DB.PurgeOldLogVerdicts) and declared
// counts (store.DB.PurgeOldDeclarations).
const stationLogRetentionDays = 90

// LogPageFault fails one page's transaction before it commits: a test's or a
// rig's way to make a page apply fail where a database fault would.
type LogPageFault func(station string, era, first int64) error

// SetLogPageFault installs fault, run last in each page's transaction; an
// error from it rolls the page back. nil, the default, runs none.
func (s *CoreDataService) SetLogPageFault(fault LogPageFault) {
	s.logPageFault = fault
}

// SetLogCorrectionSender installs the sender of the corrections Core keeps
// for a station's seats as it judges the station's log
// (NewLogCorrectionSender), which sendLogCorrections calls. nil, the default,
// sends none.
func (s *CoreDataService) SetLogCorrectionSender(sender *LogCorrectionSender) {
	s.corrections = sender
}

// HandleLogPage applies one page of the envelope's station's log
// (protocol.SubjectLogPage) in one transaction (store.DB.ApplyLogPage), its
// draws counted into their carts with the count applier's effects beside each
// change (stationlog.Page.Effects). A refused page writes nothing and is logged:
// the Edge should send again from the applied row the heartbeat ack names. After
// the commit, each stored tick that counts pulses the cells pages, each change to
// a cart's count fires its bin row and threshold check, and a stored page sends
// the corrections due. Last, the page's list of the acts that wait is taken
// (takeActs), a repeat's too: Core may have stopped between the commit and the
// list.
// PIN: TestHandleLogPage_TheStationIsTheEnvelopes
// PIN: TestHandleLogPage_AStoredTickPulsesTheCells
// PIN: TestHandleLogPage_ACountedDrawFiresTheThresholdAndTheBinCountOnce
// PIN: TestHandleLogPage_AClearedCartPushesTheBinsFeed
// PIN: TestLogCorrections_AStoredPageAndAHeartbeatSendWhatIsDue
// PIN: TestActs_APagesListIsTakenOnceItsRowsAreIn
func (s *CoreDataService) HandleLogPage(env *protocol.Envelope, p *protocol.LogPage) {
	station := env.Src.Station
	page := stationlog.DecodePage(station, *p)
	if s.inventoryDelta != nil {
		page.Effects = s.inventoryDelta
	}
	// Each person's count the page stores is declared at its row, and what a
	// catch-up's split took as used is recorded on its bin.
	page.Persons = service.DeclarePersonsCountTx
	page.Absorbed = service.RecordCatchUpAbsorbedTx
	var beforeCommit func(*sql.Tx) error
	if fault := s.logPageFault; fault != nil {
		beforeCommit = func(*sql.Tx) error { return fault(station, p.Era, p.First) }
	}
	res, err := s.db.ApplyLogPage(page, beforeCommit)
	switch {
	case err != nil:
		log.Printf("core_handler: log page station=%s era=%d first=%d rows=%d not applied: %v",
			station, p.Era, p.First, len(p.Rows), err)
		return
	case res.Outcome == stationlog.Repeat || res.Outcome == stationlog.Empty:
		s.resp.dbg("log page station=%s era=%d first=%d rows=%d: %s (applied era=%d row=%d)",
			station, p.Era, p.First, len(p.Rows), res.Outcome, res.Era, res.Applied)
		s.takeActs(station, p.Acts, false)
		return
	case res.Outcome == stationlog.Refused:
		log.Printf("core_handler: log page station=%s era=%d first=%d rows=%d refused: Core has applied era %d to row %d",
			station, p.Era, p.First, len(p.Rows), res.Era, res.Applied)
		return
	}
	for _, a := range res.Aside {
		log.Printf("core_handler: log row set aside station=%s era=%d id=%d rows=%d kind=%q: %s", station, a.Era, a.ID,
			max(a.Rows, 1), a.Kind, a.Reason)
	}
	s.resp.dbg("log page station=%s era=%d first=%d rows=%d %s (%d set aside, %d counts moved)", station, p.Era,
		p.First, len(p.Rows), res.Outcome, len(res.Aside), len(res.Counted))
	logCutover(station, res.Cutover)
	s.emitStoredTicks(station, p.Era, res.Stored)
	s.emitCounted(res.Counted)
	if res.Outcome == stationlog.Stored {
		s.sendLogCorrections(station)
	}
	s.takeActs(station, p.Acts, false)
}

// ActRunner runs the acts of the stations' logs (acts.Runner).
type ActRunner interface {
	// Kinds is every kind of act this Core takes, none while it takes none.
	Kinds() []string
	// Take takes a station's list of the acts that wait and runs none itself;
	// beat is whether a heartbeat brought it.
	Take(station string, l *protocol.LogActs, beat bool)
}

// SetActs installs the runner of the stations' acts, whose kinds every heartbeat
// ack names and which each list on a page or a heartbeat goes to. Set before
// Core reads its first message; nil, the default, names none and takes no list.
func (s *CoreDataService) SetActs(r ActRunner) { s.acts = r }

// takeActs hands station's list to the runner, beat for a heartbeat's; nil, a
// station that sent none, is not a list.
func (s *CoreDataService) takeActs(station string, l *protocol.LogActs, beat bool) {
	if s.acts != nil && l != nil {
		s.acts.Take(station, l, beat)
	}
}

// actKinds is the ack's Acts.
func (s *CoreDataService) actKinds() []string {
	if s.acts == nil {
		return nil
	}
	return s.acts.Kinds()
}

// sendLogCorrections sends station the corrections due to it
// (LogCorrectionSender.Send): after a stored page's apply commits, and on each
// heartbeat whose log Core answered (HandleEdgeHeartbeat), the sweep that
// sends one a failed send left due. A send that fails is logged. A nil sender
// sends none.
func (s *CoreDataService) sendLogCorrections(station string) {
	if s.corrections == nil {
		return
	}
	n, err := s.corrections.Send(station)
	switch {
	case err != nil:
		log.Printf("core_handler: send station %s its log corrections: %v", station, err)
	case n > 0:
		log.Printf("core_handler: sent station %s %d log correction(s)", station, n)
	}
}

// logCutover logs the cutover row a page's apply took, nil for none: its
// carry's totals, applied and listed, each carry listed with why, and the
// carts it declared, where the deploy's checks read them.
func logCutover(station string, cut *stationlog.Cutover) {
	if cut == nil {
		return
	}
	var added, applied, listed int64
	for _, c := range cut.Carried {
		switch {
		case c.Listed != "":
			listed++
			log.Printf("core_handler: station %s's cutover row %d/%d: cart %d's carry (epoch %d, net %d) listed for a look: %s",
				station, cut.Era, cut.ID, c.Bin, c.Epoch, c.Net, c.Listed)
		case c.Add != 0:
			applied++
			added += c.Add
		}
	}
	log.Printf("core_handler: station %s counts from its log above row %d/%d: %d carries, %d applied (%+d parts), "+
		"%d listed; %d carts declared %v", station, cut.Era, cut.ID, len(cut.Carried), applied, added, listed,
		len(cut.Declared), cut.Declared)
}

// emitCounted fires, after the commit, once per change a page's apply made
// to a cart's count (stationlog.Result.Counted): the bin's row on the bins
// pages (SetBinCountEmitter), and the payload's threshold check, handed off
// the reader (ThresholdMonitor.OnBinUOPDelta). A cart with no payload checks
// none. A change that cleared its cart (Counted.Cleared), which started the
// cart's next generation, pushes the bins feed (NotifyBinChanged).
func (s *CoreDataService) emitCounted(counted []stationlog.Counted) {
	for _, c := range counted {
		if c.Cleared && s.binManifest != nil {
			s.binManifest.NotifyBinChanged(c.Cart)
		}
		if s.binCountEmitter != nil {
			s.binCountEmitter(c.Cart)
		}
		if s.thresholdMonitor != nil && c.Payload != "" {
			s.thresholdMonitor.OnBinUOPDelta(c.Payload, int(c.Parts))
		}
	}
}

// emitStoredTicks pulses the cells pages (SetCellTickEmitter) for each row of
// era a page stored that is a tick that counts, read as the cells pages read
// them (store.DB.StoredLogTicks). A read that fails is logged: the rows are
// stored, and only the pulse is lost.
func (s *CoreDataService) emitStoredTicks(station string, era int64, stored []int64) {
	if s.cellTickEmitter == nil || len(stored) == 0 {
		return
	}
	ticks, err := s.db.StoredLogTicks(station, era, stored)
	if err != nil {
		log.Printf("core_handler: log page station=%s era=%d: read the stored ticks to pulse the cells: %v", station, era, err)
		return
	}
	for _, e := range ticks {
		s.cellTickEmitter(e.StationUID, e.ProcessID, e.StyleID, e.RecordedAt)
	}
}

// answerLog answers the log on a station's heartbeat (stationlog's
// AnswerHeartbeat, under the station's applied row): the ack's Log and the
// registry's record of both: Core's era and applied row, or, while Core holds
// the Edge's era open below its own (Eras), that era and the row Core applied
// there. A heartbeat with no log is the old stream: no answer, and the
// station's applied row is not touched. A closed or adopted era is logged. An
// answer that fails is logged and the ack carries none.
// PIN: TestLogHeartbeat_AnOlderEdgeIsOnTheOldStream
// PIN: TestLogHeartbeat_AFileThatWentBackClosesTheEra
// PIN: TestLogHeartbeat_AnEdgeBelowCoresEraShipsThere
func (s *CoreDataService) answerLog(station string, h *protocol.LogHead) (*protocol.LogAnswer, *store.LogBeat) {
	if h == nil {
		return nil, nil
	}
	beat := &store.LogBeat{Era: h.Era, Head: h.Head}
	ans, err := s.db.AnswerLogHeartbeat(station, *h)
	if err != nil {
		log.Printf("core_handler: answer station %s's log (era %d, head %d): %v — acking without it", station, h.Era, h.Head, err)
		return nil, beat
	}
	switch {
	case ans.Closed:
		log.Printf("core_handler: station %s's log went back: era %d closed before row %d, era %d named",
			station, ans.Rekey.Era, ans.Rekey.From, ans.Era)
	case ans.Adopted:
		log.Printf("core_handler: station %s's log is in era %d: Core takes it from row 1", station, ans.Era)
	}
	beat.Answered, beat.CoreEra, beat.Applied = true, ans.Era, ans.Applied
	for _, e := range ans.Eras {
		if e.Era == h.Era {
			beat.CoreEra, beat.Applied = e.Era, e.Applied
		}
	}
	return &protocol.LogAnswer{Capability: protocol.LogCapability, Era: ans.Era, Applied: ans.Applied, Rekey: ans.Rekey,
		Eras: ans.Eras}, beat
}
