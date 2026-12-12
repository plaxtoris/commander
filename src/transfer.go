package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
)

func hasLogin(service string, state object, m member) bool {
	if codingService(service) || tokenService(service) || service == "gcloud" {
		_, ok := state[m.selector()]
		return ok
	}
	if service == "github" {
		host, user := m.github()
		entry := obj(state[host])
		_, ok := obj(entry["users"])[user]
		return ok || entry["user"] == user
	}
	var rows []any
	key := "name"
	switch service {
	case "azure":
		rows = list(obj(state["profile"])["subscriptions"])
		key = "id"
	case "office":
		rows = list(state["connections"])
	case "hetzner":
		rows = list(state["contexts"])
	}
	for _, row := range rows {
		if obj(row)[key] == m.selector() {
			return true
		}
	}
	return false
}

func normalizeArchive(p profileArchive) (profileArchive, error) {
	if p.Format != "commander-profile" || p.Version != 2 || p.Profile.Active != nil {
		return p, errFormat
	}
	if p.Memory != nil {
		if err := validateMemory([]byte(*p.Memory)); err != nil {
			return p, err
		}
	}
	if p.SSH != nil {
		if err := p.SSH.validate(); err != nil {
			return p, err
		}
	}
	if err := p.CodingConfigs.validate(); err != nil {
		return p, err
	}
	if err := validateSelections(p.Profile); err != nil {
		return p, err
	}
	if p.Accounts == nil {
		p.Accounts = []member{}
	}
	if err := validateMembers(p.Accounts); err != nil {
		return p, err
	}
	grouped := map[string][]member{}
	named := 0
	for _, m := range p.Accounts {
		grouped[m.Service] = append(grouped[m.Service], m)
		if name, ok := p.LoginNames[m.id()]; ok {
			if !validName(name) {
				return p, errFormat
			}
			named++
		}
	}
	if named != len(p.LoginNames) || len(grouped) != len(p.Logins) {
		return p, errFormat
	}
	if len(p.Claude) > 0 {
		selected := map[string]bool{}
		for _, m := range p.sessionAccounts() {
			if m.Service == "claude" {
				selected[m.selector()] = true
			}
		}
		for key, login := range p.Claude {
			if !selected[key] || obj(p.Logins["claude"][key])["type"] != "native" || !login.valid() {
				return p, errFormat
			}
		}
	}
	for service, members := range grouped {
		state := p.Logins[service]
		selected, err := selectLogins(service, state, members)
		if err != nil || !reflect.DeepEqual(selected, state) {
			return p, errFormat
		}
	}
	return p, nil
}

func (a *app) archiveSessions(sessions []session, memory *string) (profileArchive, error) {
	p := profileArchive{
		Format: "commander-profile", Version: 2, Accounts: []member{}, Memory: memory,
		Profile:    selections{Version: 1, Profiles: map[string][]member{}, Scopes: map[string][]string{}},
		Logins:     map[string]object{},
		LoginNames: loginNames{},
	}
	store := newStorage(a.root)
	aliases, err := store.loginNames()
	if err != nil {
		return p, err
	}
	grouped := map[string][]member{}
	seen := map[string]bool{}
	for _, s := range sessions {
		p.Profile.Profiles[s.Name], p.Profile.Scopes[s.Name] = s.Accounts, s.Repositories
		for _, m := range s.Accounts {
			if !seen[m.id()] {
				seen[m.id()] = true
				if name := aliases[m.id()]; name != "" {
					p.LoginNames[m.id()] = name
				}
				p.Accounts = append(p.Accounts, m)
				grouped[m.Service] = append(grouped[m.Service], m)
			}
		}
	}
	configs, err := store.codingConfigs()
	if err != nil {
		return p, err
	}
	p.CodingConfigs = configs
	for service, members := range grouped {
		state, err := store.state(service, members...)
		if err != nil {
			return p, err
		}
		for _, m := range members {
			if !hasLogin(service, state, m) {
				return p, errors.New(m.label() + " has no saved login; sign in again or remove it from the session")
			}
		}
		p.Logins[service], err = selectLogins(service, state, members)
		if err != nil {
			return p, err
		}
	}
	for key, record := range p.Logins["claude"] {
		if obj(record)["type"] != "native" {
			continue
		}
		login, err := store.claudeSession(key)
		if err != nil {
			return p, err
		}
		if login.valid() {
			if p.Claude == nil {
				p.Claude = map[string]claudeSession{}
			}
			p.Claude[key] = login
		}
	}
	if err := store.checkAgentSnapshot(); err != nil {
		return p, err
	}
	return normalizeArchive(p)
}

