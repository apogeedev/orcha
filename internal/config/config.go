package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"orcha/internal/agentcfg"
	"orcha/internal/agentruntime"

	"gopkg.in/yaml.v3"
)

const (
	DefaultRelativePath      = ".orcha/config.yaml"
	DefaultWebAddr           = "127.0.0.1:8090"
	DefaultLLMBaseURL        = "http://localhost:8083"
	DefaultLLMModel          = "gemma-4-12b-qat"
	DefaultLLMHFRepo         = "unsloth/gemma-4-12B-it-qat-GGUF"
	DefaultLLMModelFile      = "gemma-4-12B-it-qat-UD-Q4_K_XL.gguf"
	DefaultLLMDraftModelFile = "mtp-gemma-4-12B-it.gguf"
	DefaultLLMSpecDraftNMax  = 2
	DefaultLLMCtxSize        = 131072
	DefaultLLMMinRAMGB       = 10
	DefaultLLMServerBinary   = "llama-server"
	DefaultFallbackThreshold = 90
)

// Config is the root daemon configuration loaded from .orcha/config.yaml.
type Config struct {
	Path         string
	Project      Project
	Dispatch     Dispatch
	Workspace    Workspace
	LLM          LLM
	AskUserEmail bool               // when true, dashboard prompts for user email to stamp on director-created cards
	Agents       []agentcfg.Agent   // raw user-listed agents, before merge
	DefaultAgent string             // raw default_agent value
	Registry     *agentcfg.Registry // built after parsing
	// FallbackThreshold is the usage percentage (0-100) at or above which an
	// agent with a fallback is replaced by it for newly launched workers.
	FallbackThreshold int
}

type Project struct {
	Name string
}

type Dispatch struct {
	MaxActive              int
	PollInterval           time.Duration
	ReadyTimeout           time.Duration
	ReadyPollInterval      time.Duration
	StatusPollInterval     time.Duration
	IdleReapThreshold      time.Duration
	WatchdogBackoff        time.Duration
	LLMHealthcheckInterval time.Duration
	IssueLabels            []string
}

// Workspace locates the bdd workspace database the daemon opens at startup.
type Workspace struct {
	// Path is the directory containing .bdd/bdd.sqlite. Empty means the
	// project root (the directory holding .orcha/).
	Path string
}

type LLM struct {
	BaseURL        string
	Model          string
	ManageServer   bool
	ModelsDir      string
	HFRepo         string
	ModelFile      string
	DraftModelFile string
	CtxSize        int
	MinRAMGB       int
	ServerBinary   string
	ServerArgs     []string
}

// Load reads the daemon config from projectDir/.orcha/config.yaml.
func Load(projectDir string) (Config, error) {
	projectDir = strings.TrimSpace(projectDir)
	if projectDir == "" {
		return Config{}, fmt.Errorf("config: project dir is required")
	}

	return LoadFile(filepath.Join(projectDir, DefaultRelativePath))
}

