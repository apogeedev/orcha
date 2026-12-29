package main

import (
	"encoding/json"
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

// minOpenCodeVersion is the oldest OpenCode release whose CLI, API and database
// orcha workers use.
const minOpenCodeVersion = "2.0.0"

const openCodeUpgradeHint = "upgrade to OpenCode 2.x (https://v2.opencode.ai/migrate-v1)"

// openCodeServiceAdvice says why the shared service should be off and how to
// turn it off. Orcha never changes the setting itself.
const openCodeServiceAdvice = "orcha gives each worker a private server, but whenever the shared service starts it resumes sessions that were mid-turn in the common database, " +
	"which can include a worker's, so two agents could edit one worktree; run 'opencode service set disabled true' " +
	"(your own 'opencode' then uses private servers too, and device pairing is unavailable)"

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
	env       []string
	providers map[string][]string
}

func checkOpenCodeEnvironment(group *openCodeEnvironment) Result {
	path := envValue(group.env, "PATH")
	binary, err := findExecutable("opencode", path)
	if err != nil {
		return Result{Level: levelFail, Message: "opencode was not found on the configured PATH; install it with 'npm install -g @opencode/cli'"}
	}
	versionOutput, err := runOpenCode(binary, group.env, "--version")
	if err != nil {
		return Result{Level: levelFail, Message: "'opencode --version' failed; reinstall OpenCode and verify it can run"}
	}
	level := levelOK
	var messages []string
	report := func(l checkLevel, message string) {
		level = maxCheckLevel(level, l)
		messages = append(messages, message)
	}
	// Stop at an older CLI: 1.x takes unknown subcommands as directories to open.
	if version, ok := parseBDDVersion(versionOutput); !ok {
		report(levelWarn, fmt.Sprintf("could not parse the output of 'opencode --version'; orcha needs OpenCode %s or later", minOpenCodeVersion))
	} else if compareBDDVersions(version, minOpenCodeVersion) < 0 {
		return Result{Level: levelFail, Message: fmt.Sprintf("OpenCode %s is too old, orcha needs %s or later; %s", version, minOpenCodeVersion, openCodeUpgradeHint)}
	}

	help, err := runOpenCode(binary, group.env, "--help")
	if err != nil {
		return Result{Level: levelFail, Message: "could not inspect 'opencode --help'; " + openCodeUpgradeHint}
	}
	for _, flag := range []string{"--server", "--auto", "--session"} {
		if !openCodeOptionAdvertised(help, flag) {
			return Result{Level: levelFail, Message: fmt.Sprintf("'opencode' does not advertise %s; %s", flag, openCodeUpgradeHint)}
		}
	}

	// Reading the setting does not start the service.
	if disabled, err := runOpenCode(binary, group.env, "service", "get", "disabled"); err != nil {
		report(levelWarn, "could not confirm that the shared OpenCode service is disabled ('opencode service get disabled' failed); "+openCodeServiceAdvice)
	} else if strings.TrimSpace(disabled) != "true" {
		report(levelWarn, "the shared OpenCode service is not disabled; "+openCodeServiceAdvice)
	}

	// Commands that need a server get --standalone, a private one which exits
	// with the command. Without it they would start the shared service.
	models, modelsErr := runOpenCode(binary, group.env, "models", "--standalone")
	if modelsErr != nil {
		report(levelWarn, "could not list OpenCode models; run 'opencode models --standalone' and verify configured provider/model entries")
	}

	// Checked after the models because that command creates a missing database.
	dbOutput, err := runOpenCode(binary, group.env, "debug", "paths", "db")
	dbPath := strings.TrimSpace(dbOutput)
	if err != nil {
		report(levelFail, "'opencode debug paths db' failed; "+openCodeUpgradeHint)
	} else if !filepath.IsAbs(dbPath) {
		report(levelFail, "'opencode debug paths db' did not report a file; orcha reads worker sessions from that database, so check OPENCODE_DB")
	} else if err := usableOpenCodeDB(dbPath); os.IsNotExist(err) {
		report(levelWarn, "OpenCode database has not been created yet; run 'opencode --standalone' once to initialize it")
	} else if err != nil {
		report(levelFail, "OpenCode database is not readable; fix the ownership or permissions of the file shown by 'opencode debug paths db'")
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
					report(levelFail, fmt.Sprintf("configured OpenCode model %q is absent from 'opencode models --standalone'; configure it or choose an advertised model", model))
				}
			}
		}
		if !openCodeAuthPlausible(binary, group.env, provider) {
			report(levelWarn, fmt.Sprintf("could not confirm credentials for OpenCode provider %q; run 'opencode auth list --standalone' or configure that provider's credentials", provider))
		}
	}
	if len(messages) == 0 {
		return Result{Level: levelOK, Message: "OpenCode CLI, service setting, database, models, and credentials are ready"}
	}
	return Result{Level: level, Message: strings.Join(messages, "; ")}
}

var ansiEscapeRE = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)

// openCodeOptionAdvertised recognizes an option as its own help token. A
// substring check would incorrectly accept options such as --automatic for
// --auto or --session-list for --session.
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

// runOpenCode returns only standard output, so that a diagnostic on standard
// error is not taken for part of a path, setting or model list.
func runOpenCode(binary string, env []string, args ...string) (string, error) {
	cmd := exec.Command(binary, args...) //nolint:gosec // binary is discovered from configured PATH
	cmd.Env = env
	out, err := cmd.Output()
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
	// The default format shows only display names, such as "Amazon Bedrock" for
	// amazon-bedrock.
	if output, err := runOpenCode(binary, env, "auth", "list", "--standalone", "--format", "json"); err == nil {
		var integrations []struct {
			ID string `json:"id"`
		}
		if json.Unmarshal([]byte(output), &integrations) == nil {
			for _, integration := range integrations {
				if strings.EqualFold(integration.ID, provider) {
					return true
				}
			}
		}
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
