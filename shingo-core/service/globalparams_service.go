package service

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"shingocore/globalparams"
	"shingocore/store"
	globalparamsstore "shingocore/store/globalparams"
)

// GlobalParamsService is the Global Parameter tab's persistence surface: a
// thin door over store/globalparams (the deviceconfig/robothours pattern).
// Handlers reach it via the engine rather than importing store directly
// (www-no-direct-store depguard); the #1400 fetch itself goes through
// fleet.GlobalParamsReader, not here — the layers meet in the pull handler.
type GlobalParamsService struct {
	db *store.DB
}

func NewGlobalParamsService(db *store.DB) *GlobalParamsService {
	return &GlobalParamsService{db: db}
}

// SavePull appends one robot's pull: the FULL flattened row set (option B —
// default drift needs every value). The rows must already be sanitized —
// credential values fingerprinted — which the pull handler does before it
// calls this.
func (s *GlobalParamsService) SavePull(ctx context.Context, vehicle, rawSHA string, pulledAt time.Time, rows []globalparams.Row) error {
	params, err := json.Marshal(rows)
	if err != nil {
		return fmt.Errorf("globalparams service: marshal params: %w", err)
	}
	return s.db.SaveGlobalParamsPull(ctx, globalparamsstore.Pull{
		Vehicle: vehicle, PulledAt: pulledAt, RawSHA: rawSHA, Params: params,
	})
}

// LatestPulls reads the newest pull per robot with its rows decoded, keyed
// by vehicle — the input the GET view and the pull handler's responses are
// built from. A robot whose stored row fails to decode is SKIPPED with a
// log line, not failed over the whole tab: the app's own writes always
// marshal cleanly, so a bad row is out-of-band corruption, and one robot's
// corruption must not blank the page for every user (round 1,
// indigo-kestrel #3 — the tab's degradation philosophy: 501 is degraded,
// not papered over; a vanished column is degraded too).
func (s *GlobalParamsService) LatestPulls(ctx context.Context) (map[string]globalparams.Pull, error) {
	rows, err := s.db.LatestGlobalParamsPulls(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]globalparams.Pull, len(rows))
	for _, r := range rows {
		p := globalparams.Pull{Vehicle: r.Vehicle, PulledAt: r.PulledAt, RawSHA: r.RawSHA}
		if len(r.Params) > 0 {
			if err := json.Unmarshal(r.Params, &p.Rows); err != nil {
				log.Printf("service: globalparams pull for %s fails to decode; column skipped: %v", r.Vehicle, err)
				continue
			}
		}
		out[r.Vehicle] = p
	}
	return out, nil
}