// LoadFile reads and parses a specific config file path.
func LoadFile(path string) (Config, error) {
	if strings.TrimSpace(path) == "" {
		return Config{}, fmt.Errorf("config: path is required")
	}

	absPath, err := filepath.Abs(path)
	if err != nil {
		return Config{}, fmt.Errorf("config: resolve path: %w", err)
	}

	data, err := os.ReadFile(absPath)
	if err != nil {
		return Config{}, fmt.Errorf("config: read %s: %w", absPath, err)
	}

	cfg := Config{
		Path:              absPath,
		FallbackThreshold: DefaultFallbackThreshold,
		LLM: LLM{
			BaseURL:        DefaultLLMBaseURL,
			Model:          DefaultLLMModel,
			ManageServer:   true,
			HFRepo:         DefaultLLMHFRepo,
			ModelFile:      DefaultLLMModelFile,
			DraftModelFile: DefaultLLMDraftModelFile,
			CtxSize:        DefaultLLMCtxSize,
			MinRAMGB:       DefaultLLMMinRAMGB,
			ServerBinary:   DefaultLLMServerBinary,
		},
		Dispatch: Dispatch{
			LLMHealthcheckInterval: 60 * time.Second,
		},
	}

	doc, err := parseDoc(data)
	if err != nil {
		return Config{}, err
	}

	cfg.Agents = doc.agents
	cfg.DefaultAgent = doc.defaultAgent
	if doc.fallbackThreshold != nil {
		cfg.FallbackThreshold = *doc.fallbackThreshold
	}

	for _, e := range doc.entries {
		key := canonicalKey(e.key)
		if e.isList && key != "dispatch.issue-labels" && key != "llm.server-args" {
			return Config{}, fmt.Errorf("config: %s must be a scalar or mapping", e.key)
		}
		switch key {
		case "project.name":
			cfg.Project.Name = e.value
		case "project.conventions-id":
			return Config{}, fmt.Errorf("config: 'project.conventions-id' is no longer supported; conventions now live in the 'conventions/main' bdd rune (run `orcha setup` to create it)")
		case "dispatch.max-active":
			cfg.Dispatch.MaxActive, err = parseInt(e.key, e.value)
		case "dispatch.poll-interval":
			cfg.Dispatch.PollInterval, err = parseDuration(e.key, e.value)
		case "dispatch.ready-timeout":
			cfg.Dispatch.ReadyTimeout, err = parseDuration(e.key, e.value)
		case "dispatch.ready-poll-interval":
			cfg.Dispatch.ReadyPollInterval, err = parseDuration(e.key, e.value)
		case "dispatch.status-poll-interval":
			cfg.Dispatch.StatusPollInterval, err = parseDuration(e.key, e.value)
		case "dispatch.idle-reap-threshold":
			cfg.Dispatch.IdleReapThreshold, err = parseDuration(e.key, e.value)
		case "dispatch.watchdog-backoff":
			cfg.Dispatch.WatchdogBackoff, err = parseDuration(e.key, e.value)
		case "dispatch.llm-healthcheck-interval":
			cfg.Dispatch.LLMHealthcheckInterval, err = parseNonNegDuration(e.key, e.value)
		case "dispatch.issue-labels":
			if e.isList {
				cfg.Dispatch.IssueLabels = cleanStringList(e.values)
			} else {
				cfg.Dispatch.IssueLabels = parseStringList(e.value)
			}
		case "workspace.path":
			cfg.Workspace.Path = e.value
		case "bd.path":
			return Config{}, fmt.Errorf("config: 'bd.path' is no longer supported; the daemon uses the bdd Go library directly (set 'workspace.path' if the .bdd workspace is not at the project root)")
		case "llm.base-url":
			cfg.LLM.BaseURL = e.value
		case "llm.model":
			cfg.LLM.Model = e.value
		case "llm.manage-server":
			cfg.LLM.ManageServer, err = parseBool(e.key, e.value)
		case "llm.models-dir":
			cfg.LLM.ModelsDir = e.value
		case "llm.hf-repo":
			cfg.LLM.HFRepo = e.value
		case "llm.model-file":
			cfg.LLM.ModelFile = e.value
		case "llm.draft-model-file":
			cfg.LLM.DraftModelFile = e.value
		case "llm.ctx-size":
			cfg.LLM.CtxSize, err = parseInt(e.key, e.value)
		case "llm.min-ram-gb":
			cfg.LLM.MinRAMGB, err = parseInt(e.key, e.value)
		case "llm.server-binary":
			cfg.LLM.ServerBinary = e.value
		case "llm.server-args":
			if e.isList {
				cfg.LLM.ServerArgs = cleanStringList(e.values)
			} else {
				cfg.LLM.ServerArgs = parseStringList(e.value)
			}
		case "dolt.connection":
			return Config{}, fmt.Errorf("config: 'dolt.connection' is no longer supported; the daemon reads the bdd sqlite workspace directly (set 'workspace.path' if it is not at the project root)")
		case "ask-user-email":
			cfg.AskUserEmail, err = parseBool(e.key, e.value)
		default:
			return Config{}, fmt.Errorf("config: unknown key %q", e.key)
		}
		if err != nil {
			return Config{}, err
		}
	}

	if cfg.Project.Name == "" {
		cfg.Project.Name = inferProjectName(absPath)
	}

	defaultName := strings.TrimSpace(cfg.DefaultAgent)
	if defaultName == "" {
		defaultName = "claude"
	}
	registry, err := agentcfg.NewRegistry(agentcfg.MergeWithDefaults(cfg.Agents), defaultName)
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	cfg.Registry = registry

	return cfg, nil
}