var errEmptyArchive = errors.New("the archive is empty")

func (p profileArchive) hasProfile() bool {
	return len(p.Profile.Profiles) > 0 || p.Memory != nil || len(p.CodingConfigs) > 0
}

func (p profileArchive) empty() bool {
	return !p.hasProfile() && p.SSH == nil
}

// Older archives can include logins outside the exported sessions.
func (p profileArchive) sessionAccounts() []member {
	used := map[string]bool{}
	for _, members := range p.Profile.Profiles {
		for _, m := range members {
			used[m.id()] = true
		}
	}
	var accounts []member
	for _, m := range p.Accounts {
		if used[m.id()] {
			accounts = append(accounts, m)
		}
	}
	return accounts
}

func (p profileArchive) contents(accounts int) string {
	var items []string
	if len(p.Profile.Profiles) > 0 {
		items = append(items, count(len(p.Profile.Profiles), "session"), count(accounts, "account"))
	}
	if p.Memory != nil {
		items = append(items, "memory")
	}
	if len(p.CodingConfigs) > 0 {
		items = append(items, "agent settings")
	}
	if p.SSH != nil {
		items = append(items, "~/.ssh")
	}
	return strings.Join(items, ", ")
}

// Use the local catalog for this machine. A ZIP can select accounts, never
// commands, download sources or versions.
func (p profileArchive) requiredTools() []string {
	need := map[string]bool{}
	for _, m := range p.sessionAccounts() {
		name := agents[m.Service]
		if name == "" {
			name = serviceTools[m.Service]
		}
		if _, ok := toolDependencies[name]; ok {
			need[name] = true
		}
	}
	for _, repos := range p.Profile.Scopes {
		if len(repos) > 0 && !need["gh"] {
			need["git"] = true
		}
	}
	var tools []string
	for _, name := range managedTools {
		if need[name] {
			tools = append(tools, name)
		}
	}
	return tools
}

func (p profileArchive) loginHint() string {
	var included, missing int
	for _, m := range p.sessionAccounts() {
		if m.Service != "claude" || obj(p.Logins["claude"][m.selector()])["type"] != "native" {
			continue
		}
		if _, ok := p.Claude[m.selector()]; ok {
			included++
		} else {
			missing++
		}
	}
	if missing > 0 {
		return count(missing, "claude account") + " · sign in again"
	}
	if included > 0 {
		return count(included, "claude subscription") + " included"
	}
	return ""
}

func (p profileArchive) preview() string {
	lines := []string{p.contents(len(p.sessionAccounts()))}
	if hint := p.loginHint(); hint != "" {
		lines = append(lines, hint)
	}
	if tools := p.requiredTools(); len(tools) > 0 {
		for i, tool := range tools {
			tools[i] = toolLabel(tool)
		}
		lines = append(lines, "check and install · "+strings.Join(tools, ", "))
	}
	return strings.Join(lines, " · ")
}

func (p profileArchive) files(accounts []member) (map[string][]byte, error) {
	files := map[string][]byte{}
	for name, members := range p.Profile.Profiles {
		id, err := newSessionID()
		if err != nil {
			return nil, err
		}
		s := session{ID: id, Name: name, Accounts: members, Repositories: p.Profile.Scopes[name]}
		if err := s.validate(); err != nil {
			return nil, err
		}
		files[filepath.Join(".sessions", id, "session.json")] = encode(s)
	}
	names := loginNames{}
	grouped := map[string][]member{}
	for _, m := range accounts {
		grouped[m.Service] = append(grouped[m.Service], m)
		if login, ok := p.Claude[m.selector()]; m.Service == "claude" && ok {
			if !login.valid() || obj(p.Logins["claude"][m.selector()])["type"] != "native" {
				return nil, errFormat
			}
			dir := filepath.Join(".secrets", "coding", "claude", m.selector(), "native")
			files[filepath.Join(dir, ".credentials.json")] = encode(object{"claudeAiOauth": login.OAuth})
			if login.Identity != nil || login.Onboarded {
				files[filepath.Join(dir, ".claude.json")] = encode(login.claudeProfile)
			}
		}
		if name := p.LoginNames[m.id()]; name != "" {
			names[m.id()] = name
		}
	}
	for service, members := range grouped {
		state, err := selectLogins(service, p.Logins[service], members)
		if err != nil {
			return nil, err
		}
		logins, err := encodeLogins(service, state)
		if err != nil {
			return nil, err
		}
		for name, data := range logins {
			files[filepath.Join(".secrets", name)] = data
		}
	}
	if len(names) > 0 {
		files[filepath.Join(".secrets", loginNamesFile)] = encode(names)
	}
	if len(p.CodingConfigs) > 0 {
		files[filepath.Join(".secrets", codingConfigFile)] = encode(p.CodingConfigs)
	}
	if p.Memory != nil {
		files["MEMORY.md"] = []byte(*p.Memory)
	}
	return files, nil
}

