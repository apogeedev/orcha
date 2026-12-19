package agentcfg_test

import (
	"strings"
	"testing"

	"orcha/internal/agentcfg"
	"orcha/internal/agentruntime"
)

func TestParseFamily(t *testing.T) {
	ok := []struct {
		name string
		want agentcfg.Family
	}{
		{"claude", agentcfg.FamilyClaude},
		{"claude-pro", agentcfg.FamilyClaude},
		{"codex", agentcfg.FamilyCodex},
		{"codex2", agentcfg.FamilyCodex},
		{"opencode", agentcfg.FamilyOpencode},
		{"opencode-fast", agentcfg.FamilyOpencode},
	}
	for _, tc := range ok {
		fam, err := agentcfg.ParseFamily(tc.name)
		if err != nil {
			t.Errorf("ParseFamily(%q) unexpected error: %v", tc.name, err)
			continue
		}
		if fam != tc.want {
			t.Errorf("ParseFamily(%q) = %v, want %v", tc.name, fam, tc.want)
		}
	}

	bad := []string{"Claude", "claude_pro", "foo", "claude.pro", "", "gpt-4"}
	for _, name := range bad {
		if _, err := agentcfg.ParseFamily(name); err == nil {
			t.Errorf("ParseFamily(%q) expected error, got nil", name)
		}
	}
}

func TestNewRegistry_BuiltinDefaults(t *testing.T) {
	agents := agentcfg.MergeWithDefaults(nil)
	r, err := agentcfg.NewRegistry(agents, "")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	a, ok := r.Get("claude")
	if !ok {
		t.Fatal("Get(claude) not found")
	}
	if a.Family != agentcfg.FamilyClaude {
		t.Errorf("claude family = %v, want FamilyClaude", a.Family)
	}

	c, ok := r.Get("codex")
	if !ok {
		t.Fatal("Get(codex) not found")
	}
	if c.Family != agentcfg.FamilyCodex {
		t.Errorf("codex family = %v, want FamilyCodex", c.Family)
	}

	def := r.Default()
	if def.Name != "claude" {
		t.Errorf("Default().Name = %q, want %q", def.Name, "claude")
	}
}

func TestBuiltinDefaults_NoOpencode(t *testing.T) {
	defaults := agentcfg.BuiltinDefaults()
	if len(defaults) != 4 {
		t.Errorf("BuiltinDefaults() length = %d, want 4", len(defaults))
	}
	for _, a := range defaults {
		if a.Family == agentcfg.FamilyOpencode {
			t.Errorf("BuiltinDefaults() contains opencode-family agent %q", a.Name)
		}
	}
}

func TestBuiltinDefaults_ClaudeDirector(t *testing.T) {
	defaults := agentcfg.BuiltinDefaults()
	var director *agentcfg.Agent
	for i := range defaults {
		if defaults[i].Name == "claude-director" {
			director = &defaults[i]
			break
		}
	}
	if director == nil {
		t.Fatal("BuiltinDefaults() missing claude-director entry")
	}
	if director.Family != agentcfg.FamilyClaude {
		t.Errorf("claude-director family = %v, want FamilyClaude", director.Family)
	}
	if director.Model != "opus" {
		t.Errorf("claude-director model = %q, want %q", director.Model, "opus")
	}
	if director.Effort != "medium" {
		t.Errorf("claude-director effort = %q, want %q", director.Effort, "medium")
	}
	if director.ClaudePermMode != agentruntime.ClaudePermissionYolo {
		t.Errorf("claude-director perm = %q, want yolo", director.ClaudePermMode)
	}
	if director.ReviewerName != "codex" {
		t.Errorf("claude-director reviewer = %q, want %q", director.ReviewerName, "codex")
	}
	if director.Envs != nil {
		t.Errorf("claude-director envs = %v, want nil", director.Envs)
	}
}

func TestNewRegistry_BuiltinDefaultsDirect(t *testing.T) {
	r, err := agentcfg.NewRegistry(agentcfg.BuiltinDefaults(), "")
	if err != nil {
		t.Fatalf("NewRegistry(BuiltinDefaults(), \"\") unexpected error: %v", err)
	}

	a, ok := r.Get("claude-director")
	if !ok {
		t.Fatal("Get(claude-director) not found")
	}
	if a.Name != "claude-director" {
		t.Errorf("Get(claude-director).Name = %q, want %q", a.Name, "claude-director")
	}
	if a.Model != "opus" {
		t.Errorf("Get(claude-director).Model = %q, want %q", a.Model, "opus")
	}
}

