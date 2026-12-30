package dispatch

import (
	"reflect"
	"testing"

	"shingo/protocol"
	"shingocore/dispatch/plan"
)

// TestQueueParams_EveryFieldIsRead pins that every QueueParams field changes
// the sentence FormatQueueSentence renders for at least one queue code. Each
// field has a case: a base (the companion fields its sentence needs, such as
// TableNode for a table angle) and the field set on top of it. A field with no
// case, or whose case renders the same sentence as its base, fails.
//
// Scar: a Springfield queue-reason study found Lane and Sibling documented,
// set by their callers and read by nothing, so the floor read "Rearranging
// storage to reach this material" with no lane and "Waiting for partner robot"
// with no partner. A field nobody renders looks like context the operator is
// getting.
func TestQueueParams_EveryFieldIsRead(t *testing.T) {
	t.Parallel()
	deg := 45.0
	table := QueueParams{TableNode: "TT-1"}
	cases := map[string]struct {
		base QueueParams
		set  func(*QueueParams)
	}{
		"Say":                  {set: func(p *QueueParams) { p.Say = "Bin BIN-1 on SPOT-1 is locked. Move it by hand." }},
		"Payload":              {set: func(p *QueueParams) { p.Payload = "PART-A" }},
		"Kind":                 {set: func(p *QueueParams) { p.Kind = plan.KindEmpty }},
		"Partial":              {set: func(p *QueueParams) { p.Partial = true }},
		"Destination":          {set: func(p *QueueParams) { p.Destination = "DEST-1" }},
		"Lane":                 {set: func(p *QueueParams) { p.Lane = "LANE-1" }},
		"CartsInFront":         {base: QueueParams{Lane: "LANE-1"}, set: func(p *QueueParams) { p.CartsInFront = true }},
		"LaneInUse":            {base: QueueParams{Lane: "LANE-1"}, set: func(p *QueueParams) { p.LaneInUse = true }},
		"DigOrderID":           {set: func(p *QueueParams) { p.DigOrderID = 7 }},
		"StoppedOrderID":       {set: func(p *QueueParams) { p.StoppedOrderID = 7 }},
		"HolderOrderID":        {set: func(p *QueueParams) { p.HolderOrderID = 7 }},
		"StationHolderOrderID": {set: func(p *QueueParams) { p.StationHolderOrderID = 7 }},
		"BehindOrderID":        {set: func(p *QueueParams) { p.BehindOrderID = 7 }},
		"DugLaneHeld":          {base: QueueParams{Lane: "LANE-1"}, set: func(p *QueueParams) { p.DugLaneHeld = true }},
		"TakenByOrderID":       {set: func(p *QueueParams) { p.TakenByOrderID = 7 }},
		"Sibling":              {set: func(p *QueueParams) { p.Sibling = "abc-def" }},
		"SiblingStatus": {base: QueueParams{Sibling: "abc-def"},
			set: func(p *QueueParams) { p.SiblingStatus = StatusReshuffling }},
		"MemberOf":       {set: func(p *QueueParams) { p.MemberOf = "GROUP-1" }},
		"Group":          {set: func(p *QueueParams) { p.Group = "GROUP-1" }},
		"EmptyOneOf":     {set: func(p *QueueParams) { p.EmptyOneOf = "SPOT-1, SPOT-2" }},
		"BlockingBins":   {set: func(p *QueueParams) { p.BlockingBins = 2 }},
		"InboundOrders":  {set: func(p *QueueParams) { p.InboundOrders = 2 }},
		"Step":           {base: QueueParams{HasStep: true}, set: func(p *QueueParams) { p.Step = 3 }},
		"HasStep":        {set: func(p *QueueParams) { p.HasStep = true }},
		"DestUnresolved": {set: func(p *QueueParams) { p.DestUnresolved = true }},
		"Reserved":       {set: func(p *QueueParams) { p.Reserved = true }},
		"SourceMissing":  {set: func(p *QueueParams) { p.SourceMissing = true }},
		"CarrierRefused": {set: func(p *QueueParams) { p.CarrierRefused = true }},
		"NoToteCarrier":  {set: func(p *QueueParams) { p.NoToteCarrier = true }},
		"Family":         {set: func(p *QueueParams) { p.Family = "FAMILY-1" }},
		"NotInUse":       {base: QueueParams{Family: "FAMILY-1"}, set: func(p *QueueParams) { p.NotInUse = true }},
		"AtLevel":        {set: func(p *QueueParams) { p.AtLevel = true }},
		"VacateBin":      {set: func(p *QueueParams) { p.VacateBin = "BIN-1" }},
		"VacateLifterGone": {base: QueueParams{VacateBin: "BIN-1"},
			set: func(p *QueueParams) { p.VacateLifterGone = true }},
		"TableNode":    {set: func(p *QueueParams) { p.TableNode = "TT-1" }},
		"TableWantDeg": {base: table, set: func(p *QueueParams) { p.TableWantDeg = 90 }},
		"TableReadsDeg": {base: QueueParams{TableNode: "TT-1", TableFailed: true},
			set: func(p *QueueParams) { p.TableReadsDeg = &deg }},
		"TableBlocked":      {base: table, set: func(p *QueueParams) { p.TableBlocked = "a robot is on it" }},
		"TableFailed":       {base: table, set: func(p *QueueParams) { p.TableFailed = true }},
		"TableLoadSequence": {base: table, set: func(p *QueueParams) { p.TableLoadSequence = true }},
		"FleetReason":       {set: func(p *QueueParams) { p.FleetReason = "RDS error 60009: no path" }},
		"FleetUnanswered":   {set: func(p *QueueParams) { p.FleetUnanswered = true }},
	}
	typ := reflect.TypeOf(QueueParams{})
	for i := range typ.NumField() {
		name := typ.Field(i).Name
		c, ok := cases[name]
		if !ok {
			t.Errorf("QueueParams.%s has no case here: render it in a sentence and add the case, or delete the field", name)
			continue
		}
		with := c.base
		c.set(&with)
		read := false
		for _, code := range protocol.AllQueueCodes() {
			if FormatQueueSentence(code, c.base) != FormatQueueSentence(code, with) {
				read = true
				break
			}
		}
		if !read {
			t.Errorf("QueueParams.%s changes no queue code's sentence: render it, or delete the field", name)
		}
	}
	for name := range cases {
		if _, ok := typ.FieldByName(name); !ok {
			t.Errorf("the case %q names no QueueParams field: delete it", name)
		}
	}
}
