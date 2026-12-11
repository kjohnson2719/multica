package prhub

import "testing"

func TestAgentForBranch(t *testing.T) {
	names := map[string]string{"atlas": "Atlas", "code-bot": "Code Bot"}
	tests := []struct {
		name     string
		branch   string
		wantName string
		wantOK   bool
	}{
		{"agent branch", "agent/atlas/eng-1-x", "Atlas", true},
		{"agent branch with hyphenated name", "agent/code-bot/abc123", "Code Bot", true},
		{"conversation branch", "agent/atlas/eng-1-x/extra", "Atlas", true},
		{"human branch", "feature/x", "", false},
		{"unknown agent", "agent/unknown/x", "", false},
		{"missing task segment", "agent/atlas", "", false},
		{"empty segment", "agent//x", "", false},
		{"prefix only", "agent/", "", false},
		{"empty", "", "", false},
		{"lookalike prefix", "agents/atlas/x", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := AgentForBranch(tt.branch, names)
			if got != tt.wantName || ok != tt.wantOK {
				t.Fatalf("AgentForBranch(%q) = (%q, %v), want (%q, %v)", tt.branch, got, ok, tt.wantName, tt.wantOK)
			}
		})
	}
}