func TestMergeWithDefaults_ClaudeDirectorPropagated(t *testing.T) {
	agents := agentcfg.MergeWithDefaults(nil)
	var found bool
	for _, a := range agents {
		if a.Name == "claude-director" {
			found = true
			if a.Model != "opus" {
				t.Errorf("claude-director model = %q, want %q", a.Model, "opus")
			}
			if a.Effort != "medium" {
				t.Errorf("claude-director effort = %q, want %q", a.Effort, "medium")
			}
			if a.ReviewerName != "codex" {
				t.Errorf("claude-director reviewer = %q, want %q", a.ReviewerName, "codex")
			}
		}
	}
	if !found {
		t.Error("MergeWithDefaults(nil) missing claude-director")
	}
}

func TestNewRegistry_OverrideClaudeOnly(t *testing.T) {
	user := []agentcfg.Agent{
		{Name: "claude", Model: "opus"},
	}
	agents := agentcfg.MergeWithDefaults(user)
	r, err := agentcfg.NewRegistry(agents, "")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	cl, ok := r.Get("claude")
	if !ok {
		t.Fatal("Get(claude) not found")
	}
	if cl.Model != "opus" {
		t.Errorf("claude model = %q, want %q", cl.Model, "opus")
	}

	codex, ok := r.Get("codex")
	if !ok {
		t.Fatal("Get(codex) not found")
	}
	if codex.Model != "gpt-6.2-sol" {
		t.Errorf("codex model = %q, want %q (built-in default)", codex.Model, "gpt-6.2-sol")
	}
	if codex.CodexPermMode != agentruntime.CodexPermissionYolo {
		t.Errorf("codex perm = %q, want yolo default", codex.CodexPermMode)
	}
}

func TestNewRegistry_FamilyInheritance(t *testing.T) {
	user := []agentcfg.Agent{
		{Name: "claude-pro"},
	}
	agents := agentcfg.MergeWithDefaults(user)
	r, err := agentcfg.NewRegistry(agents, "")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	pro, ok := r.Get("claude-pro")
	if !ok {
		t.Fatal("Get(claude-pro) not found")
	}
	if pro.Model != "sonnet" {
		t.Errorf("claude-pro model = %q, want %q", pro.Model, "sonnet")
	}
	if pro.Effort != "medium" {
		t.Errorf("claude-pro effort = %q, want %q", pro.Effort, "medium")
	}
	if pro.ClaudePermMode != agentruntime.ClaudePermissionYolo {
		t.Errorf("claude-pro perm = %q, want yolo default", pro.ClaudePermMode)
	}
	if pro.ReviewerName != "codex" {
		t.Errorf("claude-pro reviewer = %q, want %q", pro.ReviewerName, "codex")
	}
}

func TestMergeWithDefaults_ReviewerInheritance(t *testing.T) {
	user := []agentcfg.Agent{
		{Name: "claude-pro", ReviewerName: "claude-pro"},
	}
	agents := agentcfg.MergeWithDefaults(user)
	r, err := agentcfg.NewRegistry(agents, "")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	pro, ok := r.Get("claude-pro")
	if !ok {
		t.Fatal("Get(claude-pro) not found")
	}
	if pro.ReviewerName != "claude-pro" {
		t.Errorf("claude-pro reviewer = %q, want %q (user-supplied)", pro.ReviewerName, "claude-pro")
	}

	// claude should still have its default reviewer
	cl, _ := r.Get("claude")
	if cl.ReviewerName != "codex" {
		t.Errorf("claude reviewer = %q, want %q (unchanged default)", cl.ReviewerName, "codex")
	}
}

