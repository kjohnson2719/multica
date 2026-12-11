package daemon

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/multica-ai/multica/server/internal/daemon/execenv"
)

func TestPooledAgentDataDecodesIgnoreRuntimeLocalSkills(t *testing.T) {
	var data AgentData
	if err := json.Unmarshal([]byte(`{"id":"a","name":"n","instructions":"","ignore_runtime_local_skills":true}`), &data); err != nil {
		t.Fatal(err)
	}
	if !data.IgnoreRuntimeLocalSkills {
		t.Fatal("ignore_runtime_local_skills not decoded")
	}
}

func TestPooledRuntimeLocalSkillsForEnvListsMachineSkills(t *testing.T) {
	home := t.TempDir()
	redirectTestHome(t, home)
	writeTestLocalSkill(t, filepath.Join(home, ".claude", "skills"), "review-helper", map[string]string{
		"SKILL.md": "---\nname: Review Helper\n---\n# Review Helper\n",
	})
	writeTestLocalSkill(t, filepath.Join(home, ".agents", "skills"), "shared-tool", map[string]string{
		"SKILL.md": "---\nname: shared-tool\n---\n# Shared\n",
	})

	if got := runtimeLocalSkillsForEnv(&AgentData{}, "claude", nil); got != nil {
		t.Fatalf("bound agent inventory = %+v, want none", got)
	}
	got := runtimeLocalSkillsForEnv(&AgentData{IgnoreRuntimeLocalSkills: true}, "claude", nil)
	want := map[string]execenv.RuntimeSkillRefForEnv{
		"review-helper": {Root: "provider", Key: "review-helper", Name: "Review Helper"},
		"shared-tool":   {Root: "universal", Key: "shared-tool", Name: "shared-tool"},
	}
	if len(got) != len(want) {
		t.Fatalf("inventory = %+v, want %+v", got, want)
	}
	for _, ref := range got {
		if want[ref.Key] != ref {
			t.Fatalf("inventory entry %+v, want %+v", ref, want[ref.Key])
		}
	}
}
