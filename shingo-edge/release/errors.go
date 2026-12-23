package release

import (
	"fmt"
	"strings"
)

// CurtainHeldError is the light curtain's refusal. Its text is the sentence
// the operator sees: on the toast for a click, in the position's panel for an
// automatic release.
type CurtainHeldError struct {
	Node     string
	Sentence string
}

func (c *CurtainHeldError) Error() string { return c.Sentence }

// QueueReasonSuffix renders Core's mirrored blocking reason for an operator-
// facing refusal, or "" when Core has not told us one. Leading separator
// included so callers can append it unconditionally.
func QueueReasonSuffix(reason, code string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return ""
	}
	if code = strings.TrimSpace(code); code != "" {
		return fmt.Sprintf(" — %s (%s)", reason, code)
	}
	return " — " + reason
}

// WaitsOnCore is the refusal of a RELEASE tapped at a position of an open
// changeover still waiting on Core's act: from CONFIRM until Core answers,
// the changeover overrides a RELEASE there, so the station offers none
// (service.ReleaseOfferRows.WaitsOnCore) and the doors refuse a tap that
// still arrives, having written nothing. A sweep leaves such a position out.
// After Core's answer a leg it sends home stays without RELEASE
// (Facts.SentHome); the rest get theirs back as the position is planned.
// PIN: TestChangeoverStart_NoReleaseWhileCoreActs
func WaitsOnCore(node string) error {
	return fmt.Errorf("RELEASE is not offered at %s yet: Core is deciding what the changeover does with the robots "+
		"coming there, nothing was done", node)
}
