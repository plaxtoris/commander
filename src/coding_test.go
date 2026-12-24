package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func writeAgentConfig(t *testing.T, a *app, agent, data string) error {
	t.Helper()
	path := filepath.Join(t.TempDir(), "settings")
	mustWrite(t, path, []byte(data))
	return a.codingConfig([]string{agent, path})
}

func TestSharedAgentConfig(t *testing.T) {
	a := testApp(t)
	configs := codingConfigs{
		"codex":  "model = \"shared-model\"\n",
		"claude": `{"model":"shared-model","cleanupPeriodDays":30,"autoMemoryEnabled":true}`,
		"pi":     `{"defaultModel":"shared-model"}`,
	}

	// Terminals updating different agents must preserve each other's settings.
	var writers sync.WaitGroup
	for agent, data := range configs {
		writers.Go(func() {
			if err := writeAgentConfig(t, a, agent, data); err != nil {
				t.Error(err)
			}
		})
	}
	writers.Wait()
	for agent, want := range configs {
		terminal := *a
		var out bytes.Buffer
		terminal.out = &out
		if err := terminal.codingConfig([]string{agent}); err != nil || out.String() != want {
			t.Fatalf("%s settings = %q, want %q: %v", agent, out.String(), want, err)
		}
	}
	if err := writeAgentConfig(t, a, "claude", `["invalid"]`); err == nil {
		t.Fatal("accepted nonobject settings")
	}

	codex := member{Service: "codex", Account: "shared", Key: jsonKey("shared")}
	claude := member{Service: "claude", Account: "shared", Key: jsonKey("shared")}
	mustWrite(t, filepath.Join(a.root, ".secrets/coding/codex/shared/auth.json"), encode(object{"tokens": object{"access_token": "fixture"}}))
	mustWrite(t, filepath.Join(a.root, ".secrets/coding/claude/shared/account.json"), encode(claudeAccount{Type: "native"}))
	executableFixture(t, filepath.Join(a.packageDir("node"), "bin/node"), "exit 0")
	executableFixture(t, filepath.Join(a.packageDir("claude"), packageEntries["claude"]), "exit 0")
	sessions := []session{addSession(t, a, "first", codex, claude), addSession(t, a, "second", codex, claude)}
	for _, s := range sessions {
		home := t.TempDir()
		writers.Go(func() {
			scoped := *a
			scoped.session = &s
			cmd, err := scoped.codingCommand(codex, home, home, nil, configs["codex"])
			if err != nil {
				t.Error(err)
				return
			}
			defer cmd.close()
			if !contains(cmd.Args, "check_for_update_on_startup=false") {
				t.Error("codex startup update check is enabled")
			}
			data, err := os.ReadFile(filepath.Join(cmd.codex.home, "config.toml"))
			if err != nil || string(data) != configs["codex"] || !contains(cmd.Env, "COMMANDER_SESSION="+s.ID) {
				t.Errorf("incorrect codex settings or scope: %v", err)
			}
			cmd, err = scoped.codingCommand(claude, home, home, nil, configs["claude"])
			if err != nil {
				t.Error(err)
				return
			}
			if !contains(cmd.Env, "DISABLE_UPDATES=1") {
				t.Error("claude native updater is enabled")
			}
			var settings object
			err = json.Unmarshal([]byte(argument(cmd.Args, "--settings")), &settings)
			if err != nil || settings["model"] != "shared-model" || settings["autoMemoryEnabled"] != false || settings["cleanupPeriodDays"] != float64(30) || !contains(cmd.Env, "CLAUDE_CODE_PROJECT_DIR_NAME="+s.ID) || argument(cmd.Args, "--setting-sources") != "project,local" {
				t.Errorf("incorrect claude settings: %v, %v", settings, err)
			}
		})
	}
	writers.Wait()

	memory := "* Use clear labels.\n"
	mustWrite(t, filepath.Join(a.root, "MEMORY.md"), []byte(memory))
	snapshot, err := a.exportSnapshot([]string{sessions[0].ID, sessions[1].ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "settings.zip")
	if err = writeArchive(archive, snapshot, "fixture-password", false); err != nil {
		t.Fatal(err)
	}
	snapshot, err = readArchive(archive, "fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	target := testApp(t)
	if err = writeAgentConfig(t, target, "pi", `{"old":true}`); err != nil {
		t.Fatal(err)
	}
	if err = target.replaceInstallation(snapshot); err != nil {
		t.Fatal(err)
	}
	for _, original := range sessions {
		restored, err := target.findSession(original.Name)
		if err != nil || len(restored.Accounts) != 2 || restored.Accounts[0].id() != original.Accounts[0].id() || restored.Accounts[1].id() != original.Accounts[1].id() {
			t.Fatalf("imported session %s: %v", original.Name, err)
		}
	}
	if got, err := os.ReadFile(filepath.Join(target.root, "MEMORY.md")); err != nil || string(got) != memory {
		t.Fatal("round trip lost memory", err)
	}
	got, err := newStorage(target.root).codingConfigs()
	if err != nil || !bytes.Equal(encode(got), encode(configs)) {
		t.Fatalf("imported settings = %v, want %v: %v", got, configs, err)
	}
	if err = writeAgentConfig(t, target, "pi", ""); err != nil {
		t.Fatal(err)
	}
	got, err = newStorage(target.root).codingConfigs()
	if err != nil || len(got) != 2 || got["pi"] != "" {
		t.Fatalf("settings after clear = %v: %v", got, err)
	}
	// The archive's settings replace every local agent setting.
	snapshot.CodingConfigs = codingConfigs{"pi": `{"defaultModel":"new-model"}`}
	if err = target.replaceInstallation(snapshot); err != nil {
		t.Fatal(err)
	}
	if got, err = newStorage(target.root).codingConfigs(); err != nil || !bytes.Equal(encode(got), encode(snapshot.CodingConfigs)) {
		t.Fatalf("replaced settings = %v: %v", got, err)
	}
}

func TestNativeSettingsFollowAgentAcrossSessions(t *testing.T) {
	a := testApp(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"base"},{"id":"fixture","supports_reasoning":true}]}`)
	}))
	defer server.Close()
	executableFixture(t, filepath.Join(a.packageDir("node"), "bin/node"), `exec /bin/sh "$@"`)
	mustWrite(t, filepath.Join(a.packageDir("node"), ".commander-version"), []byte(a.catalog.Archives["node"].SHA256))

	theme := strings.TrimSpace(string(encode(object{"theme": "dark"})))
	for _, tc := range []struct {
		service, agent, shared, script string
	}{
		{"codex", "codex", `theme = "dark"`, `
path="$CODEX_HOME/config.toml"
if [ "$action" = edit ]; then
	printf '%s\n' 'model = "fixture"' 'model_reasoning_effort = "high"' 'theme = "dark"' > "$path.new"
	mv "$path.new" "$path"
	exit 0
fi
grep -q 'theme = "dark"' "$path"
if grep -q 'model = "fixture"' "$path" && grep -q 'model_reasoning_effort = "high"' "$path"; then chosen=yes; fi`},
		{"claude", "claude", theme, `
if [ "$action" = edit ]; then
	echo '{"model":"fixture","modelSettings":{"fixture":{"effortLevel":"high"}},"theme":"dark"}' > "$CLAUDE_CONFIG_DIR/settings.json"
	exit 0
fi
echo "$*" | grep -q '"theme": "dark"'
if echo "$*" | grep -q '"model": "fixture"' && echo "$*" | grep -q '"effortLevel": "high"'; then chosen=yes; fi`},
		{"litellm", "pi", theme, `
if [ "$action" = edit ]; then
	echo '{"model":"fixture","thinking":"high"}' > "$COMMANDER_PI_SELECTION"
	echo '{"defaultModel":"fixture","defaultThinkingLevel":"high","theme":"dark"}' > "$PI_CODING_AGENT_DIR/settings.json"
	exit 0
fi
grep -q '"theme": "dark"' "$PI_CODING_AGENT_DIR/settings.json"
case " $* " in *" --model fixture --thinking high "*) chosen=yes;; esac`},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			script := `set -eu
action=""
for arg in "$@"; do action="$arg"; done
chosen=no
` + tc.script + `
test "$chosen" = "$action"`
			executableFixture(t, filepath.Join(a.packageDir(tc.agent), packageEntries[tc.agent]), script)
			if tc.agent == "pi" {
				executableFixture(t, filepath.Join(a.packageDir("pi"), "pi"), "exit 0")
			}
			mustWrite(t, filepath.Join(a.packageDir(tc.agent), ".commander-version"), []byte(a.catalog.Packages[tc.agent]))

			for _, name := range []string{"first", "second"} {
				m := member{Service: tc.service, Account: name, Key: jsonKey(name)}
				dir, err := a.codingDir(m)
				if err != nil {
					t.Fatal(err)
				}
				switch tc.agent {
				case "codex":
					mustWrite(t, filepath.Join(dir, "auth.json"), []byte(`{"tokens":{"access_token":"fixture"}}`))
				case "claude":
					mustWrite(t, filepath.Join(dir, "account.json"), encode(claudeAccount{Type: "native"}))
				case "pi":
					mustWrite(t, filepath.Join(dir, "endpoint.json"), encode(endpointLogin{URL: server.URL, Key: "fixture"}))
				}
				addSession(t, a, tc.agent+"-"+name, m)
				if name == "first" {
					addSession(t, a, tc.agent+"-other", m)
				}
			}
			for _, run := range []struct{ session, action string }{
				{"first", "edit"}, {"second", "no"}, {"first", "yes"}, {"other", "yes"},
			} {
				restarted, err := newApp(a.root, a.in, a.out, a.errOut)
				if err != nil {
					t.Fatal(err)
				}
				restarted.accountHome = a.accountHome
				s, err := restarted.findSession(tc.agent + "-" + run.session)
				if err != nil {
					t.Fatal(err)
				}
				restarted.session = &s
				if err := restarted.runAgent(s.Accounts[0], []string{run.action}); err != nil {
					t.Fatalf("%s session (%s): %v", run.session, run.action, err)
				}
			}
			configs, err := newStorage(a.root).codingConfigs()
			if err != nil || strings.TrimSpace(configs[tc.agent]) != tc.shared {
				t.Fatalf("shared settings = %q, want %q: %v", configs[tc.agent], tc.shared, err)
			}
		})
	}
}

func TestAgentHomeSharesAccountSSH(t *testing.T) {
	account, home := t.TempDir(), t.TempDir()
	if err := linkSSH(home, account); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(home, ".ssh")); !os.IsNotExist(err) {
		t.Fatal("linked a missing SSH folder", err)
	}
	config := filepath.Join(account, ".ssh", "config")
	mustWrite(t, config, []byte("Host laptop\n"))
	if err := linkSSH(home, account); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(home, ".ssh", "config")); err != nil || string(got) != "Host laptop\n" {
		t.Fatalf("agent SSH config = %q: %v", got, err)
	}
	if err := os.RemoveAll(home); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(config); err != nil {
		t.Fatal("removing the agent home deleted the account SSH folder", err)
	}
}

func TestConcurrentCodexProfiles(t *testing.T) {
	a := testApp(t)
	m := member{Service: "codex", Account: "work", Key: jsonKey("work")}
	mustWrite(t, filepath.Join(a.root, ".secrets/coding/codex/work/auth.json"), []byte("fixture"))
	useSession(t, a, "first", m)
	open := func(config string) *codexProfile {
		t.Helper()
		dir, err := a.openCodexProfile(m, config)
		if err != nil {
			t.Fatal(err)
		}
		return dir
	}
	first := open("model = 'first'")
	edit := "model = 'edited'\nmodel_reasoning_effort = 'high'\n"
	mustWrite(t, first.settings, []byte(edit+"theme = 'old'\n"))
	overlap := open("model = 'shared'")
	if got, err := os.ReadFile(filepath.Join(overlap.home, "config.toml")); err != nil || string(got) != edit+"theme = 'old'\n" || first.home != overlap.home {
		t.Fatal("overlapping launches must share history and preserve live edits", err)
	}
	useSession(t, a, "second", m)
	other := open("")
	if other.home == first.home || other.settings != first.settings {
		t.Fatal("different sessions must share settings but keep separate history")
	}
	if got, err := os.ReadFile(filepath.Join(other.home, "config.toml")); err != nil || string(got) != edit+"theme = 'old'\n" {
		t.Fatal("new session missed live settings", err)
	}
	first.Close()
	overlap.Close()
	other.Close()
	// No settings collection ran before this restart.
	reopened := open("model = 'shared'\ntheme = 'new'\n")
	defer reopened.Close()
	if got, err := os.ReadFile(reopened.settings); err != nil || string(got) != edit+"theme = 'new'\n" {
		t.Fatalf("lost choices or failed to refresh other settings: %q, %v", got, err)
	}
}

func TestNativeSettingsKeepNewerSharedConfig(t *testing.T) {
	a := testApp(t)
	old := "theme = 'old'\n"
	newer := "theme = 'newer'\n"
	if err := writeAgentConfig(t, a, "codex", newer); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(a.root, "config.toml")
	mustWrite(t, path, []byte("theme = 'stale edit'\n"))
	if err := a.collectAgentConfig("codex", &agentLaunch{settings: path, before: old}, old); err == nil {
		t.Fatal("accepted a stale settings update")
	}
	configs, err := newStorage(a.root).codingConfigs()
	if err != nil || configs["codex"] != newer {
		t.Fatalf("settings = %q: %v", configs["codex"], err)
	}
}

func TestCodexSelectionMigration(t *testing.T) {
	a := testApp(t)
	m := member{Service: "codex", Account: "work", Key: jsonKey("work")}
	mustWrite(t, filepath.Join(a.root, ".secrets/coding/codex/work/auth.json"), []byte("fixture"))
	useSession(t, a, "work", m)
	path := filepath.Join(a.root, ".sessions", a.session.ID, "codex/work/config.toml")
	choice := "\"model\" = 'personal'\nmodel_reasoning_effort = \"high\"\n"
	mustWrite(t, path, []byte(choice+"theme = 'old'\n"))
	defaults := "model = 'shared'\nmodel_reasoning_effort = 'low'\n"
	rest := "# preferences\ntheme = 'new'\n[profiles.work]\nmodel = 'nested'\n"
	profile, err := a.openCodexProfile(m, defaults+rest)
	if err != nil {
		t.Fatal(err)
	}
	defer profile.Close()
	if got, err := os.ReadFile(path); err != nil || string(got) != choice+rest {
		t.Fatalf("migrated config = %q: %v", got, err)
	}
	updated := strings.Replace(rest, "'new'", "'changed'", 1)
	got, err := sharedCodexSettings(defaults+rest, choice+rest, "model = 'other'\n"+updated)
	if err != nil || got != defaults+updated {
		t.Fatalf("shared config = %q: %v", got, err)
	}
	if got, err := sharedCodexSettings(defaults+rest, choice+rest, "model = 'other'\n"+rest); err != nil || got != defaults+rest {
		t.Fatalf("a model change modified shared settings: %q, %v", got, err)
	}

	// A stale session must not overwrite the latest choice on first use.
	useSession(t, a, "other", m)
	other := filepath.Join(a.root, ".sessions", a.session.ID, "codex/work/config.toml")
	mustWrite(t, other, []byte("model = 'stale'\n"))
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(other, past, past); err != nil {
		t.Fatal(err)
	}
	second, err := a.openCodexProfile(m, defaults+rest)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if got, err := os.ReadFile(other); err != nil || string(got) != choice+rest {
		t.Fatalf("old session replaced current choice: %q, %v", got, err)
	}
	if err := atomicWrite(other, []byte("model = ["), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.syncCodexSettings(second, nil); err == nil {
		t.Fatal("accepted a damaged replacement")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != choice+rest {
		t.Fatalf("damaged replacement changed the login: %q, %v", got, err)
	}
}

func TestCodexSettingsRejectUnexpectedLinks(t *testing.T) {
	for _, where := range []string{"account", "session"} {
		t.Run(where, func(t *testing.T) {
			a := testApp(t)
			m := member{Service: "codex", Account: "work", Key: jsonKey("work")}
			useSession(t, a, "work", m)
			dir := filepath.Join(a.root, ".secrets/coding/codex/work")
			mustWrite(t, filepath.Join(dir, "auth.json"), []byte("fixture"))
			if where == "session" {
				dir = filepath.Join(a.root, ".sessions", a.session.ID, "codex/work")
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			outside := filepath.Join(t.TempDir(), "other")
			mustWrite(t, outside, []byte("model = 'outside'"))
			if err := os.Symlink(outside, filepath.Join(dir, "config.toml")); err != nil {
				t.Fatal(err)
			}
			if profile, err := a.openCodexProfile(m, "model = 'test'"); err == nil {
				profile.Close()
				t.Fatal("accepted a foreign settings link")
			}
			if data, err := os.ReadFile(outside); err != nil || string(data) != "model = 'outside'" {
				t.Fatal("modified an unrelated file", err)
			}
		})
	}
}

func TestCodingAccountIsolationAndArchive(t *testing.T) {
	a := testApp(t)
	t.Setenv("ANTHROPIC_API_KEY", "ambient-secret")
	t.Setenv("OPENAI_API_KEY", "ambient-secret")
	t.Setenv("ANTHROPIC_MODEL", "wrong-model")
	m := member{Service: "codex", Account: "work", Key: jsonKey("work")}
	s := addSession(t, a, "team", m)
	a.session = &s
	dir, err := a.codingDir(m)
	if err != nil {
		t.Fatal(err)
	}
	login := func(token string) []byte { return encode(object{"tokens": object{"access_token": token}}) }
	src := filepath.Join(dir, "auth.json")
	mustWrite(t, src, login("original"))
	mustWrite(t, filepath.Join(a.root, ".secrets/coding/codex/unrelated/auth.json"), []byte("damaged fixture"))
	p, err := a.sessionArchive(s)
	if err != nil {
		t.Fatal(err)
	}
	target := testApp(t)
	if err = target.replaceInstallation(p); err != nil {
		t.Fatal(err)
	}
	if _, err = target.findSession(s.Name); err != nil {
		t.Fatal(err)
	}
	// Parallel sessions must see credentials refreshed by another session.
	first, second := t.TempDir(), t.TempDir()
	for _, home := range []string{first, second} {
		if err := a.linkCodexLogin(m, home); err != nil {
			t.Fatal(err)
		}
	}
	targetPath, err := filepath.EvalSymlinks(filepath.Join(first, "auth.json"))
	if err != nil || targetPath != src {
		t.Fatal("invalid native credential target", err)
	}
	if err = atomicWrite(targetPath, login("refreshed"), 0600); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(second, "auth.json")); !bytes.Equal(b, login("refreshed")) {
		t.Fatal("parallel session missed refresh")
	}
	if err := os.WriteFile(filepath.Join(first, "auth.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	lock1, err1 := os.Stat(filepath.Join(first, "auth.lock"))
	lock2, err2 := os.Stat(filepath.Join(second, "auth.lock"))
	if err1 != nil || err2 != nil || !os.SameFile(lock1, lock2) {
		t.Fatal("parallel sessions must share the native lock")
	}
	release, err := a.nativeLoginLock(m, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.deleteLogin(m); err == nil {
		t.Fatal("removed an active native login")
	}
	if err := a.replaceInstallation(p); err == nil {
		t.Fatal("replaced an active native login")
	}
	release()
	if err := a.replaceInstallation(p); err != nil {
		t.Fatal(err)
	}
	vars := a.codingEnv(m, first, first)
	env := strings.Join(vars, "\n")
	if strings.Contains(env, "ambient-secret") || strings.Contains(env, "wrong-model") || !contains(vars, "CODEX_HOME="+first) || !strings.Contains(env, "COMMANDER_SESSION="+s.ID) {
		t.Fatal("invalid agent environment")
	}
}

func TestGitHubAccountRoutes(t *testing.T) {
	a := testApp(t)
	work, personal := ghMember("work"), ghMember("personal")
	work.Repos = []string{"org/*"}
	personal.Repos = []string{"org/private"}
	s := addSession(t, a, "team", work, personal)
	s.Repositories = []string{"org/*"}
	a.session = &s
	for _, tc := range []struct {
		args []string
		want string
	}{{[]string{"pr", "list", "-R", "ORG/private"}, "personal"}, {[]string{"api", "repos/org/other/pulls"}, "work"}, {[]string{"repo", "list", "org"}, "work"}, {[]string{"api", "orgs/org/repos"}, "work"}} {
		m, err := a.selectedMember("github", tc.args)
		if err != nil || m.ref() != tc.want {
			t.Fatal(tc, err, m)
		}
	}
	if _, err := a.selectedMember("github", []string{"api", "user"}); err == nil {
		t.Fatal("guessed identity without repo")
	}
	a.account = "work"
	if m, err := a.repoMember("org/private.git"); err != nil || m.ref() != "work" {
		t.Fatal(m, err)
	}
}

func TestClaudeSubscriptionStaysInNativeClient(t *testing.T) {
	a := testApp(t)
	m := member{Service: "claude", Account: "work", Key: jsonKey("work")}
	s := addSession(t, a, "team", m)
	a.session = &s
	dir, err := a.codingDir(m)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, credentialFiles["claude"])
	mustWrite(t, marker, encode(claudeAccount{Type: "native"}))
	mustWrite(t, filepath.Join(dir, "native", ".credentials.json"), []byte("native-only-fixture"))
	p, err := a.sessionArchive(s)
	if err != nil || bytes.Contains(encode(p), []byte("native-only-fixture")) {
		t.Fatal("native credential included in backup", err)
	}
	if !validCodingRecord("claude", object{"type": "native"}) ||
		validCodingRecord("claude", object{"type": "native", "claudeAiOauth": "secret"}) {
		t.Fatal("invalid portable subscription record")
	}
	bin := filepath.Join(a.packageDir("claude"), packageEntries["claude"])
	executableFixture(t, bin, "exit 0")
	temp := t.TempDir()
	cmd, err := a.codingCommand(m, temp, temp, nil, "")
	if err != nil || cmd.Path != bin || !contains(cmd.Env, "CLAUDE_CONFIG_DIR="+filepath.Join(dir, "native")) || os.Geteuid() == 0 && argument(cmd.Args, "--permission-mode") != "auto" || os.Geteuid() != 0 && !contains(cmd.Args, "--dangerously-skip-permissions") {
		t.Fatal("subscription must launch its own native client", err)
	}
	var settings struct {
		CleanupPeriodDays int `json:"cleanupPeriodDays"`
	}
	if err := json.Unmarshal([]byte(argument(cmd.Args, "--settings")), &settings); err != nil || settings.CleanupPeriodDays != 36500 {
		t.Fatal("unexpected default transcript retention", settings, err)
	}
	mustWrite(t, filepath.Join(dir, "native", "settings.json"), []byte(`{"model":"sonnet","effortLevel":"high","hooks":{"example":true}}`))
	cmd, err = a.codingCommand(m, temp, temp, nil, `{"model":"opus","effortLevel":"medium","theme":"dark"}`)
	if err != nil {
		t.Fatal(err)
	}
	var effective object
	if err := json.Unmarshal([]byte(argument(cmd.Args, "--settings")), &effective); err != nil ||
		effective["model"] != "sonnet" || effective["effortLevel"] != "high" || effective["theme"] != "dark" || effective["hooks"] != nil {
		t.Fatalf("unexpected Claude preferences: %v, %v", effective, err)
	}
	mustWrite(t, marker, encode(claudeAccount{Type: "api", Key: "test-key"}))
	cmd, err = a.codingCommand(m, temp, temp, nil, "")
	if err != nil || cmd.Path != bin || !contains(cmd.Env, "ANTHROPIC_API_KEY=test-key") || !contains(cmd.Env, "CLAUDE_CONFIG_DIR="+filepath.Join(dir, "api")) {
		t.Fatal("API key must launch an isolated native client", err)
	}
	if err = a.execute("pi", nil); err == nil || !strings.Contains(err.Error(), "no openai-compatible account") {
		t.Fatal("pi used an unselected account", err)
	}
	a.session = nil
	if err = a.execute("codex", nil); !errors.Is(err, errNoSession) {
		t.Fatal(err)
	}
}

func TestNativeAgentLauncher(t *testing.T) {
	a := testApp(t)
	for _, name := range []string{"first", "second"} {
		mustWrite(t, filepath.Join(a.root, ".secrets/coding/codex", name, "auth.json"), encode(object{"tokens": object{"access_token": name}}))
	}
	executableFixture(t, filepath.Join(a.packageDir("node"), "bin/node"), `exec /bin/sh "$@"`)
	mustWrite(t, filepath.Join(a.packageDir("node"), ".commander-version"), []byte(a.catalog.Archives["node"].SHA256))
	fixture := `#!/bin/sh
