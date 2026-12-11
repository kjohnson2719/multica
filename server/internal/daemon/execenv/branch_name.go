package execenv

// SanitizeAgentBranchName returns the agent segment the daemon puts in
// `agent/<segment>/<task>` branch names, so other packages can recognise an
// agent's branches without re-implementing the sanitizer.
func SanitizeAgentBranchName(name string) string { return sanitizeName(name) }