type entry struct {
	key    string
	value  string
	values []string
	isList bool
}

type docResult struct {
	entries      []entry
	agents       []agentcfg.Agent
	defaultAgent string

	fallbackThreshold *int // nil when unset
}

// parseDoc parses raw YAML, intercepts top-level special keys (agents, default_agent,
// fallback_threshold),
// rejects the old runtimes: key, and returns flat entries for all remaining keys.
func parseDoc(raw []byte) (docResult, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return docResult{}, fmt.Errorf("config: parse yaml: %w", err)
	}
	if len(doc.Content) == 0 {
		return docResult{}, nil
	}

	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return docResult{}, fmt.Errorf("config: root must be a mapping")
	}

	var result docResult
	filtered := &yaml.Node{Kind: yaml.MappingNode}

	for i := 0; i < len(root.Content); i += 2 {
		keyNode := root.Content[i]
		valueNode := root.Content[i+1]
		if keyNode.Kind != yaml.ScalarNode {
			return docResult{}, fmt.Errorf("config: line %d: keys must be scalars", keyNode.Line)
		}
		key := canonicalKey(keyNode.Value)
		switch key {
		case "runtimes":
			return docResult{}, fmt.Errorf("config: 'runtimes:' is no longer supported; see docs/config.md for the new 'agents:' schema")
		case "agents":
			agents, err := parseAgentsList(valueNode)
			if err != nil {
				return docResult{}, err
			}
			result.agents = agents
		case "fallback-threshold":
			// Handled here because validation needs the YAML node type.
			threshold, err := parseFallbackThreshold(valueNode)
			if err != nil {
				return docResult{}, err
			}
			result.fallbackThreshold = &threshold
		case "default-agent":
			if valueNode.Kind != yaml.ScalarNode {
				return docResult{}, fmt.Errorf("config: default_agent must be a scalar")
			}
			result.defaultAgent = strings.TrimSpace(valueNode.Value)
		default:
			filtered.Content = append(filtered.Content, keyNode, valueNode)
		}
	}

	result.entries = make([]entry, 0, len(filtered.Content)/2)
	if err := flattenEntries(filtered, nil, &result.entries); err != nil {
		return docResult{}, err
	}
	return result, nil
}

// parseFallbackThreshold accepts a bare integer (90) or a percent string
// ("90%") in the range 0-100.
func parseFallbackThreshold(node *yaml.Node) (int, error) {
	invalid := fmt.Errorf("config: line %d: fallback_threshold must be an integer from 0 to 100, optionally as a percent string such as \"90%%\"", node.Line)
	if node.Kind != yaml.ScalarNode {
		return 0, invalid
	}
	var n int
	var err error
	switch node.Tag {
	case "!!int":
		// Decode so YAML notations such as 0x4b or 0100 keep their YAML value.
		err = node.Decode(&n)
	case "!!str":
		trimmed, ok := strings.CutSuffix(strings.TrimSpace(node.Value), "%")
		if !ok {
			return 0, invalid
		}
		n, err = strconv.Atoi(trimmed)
	default:
		return 0, invalid
	}
	if err != nil || n < 0 || n > 100 {
		return 0, invalid
	}
	return n, nil
}

func parseAgentsList(node *yaml.Node) ([]agentcfg.Agent, error) {
	if node.Kind == yaml.ScalarNode && node.Tag == "!!null" {
		return nil, nil
	}
	if node.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("config: agents must be a sequence")
	}
	agents := make([]agentcfg.Agent, 0, len(node.Content))
	seen := make(map[string]bool, len(node.Content))
	for _, elem := range node.Content {
		agent, err := parseAgentMapping(elem)
		if err != nil {
			return nil, err
		}
		if seen[agent.Name] {
			return nil, fmt.Errorf("config: duplicate agent name %q", agent.Name)
		}
		seen[agent.Name] = true
		agents = append(agents, agent)
	}
	return agents, nil
}

