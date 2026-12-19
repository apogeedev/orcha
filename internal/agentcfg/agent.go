package agentcfg

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"orcha/internal/agentruntime"
)

// Family identifies which CLI binary an agent uses.
type Family int

const (
	FamilyClaude Family = iota
	FamilyCodex
	FamilyOpencode
)

// Agent holds the configuration for a single named agent.
type Agent struct {
	Name             string
	Family           Family
	Model            string
	Effort           string
	ClaudePermMode   agentruntime.ClaudePermissionMode   // valid only when Family==FamilyClaude
	CodexPermMode    agentruntime.CodexPermissionMode    // valid only when Family==FamilyCodex
	OpencodePermMode agentruntime.OpencodePermissionMode // valid only when Family==FamilyOpencode
	ReviewerName     string
	FallbackName     string // empty means the agent never falls back; no default
	Envs             map[string]string
}

// Registry indexes agents by name and holds the default agent.
type Registry struct {
	byName       map[string]*Agent
	defaultAgent *Agent
	ordered      []*Agent
}

var nameRegex = regexp.MustCompile(`^(claude|codex|opencode)[a-z0-9-]*$`)

// ParseFamily returns the family implied by the name prefix.
func ParseFamily(name string) (Family, error) {
	if !nameRegex.MatchString(name) {
		return 0, fmt.Errorf("agent name %q does not match ^(claude|codex|opencode)[a-z0-9-]*$", name)
	}
	if strings.HasPrefix(name, "claude") {
		return FamilyClaude, nil
	}
	if strings.HasPrefix(name, "opencode") {
		return FamilyOpencode, nil
	}
	return FamilyCodex, nil
}

// BuiltinDefaults returns the implicit claude, codex, claude-director, and
// codex-director agents.
func BuiltinDefaults() []Agent {
	return []Agent{
		{
			Name:           "claude",
			Family:         FamilyClaude,
			Model:          "sonnet",
			Effort:         "medium",
			ClaudePermMode: agentruntime.ClaudePermissionYolo,
			ReviewerName:   "codex",
		},
		{
			Name:          "codex",
			Family:        FamilyCodex,
			Model:         "gpt-6.2-sol",
			Effort:        "high",
			CodexPermMode: agentruntime.CodexPermissionYolo,
			ReviewerName:  "claude",
		},
		{
			Name:           "claude-director",
			Family:         FamilyClaude,
			Model:          "opus",
			Effort:         "medium",
			ClaudePermMode: agentruntime.ClaudePermissionYolo,
			ReviewerName:   "codex",
		},
		{
			Name:          "codex-director",
			Family:        FamilyCodex,
			Model:         "gpt-6.2-sol",
			Effort:        "medium",
			CodexPermMode: agentruntime.CodexPermissionYolo,
			ReviewerName:  "claude",
		},
	}
}