func (a *app) restoreArchive(p profileArchive) error {
	if p.empty() {
		return errEmptyArchive
	}
	if !p.hasProfile() {
		return p.SSH.restore(a.sshDir())
	}
	accounts := p.sessionAccounts()
	files, err := p.files(accounts)
	if err != nil {
		return err
	}
	unlock, err := a.lock("native")
	if err != nil {
		return errors.New("saved logins are in use. close open sessions and retry import")
	}
	defer unlock()
	for _, name := range []string{"sessions", "coding-config", "memory", "health"} {
		unlock, err := a.waitLock(name)
		if err != nil {
			return err
		}
		defer unlock()
	}
	dirs, err := os.ReadDir(filepath.Join(a.root, ".sessions"))
	if err != nil {
		return err
	}
	var retired []session
	for _, d := range dirs {
		if !d.IsDir() || !sessionID.MatchString(d.Name()) {
			continue
		}
		// Incomplete sessions may still own a chat or a container.
		path := filepath.Join(a.root, ".sessions", d.Name(), ".lock")
		if err := noSymlinks(a.root, path); err != nil {
			return err
		}
		unlock, err := fileLock(path, false, false)
		if err != nil {
			name := d.Name()
			if s, err := a.readSession(name); err == nil {
				name = s.Name
			}
			return fmt.Errorf("session %s is in use. close it and retry import", name)
		}
		defer unlock()
		retired = append(retired, session{ID: d.Name()})
	}
	for _, service := range []string{"codex", "claude"} {
		logins, err := a.codingAccounts(service)
		if err != nil {
			return err
		}
		for _, login := range logins {
			unlock, err := a.nativeLoginLock(login.member, false)
			if err != nil {
				return err
			}
			defer unlock()
		}
	}
	return a.replaceProfile(files, retired, p.SSH)
}

func (a *app) transfer(args []string) error {
	if len(args) > 2 {
		return errors.New("usage: commander export [SESSION] or commander import [FILE.zip]")
	}
	if !a.terminal() {
		return errors.New("open a terminal to enter the archive password")
	}
	if err := a.ensure(); err != nil {
		return err
	}
	var message string
	var err error
	if args[0] == "import" {
		path := ""
		if len(args) == 2 {
			path = args[1]
		}
		message, err = a.importArchive(path)
	} else if len(args) == 1 {
		message, err = a.chooseExport()
	} else {
		var s session
		if s, err = a.findSession(args[1]); err == nil {
			name := "commander.zip"
			if workspaceName(s.Name) {
				name = s.Name + ".zip"
			}
			includeSSH := false
			if a.hasSSH() {
				includeSSH, err = a.sshChoice(view{title: "export", info: name, keys: "[space] toggle  [enter] export  [esc] cancel"}, sshExportLabel, "enter")
				if err != nil {
					return err
				}
			}
			message, err = a.exportArchive(name, []string{s.ID}, true, includeSSH)
		}
	}
	a.clear()
	if err == nil {
		fmt.Fprintln(a.out, message)
	}
	return err
}

const importWarning = "this permanently deletes all local sessions, logins, chat history, memory and agent settings."
const sshExportLabel = "~/.ssh (includes private keys)"

func checkbox(label string, on bool) row {
	box := "[ ] "
	if on {
		box = "[x] "
	}
	return row{pick: true, line: uiLine{{box + label, ""}}}
}

func (a *app) sshChoice(v view, label, confirm string) (bool, error) {
	selected := false
	at := len(v.rows)
	v.rows = append(v.rows, row{})
	for {
		v.rows[at] = checkbox(label, selected)
		key, _, err := a.list(v, at)
		if err != nil {
			return false, err
		}
		switch key {
		case "esc", "q", "n":
			return false, errCancelled
		case "space":
			selected = !selected
		case confirm:
			return selected, nil
		}
	}
}