func TestNewRegistry_Errors(t *testing.T) {
	defaults := agentcfg.MergeWithDefaults(nil)

	// bad name regex
	badNames := []string{"Claude", "foo", "claude_x"}
	for _, name := range badNames {
		agents := append(defaults, agentcfg.Agent{Name: name, Family: agentcfg.FamilyClaude, Model: "sonnet", Effort: "medium"})
		if _, err := agentcfg.NewRegistry(agents, ""); err == nil {
			t.Errorf("NewRegistry with bad name %q: expected error, got nil", name)
		}
	}

	// duplicate names
	dups := append(defaults, agentcfg.Agent{Name: "claude", Family: agentcfg.FamilyClaude, Model: "sonnet", Effort: "medium", ReviewerName: "codex"})
	if _, err := agentcfg.NewRegistry(dups, ""); err == nil {
		t.Error("NewRegistry with duplicate name: expected error, got nil")
	}

	// reviewer references undefined agent
	withBadReviewer := []agentcfg.Agent{
		{Name: "claude", Family: agentcfg.FamilyClaude, Model: "sonnet", Effort: "medium", ReviewerName: "nonexistent"},
		{Name: "codex", Family: agentcfg.FamilyCodex, Model: "sonnet", Effort: "medium", ReviewerName: "claude"},
	}
	if _, err := agentcfg.NewRegistry(withBadReviewer, ""); err == nil {
		t.Error("NewRegistry with undefined reviewer: expected error, got nil")
	}

	// defaultName references undefined agent
	if _, err := agentcfg.NewRegistry(defaults, "claude-missing"); err == nil {
		t.Error("NewRegistry with undefined defaultName: expected error, got nil")
	}

	// ClaudePermMode set on codex-family agent
	crossPerm := []agentcfg.Agent{
		{Name: "claude", Family: agentcfg.FamilyClaude, Model: "sonnet", Effort: "medium", ReviewerName: "codex"},
		{Name: "codex", Family: agentcfg.FamilyCodex, Model: "sonnet", Effort: "medium", ClaudePermMode: agentruntime.ClaudePermissionAuto, ReviewerName: "claude"},
	}
	if _, err := agentcfg.NewRegistry(crossPerm, ""); err == nil {
		t.Error("NewRegistry with ClaudePermMode on codex agent: expected error, got nil")
	}
}

func TestRegistry_GetCaseInsensitive(t *testing.T) {
	user := []agentcfg.Agent{
		{Name: "claude-pro"},
	}
	agents := agentcfg.MergeWithDefaults(user)
	r, err := agentcfg.NewRegistry(agents, "")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	a, ok := r.Get("CLAUDE-PRO")
	if !ok {
		t.Fatal("Get(CLAUDE-PRO) not found")
	}
	if a.Name != "claude-pro" {
		t.Errorf("Get(CLAUDE-PRO).Name = %q, want %q", a.Name, "claude-pro")
	}
}

func TestMergeWithDefaults_OpencodeAgent(t *testing.T) {
	user := []agentcfg.Agent{
		{
			Name:         "opencode",
			Model:        "llamacoder/qwen3-coder-next",
			ReviewerName: "claude",
		},
	}
	agents := agentcfg.MergeWithDefaults(user)
	r, err := agentcfg.NewRegistry(agents, "")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	oc, ok := r.Get("opencode")
	if !ok {
		t.Fatal("Get(opencode) not found")
	}
	if oc.Family != agentcfg.FamilyOpencode {
		t.Errorf("opencode family = %v, want FamilyOpencode", oc.Family)
	}
	if oc.Model != "llamacoder/qwen3-coder-next" {
		t.Errorf("opencode model = %q, want %q", oc.Model, "llamacoder/qwen3-coder-next")
	}
	if oc.ReviewerName != "claude" {
		t.Errorf("opencode reviewer = %q, want %q", oc.ReviewerName, "claude")
	}
	if oc.OpencodePermMode != "" {
		t.Errorf("opencode perm mode = %q, want empty zero value", oc.OpencodePermMode)
	}

	// claude and codex should remain at built-in defaults
	cl, ok := r.Get("claude")
	if !ok {
		t.Fatal("Get(claude) not found")
	}
	if cl.Model != "sonnet" {
		t.Errorf("claude model = %q, want %q (built-in default)", cl.Model, "sonnet")
	}
	cx, ok := r.Get("codex")
	if !ok {
		t.Fatal("Get(codex) not found")
	}
	if cx.Model != "gpt-6.2-sol" {
		t.Errorf("codex model = %q, want %q (built-in default)", cx.Model, "gpt-6.2-sol")
	}
}

func TestNewRegistry_OpencodeRequiresModel(t *testing.T) {
	agents := []agentcfg.Agent{
		{Name: "claude", Family: agentcfg.FamilyClaude, Model: "sonnet", Effort: "medium", ReviewerName: "codex"},
		{Name: "codex", Family: agentcfg.FamilyCodex, Model: "sonnet", Effort: "medium", ReviewerName: "claude"},
		{Name: "opencode", Family: agentcfg.FamilyOpencode, Model: "", ReviewerName: "claude"},
	}
	_, err := agentcfg.NewRegistry(agents, "")
	if err == nil {
		t.Fatal("NewRegistry with empty opencode model: expected error, got nil")
	}
	if !strings.Contains(err.Error(), "model is required") {
		t.Errorf("error %q should mention 'model is required'", err.Error())
	}
}