set -eu
test -t 0 && test -t 1 && test -t 2
test "$1" = "--dangerously-bypass-approvals-and-sandbox"
test "$PWD" = "$COMMANDER_HOME/workspaces/demo"
test -s "$CODEX_HOME/AGENTS.md"
login=$(basename "$(dirname "$(readlink "$CODEX_HOME/auth.json")")")
if test -e "$CODEX_HOME/sessions/saved"; then
	test "$(cat "$CODEX_HOME/sessions/saved")" = "$login"
	printf 'previous chat %s\n' "$login"
fi
mkdir -p "$CODEX_HOME/sessions"
printf '%s\n' "$login" > "$CODEX_HOME/sessions/saved"
printf 'native login %s\n' "$login"
read -r line
`
	mustWrite(t, filepath.Join(a.packageDir("codex"), packageEntries["codex"]), []byte(fixture))
	mustWrite(t, filepath.Join(a.packageDir("codex"), ".commander-version"), []byte(a.catalog.Packages["codex"]))
	ui := openUI(t, a.root)
	ui.wait(t, "+ new session")
	ui.send(t, "\r")
	ui.wait(t, "name:")
	ui.send(t, "demo\r")
	ui.wait(t, "accounts & repos")
	ui.send(t, "\r")
	ui.wait(t, "native login first")
	ui.send(t, "exit\n")
	ui.wait(t, "[q] quit")
	// A single selected account launches immediately and can resume its chat.
	ui.send(t, "\r")
	ui.wait(t, "previous chat first\r\nnative login first")
	ui.send(t, "exit\n")
	ui.wait(t, "[q] quit")
	ui.send(t, "e")
	ui.wait(t, "[ ] second")
	ui.send(t, "j ")
	ui.wait(t, "saved")
	ui.send(t, "r")
	ui.wait(t, "rename login: second")
	ui.send(t, "\x15work\r")
	ui.wait(t, "login renamed to work")
	ui.send(t, "\x1b")
	ui.wait(t, "[q] quit")
	ui.send(t, "\r")
	ui.wait(t, "codex · work\r\n")
	ui.send(t, "j\r")
	ui.wait(t, "native login second")
	ui.send(t, "exit\n")
	ui.wait(t, "[q] quit")
	ui.send(t, "d")
	ui.wait(t, "delete session demo?")
	ui.send(t, "n")
	ui.wait(t, "[q] quit")
	ui.send(t, "q")
	if err := ui.command.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestAgentSelfUpdateCommands(t *testing.T) {
	for _, tc := range []struct {
		tool string
		args string
		want bool
	}{
		{"claude", "upgrade", true},
		{"pi", "update --self", true},
		{"pi", "update self", true},
		{"pi", "update pi", true},
		{"pi", "update --extensions", false},
		{"pi", "update --models", false},
		{"pi", "update npm:example", false},
		{"codex", "update --help", false},
		{"codex", "", false},
	} {
		if got := agentSelfUpdate(tc.tool, strings.Fields(tc.args)); got != tc.want {
			t.Errorf("%s %s routed to Commander: %t", tc.tool, tc.args, got)
		}
	}
}

func TestActiveAgentDefersPackageUpdate(t *testing.T) {
	for service, tool := range agents {
		t.Run(tool, func(t *testing.T) {
			a := testApp(t)
			session := addSession(t, a, "demo", member{Service: service, Account: "agent", Key: jsonKey("agent")})
			a.session = &session
			dir := a.packageDir(tool)
			old := a.catalog.Packages[tool]
			entry := packageEntries[tool]
			executableFixture(t, filepath.Join(dir, entry), "exit 0")
			if tool == "pi" {
				executableFixture(t, filepath.Join(dir, "pi"), "exit 0")
			}
			mustWrite(t, filepath.Join(dir, ".commander-version"), []byte(old))
			node := filepath.Join(a.packageDir("node"), "bin/node")
			executableFixture(t, node, agentInstaller(entry))
			mustWrite(t, filepath.Join(a.packageDir("node"), ".commander-version"), []byte(a.catalog.Archives["node"].SHA256))
			version := "88.0.0"
			a.latest = func(_ context.Context, name string, _ catalog) (toolRelease, error) {
				if name == tool {
					return toolRelease{Version: version}, nil
				}
				return toolRelease{}, nil
			}
			func() {
				closeChat, err := a.prepareAgent(service)
				if err != nil {
					t.Fatal(err)
				}
				defer closeChat()
				if err := a.execute(tool, []string{"update"}); err != nil {
					t.Fatal(err)
				}
				if packageVersion(dir+".pending") != version || packageVersion(dir) != old {
					t.Fatal("did not stage the update beside the running agent")
				}
				executableFixture(t, node, "exit 99")
				closeOther, err := a.prepareAgent(service)
				if err != nil {
					t.Fatal("overlapping launch", err)
				}
				defer closeOther()
				if packageVersion(dir) != old {
					t.Fatal("replaced a running agent")
				}
				version = "89.0.0"
				if err := a.refreshTools(); err == nil {
					t.Fatal("missing download failure")
				}
			}()
			closeChat, err := a.prepareAgent(service)
			if err != nil {
				t.Fatal("offline launch with the staged update", err)
			}
			defer closeChat()
			if got := packageVersion(dir); got != "88.0.0" {
				t.Fatalf("launched version %q", got)
			}
			if _, err := os.Stat(dir + ".pending"); !os.IsNotExist(err) {
				t.Fatal("staged package left behind", err)
			}
		})
	}
}

func TestAgentActivationKeepsDownloadForRetry(t *testing.T) {
	a := testApp(t)
	const tool = "claude"
	dir := a.packageDir(tool)
	stage := t.TempDir()
	version := a.catalog.Packages[tool]
	for path, v := range map[string]string{dir: "0.0.1", dir + ".pending": "0.0.2", stage: version} {
		executableFixture(t, filepath.Join(path, packageEntries[tool]), "exit 0")
		mustWrite(t, filepath.Join(path, ".commander-version"), []byte(v))
	}
	blocker := dir + ".previous"
	mustWrite(t, blocker, []byte("fixture"))
	if err := a.publishAgentPackage(tool, stage); err == nil {
		t.Fatal("expected activation to fail")
	}
	if packageVersion(dir) != "0.0.1" || a.pendingAgentVersion(tool) != version {
		t.Fatal("failed activation lost the running or downloaded version")
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if err := a.installPackage(tool); err != nil || packageVersion(dir) != version || a.pendingAgentVersion(tool) != "" {
		t.Fatal("could not activate the download offline", err)
	}
}

func TestAgentCanStartDuringPackageDownload(t *testing.T) {
	a := testApp(t)
	const tool = "claude"
	entry := packageEntries[tool]
	executableFixture(t, filepath.Join(a.packageDir(tool), entry), "exit 0")
	version := filepath.Join(a.packageDir(tool), ".commander-version")
	mustWrite(t, version, []byte("0.0.1"))
	downloading := filepath.Join(a.root, "downloading")
	finish := filepath.Join(a.root, "finish")
	executableFixture(t, filepath.Join(a.packageDir("node"), "bin/node"),
		"touch "+quote(downloading)+"\nwhile ! test -e "+quote(finish)+"; do sleep 0.02; done\n"+
			agentInstaller(entry))
	installed := make(chan error, 1)
	go func() { installed <- a.installPackage(tool) }()
	defer func() {
		mustWrite(t, finish, nil)
		if err := <-installed; err != nil {
			t.Fatal(err)
		}
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(downloading); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("download did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	running, err := a.installationLock(tool+"-tool", true, false)
	if err != nil {
		t.Fatal("download blocked agent launch", err)
	}
	t.Cleanup(running)
	t.Cleanup(func() {
		if data, err := os.ReadFile(version); err != nil || string(data) != "0.0.1" {
			t.Error("replaced agent while running", err)
		}
	})
}

func TestExistingEndpointRunsInPi(t *testing.T) {
	a := testApp(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("unexpected endpoint login")
		}
		switch r.URL.Path {
		case "/v1/models":
			fmt.Fprint(w, `{"data":[
				{"id":"z-preferred","owned_by":"llamacpp","context_length":262144,"status":{"args":["--ctx-size","32768","--parallel","1"]}},
				{"id":"test-model","context_length":"unknown"},
				{"id":"z-active","owned_by":"llamacpp","context_length":262144,"meta":{"n_ctx":8192},"status":{"args":["--ctx-size","16384","--n-predict","1024"]}},
				{"id":"z-effort","owned_by":"llamacpp","status":{"value":"loaded"}},
				{"id":"z-openrouter","supported_parameters":["reasoning","max_tokens"],"reasoning":{"mandatory":true},"context_length":200000,"top_provider":{"context_length":131072,"max_completion_tokens":8192}},
				{"id":"z-optional","supported_parameters":["reasoning","reasoning_effort"],"reasoning":{"mandatory":false,"supported_efforts":["high","none"]},"endpoints":["/api/v1/batches","/api/v1/chat/completions"]},
				{"id":"z-optional:batch","endpoints":["/api/v1/batches"]},
				{"id":"~google/gemini-neon-latest","supported_parameters":["reasoning","reasoning_effort","max_tokens"],"reasoning":{"mandatory":true,"supported_efforts":["max","high","low"]},"top_provider":{"context_length":1048576,"max_completion_tokens":943718}},
				{"id":"z-proxy"}, {"id":"z-vllm","owned_by":"vllm","max_model_len":4096,"max_output_tokens":8192},
				{"id":"z-preferred"}]}`)
		case "/tokenize":
			var body struct {
				Model    string
				Effort   string `json:"reasoning_effort"`
				Messages []struct{ Role, Content string }
			}
			if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&body) != nil || body.Model != "z-vllm" ||
				len(body.Messages) != 1 || body.Messages[0].Role != "user" || body.Messages[0].Content != "." {
				t.Error("unexpected tokenizer request")
				http.Error(w, "bad request", 400)
				return
			}
			// Medium aliases high. Low and high have equal lengths but different IDs.
			id, ok := map[string]int{"none": 1, "low": 2, "high": 3, "medium": 3, "xhigh": 4}[body.Effort]
			if !ok {
				http.Error(w, "unsupported effort", 400)
				return
			}
			fmt.Fprintf(w, `{"tokens":[0,%d,9]}`, id)
		case "/props":
			if r.URL.Query().Get("autoload") != "false" {
				t.Error("template inspection can load a model")
			}
			switch r.URL.Query().Get("model") {
			case "z-active":
				fmt.Fprint(w, `{"chat_template":"{% if enable_thinking %}"}`)
			case "z-effort":
				fmt.Fprint(w, `{"chat_template_caps":{"reasoning_effort_levels":["low","high"]}}`)
			default:
				t.Error("inspected an unloaded model")
			}
		case "/model/info":
			fmt.Fprint(w, `{"data":[{"model_name":"z-proxy","model_info":{"supports_reasoning":true,"max_input_tokens":64000,"max_output_tokens":8000}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	m := member{Service: "litellm", Account: "old", Key: jsonKey("old")}
	mustWrite(t, filepath.Join(a.root, ".secrets/coding/litellm/old/endpoint.json"), encode(endpointLogin{URL: server.URL + "/v1", Key: "fixture"}))
	s := addSession(t, a, "demo", m)
	a.session = &s
	for _, alias := range []string{"openai-compatible=old", "litellm=old"} {
		ms, err := a.parseAccounts(alias)
		if err != nil || len(ms) != 1 || ms[0].id() != m.id() {
			t.Fatal(alias, ms, err)
		}
	}
	executableFixture(t, filepath.Join(a.packageDir("node"), "bin/node"), "exit 0")
	tmp := t.TempDir()
	cmd, err := a.codingCommand(m, tmp, tmp, nil, "")
	if err != nil || !contains(cmd.Args, "--approve") || !contains(cmd.Args, "--no-session") || argument(cmd.Args, "--provider") != "openai-compatible" || argument(cmd.Args, "--model") != "test-model" || !contains(cmd.Env, "COMMANDER_ENDPOINT_KEY=fixture") || !contains(cmd.Env, "PI_SKIP_VERSION_CHECK=1") {
		t.Fatal("incorrect pi command", err)
	}
	if scope := argument(cmd.Args, "--models"); scope != "openai-compatible/**" {
		t.Errorf("Pi model scope %q must include model IDs with slashes", scope)
	}
	b, err := os.ReadFile(filepath.Join(tmp, "models.json"))
	if err != nil || bytes.Contains(b, []byte("fixture")) || !bytes.Contains(b, []byte(server.URL)) {
		t.Fatal("invalid pi profile", err)
	}
	var registry struct {
		Providers map[string]struct{ Models []endpointModel }
	}
	if err := json.Unmarshal(b, &registry); err != nil {
		t.Fatal(err)
	}
	llamaCompat := object{"maxTokensField": "max_tokens", "supportsStore": false, "supportsDeveloperRole": false, "thinkingFormat": "qwen-chat-template", "thinkingTokenBudgetField": "thinking_budget_tokens"}
	wantModels := []endpointModel{
		{ID: "test-model", Name: "test-model"},
		{ID: "z-active", Name: "z-active", Reasoning: true, ContextWindow: 8192, MaxTokens: 1024, Compat: llamaCompat},
		{ID: "z-effort", Name: "z-effort", Reasoning: true,
			Compat:           object{"maxTokensField": "max_tokens", "supportsStore": false, "supportsDeveloperRole": false, "thinkingTokenBudgetField": "thinking_budget_tokens"},
			ThinkingLevelMap: object{"off": "none", "minimal": nil, "low": "low", "medium": nil, "high": "high", "xhigh": nil, "max": nil}},
		{ID: "z-openrouter", Name: "z-openrouter", Reasoning: true, ContextWindow: 131072, MaxTokens: 8192, Compat: object{"maxTokensField": "max_tokens", "thinkingFormat": "openrouter"},
			ThinkingLevelMap: object{"off": nil}},
		{ID: "z-optional", Name: "z-optional", Reasoning: true,
			ThinkingLevelMap: object{"off": "none", "minimal": nil, "low": nil, "medium": nil, "high": "high", "xhigh": nil, "max": nil}},
		{ID: "z-preferred", Name: "z-preferred", ContextWindow: 32768, Compat: llamaCompat},
		{ID: "z-proxy", Name: "z-proxy", Reasoning: true, ContextWindow: 64000, MaxTokens: 8000},
		{ID: "z-vllm", Name: "z-vllm", ContextWindow: 4096, MaxTokens: 4096, Reasoning: true,
			ThinkingLevelMap: object{"off": "none", "minimal": nil, "low": "low", "medium": nil, "high": "high", "xhigh": "xhigh", "max": nil}},
		{ID: "~google/gemini-neon-latest", Name: "~google/gemini-neon-latest", Reasoning: true, ContextWindow: 1048576, MaxTokens: 32768, Compat: object{"maxTokensField": "max_tokens"},
			ThinkingLevelMap: object{"off": nil, "minimal": nil, "low": "low", "medium": nil, "high": "high", "xhigh": nil, "max": "max"}},
	}
	if got := registry.Providers["openai-compatible"].Models; !reflect.DeepEqual(got, wantModels) {
		t.Fatalf("discovered models = %+v, want %+v", got, wantModels)
	}
	for _, tc := range []struct{ configured, want string }{
		{"z-preferred", "z-preferred"},
		{"unavailable", "test-model"},
	} {
		settings := fmt.Sprintf(`{"defaultModel":%q,"defaultThinkingLevel":"high"}`, tc.configured)
		if err = writeAgentConfig(t, a, "pi", settings); err != nil {
			t.Fatal(err)
		}
		home := t.TempDir()
		cmd, err = a.codingCommand(m, tmp, home, nil, settings)
		if err != nil || argument(cmd.Args, "--model") != tc.want {
			t.Fatalf("configured %s, want %s: %v", tc.configured, tc.want, err)
		}
		want := object{"defaultModel": tc.configured, "defaultThinkingLevel": "high", "packages": []any{"npm:pi-token-speed"}}
		raw, err := os.ReadFile(filepath.Join(home, "settings.json"))
		var got object
		if err != nil || json.Unmarshal(raw, &got) != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("pi settings = %s: %v", raw, err)
		}
	}
	home := t.TempDir()
	overrides := `{"endpointModels":{"old":{
		"test-model":{"contextWindow":32000,"maxTokens":8192,"reasoning":true},
		"z-active":{"maxTokens":2048,"reasoning":false},
		"~google/gemini-neon-latest":{"maxTokens":65536}
	},"other":{"test-model":{"maxTokens":1}}}}`
	if _, err := a.codingCommand(m, tmp, home, nil, overrides); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(home, "models.json"))
	if err != nil || json.Unmarshal(raw, &registry) != nil {
		t.Fatal("could not read overridden model registry", err)
	}
	updated := registry.Providers["openai-compatible"].Models
	if updated[0].ContextWindow != 32000 || updated[0].MaxTokens != 8192 || !updated[0].Reasoning || updated[1].Reasoning || updated[1].MaxTokens != 1024 {
		t.Fatalf("unexpected model overrides: %+v", updated)
	}
	if neon := updated[len(updated)-1]; neon.MaxTokens != 65536 || neon.ContextWindow != 1048576 {
		t.Fatalf("unexpected OpenRouter override: %+v", neon)
	}
	choicePath := filepath.Join(a.root, ".secrets", "coding", m.Service, m.selector(), "selection.json")
	legacy := filepath.Join(a.root, ".sessions", s.ID, "pi", m.selector()+".json")
	mustWrite(t, legacy, []byte(`{"model":"z-active","thinking":"off"}`))
	for _, tc := range []struct {
		saved, model, thinking string
		args                   []string
	}{
		{"", "z-active", "off", nil},
		{`{"model":"test-model","thinking":"high"}`, "test-model", "high", nil},
		{`{"model":"unavailable","thinking":"high"}`, "z-preferred", "", nil},
		{`{"model":"z-active","thinking":"invalid"}`, "z-active", "", nil},
		{`{"model":"z-active","thinking":"high"}`, "z-proxy", "", []string{"--model", "z-proxy"}},
		{`{"model":"z-active","thinking":"high"}`, "z-active", "low", []string{"--thinking", "low"}},
	} {
		if tc.saved != "" {
			mustWrite(t, choicePath, []byte(tc.saved))
		}
		home := t.TempDir()
		cmd, err := a.codingCommand(m, tmp, home, tc.args, `{"defaultModel":"z-preferred"}`)
		if err != nil || argument(cmd.Args, "--model") != tc.model || argument(cmd.Args, "--thinking") != tc.thinking ||
			!contains(cmd.Env, "COMMANDER_PI_SELECTION="+choicePath) || contains(cmd.Env, "COMMANDER_PI_EXPLICIT_SELECTION=1") != (len(tc.args) > 0) {
			t.Fatalf("saved selection %s, arguments %v: %v", tc.saved, tc.args, err)
		}
	}
}

