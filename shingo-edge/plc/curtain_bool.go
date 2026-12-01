package plc

import "strings"

// CurtainBool reads a WarLink tag value as a BOOL: the value, and whether it
// is one. The FG light-curtain interlock reads it at the release gate (engine)
// and at the button's render stamp (www), one spelling so the two should not
// disagree about a value the same tag produced. The PLC's BOOL surfaces as a
// JSON bool; the 0/1 and "0"/"1" spellings drivers hand back are accepted.
// Anything else is not a BOOL: a safety gate that guesses has already failed.
func CurtainBool(raw any) (bool, bool) {
	switch v := raw.(type) {
	case bool:
		return v, true
	case int:
		if v == 0 || v == 1 {
			return v == 1, true
		}
	case int64:
		if v == 0 || v == 1 {
			return v == 1, true
		}
	case float64:
		if v == 0 || v == 1 {
			return v == 1, true
		}
	case string:
		s := strings.TrimSpace(v)
		switch s {
		case "0":
			return false, true
		case "1":
			return true, true
		}
	}
	return false, false
}