func TestNewRegistry_OpencodeRequiresReviewer(t *testing.T) {
	agents := []agentcfg.Agent{
		{Name: "claude", Family: agentcfg.FamilyClaude, Model: "sonnet", Effort: "medium", ReviewerName: "codex"},
		{Name: "codex", Family: agentcfg.FamilyCodex, Model: "sonnet", Effort: "medium", ReviewerName: "claude"},
		{Name: "opencode", Family: agentcfg.FamilyOpencode, Model: "llamacoder/qwen3-coder-next", ReviewerName: ""},
	}
	_, err := agentcfg.NewRegistry(agents, "")
	if err == nil {
		t.Fatal("NewRegistry with empty opencode reviewer: expected error, got nil")
	}
	if !strings.Contains(err.Error(), "reviewer is required") {
		t.Errorf("error %q should mention 'reviewer is required'", err.Error())
	}
}

func TestNewRegistry_OpencodeRejectsCodexPermMode(t *testing.T) {
	agents := []agentcfg.Agent{
		{Name: "claude", Family: agentcfg.FamilyClaude, Model: "sonnet", Effort: "medium", ReviewerName: "codex"},
		{Name: "codex", Family: agentcfg.FamilyCodex, Model: "sonnet", Effort: "medium", ReviewerName: "claude"},
		{
			Name:          "opencode",
			Family:        agentcfg.FamilyOpencode,
			Model:         "llamacoder/qwen3-coder-next",
			ReviewerName:  "claude",
			CodexPermMode: agentruntime.CodexPermissionAuto,
		},
	}
	_, err := agentcfg.NewRegistry(agents, "")
	if err == nil {
		t.Fatal("NewRegistry with CodexPermMode on opencode agent: expected error, got nil")
	}
}

func TestNewRegistry_ValidOpencodeAgent(t *testing.T) {
	agents := []agentcfg.Agent{
		{Name: "claude", Family: agentcfg.FamilyClaude, Model: "sonnet", Effort: "medium", ReviewerName: "codex"},
		{Name: "codex", Family: agentcfg.FamilyCodex, Model: "sonnet", Effort: "medium", ReviewerName: "claude"},
		{
			Name:             "opencode",
			Family:           agentcfg.FamilyOpencode,
			Model:            "llamacoder/qwen3-coder-next",
			ReviewerName:     "claude",
			OpencodePermMode: "",
		},
	}
	r, err := agentcfg.NewRegistry(agents, "")
	if err != nil {
		t.Fatalf("NewRegistry with valid opencode agent: %v", err)
	}

	oc, ok := r.Get("opencode")
	if !ok {
		t.Fatal("Get(opencode) not found")
	}
	if oc.Name != "opencode" {
		t.Errorf("Name = %q, want %q", oc.Name, "opencode")
	}
	if oc.Family != agentcfg.FamilyOpencode {
		t.Errorf("Family = %v, want FamilyOpencode", oc.Family)
	}
	if oc.Model != "llamacoder/qwen3-coder-next" {
		t.Errorf("Model = %q, want %q", oc.Model, "llamacoder/qwen3-coder-next")
	}
	if oc.ReviewerName != "claude" {
		t.Errorf("ReviewerName = %q, want %q", oc.ReviewerName, "claude")
	}
	if oc.OpencodePermMode != "" {
		t.Errorf("OpencodePermMode = %q, want empty", oc.OpencodePermMode)
	}
}

func TestMergeWithDefaults_ClaudeDirectorPartialOverride(t *testing.T) {
	// A user entry that only overrides Effort should keep opus (not fall back to
	// the generic claude default of sonnet).
	user := []agentcfg.Agent{
		{Name: "claude-director", Effort: "high"},
	}
	agents := agentcfg.MergeWithDefaults(user)
	r, err := agentcfg.NewRegistry(agents, "")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	d, ok := r.Get("claude-director")
	if !ok {
		t.Fatal("Get(claude-director) not found")
	}
	if d.Model != "opus" {
		t.Errorf("claude-director model = %q, want %q (built-in default, not overridden)", d.Model, "opus")
	}
	if d.Effort != "high" {
		t.Errorf("claude-director effort = %q, want %q (user override)", d.Effort, "high")
	}
	if d.ReviewerName != "codex" {
		t.Errorf("claude-director reviewer = %q, want %q (built-in default)", d.ReviewerName, "codex")
	}
}

