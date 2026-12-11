package scene

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"

	"shingo/protocol"
)

// Revision identifies one state of the scene, for the node-list sync's "send
// geometry only when it changed" short-circuit and the scene feed's digest: a
// SHA-256 over every column a sync writes, of every point and edge, and not a
// row's id or synced_at, which ReplaceArea renews on every sync. Each row is one
// line (strings quoted, numbers exact) and the lines are sorted, so the value
// does not depend on read order, ids, the clock or the process, and an Edge's
// cached revision compares across Core restarts and syncs. A scene the Edge
// cannot cache, missing points or edges (domain.NewSceneGeometry), is
// protocol.SceneRevisionNone, which the Edge holds as no scene; "" stays what a
// partial read mints (messaging/scene_slices.go).
// PIN: TestRevision_IsAFunctionOfTheContentOnly
// PIN: TestRevision_NoneForASceneTheEdgeCannotCache
// PIN: TestNodeFeed_TheSameSceneReSyncedIsNotSentAgain
func Revision(points []*Point, edges []*Edge) string {
	if len(points) == 0 || len(edges) == 0 {
		return protocol.SceneRevisionNone
	}
	lines := make([]string, 0, len(points)+len(edges))
	for _, p := range points {
		lines = append(lines, fmt.Sprintf("p %q %q %q %q %q %q %s %s %s %s %q",
			p.AreaName, p.InstanceName, p.ClassName, p.PointName, p.GroupName, p.Label,
			revisionFloat(p.PosX), revisionFloat(p.PosY), revisionFloat(p.PosZ), revisionFloat(p.Dir),
			p.PropertiesJSON))
	}
	for _, e := range edges {
		lines = append(lines, fmt.Sprintf("e %q %q %q %q %q %s %s %s %s %s %s %s %s",
			e.AreaName, e.InstanceName, e.ClassName, e.FromName, e.ToName,
			revisionFloat(e.FromX), revisionFloat(e.FromY), revisionFloat(e.ToX), revisionFloat(e.ToY),
			revisionHandle(e.Ctrl1X), revisionHandle(e.Ctrl1Y), revisionHandle(e.Ctrl2X), revisionHandle(e.Ctrl2Y)))
	}
	sort.Strings(lines)
	h := sha256.New()
	for _, l := range lines {
		fmt.Fprintln(h, l)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// revisionFloat is a number exactly: the shortest text that reads back as the
// same float64.
func revisionFloat(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

// revisionHandle is a control handle: "-" for none, which no number prints as.
func revisionHandle(v *float64) string {
	if v == nil {
		return "-"
	}
	return revisionFloat(*v)
}