func parseAgentMapping(node *yaml.Node) (agentcfg.Agent, error) {
	if node.Kind != yaml.MappingNode {
		return agentcfg.Agent{}, fmt.Errorf("config: agents: each element must be a mapping (line %d)", node.Line)
	}
	var a agentcfg.Agent
	var permMode string
	var hasPermMode bool

	for i := 0; i < len(node.Content); i += 2 {
		keyNode := node.Content[i]
		valueNode := node.Content[i+1]
		if keyNode.Kind != yaml.ScalarNode {
			return agentcfg.Agent{}, fmt.Errorf("config: agents: keys must be scalars (line %d)", keyNode.Line)
		}
		key := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(keyNode.Value, "_", "-")))
		switch key {
		case "name":
			if valueNode.Kind != yaml.ScalarNode {
				return agentcfg.Agent{}, fmt.Errorf("config: agents.name must be a scalar")
			}
			a.Name = strings.TrimSpace(valueNode.Value)
		case "model":
			if valueNode.Kind != yaml.ScalarNode {
				return agentcfg.Agent{}, fmt.Errorf("config: agents.model must be a scalar")
			}
			a.Model = strings.TrimSpace(valueNode.Value)
		case "effort":
			if valueNode.Kind != yaml.ScalarNode {
				return agentcfg.Agent{}, fmt.Errorf("config: agents.effort must be a scalar")
			}
			a.Effort = strings.TrimSpace(valueNode.Value)
		case "permission-mode":
			if valueNode.Kind != yaml.ScalarNode {
				return agentcfg.Agent{}, fmt.Errorf("config: agents.permission_mode must be a scalar")
			}
			permMode = strings.TrimSpace(valueNode.Value)
			hasPermMode = true
		case "reviewer":
			if valueNode.Kind != yaml.ScalarNode {
				return agentcfg.Agent{}, fmt.Errorf("config: agents.reviewer must be a scalar")
			}
			a.ReviewerName = strings.TrimSpace(valueNode.Value)
		case "fallback":
			if valueNode.Kind != yaml.ScalarNode {
				return agentcfg.Agent{}, fmt.Errorf("config: agents.fallback must be a scalar")
			}
			a.FallbackName = strings.TrimSpace(valueNode.Value)
		case "envs":
			envs, err := parseEnvMap(valueNode)
			if err != nil {
				return agentcfg.Agent{}, err
			}
			a.Envs = envs
		default:
			return agentcfg.Agent{}, fmt.Errorf("config: agents: unknown key %q", keyNode.Value)
		}
	}

	if a.Name == "" {
		return agentcfg.Agent{}, fmt.Errorf("config: agents: entry missing required 'name' field")
	}

	family, err := agentcfg.ParseFamily(a.Name)
	if err != nil {
		return agentcfg.Agent{}, fmt.Errorf("config: agents: %w", err)
	}
	a.Name = strings.ToLower(a.Name)
	a.Family = family

	if hasPermMode {
		switch family {
		case agentcfg.FamilyClaude:
			switch permMode {
			case "", "yolo":
				a.ClaudePermMode = agentruntime.ClaudePermissionYolo
			case "auto":
				a.ClaudePermMode = agentruntime.ClaudePermissionAuto
			default:
				return agentcfg.Agent{}, fmt.Errorf("config: agent %q: permission_mode %q is not valid for claude-family (use \"yolo\" or \"auto\")", a.Name, permMode)
			}
		case agentcfg.FamilyCodex:
			switch permMode {
			case "", "yolo":
				a.CodexPermMode = agentruntime.CodexPermissionYolo
			case "auto":
				a.CodexPermMode = agentruntime.CodexPermissionAuto
			default:
				return agentcfg.Agent{}, fmt.Errorf("config: agent %q: permission_mode %q is not valid for codex-family (use \"yolo\" or \"auto\")", a.Name, permMode)
			}
		case agentcfg.FamilyOpencode:
			switch permMode {
			case "yolo", "":
				a.OpencodePermMode = agentruntime.OpencodePermissionYolo
			default:
				return agentcfg.Agent{}, fmt.Errorf("config: agent %q: permission_mode %q is not valid for opencode-family (use \"yolo\")", a.Name, permMode)
			}
		}
	}

	return a, nil
}

func parseEnvMap(node *yaml.Node) (map[string]string, error) {
	if node.Kind == yaml.ScalarNode && node.Tag == "!!null" {
		return nil, nil
	}
	if node.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("config: agents.envs must be a mapping")
	}
	envs := make(map[string]string, len(node.Content)/2)
	for i := 0; i < len(node.Content); i += 2 {
		k := node.Content[i]
		v := node.Content[i+1]
		if k.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("config: agents.envs: keys must be scalars (line %d)", k.Line)
		}
		if v.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("config: agents.envs: values must be scalars (line %d)", v.Line)
		}
		envs[k.Value] = v.Value
	}
	return envs, nil
}