func TestBuiltinDefaults_CodexDirector(t *testing.T) {
	defaults := agentcfg.BuiltinDefaults()
	if len(defaults) != 4 {
		t.Fatalf("BuiltinDefaults() returned %d agents, want 4", len(defaults))
	}
	var director *agentcfg.Agent
	for i := range defaults {
		if defaults[i].Name == "codex-director" {
			director = &defaults[i]
			break
		}
	}
	if director == nil {
		t.Fatal("BuiltinDefaults() missing codex-director entry")
	}
	if director.Family != agentcfg.FamilyCodex {
		t.Errorf("codex-director family = %v, want FamilyCodex", director.Family)
	}
	if director.Model != "gpt-6.2-sol" {
		t.Errorf("codex-director model = %q, want %q", director.Model, "gpt-6.2-sol")
	}
	if director.Effort != "medium" {
		t.Errorf("codex-director effort = %q, want %q", director.Effort, "medium")
	}
	if director.CodexPermMode != agentruntime.CodexPermissionYolo {
		t.Errorf("codex-director perm = %q, want yolo", director.CodexPermMode)
	}
	if director.ReviewerName != "claude" {
		t.Errorf("codex-director reviewer = %q, want %q", director.ReviewerName, "claude")
	}
	if director.Envs != nil {
		t.Errorf("codex-director envs = %v, want nil", director.Envs)
	}
}

func TestNewRegistry_CodexDirectorDirect(t *testing.T) {
	r, err := agentcfg.NewRegistry(agentcfg.BuiltinDefaults(), "")
	if err != nil {
		t.Fatalf("NewRegistry(BuiltinDefaults(), \"\") unexpected error: %v", err)
	}

	a, ok := r.Get("codex-director")
	if !ok {
		t.Fatal("Get(codex-director) not found")
	}
	if a.Name != "codex-director" {
		t.Errorf("Get(codex-director).Name = %q, want %q", a.Name, "codex-director")
	}
	if a.Model != "gpt-6.2-sol" {
		t.Errorf("Get(codex-director).Model = %q, want %q", a.Model, "gpt-6.2-sol")
	}
}

func TestMergeWithDefaults_CodexDirectorPartialOverride(t *testing.T) {
	// A user entry that only overrides Effort should keep the codex-director
	// default model rather than falling back to the generic codex default.
	user := []agentcfg.Agent{
		{Name: "codex-director", Effort: "high"},
	}
	agents := agentcfg.MergeWithDefaults(user)
	r, err := agentcfg.NewRegistry(agents, "")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	d, ok := r.Get("codex-director")
	if !ok {
		t.Fatal("Get(codex-director) not found")
	}
	if d.Model != "gpt-6.2-sol" {
		t.Errorf("codex-director model = %q, want %q (built-in default, not overridden)", d.Model, "gpt-6.2-sol")
	}
	if d.Effort != "high" {
		t.Errorf("codex-director effort = %q, want %q (user override)", d.Effort, "high")
	}
	if d.ReviewerName != "claude" {
		t.Errorf("codex-director reviewer = %q, want %q (built-in default)", d.ReviewerName, "claude")
	}
}

func TestMergeWithDefaults_CodexAndCodexDirectorIsolated(t *testing.T) {
	// Overriding the generic codex agent must not affect codex-director, and
	// vice versa.
	user := []agentcfg.Agent{
		{Name: "codex", Model: "gpt-override"},
		{Name: "codex-director", Effort: "high"},
	}
	agents := agentcfg.MergeWithDefaults(user)
	r, err := agentcfg.NewRegistry(agents, "")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	codex, ok := r.Get("codex")
	if !ok {
		t.Fatal("Get(codex) not found")
	}
	if codex.Model != "gpt-override" {
		t.Errorf("codex model = %q, want %q (user override)", codex.Model, "gpt-override")
	}
	if codex.Effort != "high" {
		t.Errorf("codex effort = %q, want %q (unaffected by codex-director override)", codex.Effort, "high")
	}

	director, ok := r.Get("codex-director")
	if !ok {
		t.Fatal("Get(codex-director) not found")
	}
	if director.Model != "gpt-6.2-sol" {
		t.Errorf("codex-director model = %q, want %q (unaffected by codex override)", director.Model, "gpt-6.2-sol")
	}
	if director.Effort != "high" {
		t.Errorf("codex-director effort = %q, want %q (user override)", director.Effort, "high")
	}
}