func (a *app) chooseExport() (string, error) {
	sessions, err := a.sessions()
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(sessions)+1)
	for _, s := range sessions {
		names = append(names, s.Name)
	}
	memoryPath := filepath.Join(a.root, "MEMORY.md")
	if err = noSymlinks(a.root, memoryPath); err != nil {
		return "", err
	}
	_, err = os.Stat(memoryPath)
	hasMemory := err == nil
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if hasMemory {
		names = append(names, "MEMORY.md")
	}
	configs, err := newStorage(a.root).codingConfigs()
	if err != nil {
		return "", err
	}
	profileItems := len(names)
	hasSSH := a.hasSSH()
	if hasSSH {
		names = append(names, sshExportLabel)
	}
	if len(names) == 0 {
		if len(configs) > 0 {
			return a.exportArchive(filepath.Join(a.root, "commander.zip"), nil, false, false)
		}
		return "", errors.New("no sessions, memory or agent settings to export")
	}
	selected := make([]bool, len(names))
	for i := range profileItems {
		selected[i] = true
	}
	at := 0
	notice, tone := "", "2"
	if len(configs) > 0 {
		notice, tone = "includes shared agent settings", "2"
	}
	for {
		rows := make([]row, len(names))
		for i, name := range names {
			rows[i] = checkbox(name, selected[i])
		}
		keys := "[space] toggle  [a] all / none  [enter] export  [esc] cancel"
		if hasSSH {
			keys = "[space] toggle  [a] sessions / memory  [enter] export  [esc] cancel"
		}
		hint := notice
		for i, s := range sessions {
			if selected[i] && len(s.Accounts) > 0 {
				if hint != "" {
					hint += " · "
				}
				hint += "selected logins are encrypted in the zip"
				break
			}
		}
		key, i, err := a.list(view{title: "export", info: "commander.zip", keys: keys, notice: hint, tone: tone, rows: rows}, at)
		if err != nil {
			return "", err
		}
		at = i
		switch key {
		case "esc", "q":
			return "", errCancelled
		case "space":
			selected[i] = !selected[i]
		case "a":
			all := true
			for _, on := range selected[:profileItems] {
				all = all && on
			}
			for i := range profileItems {
				selected[i] = !all
			}
		case "enter":
			var ids []string
			for i, s := range sessions {
				if selected[i] {
					ids = append(ids, s.ID)
				}
			}
			memory := hasMemory && selected[len(sessions)]
			includeSSH := hasSSH && selected[profileItems]
			if len(ids) > 0 || memory || len(configs) > 0 || includeSSH {
				return a.exportArchive(filepath.Join(a.root, "commander.zip"), ids, memory, includeSSH)
			}
			notice, tone = "select at least one item", "33"
		}
	}
}

func (a *app) exportArchive(name string, ids []string, memory, includeSSH bool) (string, error) {
	path, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(path)
	replace := err == nil
	if replace && !info.Mode().IsRegular() {
		return "", errors.New(path + " exists and is not a file")
	}
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if replace && !a.ask("replace "+filepath.Base(path)+"?") {
		return "", errCancelled
	}
	password, err := a.password("archive password", true)
	if err != nil {
		return "", err
	}
	progress := a.progress("export", "profile", "archive")
	progress.set("profile", "preparing", "")
	payload, err := a.exportSnapshot(ids, memory)
	if err != nil {
		return "", err
	}
	var skipped int
	if includeSSH {
		payload.SSH, skipped, err = readSSH(a.sshDir())
		if err != nil {
			return "", err
		}
	}
	if payload.empty() {
		return "", errors.New("no sessions, memory or agent settings to export")
	}
	progress.set("profile", "ready", "")
	progress.set("archive", "saving", "")
	if err = writeArchive(path, payload, password, replace); err != nil {
		return "", err
	}
	progress.set("archive", "saved", "")
	message := "exported " + payload.contents(len(payload.Accounts)) + " to " + clean(path)
	if hint := payload.loginHint(); hint != "" {
		message += " · " + hint
	}
	if skipped > 0 {
		message += fmt.Sprintf(" (skipped %d links or special files)", skipped)
	}
	return message, nil
}

