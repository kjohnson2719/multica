package prhub

import "strings"

// AgentForBranch reports which agent opened a pull request from branch.
// agentNames maps an agent's sanitized branch segment (the one the daemon puts
// in `agent/<segment>/<task>`) to its display name.
func AgentForBranch(branch string, agentNames map[string]string) (agentName string, ok bool) {
	rest, found := strings.CutPrefix(branch, "agent/")
	if !found {
		return "", false
	}
	segment, _, found := strings.Cut(rest, "/")
	if !found || segment == "" {
		return "", false
	}
	agentName, ok = agentNames[segment]
	return agentName, ok
}