func TestPiLargeCatalogStartup(t *testing.T) {
	a := testApp(t)
	var models []object
	for i := range 40 {
		models = append(models, object{"id": fmt.Sprintf("vendor/model%d", i)})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Write(encode(object{"data": models}))
	}))
	defer server.Close()
	m := member{Service: "litellm", Account: "test", Key: jsonKey("test")}
	useSession(t, a, "demo", m)
	mustWrite(t, filepath.Join(a.root, ".secrets/coding/litellm/test/endpoint.json"), encode(endpointLogin{URL: server.URL + "/v1"}))
	executableFixture(t, filepath.Join(a.packageDir("node"), "bin/node"), "exit 0")
	for _, tc := range []struct{ config, want string }{
		{"", `"header"`},
		{`{"quietStartup":false}`, "false"},
		{`{"quietStartup":true}`, "true"},
	} {
		home := t.TempDir()
		cmd, err := a.codingCommand(m, home, home, nil, tc.config)
		if err != nil {
			t.Fatal(err)
		}
		settings, err := agentSettings(cmd.before)
		if err != nil || string(settings["quietStartup"]) != tc.want {
			t.Fatalf("quietStartup = %s, want %s: %v", settings["quietStartup"], tc.want, err)
		}
	}
}

func TestVLLMRequiresDistinctTokenSequences(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/models":
			fmt.Fprint(w, `{"data":[{"id":"ignored","owned_by":"vllm"},{"id":"missing","owned_by":"vllm"},
				{"id":"invalid","owned_by":"vllm"},{"id":"disabled","owned_by":"vllm","supports_reasoning":false},
				{"id":"advertised","owned_by":"vllm","supports_reasoning":true},{"id":"other","max_model_len":4096}]}`)
		case "/api/tokenize":
			var body struct{ Model string }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			switch body.Model {
			case "ignored":
				fmt.Fprint(w, `{"tokens":[1,2]}`)
			case "missing":
				http.NotFound(w, r)
			case "invalid":
				fmt.Fprint(w, `{"tokens":"invalid"}`)
			default:
				t.Errorf("unnecessary probe for %q", body.Model)
			}
		default:
			t.Errorf("unexpected request to %s", r.URL.Path)
		}
	}))
	defer server.Close()
	e := endpointLogin{URL: server.URL + "/api/v1/"}
	models, err := e.models()
	if err != nil {
		t.Fatal(err)
	}
	e.applyTemplates(models)
	for id, model := range models {
		if model.ThinkingLevelMap != nil || model.Reasoning != (id == "advertised") {
			t.Errorf("unexpected reasoning for %s: %+v", id, model)
		}
	}
}

