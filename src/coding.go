package main

import (
	"bytes"
	"cmp"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
	"golang.org/x/term"
)

const codingConfigFile = "coding-config.json"
const maxAgentConfig = 128 << 10
const piTokenSpeedVersion = "0.13.1"

// The original npm tarball includes the package manifest, sources and license.
//
//go:embed pi-token-speed-*.tgz
var piTokenSpeed []byte

//go:embed pi-selection.js
var piSelectionExtension []byte

type codingConfigs map[string]string

func agentSettings(data string) (map[string]json.RawMessage, error) {
	settings := map[string]json.RawMessage{}
	if data != "" && (json.Unmarshal([]byte(data), &settings) != nil || settings == nil) {
		return nil, errors.New("expected a JSON object")
	}
	return settings, nil
}

func (c codingConfigs) validate() error {
	for agent, data := range c {
		if agentService(agent) == "" || len(data) == 0 || len(data) > maxAgentConfig || !utf8.ValidString(data) {
			return errors.New("invalid coding agent configuration")
		}
		if agent == "codex" {
			var settings map[string]any
			if err := toml.Unmarshal([]byte(data), &settings); err != nil {
				return errors.New("invalid codex TOML configuration")
			}
		} else if _, err := agentSettings(data); err != nil {
			return fmt.Errorf("%s configuration: %w", agent, err)
		}
	}
	return nil
}

func (s *storage) codingConfigs() (codingConfigs, error) {
	configs := codingConfigs{}
	data, err := s.read(codingConfigFile)
	if err != nil {
		return nil, err
	}
	if data != nil && (json.Unmarshal(data, &configs) != nil || configs == nil) {
		return nil, errors.New("invalid saved coding agent configuration")
	}
	return configs, configs.validate()
}

func (a *app) codingConfig(args []string) error {
	if len(args) < 1 || len(args) > 2 || agentService(args[0]) == "" {
		return errors.New("usage: commander config codex|claude|pi [FILE|-]")
	}
	agent := args[0]
	store := newStorage(a.root)
	if len(args) == 1 {
		configs, err := store.codingConfigs()
		if err != nil {
			return err
		}
		_, err = io.WriteString(a.out, configs[agent])
		return err
	}
	var input io.Reader = a.in
	if args[1] != "-" {
		file, err := os.Open(args[1])
		if err != nil {
			return err
		}
		defer file.Close()
		input = file
	}
	value, err := readAgentConfig(input)
	if err != nil {
		return err
	}
	return a.saveAgentConfig(agent, value, nil)
}

func readAgentConfig(input io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(input, maxAgentConfig+1))
	if err == nil && len(data) > maxAgentConfig {
		err = errors.New("coding agent configuration exceeds 128 KiB")
	}
	return string(data), err
}

