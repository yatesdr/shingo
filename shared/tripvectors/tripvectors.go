// Package tripvectors holds the cases for the trip out a cart at a loader's
// window owes (protocol.LoaderWindow.TripOut). The rule's own test, Core's taps
// and the station's tile all run them, so what Core writes and what a tile says
// cannot part.
//
// ADDING A CASE: add it here and all three must satisfy it.
//
// PIN: TestTripOut_EveryWindow, TestWindowTrip_EveryWindow, TestTile_ACartWithNoTripIsReadFromTheRows
package tripvectors

import "shingo/protocol"

// The window every row is about, and the place its loader sends its bins.
const (
	Window = "TRIP-WINDOW"
	Market = "TRIP-MARKET"
)

// Row is one window, the cart on it, and the trip owed: to To, or none and why.
type Row struct {
	Name   string
	Window protocol.LoaderWindow
	Cart   protocol.WindowCart
	To     string
	None   protocol.NoTrip
}

const (
	loader   = protocol.ClaimRoleProduce
	unloader = protocol.ClaimRoleConsume
)

// Rows is every case.
var Rows = []Row{
	{Name: "a loader's full", Window: at(loader, Market), Cart: full, To: Market},
	{Name: "a loader's empty", Window: at(loader, Market), Cart: empty, None: protocol.NoTripEmpty},
	{Name: "a loader's full, no outbound", Window: at(loader, ""), Cart: full, None: protocol.NoTripNoOutbound},
	{Name: "a loader's full, sent to its own window", Window: at(loader, Window), Cart: full, None: protocol.NoTripItself},
	{Name: "a loader's full, pulled directly", Window: pulled(at(loader, "")), Cart: full, None: protocol.NoTripPulled},
	{Name: "a home's full", Window: home(at(loader, "")), Cart: full, None: protocol.NoTripHome},
	{Name: "a home's full, sent to itself", Window: home(at(loader, Window)), Cart: full, None: protocol.NoTripHome},
	{Name: "a home's full, sent on", Window: home(at(loader, Market)), Cart: full, To: Market},
	{Name: "a home's empty, sent on", Window: home(at(loader, Market)), Cart: empty, None: protocol.NoTripEmpty},
	{Name: "an unloader's empty", Window: at(unloader, Market), Cart: empty, To: Market},
	{Name: "an unloader's full", Window: at(unloader, Market), Cart: full, None: protocol.NoTripFull},
	{Name: "an unloader's empty, no outbound", Window: at(unloader, ""), Cart: empty, None: protocol.NoTripNoOutbound},
	{Name: "an unloader's home's empty", Window: home(at(unloader, Market)), Cart: empty, To: Market},
	{Name: "a stage 1's bare cart", Window: at(unloader, Market), Cart: bare, To: Market},
	{Name: "a stage 2's empty", Window: stageTwo(at(loader, Market)), Cart: empty, To: Market},
	{Name: "a stage 2's partial", Window: stageTwo(at(loader, Market)), Cart: full, To: Market},
	{Name: "a stage 2's bare cart", Window: stageTwo(at(loader, Market)), Cart: bare, None: protocol.NoTripBare},
	{Name: "a stage 2's empty, no outbound", Window: stageTwo(at(loader, "")), Cart: empty, None: protocol.NoTripNoOutbound},
	{Name: "a stage 2's partial, pulled directly", Window: pulled(stageTwo(at(loader, ""))), Cart: full, None: protocol.NoTripPulled},
	{Name: "a stage 2's empty, pulled directly", Window: pulled(stageTwo(at(unloader, ""))), Cart: empty, None: protocol.NoTripPulled},
}

var (
	full  = protocol.WindowCart{Loaded: true}
	empty = protocol.WindowCart{}
	bare  = protocol.WindowCart{Bare: true}
)

func at(role protocol.ClaimRole, outbound string) protocol.LoaderWindow {
	return protocol.LoaderWindow{Name: Window, Role: role, Outbound: outbound}
}

func home(w protocol.LoaderWindow) protocol.LoaderWindow     { w.Home = true; return w }
func stageTwo(w protocol.LoaderWindow) protocol.LoaderWindow { w.TakesBare = true; return w }
func pulled(w protocol.LoaderWindow) protocol.LoaderWindow   { w.PulledDirectly = true; return w }
