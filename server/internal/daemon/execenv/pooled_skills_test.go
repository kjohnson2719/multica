package execenv

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// isolateSkillHomes points every home a provider reads skills from at temp
// directories, so no developer skill or config is read or written.
func isolateSkillHomes(t *testing.T) (home, sharedCodexHome string) {
	t.Helper()
	home = t.TempDir()
	sharedCodexHome = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", sharedCodexHome)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	return home, sharedCodexHome
}

// pooledTaskContext is a pooled agent's task: one assigned workspace skill and
// an inventory of machine-local skills that must all be hidden.
func pooledTaskContext(ignore bool) TaskContextForEnv {
	return TaskContextForEnv{
		IssueID:                  "issue-pooled-skills",
		AgentSkills:              []SkillContextForEnv{{Name: "Assigned", Content: "Assigned workspace skill."}},
		IgnoreRuntimeLocalSkills: ignore,
		RuntimeLocalSkills: []RuntimeSkillRefForEnv{
			{Root: "provider", Key: "local-review", Name: "local-review"},
			{Root: "universal", Key: "shared-tool", Name: "shared-tool"},
			{Root: "plugin", Key: "paper:design", Name: "paper:design", Plugin: "paper@market"},
		},
	}
}

func TestIgnoreRuntimeLocalSkillsDisablesAll(t *testing.T) {
	t.Run("claude", func(t *testing.T) {
		isolateSkillHomes(t)
		for _, phase := range []string{"prepare", "reuse"} {
			params := PrepareParams{
				WorkspacesRoot: t.TempDir(), WorkspaceID: "workspace-pooled-claude",
				TaskID: "task-pooled-claude-" + phase, Provider: "claude", Task: pooledTaskContext(true),
			}
			env, err := Prepare(params, testLogger())
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			defer env.Cleanup(true)
			if phase == "reuse" {
				env = Reuse(ReuseParams{
					WorkspacesRoot: params.WorkspacesRoot, WorkDir: env.WorkDir,
					Provider: params.Provider, Task: params.Task,
				}, testLogger())
				if env == nil {
					t.Fatal("Reuse returned nil")
				}
			}
			if env.ClaudeSettingsPath == "" {
				t.Fatalf("%s: no Claude skill policy written for a pooled task", phase)
			}
			raw, err := os.ReadFile(env.ClaudeSettingsPath)
			if err != nil {
				t.Fatalf("%s: read Claude skill policy: %v", phase, err)
			}
			var policy struct {
				SkillOverrides map[string]string `json:"skillOverrides"`
				Permissions    struct {
					Deny []string `json:"deny"`
				} `json:"permissions"`
			}
			if err := json.Unmarshal(raw, &policy); err != nil {
				t.Fatalf("%s: decode policy %s: %v", phase, raw, err)
			}
			for _, name := range []string{"local-review", "shared-tool"} {
				if policy.SkillOverrides[name] != "off" {
					t.Errorf("%s: runtime-local skill %q not turned off: %s", phase, name, raw)
				}
			}
			for _, name := range []string{"local-review", "shared-tool", "paper:design"} {
				if !slices.Contains(policy.Permissions.Deny, "Skill("+name+")") {
					t.Errorf("%s: runtime-local skill %q not denied: %s", phase, name, raw)
				}
			}
			if strings.Contains(string(raw), "assigned") {
				t.Errorf("%s: policy hides the assigned workspace skill: %s", phase, raw)
			}
		}

		// A bound agent's task (no ignore) keeps today's behavior: no policy
		// beyond its own per-skill denylist, which is empty here.
		params := PrepareParams{
			WorkspacesRoot: t.TempDir(), WorkspaceID: "workspace-bound-claude",
			TaskID: "task-bound-claude", Provider: "claude", Task: pooledTaskContext(false),
		}
		env, err := Prepare(params, testLogger())
		if err != nil {
			t.Fatalf("Prepare bound: %v", err)
		}
		defer env.Cleanup(true)
		if env.ClaudeSettingsPath != "" {
			t.Fatalf("bound task got a skill policy at %s", env.ClaudeSettingsPath)
		}
	})

	t.Run("codex", func(t *testing.T) {
		home, shared := isolateSkillHomes(t)
		mustWrite(t, filepath.Join(shared, "skills", "local-review", "SKILL.md"), "---\nname: local-review\n---\n\nMachine-local skill.\n")
		mustWrite(t, filepath.Join(home, ".agents", "skills", "shared-tool", "SKILL.md"), "---\nname: shared-tool\n---\n\nUniversal skill.\n")

		for _, phase := range []string{"prepare", "reuse"} {
			params := PrepareParams{
				WorkspacesRoot: t.TempDir(), WorkspaceID: "workspace-pooled-codex",
				TaskID: "task-pooled-codex-" + phase, Provider: "codex", Task: pooledTaskContext(true),
			}
			env, err := Prepare(params, testLogger())
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			defer env.Cleanup(true)
			if phase == "reuse" {
				env = Reuse(ReuseParams{
					WorkspacesRoot: params.WorkspacesRoot, WorkDir: env.WorkDir,
					Provider: params.Provider, Task: params.Task,
				}, testLogger())
				if env == nil {
					t.Fatal("Reuse returned nil")
				}
			}
			if env.CodexHome == "" {
				t.Fatalf("%s: no task CODEX_HOME", phase)
			}
			if _, err := os.Stat(filepath.Join(env.CodexHome, "skills", "local-review")); !os.IsNotExist(err) {
				t.Errorf("%s: machine-local Codex skill reached the task CODEX_HOME (stat err %v)", phase, err)
			}
			entries, _ := os.ReadDir(filepath.Join(env.CodexHome, "skills"))
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			if !slices.Contains(names, "assigned") {
				t.Errorf("%s: assigned workspace skill missing from task CODEX_HOME: %v", phase, names)
			}
			config, err := os.ReadFile(filepath.Join(env.CodexHome, "config.toml"))
			if err != nil {
				t.Fatalf("%s: read config.toml: %v", phase, err)
			}
			universal := filepath.ToSlash(filepath.Join(home, ".agents", "skills", "shared-tool", "SKILL.md"))
			if !strings.Contains(string(config), "path = "+strconv.Quote(universal)+"\nenabled = false") {
				t.Errorf("%s: universal skill not disabled in config.toml:\n%s", phase, config)
			}
		}

		// Bound control: the machine-local skill is still seeded.
		params := PrepareParams{
			WorkspacesRoot: t.TempDir(), WorkspaceID: "workspace-bound-codex",
			TaskID: "task-bound-codex", Provider: "codex", Task: pooledTaskContext(false),
		}
		env, err := Prepare(params, testLogger())
		if err != nil {
			t.Fatalf("Prepare bound: %v", err)
		}
		defer env.Cleanup(true)
		if _, err := os.Stat(filepath.Join(env.CodexHome, "skills", "local-review", "SKILL.md")); err != nil {
			t.Fatalf("bound task lost its machine-local Codex skill: %v", err)
		}
	})
}
