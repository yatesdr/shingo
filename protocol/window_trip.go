package protocol

import "fmt"

// window_trip.go: does the cart that stands on a loader's window owe a trip
// out of it, and to where. Core writes the trip by it, in the commit of the tap
// that loads or clears the cart; a station's tile says a cart has none, and
// offers PUSH, by it.

// LoaderWindow is what a loader's setup says of one of its windows.
type LoaderWindow struct {
	Name           string
	Role           ClaimRole // produce is a loader, consume an unloader
	TakesBare      bool      // a stage 2, worked as an unloader whatever its role
	PulledDirectly bool      // the process pulls its finished carts off it
	Home           bool      // a dedicated loader's position
	Outbound       string    // where the loader's setup sends what leaves it
}

// WindowCart is what TripOut asks of the cart: whether a part is on it, and
// whether it is a bare cart, with nothing to put a part in.
type WindowCart struct {
	Loaded bool
	Bare   bool
}

// NoTrip is why the cart on a window has no trip out; "" is one that has.
type NoTrip string

const (
	// The window, as its cart stands, owes none.
	NoTripPulled NoTrip = "pulled_directly" // the process takes the cart off the window
	NoTripHome   NoTrip = "home"            // the cart is where it belongs
	NoTripEmpty  NoTrip = "empty_to_load"   // a loader's empty, waiting for a part
	NoTripFull   NoTrip = "full_to_unload"  // an unloader's full, waiting for its CLEAR
	NoTripBare   NoTrip = "bare"            // a stage 2's bare cart, waiting for a bin
	// The setup has no place to send it.
	NoTripNoOutbound NoTrip = "no_outbound" // the loader names no outbound
	NoTripNoPlace    NoTrip = "no_place"    // it names a place Core does not have
	NoTripItself     NoTrip = "itself"      // the drop is the window the cart stands on
	NoTripNoLoader   NoTrip = "no_loader"   // no loader has the node for a window
	// Another order's robot has the cart.
	NoTripRobot NoTrip = "robot_has_it"
)

// TripOut is where cart's trip out of w goes, or why it owes none.
// PIN: TestTripOut_EveryWindow
func (w LoaderWindow) TripOut(cart WindowCart) (string, NoTrip) {
	unloader := w.TakesBare || w.Role == ClaimRoleConsume
	switch {
	case w.PulledDirectly:
		return "", NoTripPulled
	case w.Home && !unloader && (w.Outbound == "" || w.Outbound == w.Name):
		return "", NoTripHome
	case !unloader && !cart.Loaded:
		return "", NoTripEmpty
	case unloader && !w.TakesBare && cart.Loaded:
		return "", NoTripFull
	case w.TakesBare && cart.Bare:
		return "", NoTripBare
	case w.Outbound == "":
		return "", NoTripNoOutbound
	case w.Outbound == w.Name:
		return "", NoTripItself
	}
	return w.Outbound, ""
}

// Told reports whether a person hears of it when they tap: a cart that should
// have left and cannot. The rest is how the window works.
func (n NoTrip) Told() bool {
	switch n {
	case "", NoTripPulled, NoTripHome, NoTripEmpty, NoTripFull, NoTripBare:
		return false
	}
	return true
}

// Say is n as the operator at window reads it, the one spelling of each.
func (n NoTrip) Say(window string) string {
	switch n {
	case "":
		return ""
	case NoTripPulled:
		return fmt.Sprintf("the line takes the bin straight off %s: it waits there", window)
	case NoTripHome:
		return fmt.Sprintf("the bin stays at %s: that is its place", window)
	case NoTripEmpty:
		return fmt.Sprintf("the bin at %s is empty: LOAD it and it goes", window)
	case NoTripFull:
		return fmt.Sprintf("the bin at %s is still full: CLEAR it and it goes", window)
	case NoTripBare:
		return fmt.Sprintf("the cart at %s has nothing on it: put a bin on and CLEAR or LOAD it", window)
	case NoTripNoOutbound:
		return fmt.Sprintf("%s has nowhere to send its bins: it stays in the window until it is moved by hand", window)
	case NoTripNoPlace:
		return fmt.Sprintf("%s sends its bins to a place Core does not have: it stays in the window until the setup is corrected and it is pushed", window)
	case NoTripItself:
		return fmt.Sprintf("%s sends its bins to itself: it stays in the window until it is moved by hand", window)
	case NoTripNoLoader:
		return fmt.Sprintf("no loader has %s for a window: the bin stays until it is moved by hand", window)
	case NoTripRobot:
		return fmt.Sprintf("another order's robot still has the bin at %s: PUSH it once that order is done", window)
	}
	return fmt.Sprintf("the bin at %s has no trip out (%s)", window, string(n))
}