// MergeWithDefaults overlays user agents onto built-ins by name. Named built-ins
// (claude, codex, claude-director, codex-director) are used as the base for
// same-named user overrides. Other same-family agents fall back to the generic
// family default.
// Opencode-family agents have no built-in default and are built from user input.
func MergeWithDefaults(user []Agent) []Agent {
	defaults := BuiltinDefaults()
	claudeDefault := defaults[0]
	codexDefault := defaults[1]
	directorDefault := defaults[2]
	codexDirectorDefault := defaults[3]

	byName := map[string]Agent{
		"claude":          claudeDefault,
		"codex":           codexDefault,
		"claude-director": directorDefault,
		"codex-director":  codexDirectorDefault,
	}

	for _, u := range user {
		lower := strings.ToLower(u.Name)
		fam, err := ParseFamily(lower)
		if err != nil {
			// invalid names are passed through; NewRegistry will reject them
			u.Name = lower
			byName[lower] = u
			continue
		}

		if fam == FamilyOpencode {
			merged := Agent{
				Name:             lower,
				Family:           FamilyOpencode,
				Model:            u.Model,
				Effort:           u.Effort,
				ReviewerName:     strings.ToLower(strings.TrimSpace(u.ReviewerName)),
				FallbackName:     strings.ToLower(strings.TrimSpace(u.FallbackName)),
				OpencodePermMode: u.OpencodePermMode,
				Envs:             u.Envs,
			}
			byName[lower] = merged
			continue
		}

		// Use the existing named built-in as base (e.g. claude-director inherits
		// opus/medium), falling back to the generic family default for new names.
		var base Agent
		if existing, ok := byName[lower]; ok {
			base = existing
		} else if fam == FamilyClaude {
			base = claudeDefault
		} else {
			base = codexDefault
		}

		merged := base
		merged.Name = lower
		merged.Family = fam
		merged.Envs = base.Envs
		// fallback is never inherited from the base agent.
		merged.FallbackName = strings.ToLower(strings.TrimSpace(u.FallbackName))

		if u.Model != "" {
			merged.Model = u.Model
		}
		if u.Effort != "" {
			merged.Effort = u.Effort
		}
		if u.ReviewerName != "" {
			merged.ReviewerName = strings.ToLower(u.ReviewerName)
		}
		// Both perm-mode zero values equal the family default, so a non-zero
		// value unambiguously means the user overrode it.
		if fam == FamilyClaude && u.ClaudePermMode != agentruntime.ClaudePermissionYolo {
			merged.ClaudePermMode = u.ClaudePermMode
		}
		if fam == FamilyCodex && u.CodexPermMode != agentruntime.CodexPermissionYolo {
			merged.CodexPermMode = u.CodexPermMode
		}
		if u.Envs != nil {
			merged.Envs = u.Envs
		}

		byName[lower] = merged
	}

	out := make([]Agent, 0, len(byName))
	for _, a := range byName {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// NewRegistry validates and indexes agents. defaultName empty falls back to "claude".
func NewRegistry(agents []Agent, defaultName string) (*Registry, error) {
	byName := make(map[string]*Agent, len(agents))

	for i := range agents {
		a := &agents[i]
		lower := strings.ToLower(a.Name)
		if !nameRegex.MatchString(lower) {
			return nil, fmt.Errorf("agent name %q does not match ^(claude|codex|opencode)[a-z0-9-]*$", a.Name)
		}
		if _, dup := byName[lower]; dup {
			return nil, fmt.Errorf("duplicate agent name %q", lower)
		}
		// cross-family perm mode checks
		if a.Family != FamilyClaude && a.ClaudePermMode != agentruntime.ClaudePermissionYolo {
			return nil, fmt.Errorf("agent %q has claude permission_mode set", a.Name)
		}
		if a.Family != FamilyCodex && a.CodexPermMode != agentruntime.CodexPermissionYolo {
			return nil, fmt.Errorf("agent %q has codex permission_mode set", a.Name)
		}
		// opencode-family required fields
		if a.Family == FamilyOpencode {
			if strings.TrimSpace(a.Model) == "" {
				return nil, fmt.Errorf("agent %q is opencode-family but model is required", a.Name)
			}
			if strings.TrimSpace(a.ReviewerName) == "" {
				return nil, fmt.Errorf("agent %q is opencode-family but reviewer is required", a.Name)
			}
		}
		byName[lower] = a
	}

	// validate reviewer references
	for _, a := range byName {
		rev := strings.ToLower(a.ReviewerName)
		if rev != "" {
			if _, ok := byName[rev]; !ok {
				return nil, fmt.Errorf("agent %q references undefined reviewer %q", a.Name, a.ReviewerName)
			}
		}
	}

	if err := validateFallbacks(byName); err != nil {
		return nil, err
	}

	// resolve default
	defName := strings.ToLower(strings.TrimSpace(defaultName))
	if defName == "" {
		defName = "claude"
	}
	defAgent, ok := byName[defName]
	if !ok {
		return nil, fmt.Errorf("default agent %q is not defined", defaultName)
	}

	ordered := make([]*Agent, 0, len(byName))
	for _, a := range byName {
		ordered = append(ordered, a)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Name < ordered[j].Name })

	return &Registry{
		byName:       byName,
		defaultAgent: defAgent,
		ordered:      ordered,
	}, nil
}

// validateFallbacks checks that every fallback names a defined agent and that
// no fallback chain loops. Agents are visited in name order so errors are stable.
func validateFallbacks(byName map[string]*Agent) error {
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		a := byName[name]
		if a.FallbackName == "" {
			continue
		}
		if _, ok := byName[strings.ToLower(a.FallbackName)]; !ok {
			return fmt.Errorf("agent %q references undefined fallback %q", a.Name, a.FallbackName)
		}
	}

	// Each agent has at most one fallback, so a chain is a linked list and any
	// revisit is a cycle.
	for _, start := range names {
		visited := make(map[string]int) // name -> position in path
		var path []string
		for name := start; name != ""; name = strings.ToLower(byName[name].FallbackName) {
			if i, seen := visited[name]; seen {
				cycle := append(path[i:], name)
				return fmt.Errorf("fallback cycle: %s", strings.Join(cycle, " -> "))
			}
			visited[name] = len(path)
			path = append(path, name)
		}
	}
	return nil
}

// Get performs a case-insensitive lookup by name.
func (r *Registry) Get(name string) (*Agent, bool) {
	a, ok := r.byName[strings.ToLower(name)]
	return a, ok
}

// Default returns the default agent.
func (r *Registry) Default() *Agent {
	return r.defaultAgent
}

// All returns all agents in stable alphabetical order.
func (r *Registry) All() []*Agent {
	return r.ordered
}