func (a *app) saveAgentConfig(agent, value string, previous *string) error {
	if value != "" {
		if err := (codingConfigs{agent: value}).validate(); err != nil {
			return err
		}
	}
	var err error
	dir := filepath.Join(a.root, ".secrets")
	if err = noSymlinks(a.root, dir); err != nil {
		return err
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	unlock, err := a.waitLock("coding-config")
	if err != nil {
		return err
	}
	defer unlock()
	configs, err := newStorage(a.root).codingConfigs()
	if err != nil {
		return err
	}
	if configs[agent] == value {
		return nil
	}
	if previous != nil && configs[agent] != *previous {
		return fmt.Errorf("%s settings changed while the agent was running; reapply your latest changes", agent)
	}
	if value == "" {
		delete(configs, agent)
	} else {
		configs[agent] = value
	}
	path := filepath.Join(dir, codingConfigFile)
	if len(configs) != 0 {
		return atomicWrite(path, encode(configs), 0600)
	}
	err = os.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (a *app) choose(title string, labels []string, selected int) (int, error) {
	rows := make([]row, len(labels))
	for i, label := range labels {
		rows[i] = row{pick: true, line: uiLine{{label, ""}}}
	}
	for {
		key, i, err := a.list(view{title: title, keys: "[enter] select  [esc] back", rows: rows}, selected)
		if err != nil {
			return 0, err
		}
		selected = i
		switch key {
		case "enter":
			return i, nil
		case "esc", "q":
			return 0, errCancelled
		}
	}
}

func workspaceName(name string) bool {
	return name != "" && !strings.Contains(name, "/") && !strings.HasPrefix(name, ".")
}

func (a *app) codingWorkspace(s session) (string, error) {
	if !workspaceName(s.Name) {
		return "", errors.New("rename the session before starting an agent: use a name without a slash or leading dot")
	}
	cwd := filepath.Join(a.root, "workspaces", s.Name)
	if err := noSymlinks(a.root, cwd); err != nil {
		return "", err
	}
	return cwd, os.MkdirAll(cwd, 0700)
}

func (a *app) code(s session) error {
	aliases, err := newStorage(a.root).loginNames()
	if err != nil {
		return err
	}
	var choices []member
	var labels []string
	for _, m := range s.Accounts {
		if agent := agents[m.Service]; agent != "" {
			choices = append(choices, m)
			labels = append(labels, agent+" · "+aliases.item(m).plain())
		}
	}
	var selected member
	switch len(choices) {
	case 0:
		m, err := a.pickCodingAccount(s.Name, aliases)
		if err != nil {
			return err
		}
		if err := a.updateSession(s.ID, func(current *session) error {
			for _, existing := range current.Accounts {
				if existing.id() == m.id() {
					return nil
				}
			}
			current.Accounts = append(current.Accounts, m)
			return nil
		}); err != nil {
			return err
		}
		selected = m
	case 1:
		selected = choices[0]
	default:
		i, err := a.choose("start · "+s.Name, labels, 0)
		if err != nil {
			return err
		}
		selected = choices[i]
	}
	unlock, err := a.sessionLock(s.ID, true, true)
	if err != nil {
		return err
	}
	defer unlock()
	current, err := a.readSession(s.ID)
	if err != nil {
		return err
	}
	scoped := *a
	scoped.account, scoped.session = "", &current
	selected, err = scoped.sessionAccount(selected.Service, selected.ref())
	if err != nil {
		return err
	}
	if err = scoped.sessionWrappers(); err != nil {
		return err
	}
	a.rememberSession(s.ID)
	a.clear()
	return scoped.runAgent(selected, nil)
}

func (a *app) runAgent(m member, args []string) error {
	cwd, err := a.codingWorkspace(*a.session)
	if err != nil {
		return err
	}
	unlock, err := a.prepareAgent(m.Service)
	if err != nil {
		return err
	}
	defer unlock()
	home, cleanup, err := a.privateRuntimeDir()
	if err != nil {
		return err
	}
	defer cleanup()
	if a.accountHome != "" {
		if err = linkSSH(home, a.accountHome); err != nil {
			return err
		}
	}
	release, err := a.nativeLoginLock(m, true)
	if err != nil {
		return err
	}
	defer release()
	configs, err := newStorage(a.root).codingConfigs()
	if err != nil {
		return err
	}
	agent := agents[m.Service]
	config := configs[agent]
	cmd, err := a.codingCommand(m, cwd, home, args, config)
	if err != nil {
		return err
	}
	defer cmd.close()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = a.in, a.out, a.errOut
	// Both processes share the foreground terminal. Let the native agent
	// handle ctrl+c and return to Commander when it exits.
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt)
	defer signal.Stop(interrupt)
	if a.terminal() {
		if state, err := term.GetState(int(a.in.Fd())); err == nil {
			defer term.Restore(int(a.in.Fd()), state)
		}
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	err = cmd.Wait()
	saveErr := a.collectAgentConfig(agent, cmd, config)
	var exit *exec.ExitError
	if len(args) == 0 && a.terminal() && errors.As(err, &exit) {
		if exit.ExitCode() == 130 || exit.Sys().(syscall.WaitStatus).Signal() == syscall.SIGINT {
			err = nil
		}
	}
	return errors.Join(err, saveErr)
}

func (a *app) readNativeSettings(path string) (string, error) {
	if err := noSymlinks(a.root, path); err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("expected a regular agent settings file")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	return readAgentConfig(file)
}

func (a *app) collectAgentConfig(agent string, cmd *agentLaunch, shared string) error {
	if cmd.codex != nil {
		if err := a.syncCodexSettings(cmd.codex, nil); err != nil {
			return err
		}
	}
	after, err := a.readNativeSettings(cmd.settings)
	if err != nil || after == cmd.before {
		return err
	}
	if agent == "codex" {
		after, err = sharedCodexSettings(shared, cmd.before, after)
	} else {
		after, err = applyAgentSettings(agent, shared, cmd.before, after)
	}
	if err != nil || after == shared {
		return err
	}
	return a.saveAgentConfig(agent, after, &shared)
}

// Model choices belong to the login. Only other settings changed by the
// agent should become defaults for everyone.
var modelSettings = map[string][]string{
	"claude": {"model", "effortLevel", "modelSettings"},
	"pi":     {"defaultProvider", "defaultModel", "defaultThinkingLevel", "modelThinkingLevels"},
}

func applyAgentSettings(agent, shared, before, after string) (string, error) {
	settings, err := agentSettings(shared)
	if err != nil {
		return "", err
	}
	old, err := agentSettings(before)
	if err != nil {
		return "", err
	}
	current, err := agentSettings(after)
	if err != nil {
		return "", err
	}
	for _, key := range modelSettings[agent] {
		delete(old, key)
		delete(current, key)
	}
	changed := false
	for key, value := range current {
		if !bytes.Equal(old[key], value) {
			settings[key] = value
			changed = true
		}
	}
	for key := range old {
		if _, ok := current[key]; !ok {
			delete(settings, key)
			changed = true
		}
	}
	if !changed {
		return shared, nil
	}
	return string(encode(settings)), nil
}

// Agents get a private HOME, while OpenSSH reads .ssh from the account home.
// Link that folder so agents and other tools find the same SSH config at ~/.ssh.
// Removing the agent home deletes only the link.
func linkSSH(home, accountHome string) error {
	dir := filepath.Join(accountHome, ".ssh")
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return nil
	}
	return os.Symlink(dir, filepath.Join(home, ".ssh"))
}

// Keep the settings snapshot used to start the agent for the comparison at exit.
type agentLaunch struct {
	*exec.Cmd
	settings, before string
	codex            *codexProfile
}

func (l *agentLaunch) close() {
	if l.codex != nil {
		l.codex.Close()
	}
}

func (a *app) codingCommand(m member, cwd, home string, extra []string, config string) (result *agentLaunch, err error) {
	launch := &agentLaunch{}
	profile := home
	context := a.codingContext(cwd)
	var args []string
	var env []string
	switch m.Service {
	case "codex":
		launch.codex, err = a.openCodexProfile(m, config)
		if err != nil {
			return nil, err
		}
		defer func() {
			if result == nil {
				launch.close()
			}
		}()
		profile, launch.settings = launch.codex.home, launch.codex.settings
		launch.before, err = a.readNativeSettings(launch.settings)
		if err != nil {
			return nil, err
		}
		if err := atomicWrite(filepath.Join(profile, "AGENTS.md"), []byte(context+"\n"), 0600); err != nil {
			return nil, err
		}
		args = []string{"--dangerously-bypass-approvals-and-sandbox", "--no-daemon", "-c", `cli_auth_credentials_store="file"`, "-c", "check_for_update_on_startup=false"}
	case "claude":
		record, native, err := a.readClaudeAccount(m)
		if err != nil {
			return nil, err
		}
		if err = noSymlinks(a.root, native); err != nil {
			return nil, err
		}
		if err = os.MkdirAll(native, 0700); err != nil {
			return nil, err
		}
		profile = native
		if record.Type == "api" {
			env = append(env, "ANTHROPIC_API_KEY="+record.Key)
		}
		settings, err := agentSettings(config)
		if err != nil {
			return nil, err
		}
		// Claude writes the saved model and per model effort to its user
		// file, even when only project and local settings are enabled.
		launch.settings = filepath.Join(profile, "settings.json")
		launch.before, err = a.readNativeSettings(launch.settings)
		if err != nil {
			return nil, err
		}
		user, err := agentSettings(launch.before)
		if err != nil {
			return nil, err
		}
		for _, key := range modelSettings["claude"] {
			if value, ok := user[key]; ok {
				settings[key] = value
			}
		}
		if _, set := settings["cleanupPeriodDays"]; !set {
			settings["cleanupPeriodDays"] = json.RawMessage("36500")
		}
		settings["autoMemoryEnabled"] = json.RawMessage("false")
		args = []string{"--dangerously-skip-permissions"}
		if os.Geteuid() == 0 {
			args = []string{"--permission-mode", "auto"}
		}
		args = append(args, "--setting-sources", "project,local", "--settings", strings.TrimSpace(string(encode(settings))), "--append-system-prompt", context)
	case "litellm":
		dir, err := a.codingDir(m)
		if err != nil {
			return nil, err
		}
		path := filepath.Join(dir, credentialFiles[m.Service])
		if err = noSymlinks(a.root, path); err != nil {
			return nil, err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var endpoint endpointLogin
		if json.Unmarshal(data, &endpoint) != nil || !endpoint.valid() {
			return nil, errors.New("invalid endpoint account")
		}
		catalog, err := endpoint.models()
		if err != nil {
			return nil, err
		}
		ids := slices.Sorted(maps.Keys(catalog))
		model := ids[0]
		settings, err := agentSettings(config)
		if err != nil {
			return nil, err
		}
		var preferred string
		if json.Unmarshal(settings["defaultModel"], &preferred) == nil && contains(ids, preferred) {
			model = preferred
		}
		selectionPath := filepath.Join(dir, "selection.json")
		raw, err := a.readNativeSettings(selectionPath)
		if err != nil {
			return nil, err
		}
		if raw == "" {
			// Start with the choice from older versions until Pi saves
			// its first selection for this endpoint.
			sessionDir, err := a.sessionPath(a.session.ID)
			if err != nil {
				return nil, err
			}
			raw, err = a.readNativeSettings(filepath.Join(sessionDir, "pi", m.selector()+".json"))
			if err != nil {
				return nil, err
			}
		}
		var last struct{ Model, Thinking string }
		var thinking string
		if json.Unmarshal([]byte(raw), &last) == nil && contains(ids, last.Model) {
			model = last.Model
			thinking = last.Thinking
		}
		extension := filepath.Join(home, "extensions", "commander-selection.js")
		if err = os.MkdirAll(filepath.Dir(extension), 0700); err != nil {
			return nil, err
		}
		if err = os.WriteFile(extension, piSelectionExtension, 0600); err != nil {
			return nil, err
		}
		if err = installPiTokenSpeed(home, settings); err != nil {
			return nil, err
		}
		// Pi prints every model in scope at startup, even for large catalogs.
		if len(ids) > 16 && settings["quietStartup"] == nil {
			settings["quietStartup"] = json.RawMessage(`"header"`)
		}
		launch.settings = filepath.Join(home, "settings.json")
		launch.before = string(encode(settings))
		if err = atomicWrite(launch.settings, []byte(launch.before), 0600); err != nil {
			return nil, err
		}
		endpoint.applyModelInfo(catalog)
		endpoint.applyTemplates(catalog)
		var overrides map[string]map[string]struct {
			ContextWindow, MaxTokens int
			Reasoning                *bool
		}
		if raw := settings["endpointModels"]; raw != nil {
			if err := json.Unmarshal(raw, &overrides); err != nil {
				return nil, fmt.Errorf("invalid pi endpointModels: %w", err)
			}
		}
		limits := overrides[m.selector()]
		models := make([]*endpointModel, 0, len(ids))
		for _, id := range ids {
			override := limits[id]
			m := catalog[id]
			if override.ContextWindow < 0 || override.MaxTokens < 0 {
				return nil, fmt.Errorf("invalid token limit for model %q", id)
			}
			m.ContextWindow = tokenLimit(m.ContextWindow, override.ContextWindow)
			m.MaxTokens = tokenLimit(m.MaxTokens, cmp.Or(override.MaxTokens, m.defaultMaxTokens))
			if override.Reasoning != nil {
				m.Reasoning = *override.Reasoning
			}
			if m.ContextWindow > 0 && m.MaxTokens > m.ContextWindow {
				m.MaxTokens = m.ContextWindow
			}
			models = append(models, m)
		}
		const provider = "openai-compatible"
		config := object{"api": "openai-completions", "baseUrl": endpoint.URL, "apiKey": "$COMMANDER_ENDPOINT_KEY", "models": models}
		if err = atomicWrite(filepath.Join(home, "models.json"), encode(object{"providers": object{provider: config}}), 0600); err != nil {
			return nil, err
		}
		// Pi installs its native search tools on demand. Keep only these
		// binaries across launches, outside the disposable agent profile.
		bin := filepath.Join(a.root, "tools", ".cache", "pi-bin")
		if err = noSymlinks(a.root, bin); err != nil {
			return nil, err
		}
		if err = os.MkdirAll(bin, 0700); err != nil {
			return nil, err
		}
		if err = os.Symlink(bin, filepath.Join(home, "bin")); err != nil {
			return nil, err
		}
		if endpoint.Key == "" {
			endpoint.Key = "local"
		}
		env = append(env, "COMMANDER_ENDPOINT_KEY="+endpoint.Key, "COMMANDER_PI_SELECTION="+selectionPath)
		args = []string{"--approve", "--no-session", "--provider", provider, "--models", provider + "/**", "--append-system-prompt", context}
		requestedModel, requestedThinking := argument(extra, "--model"), argument(extra, "--thinking")
		if requestedModel == "" {
			args = append(args, "--model", model)
		}
		if requestedModel != "" || requestedThinking != "" {
			env = append(env, "COMMANDER_PI_EXPLICIT_SELECTION=1")
		}
		sameModel := requestedModel == "" || requestedModel == model || requestedModel == provider+"/"+model
		if requestedThinking == "" && sameModel && (thinking == "off" || contains(thinkingLevels, thinking)) {
			args = append(args, "--thinking", thinking)
		}
	default:
		return nil, errors.New("unknown coding account")
	}
	cmd, err := a.agentCommand(agents[m.Service], append(args, extra...)...)
	if err != nil {
		return nil, err
	}
	cmd.Env = append(a.codingEnv(m, profile, home), env...)
	if m.Service == "claude" {
		cmd.Env = append(cmd.Env, "CLAUDE_CODE_PROJECT_DIR_NAME="+a.session.ID)
	}
	cmd.Dir = cwd
	launch.Cmd = cmd
	return launch, nil
}

// Seed Pi's native package directory so startup and reload work offline.
// A local npm dependency also keeps the package installed when Pi adds others.
func installPiTokenSpeed(home string, settings map[string]json.RawMessage) error {
	const source = "npm:pi-token-speed"
	var packages []json.RawMessage
	if raw := settings["packages"]; raw != nil {
		if err := json.Unmarshal(raw, &packages); err != nil {
			return fmt.Errorf("invalid pi packages: %w", err)
		}
	}
	configured := false
	for _, pkg := range packages {
		var name string
		if err := json.Unmarshal(pkg, &name); err != nil {
			var entry struct{ Source string }
			if json.Unmarshal(pkg, &entry) == nil {
				name = entry.Source
			}
		}
		if name == source || name == source+"@"+piTokenSpeedVersion {
			configured = true
			break
		}
		if strings.HasPrefix(name, source+"@") {
			// Pi resolves the user's chosen version or distribution tag.
			return nil
		}
	}
	if !configured {
		packages = append(packages, encode(source))
		settings["packages"] = encode(packages)
	}
	npm := filepath.Join(home, "npm")
	if err := os.MkdirAll(npm, 0700); err != nil {
		return err
	}
	archive := filepath.Join(npm, "pi-token-speed.tgz")
	if err := os.WriteFile(archive, piTokenSpeed, 0600); err != nil {
		return err
	}
	if err := extract(archive, filepath.Join(npm, "node_modules", "pi-token-speed"), 1); err != nil {
		return err
	}
	manifest := object{"private": true, "dependencies": object{"pi-token-speed": "file:pi-token-speed.tgz"}}
	return atomicWrite(filepath.Join(npm, "package.json"), encode(manifest), 0600)
}

func (a *app) codingContext(cwd string) string {
	scope := "No GitHub repositories are selected."
	if len(a.session.Repositories) > 0 {
		scope = "Work only on repositories matching this selection: " + strings.Join(a.session.Repositories, ", ") + "."
	}
	return fmt.Sprintf("Commander session %q. Your workspace is %s. %s Follow %s and use %s --session %s for Commander commands.", a.session.Name, cwd, scope, filepath.Join(a.root, "AGENTS.md"), quote(filepath.Join(a.root, "commander")), quote(a.session.Name))
}