func flattenEntries(node *yaml.Node, prefix []string, entries *[]entry) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("config: %s must be a mapping", strings.Join(prefix, "."))
	}

	for i := 0; i < len(node.Content); i += 2 {
		keyNode := node.Content[i]
		valueNode := node.Content[i+1]
		if keyNode.Kind != yaml.ScalarNode {
			return fmt.Errorf("config: line %d: keys must be scalars", keyNode.Line)
		}

		key := strings.TrimSpace(keyNode.Value)
		if key == "" {
			return fmt.Errorf("config: line %d: key is required", keyNode.Line)
		}

		path := append(append([]string(nil), prefix...), key)
		switch valueNode.Kind {
		case yaml.MappingNode:
			if err := flattenEntries(valueNode, path, entries); err != nil {
				return err
			}
		case yaml.ScalarNode:
			if valueNode.Tag == "!!null" {
				continue
			}
			*entries = append(*entries, entry{
				key:   strings.Join(path, "."),
				value: valueNode.Value,
			})
		case yaml.SequenceNode:
			parts := make([]string, 0, len(valueNode.Content))
			for _, child := range valueNode.Content {
				if child.Kind != yaml.ScalarNode {
					return fmt.Errorf("config: %s: sequence elements must be scalars (line %d)", strings.Join(path, "."), child.Line)
				}
				parts = append(parts, child.Value)
			}
			*entries = append(*entries, entry{
				key:    strings.Join(path, "."),
				values: parts,
				isList: true,
			})
		default:
			return fmt.Errorf("config: %s must be a scalar or mapping", strings.Join(path, "."))
		}
	}

	return nil
}

func canonicalKey(key string) string {
	key = strings.ToLower(strings.TrimSpace(key))
	key = strings.ReplaceAll(key, "_", "-")

	switch key {
	case "project-name":
		return "project.name"
	case "conventions-id":
		return "project.conventions-id"
	case "concurrency-cap":
		return "dispatch.max-active"
	case "llama-url":
		return "llm.base-url"
	case "llama-model":
		return "llm.model"
	case "bd-path":
		return "bd.path"
	case "dolt-connection", "dolt-dsn":
		return "dolt.connection"
	}

	parts := strings.Split(key, ".")
	for i := range parts {
		parts[i] = strings.ReplaceAll(parts[i], "_", "-")
	}
	key = strings.Join(parts, ".")

	switch key {
	case "project.conventions":
		return "project.conventions-id"
	case "dispatch.concurrency-cap":
		return "dispatch.max-active"
	case "llama.url":
		return "llm.base-url"
	case "llama.model":
		return "llm.model"
	case "dolt.dsn":
		return "dolt.connection"
	}

	return key
}

func parseInt(key, value string) (int, error) {
	n, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("config: %s must be an integer: %w", key, err)
	}
	return n, nil
}

func parseBool(key, value string) (bool, error) {
	b, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("config: %s must be a boolean: %w", key, err)
	}
	return b, nil
}

func parseStringList(value string) []string {
	return cleanStringList(strings.Split(value, ","))
}

func cleanStringList(in []string) []string {
	out := make([]string, 0, len(in))
	for _, piece := range in {
		piece = strings.TrimSpace(piece)
		if piece == "" {
			continue
		}
		out = append(out, piece)
	}
	return out
}

func parseDuration(key, value string) (time.Duration, error) {
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("config: %s must be a duration: %w", key, err)
	}
	return d, nil
}

func parseNonNegDuration(key, value string) (time.Duration, error) {
	d, err := parseDuration(key, value)
	if err != nil {
		return 0, err
	}
	if d < 0 {
		return 0, fmt.Errorf("config: %s must be >= 0", key)
	}
	return d, nil
}

func inferProjectName(configPath string) string {
	dir := filepath.Dir(configPath)
	if filepath.Base(dir) == ".orcha" {
		return filepath.Base(filepath.Dir(dir))
	}
	return filepath.Base(dir)
}
