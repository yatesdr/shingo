// operator_changeover_helpers.go — small predicates shared across the
// changeover phase files (and operator_node_changeover.go).

package engine

import (
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// findNodeByCoreName finds a process node by its CoreNodeName.
func findNodeByCoreName(nodes []processes.Node, coreName string) *processes.Node {
	for i := range nodes {
		if nodes[i].CoreNodeName == coreName {
			return &nodes[i]
		}
	}
	return nil
}

func isNodeTaskTerminal(task *processes.NodeTask) bool {
	return domain.IsNodeTaskStateTerminal(task.State, task.Situation)
}
