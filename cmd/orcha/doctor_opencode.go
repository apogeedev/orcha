package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"orcha/internal/agentcfg"
	"orcha/internal/config"
)

// checkOpenCode validates only explicitly configured OpenCode agents. Unlike
// Claude and Codex, OpenCode has no implicit agent, so a project which does
// not opt into it must not need its CLI installed.
func checkOpenCode(projectDir string) Result {
	cfg, err := config.Load(projectDir)
	if err != nil {
		return Result{Level: levelWarn, Message: "could not load agent configuration: " + err.Error()}
	}

	groups := make(map[string]*openCodeEnvironment)
	for _, agent := range cfg.Agents {
		if agent.Family != agentcfg.FamilyOpencode {
			continue
		}
		env := effectiveEnvironment(agent.Envs)
		key := environmentKey(env)
		group := groups[key]
		if group == nil {
			group = &openCodeEnvironment{env: env, providers: make(map[string][]string)}
			groups[key] = group
		}
		provider := openCodeProvider(agent.Model)
		group.providers[provider] = append(group.providers[provider], agent.Model)
		if agent.Effort != "" {
			group.needsVariant = true
		}
	}
	if len(groups) == 0 {
		return Result{Level: levelOK, Message: "not configured"}
	}

	level := levelOK
	var messages []string
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		group := groups[key]
		result := checkOpenCodeEnvironment(group)
		if result.Level > level {
			level = result.Level
		}
		messages = append(messages, result.Message)
	}
	return Result{Level: level, Message: strings.Join(messages, "; ")}
}

type openCodeEnvironment struct {
	env          []string
	providers    map[string][]string
	needsVariant bool
}

func checkOpenCodeEnvironment(group *openCodeEnvironment) Result {
	path := envValue(group.env, "PATH")
	binary, err := findExecutable("opencode", path)
	if err != nil {
		return Result{Level: levelFail, Message: "opencode was not found on the configured PATH; install it with 'npm install -g opencode-ai'"}
	}
	if _, err := runOpenCode(binary, group.env, "--version"); err != nil {
		return Result{Level: levelFail, Message: "'opencode --version' failed; reinstall OpenCode and verify it can run"}
	}

	help, err := runOpenCode(binary, group.env, "run", "--help")
	if err != nil {
		return Result{Level: levelFail, Message: "could not inspect 'opencode run --help'; upgrade OpenCode to a version supporting interactive runs"}
	}
	required := []string{"--interactive", "--auto", "--model", "--title"}
	if group.needsVariant {
		required = append(required, "--variant")
	}
	for _, flag := range required {
		if !openCodeOptionAdvertised(help, flag) {
			return Result{Level: levelFail, Message: fmt.Sprintf("'opencode run' does not advertise %s; upgrade OpenCode to a version supporting orcha workers", flag)}
		}
	}

	dbOutput, err := runOpenCode(binary, group.env, "db", "path")
	if err != nil {
		return Result{Level: levelFail, Message: "'opencode db path' failed; run 'opencode' once to initialize its database"}
	}
	level := levelOK
	var messages []string
	dbPath := strings.TrimSpace(dbOutput)
	if dbPath == "" {
		level = levelFail
		messages = append(messages, "'opencode db path' returned no path; run 'opencode' once to initialize its database")
	} else if err := usableOpenCodeDB(dbPath); err != nil {
		if os.IsNotExist(err) {
			level = levelWarn
			messages = append(messages, "OpenCode database has not been created yet; run 'opencode' once to initialize it")
		} else {
			level = levelFail
			messages = append(messages, "OpenCode database is not readable; fix its ownership or permissions, then run 'opencode db path'")
		}
	}

	models, modelsErr := runOpenCode(binary, group.env, "models")
	if modelsErr != nil {
		level = maxCheckLevel(level, levelWarn)
		messages = append(messages, "could not list OpenCode models; run 'opencode models' and verify configured provider/model entries")
	}
	providers := make([]string, 0, len(group.providers))
	for provider := range group.providers {
		providers = append(providers, provider)
	}
	sort.Strings(providers)
	for _, provider := range providers {
		if modelsErr == nil {
			advertisedModels := openCodeModels(models)
			for _, model := range uniqueStrings(group.providers[provider]) {
				if !advertisedModels[model] {
					level = levelFail
					messages = append(messages, fmt.Sprintf("configured OpenCode model %q is absent from 'opencode models'; configure it or choose an advertised model", model))
				}
			}
		}
		if !openCodeAuthPlausible(binary, group.env, provider) {
			level = maxCheckLevel(level, levelWarn)
			messages = append(messages, fmt.Sprintf("could not confirm credentials for OpenCode provider %q; run 'opencode auth list' or configure that provider's credentials", provider))
		}
	}
	if len(messages) == 0 {
		return Result{Level: levelOK, Message: "OpenCode CLI, database, models, and credentials are ready"}
	}
	return Result{Level: level, Message: strings.Join(messages, "; ")}
}

