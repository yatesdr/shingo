package kanban

import (
	"errors"
	"fmt"

	"shingo/protocol"
	"shingocore/domain"
)

// ErrAtLevel is the refusal a store into a kanban gets when the kanban already holds
// its level: the group has room, and the level says it must not take another carrier.
// Match it with errors.Is.
//
// TYPED, BECAUSE THE SENTENCE IS SHARED. A group with no free slot at all says the
// same words, and the words cannot change: classifyResolutionError and the park/queue
// paths read "no available slot in node group" as CAPACITY. A caller that must tell
// "at its level" from "full" (the cancel-return policy follows a kanban's overflow on
// the first and only the first) asks the type.
var ErrAtLevel = errors.New("kanban at its level")

// atLevelError carries ErrAtLevel with the capacity sentence every existing reader
// matches on, byte for byte.
type atLevelError struct{ group string }

func (e *atLevelError) Error() string        { return "no available slot in node group " + e.group }
func (e *atLevelError) Is(target error) bool { return target == ErrAtLevel }

// RefusedAtLevel is the refusal for one group: ErrAtLevel in the capacity sentence.
func RefusedAtLevel(group string) error { return &atLevelError{group: group} }

// AtLevel is the level question with the counts supplied: is a group whose declared
// levels are levels at its level for the cart stated? count answers how many empties of a
// type it holds at a height, row the want of a type's tops & bottoms row (false when it
// has none). typeID and state say what the cart is: nil for a type that could not be
// named, blank state for a type named with no cart. The capacity gate and the resolver's
// store both ask it, the group as it stands or once a committed lift has emptied a child.
// A known type is judged on its own line, an unknown one on the group total, and a type
// the group declares no level of is never at its level. A cart at 0 with no part is judged
// on its type's tops & bottoms row (refused when it has none), every other on the stack
// line, and neither takes the other's room.
// PIN: TestAtLevel_TwoLinesPerType.
func AtLevel(levels []TypeLevel, typeID *int64, state protocol.CarrierState,
	count func(binTypeCode string, h domain.Height) (int, error),
	row func(binTypeID int64) (want int, ok bool, err error)) (bool, error) {
	if len(levels) == 0 {
		return false, nil
	}

	if typeID != nil {
		for _, l := range levels {
			if l.BinTypeID != *typeID {
				continue
			}
			want, h := l.Want, domain.Height{}
			if state == protocol.CarrierTopsAndBottoms {
				rowWant, ok, rerr := row(l.BinTypeID)
				if rerr != nil {
					return false, fmt.Errorf("tops & bottoms row of %s: %w", l.BinTypeCode, rerr)
				}
				if !ok {
					return true, nil
				}
				want, h = rowWant, protocol.TopsAndBottomsOnly
			}
			held, cerr := count(l.BinTypeCode, h)
			if cerr != nil {
				return false, fmt.Errorf("count %s: %w", l.BinTypeCode, cerr)
			}
			return held >= want, nil
		}
		// A type nobody declared. NOT refused: a kanban is a group with a level on some
		// types, not a group closed to every other. Declaring a level is saying "hold at
		// least these"; it is not saying "and nothing else may ever stand here".
		return false, nil
	}

	want, held := 0, 0
	for _, l := range levels {
		want += l.Want
		n, cerr := count(l.BinTypeCode, domain.Height{})
		if cerr != nil {
			return false, fmt.Errorf("count %s: %w", l.BinTypeCode, cerr)
		}
		held += n
	}
	return held >= want, nil
}
