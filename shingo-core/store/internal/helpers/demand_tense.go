package helpers

// The tense of a demand record, spelled once. A demand_origins row carries a
// demand from forecast to open to settled, derived from its two timestamps so
// that no third column can disagree with them:
//
//	forecast   opened_at IS NULL     AND closed_at IS NULL
//	open       opened_at IS NOT NULL AND closed_at IS NULL
//	settled    closed_at IS NOT NULL  (with opened_at NULL: a forecast that
//	                                   settled without its demand opening)
//
// "Unsettled" is forecast or open: the one slot per episode key that the partial
// unique index idx_demand_origins_open_key allows, and DemandUnsettledSQL is its
// predicate's text. Every query deciding a tense composes one of these (the Go
// twin is domain.DemandTenseOf); alias is the statement's alias, or "" for none,
// and each fragment is parenthesised so it composes beside OR.
// PIN: TestDemandTense_NoQueryDecidesTenseOutsideTheHelpers

func demandCol(alias, col string) string {
	if alias == "" {
		return col
	}
	return alias + "." + col
}

// DemandForecastSQL — the record has not opened and has not settled.
func DemandForecastSQL(alias string) string {
	return "(" + demandCol(alias, "opened_at") + " IS NULL AND " + demandCol(alias, "closed_at") + " IS NULL)"
}

// DemandOpenSQL — the demand has opened and has not settled. This, not
// "closed_at IS NULL", is what every "which episode is open" reader asks.
func DemandOpenSQL(alias string) string {
	return "(" + demandCol(alias, "opened_at") + " IS NOT NULL AND " + demandCol(alias, "closed_at") + " IS NULL)"
}

// DemandUnsettledSQL — forecast or open: the one-record-per-key slot the
// partial unique index guards, and the rows a close may still settle.
func DemandUnsettledSQL(alias string) string {
	return "(" + demandCol(alias, "closed_at") + " IS NULL)"
}

// DemandSettledSQL — the record has settled, whether or not its demand opened.
func DemandSettledSQL(alias string) string {
	return "(" + demandCol(alias, "closed_at") + " IS NOT NULL)"
}

// DemandOpenedSQL — the demand opened, whether or not it has settled since: the
// forecast score's "hit". Not a tense of the record now; a fact of its history.
func DemandOpenedSQL(alias string) string {
	return "(" + demandCol(alias, "opened_at") + " IS NOT NULL)"
}

// DemandNeverOpenedSQL — the record never opened: a forecast, or one the
// forecaster closed before it could.
func DemandNeverOpenedSQL(alias string) string {
	return "(" + demandCol(alias, "opened_at") + " IS NULL)"
}