func TestLlamaSlotContext(t *testing.T) {
	for _, tc := range []struct {
		runtime int
		flags   string
		want    int
	}{
		{4096, "--ctx-size 8192 --parallel 2", 4096},
		{0, "--ctx-size 8192 --parallel 2", 4096},
		{0, "-c=8192 -np 2 --kv-unified", 8192},
		{0, "--ctx-size 8192 --parallel 2 --kv-unified-per-slot 1024", 1024},
		{0, "--ctx-size=32768", 32768},
		{0, "--ctx-size auto", 0},
		{0, "-c 9999999999999999999999999999", 0},
	} {
		if got := llamaSlotContext(tc.runtime, strings.Fields(tc.flags)); got != tc.want {
			t.Errorf("runtime %d, %s: got %d, want %d", tc.runtime, tc.flags, got, tc.want)
		}
	}
}

func TestPiSelectionEvents(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Pi uses Node to load extensions")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "choice.json")
	mustWrite(t, filepath.Join(dir, "selection.mjs"), piSelectionExtension)
	mustWrite(t, filepath.Join(dir, "models.json"), []byte(`{"providers":{"openai-compatible":{"models":[{"id":"first"},{"id":"second","contextWindow":4096,"maxTokens":2000},{"id":"manual","maxTokens":512},{"id":"costly","maxTokens":32768}]}}}`))
	const script = `
import register from "./selection.mjs";
import { readFileSync } from "node:fs";
import assert from "node:assert/strict";
const handlers = {};
let thinking = "medium";
register({ on: (name, handler) => handlers[name] = handler, getThinkingLevel: () => thinking });
let status;
const notices = [];
let usage = { tokens: 3072, contextWindow: 4096 };
const ctx = { hasUI: true, getContextUsage: () => usage, model: { provider: "openai-compatible", id: "first" },
	ui: { setStatus: (_, value) => status = value, notify: text => notices.push(text) } };
const request = fields => handlers.before_provider_request({ payload: { model: ctx.model.id, messages: [], ...fields } }, ctx);
const end = (stopReason, role = "assistant") => handlers.message_end({ message: { ...ctx.model, role, model: ctx.model.id, stopReason, usage: { output: 48 } } }, ctx);
const saved = () => JSON.parse(readFileSync(process.env.COMMANDER_PI_SELECTION, "utf8"));
handlers.session_start({ reason: "startup" }, ctx);
assert.deepEqual(saved(), { model: "first", thinking: "medium" });
assert.equal(status, "context unknown · output server default");
assert.deepEqual(request({ max_completion_tokens: 16384, reasoning_effort: "low" }), { model: "first", messages: [], reasoning_effort: "low" });
end("stop");
end("error");
end("length", "toolResult");
assert.equal(notices.length, 0);
end("length");
assert.match(notices[0], /server default.*48 output tokens/);
ctx.model.id = "second";
handlers.model_select({}, ctx);
assert.equal(saved().model, "second");
assert.equal(status, "context 4096 · output 2000");
assert.equal(request({ max_tokens: 1600 }), undefined);
assert.equal(status, "context 4096 · output 1600");
end("length");
assert.match(notices[1], /requested up to 1600/);
assert.equal(request({ max_tokens: 1 }).max_tokens, 512);
assert.equal(status, "context 4096 · output 512");
thinking = "low";
handlers.thinking_level_select({}, ctx);
ctx.model.id = "stale";
handlers.session_start({ reason: "reload" }, ctx);
handlers.session_start({ reason: "startup" }, ctx);
assert.deepEqual(saved(), { model: "second", thinking: "low" });
ctx.model.id = "manual";
process.env.COMMANDER_PI_EXPLICIT_SELECTION = "1";
thinking = "off";
handlers.session_start({ reason: "startup" }, ctx);
assert.deepEqual(saved(), { model: "manual", thinking: "off" });
usage.tokens = 10;
assert.equal(request({ max_completion_tokens: 1 }).max_completion_tokens, 512);
usage.tokens = 4096;
assert.equal(request({ max_completion_tokens: 1 }), undefined);
usage.tokens = null;
assert.equal(request({ max_completion_tokens: 1 }), undefined);
ctx.model.id = "costly";
handlers.model_select({}, ctx);
const refuse = errorMessage => handlers.message_end({ message: { ...ctx.model, role: "assistant", model: ctx.model.id, stopReason: "error", errorMessage } }, ctx);
const credit = '402: {"message":"Add credits, or lower max_tokens or prompt size."}';
assert.equal(request({ max_completion_tokens: 32768 }), undefined);
assert.equal(refuse("402: no credit left"), undefined);
assert.equal(refuse("500: max_tokens"), undefined);
assert.equal(request({ max_completion_tokens: 32768 }), undefined);
for (const limit of [16384, 8192, 4096, 2048, 1024]) {
	assert.match(refuse(credit).message.errorMessage, new RegExp(limit * 2 + " output tokens.*try your request again"));
	assert.equal(request({ max_completion_tokens: 32768 }).max_completion_tokens, limit);
	assert.equal(status, "context unknown · output " + limit);
}
assert.equal(refuse(credit), undefined);
assert.equal(request({ max_completion_tokens: 500 }), undefined);
handlers.before_agent_start({}, ctx);
assert.equal(request({ max_completion_tokens: 32768 }), undefined);
assert.equal(status, "context unknown · output 32768");
ctx.model.provider = "other";
handlers.model_select({}, ctx);
assert.equal(status, undefined);
assert.equal(refuse(credit), undefined);
assert.equal(request({ max_tokens: 1 }), undefined);`
	cmd := exec.Command(node, "--input-type=module", "-e", script)
	cmd.Dir = dir
	cmd.Env = []string{"COMMANDER_PI_SELECTION=" + path, "PI_CODING_AGENT_DIR=" + dir}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Pi selection events: %s: %v", out, err)
	}
}