// Share the native lock with running tools and serialize the short snapshot
// with credential refreshes that write more than one file.
func (a *app) exportSnapshot(ids []string, includeMemory bool) (profileArchive, error) {
	unlock, err := a.installationLock("native", true, false)
	if err != nil {
		return profileArchive{}, fmt.Errorf("saved logins are being updated; retry export: %w", err)
	}
	defer unlock()
	release, err := a.credentialLock("write")
	if err != nil {
		return profileArchive{}, err
	}
	defer release()
	sessions := make([]session, 0, len(ids))
	releaseSessions, err := a.waitLock("sessions")
	if err != nil {
		return profileArchive{}, err
	}
	defer releaseSessions()
	for _, id := range ids {
		s, err := a.readSession(id)
		if err != nil {
			return profileArchive{}, err
		}
		sessions = append(sessions, s)
	}
	var memory *string
	if includeMemory {
		path := filepath.Join(a.root, "MEMORY.md")
		if err = noSymlinks(a.root, path); err != nil {
			return profileArchive{}, err
		}
		data, err := os.ReadFile(path)
		if err == nil {
			text := string(data)
			memory = &text
		} else if !os.IsNotExist(err) {
			return profileArchive{}, err
		}
	}
	return a.archiveSessions(sessions, memory)
}

func (a *app) chooseImportPath() (string, error) {
	entries, err := os.ReadDir(a.root)
	if err != nil {
		return "", err
	}
	var names, labels []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.Type().IsRegular() && !strings.HasPrefix(name, ".") && strings.EqualFold(filepath.Ext(name), ".zip") {
			names = append(names, name)
			labels = append(labels, clean(name))
		}
	}
	if len(names) > 0 {
		i, err := a.choose("import", append(labels, "+ enter a path"), 0)
		if err != nil {
			return "", err
		}
		if i < len(names) {
			return filepath.Join(a.root, names[i]), nil
		}
	}
	return a.prompt("zip path", "", completePath)
}

func (a *app) importArchive(path string) (string, error) {
	var err error
	if path == "" {
		if path, err = a.chooseImportPath(); err != nil {
			return "", err
		}
	}
	if path, err = archivePath(path); err != nil {
		return "", err
	}
	password, err := a.password("archive password", false)
	if err != nil {
		return "", err
	}
	a.progress("import", "archive").set("archive", "opening", "")
	p, err := readArchive(path, password)
	if err != nil {
		return "", err
	}
	if p.empty() {
		return "", errEmptyArchive
	}
	summary := p.preview()
	if p.SSH == nil {
		a.clearHeading("import")
		fmt.Fprintf(a.out, "\n  %s\n  %s\n\n", clean(filepath.Base(path)), summary)
		fmt.Fprintln(a.out, "  "+importWarning)
		fmt.Fprintln(a.out, "  only the contents of this archive will be restored. project files and installed tools stay.")
		fmt.Fprintln(a.out)
		if !a.ask("delete and import?") {
			return "", errCancelled
		}
	} else {
		label := "restore ~/.ssh"
		if a.hasSSH() {
			label += " (replace matches)"
		}
		v := view{title: "import", info: clean(filepath.Base(path)), keys: "[space] toggle  [y] import  [esc] cancel"}
		width, _ := a.dimensions()
		for _, line := range (uiLine{{summary, ""}}).wrap(max(1, width-4)) {
			v.rows = append(v.rows, row{line: line})
		}
		if p.hasProfile() {
			v.notice = importWarning
			v.keys = "[space] toggle  [y] delete and import  [esc] cancel"
		}
		includeSSH, err := a.sshChoice(v, label, "y")
		if err != nil {
			return "", err
		}
		if !includeSSH {
			p.SSH = nil
			if p.empty() {
				return "", errCancelled
			}
		}
	}
	return a.importProfile(p)
}

// Commit the profile first. A failed download can then be retried without
// asking for the password or replacing the imported accounts again.
func (a *app) importProfile(p profileArchive) (string, error) {
	tools := p.requiredTools()
	progress := a.progress("import", append([]string{"profile"}, tools...)...)
	progress.set("profile", "restoring", "")
	if err := a.restoreArchive(p); err != nil {
		return "", err
	}
	progress.set("profile", "restored", "")
	result := "imported " + p.contents(len(p.sessionAccounts()))
	if hint := p.loginHint(); hint != "" {
		result += " · " + hint
	}
	if len(tools) == 0 {
		return result, nil
	}
	if err := a.syncTools(progress, tools, true); err != nil {
		var failed []string
		for _, s := range progress.items[1:] {
			if s.failed() || s.active() {
				failed = append(failed, toolLabel(s.Name))
			}
		}
		return result + " · check " + strings.Join(failed, ", ") + " · retry with commander update", nil
	}
	return result + " · " + count(len(tools), "tool") + " ready", nil
}