var ansiEscapeRE = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)

// openCodeOptionAdvertised recognizes an option as its own help token. A
// substring check would incorrectly accept options such as --automatic for
// --auto or --model-file for --model.
func openCodeOptionAdvertised(help, option string) bool {
	for _, field := range strings.Fields(ansiEscapeRE.ReplaceAllString(help, "")) {
		field = strings.Trim(field, ",;:()[]{}")
		if field == option || strings.HasPrefix(field, option+"=") {
			return true
		}
	}
	return false
}

// openCodeModels accepts one model identifier per output line. ANSI styling
// and surrounding whitespace are presentation details, but a prefix or other
// partial identifier is not an advertised model.
func openCodeModels(output string) map[string]bool {
	models := make(map[string]bool)
	for _, line := range strings.Split(ansiEscapeRE.ReplaceAllString(output, ""), "\n") {
		if model := strings.TrimSpace(line); model != "" {
			models[model] = true
		}
	}
	return models
}

func maxCheckLevel(a, b checkLevel) checkLevel {
	if b > a {
		return b
	}
	return a
}

func effectiveEnvironment(overrides map[string]string) []string {
	values := make(map[string]string)
	for _, item := range os.Environ() {
		key, value, _ := strings.Cut(item, "=")
		values[key] = value
	}
	for key, value := range overrides {
		values[key] = value
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	env := make([]string, 0, len(keys))
	for _, key := range keys {
		env = append(env, key+"="+values[key])
	}
	return env
}

func environmentKey(env []string) string { return strings.Join(env, "\x00") }

func envValue(env []string, key string) string {
	prefix := key + "="
	for _, item := range env {
		if strings.HasPrefix(item, prefix) {
			return strings.TrimPrefix(item, prefix)
		}
	}
	return ""
}

func findExecutable(name, path string) (string, error) {
	for _, dir := range filepath.SplitList(path) {
		candidate := filepath.Join(dir, name)
		info, err := os.Stat(candidate)
		if err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", exec.ErrNotFound
}

func runOpenCode(binary string, env []string, args ...string) (string, error) {
	cmd := exec.Command(binary, args...) //nolint:gosec // binary is discovered from configured PATH
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func usableOpenCodeDB(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o444 == 0 {
		return fmt.Errorf("not a readable regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return f.Close()
}

func openCodeProvider(model string) string {
	provider, _, ok := strings.Cut(model, "/")
	if !ok || provider == "" {
		return model
	}
	return provider
}

func openCodeAuthPlausible(binary string, env []string, provider string) bool {
	if output, err := runOpenCode(binary, env, "auth", "list"); err == nil && strings.Contains(strings.ToLower(output), strings.ToLower(provider)) {
		return true
	}
	provider = strings.ToUpper(strings.NewReplacer("-", "_", ".", "_", "/", "_").Replace(provider))
	for _, item := range env {
		key, value, _ := strings.Cut(item, "=")
		upper := strings.ToUpper(key)
		if value != "" && strings.Contains(upper, provider) && (strings.Contains(upper, "KEY") || strings.Contains(upper, "TOKEN") || strings.Contains(upper, "API")) {
			return true
		}
	}
	return false
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]bool, len(values))
	var result []string
	for _, value := range values {
		if !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	return result
}