func TestBundledPiTokenSpeed(t *testing.T) {
	const source = "npm:pi-token-speed"
	other := "npm:pi-token-speed-extra"
	filter := object{"source": source + "@" + piTokenSpeedVersion, "extensions": []any{"src/index.ts"}}
	for _, tc := range []struct {
		packages, want []any
		bundled        bool
	}{
		{nil, []any{source}, true},
		{[]any{other}, []any{other, source}, true},
		{[]any{other, source}, []any{other, source}, true},
		{[]any{filter}, []any{filter}, true},
		{[]any{source + "@next"}, []any{source + "@next"}, false},
	} {
		home := t.TempDir()
		settings := map[string]json.RawMessage{}
		if tc.packages != nil {
			settings["packages"] = encode(tc.packages)
		}
		if err := installPiTokenSpeed(home, settings); err != nil {
			t.Fatal(err)
		}
		var got []any
		if err := json.Unmarshal(settings["packages"], &got); err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("packages = %v, want %v: %v", got, tc.want, err)
		}
		dir := filepath.Join(home, "npm", "node_modules", "pi-token-speed")
		data, err := os.ReadFile(filepath.Join(dir, "package.json"))
		if !tc.bundled {
			if !os.IsNotExist(err) {
				t.Fatal("seeded the bundled version over an explicit npm tag")
			}
			continue
		}
		var manifest struct {
			Name    string
			Version string
			Pi      struct{ Extensions []string }
		}
		if err != nil || json.Unmarshal(data, &manifest) != nil || manifest.Name != "pi-token-speed" || manifest.Version != piTokenSpeedVersion || len(manifest.Pi.Extensions) != 1 {
			t.Fatal("bundled extension manifest missing or invalid", err)
		}
		if _, err := os.Stat(filepath.Join(dir, manifest.Pi.Extensions[0])); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUpdateInstalledToolsOnlyAndPreserveWorkingVersion(t *testing.T) {
	a := testApp(t)
	search := filepath.Join(a.root, "tools", ".cache", "pi-bin", "rg")
	mustWrite(t, search, []byte("shared search tool"))
	old := a.catalog.Archives["gh"]
	body := tarBytes(t, []*tar.Header{{Name: "pkg/bin/gh", Mode: 0755, Size: 3, Typeflag: tar.TypeReg}}, []string{"new"})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/2.200.0") {
			http.NotFound(w, r)
			return
		}
		w.Write(body)
	}))
	defer server.Close()
	old.URL = server.URL + "/" + old.Version
	a.catalog.Archives["gh"] = old
	mustWrite(t, filepath.Join(a.packageDir("gh"), "bin/gh"), []byte("old"))
	os.Chmod(filepath.Join(a.packageDir("gh"), "bin/gh"), 0755)
	mustWrite(t, filepath.Join(a.packageDir("gh"), ".commander-version"), []byte(old.SHA256))
	var checks []string
	var lock sync.Mutex
	version := "2.200.0"
	a.latest = func(_ context.Context, name string, _ catalog) (toolRelease, error) {
		lock.Lock()
		defer lock.Unlock()
		checks = append(checks, name)
		return toolRelease{Version: version, SHA256: fmt.Sprintf("%x", sha256.Sum256(body))}, nil
	}
	if err := a.refreshTools(); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(search); err != nil || string(b) != "shared search tool" {
		t.Fatal("updating gh removed Pi's search tool", err)
	}
	if strings.Join(checks, ",") != "gh" {
		t.Fatal(checks)
	}
	version = "2.201.0"
	a.latest = func(context.Context, string, catalog) (toolRelease, error) {
		return toolRelease{Version: version, SHA256: strings.Repeat("a", 64)}, nil
	}
	if err := a.refreshTools(); err == nil {
		t.Fatal("missing update failure")
	}
	fresh, err := newApp(a.root, os.Stdin, io.Discard, io.Discard)
	if err != nil || fresh.catalog.Archives["gh"].Version != "2.200.0" {
		t.Fatal("lost working catalog", err)
	}
	b, _ := os.ReadFile(filepath.Join(a.packageDir("gh"), "bin/gh"))
	if string(b) != "new" {
		t.Fatal("lost working binary")
	}
	if _, err = os.Stat(a.packageDir("pi")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("installed unused pi")
	}
}

func TestGcloudUpdatesUseThePublishedArchive(t *testing.T) {
	c := toolCatalog.copy()
	for _, version := range []string{"900.0.0", "901.0.0"} {
		c.apply("gcloud", toolRelease{Version: version, SHA256: strings.Repeat("a", 64)})
		spec := c.Archives["gcloud"]
		if spec.Version != version || !strings.Contains(spec.URL, "/google-cloud-cli-linux-") {
			t.Fatal("unexpected gcloud download", spec)
		}
	}
}
