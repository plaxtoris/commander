package main

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

const homeKeys = "[enter] start  [n] new  [e] edit  [r] rename session  [d] delete"

type menuAction struct{ key, label string }

func menuService(service string) string {
	name := serviceName(service)
	if agent := agents[service]; agent != "" && agent != name {
		return agent + " · " + name
	}
	return name
}

func (a *app) actions(title string, actions []menuAction) (string, error) {
	labels := make([]string, len(actions))
	for i, action := range actions {
		labels[i] = action.label
	}
	i, err := a.choose(title, labels, 0)
	if err != nil {
		return "", err
	}
	return actions[i].key, nil
}

func (a *app) menu(showCommanderUpdate bool) error {
	title := ""
	if a.session != nil {
		title = "session " + a.session.Name
	}
	admin := a.admin()
	updates := func() menuUpdates { return admin.menuUpdates(showCommanderUpdate) }
	notice, tone, focus, at := "", "", admin.lastSession(), 0
	var checking <-chan struct{}
	manualCheck := false
	check := true
	var restore func()
	defer func() {
		if restore != nil {
			restore()
		}
	}()
	for {
		all, err := admin.sessions()
		if err != nil {
			return err
		}
		aliases, err := newStorage(a.root).loginNames()
		if err != nil {
			return err
		}
		states := admin.health()
		if check {
			checking, check = admin.checkHealth(all, states), false
		}
		names, hasAccounts := 0, false
		for _, s := range all {
			hasAccounts = hasAccounts || len(s.Accounts) > 0
			names = max(names, min(24, textWidth(s.Name)))
		}
		// Keep space for the agent even beside a long session name.
		rows := []row{}
		for i, s := range all {
			if a.session != nil && s.ID == a.session.ID {
				title = "session " + s.Name
			}
			used := s.summary(aliases)
			warning := len(healthIssues(s, states)) > 0
			r := row{pick: true}
			r.label = func(width int) uiLine {
				name := pad(s.Name, min(names, width/3))
				if warning {
					return uiLine{{name, "1"}, {" ! ", "33"}, {used, "2"}}
				}
				return uiLine{{name, "1"}, {"   " + used, "2"}}
			}
			r.detail = func(width int) []uiLine {
				groups := s.groups(aliases)
				scope := groups[:0]
				for _, g := range groups {
					switch g.label {
					case "github", "repositories":
						scope = append(scope, g)
					case "accounts", "codex", "claude", serviceName("litellm"):
						// Already shown on the session row.
					default:
						if len(groups) <= 3 {
							scope = append(scope, g)
						}
					}
				}
				return groupLines(scope, width)
			}
			if s.ID == focus {
				at = i
			}
			rows = append(rows, r)
		}
		issues := accountIssues(all, states)
		actions := "[t] tools  [x] export  [i] import  [q] quit"
		if hasAccounts {
			actions = "[c] check accounts  " + actions
		}
		if len(issues) > 0 {
			actions = "[l] account issues  " + actions
			if notice == "" {
				notice, tone = attentionLabel(len(issues)), "33"
			}
		} else if manualCheck && checking == nil && notice == "" {
			notice, tone = "account check complete", "32"
		}
		manualCheck = manualCheck && checking != nil
		rows = append(rows, row{pick: true, line: uiLine{{"+ new session", "36"}}, keys: "[enter] create  " + actions})
		info := count(len(all), "session")
		if checking != nil {
			info += " · checking accounts…"
		}
		// Keep input raw across automatic redraws, including keys typed while
		// the refreshed session rows are being built. Actions restore it below.
		if restore == nil {
			restore, err = admin.raw()
			if err != nil {
				return err
			}
		}
		key, i, err := admin.list(view{title: title, info: info, keys: homeKeys + "  " + actions, notice: notice, tone: tone, rows: rows, refresh: checking, updates: updates}, at)
		if err != nil {
			return err
		}
		if key != "refresh" {
			restore()
			restore = nil
		}
		notice, tone, focus, at = "", "32", "", i
		picked := len(all) > 0 && i < len(all)
		var s session
		if picked {
			s = all[i]
		}
		switch {
		case key == "refresh":
			checking = nil
		case key == "q" || key == "esc":
			admin.clear()
			return nil
		case key == "u" && showCommanderUpdate && a.restartReady():
			var applied bool
			applied, err = a.applyPendingRelease()
			if err == nil && (applied || a.runningReplaced()) {
				err = a.restartCommander(nil)
			}
		case key == "t":
			err = a.toolsMenu()
		case key == "i":
			notice, err = admin.importArchive("")
			if err == nil {
				title, check, at = "", true, 0
				if slices.ContainsFunc(admin.activity(), step.failed) {
					tone = "33"
				}
			}
		case key == "x":
			notice, err = admin.chooseExport()
		case key == "c":
			if checking == nil {
				checking = admin.checkHealth(all, nil)
			}
			manualCheck = checking != nil
			if !manualCheck {
				notice, tone = "no session accounts to check", "2"
			}
		case key == "l" && len(issues) > 0:
			notice, err = admin.reviewAccountIssues(all, issues, aliases)
		case key == "n" || key == "enter" && i == len(all):
			s, err = admin.createSession()
			if err == nil {
				notice, focus = s.Name+" created", s.ID
				for _, m := range s.Accounts {
					if codingService(m.Service) {
						err = admin.code(s)
						break
					}
				}
			}
		case !picked:
		case key == "r" || key == "R":
			focus = s.ID
			var name string
			name, err = admin.sessionName("rename session", s.Name, s.ID)
			if err == nil && name != s.Name {
				err = admin.renameSession(s, name)
				if err == nil {
					notice = "session renamed to " + name
				}
			}
		case key == "enter":
			err = admin.code(s)
			focus = s.ID
		case key == "e" || key == "l":
			var selected string
			if issues := healthIssues(s, states); len(issues) > 0 {
				selected = issues[0].id()
			}
			focus = s.ID
			err = admin.editSelection(&s, selected, false)
		case key == "d":
			err = errCancelled
			if admin.ask("delete session " + s.Name + "? removes chats and containers. keeps projects and logins.") {
				err = admin.deleteSession(s)
				notice = s.Name + " deleted"
			}
		}
		if err != nil {
			notice, tone = err.Error(), ""
			if errors.Is(err, errCancelled) {
				notice = ""
			}
		}
	}
}

func (a *app) reviewAccountIssues(all []session, issues []accountIssue, aliases loginNames) (string, error) {
	rows := make([]row, len(issues))
	for i, issue := range issues {
		keys := "[enter] check again  [esc] back"
		if issue.canRepair() {
			keys = "[enter] sign in again  [c] check again  [esc] back"
		} else if issue.State == "Missing account" {
			keys = "[enter] edit accounts  [c] check again  [esc] back"
		}
		status, tone := statusLabel(issue.State)
		line := append(uiLine{{menuService(issue.Service) + "  ", "2"}}, aliases.item(issue.member)...)
		rows[i] = row{pick: true, line: append(line, uiSpan{"  " + status, tone}),
			keys: keys,
			detail: func(width int) []uiLine {
				return uiLine{{"sessions  " + strings.Join(issue.sessions, ", "), "2"}}.wrap(width)
			}}
	}
	at := 0
	for {
		key, i, err := a.list(view{title: "account issues", rows: rows}, at)
		if err != nil || key == "esc" || key == "q" {
			return "", err
		}
		at = i
		if key != "enter" && key != "c" {
			continue
		}
		issue := issues[i]
		current := a.resolve([]member{issue.member})[0]
		name, _ := aliases.display(issue.member)
		if ready(current.State) {
			return name + " connected", nil
		}
		if key == "enter" && current.State == issue.State {
			if issue.canRepair() {
				if err := a.reconnect(issue.member); err != nil {
					return "", err
				}
				return name + " connected", nil
			}
			if issue.State == "Missing account" {
				target := all[issue.first]
				err := a.editSelection(&target, issue.id(), false)
				a.resolve([]member{issue.member})
				return "", err
			}
		}
		return "", errors.New(name + " · " + strings.ToLower(current.State))
	}
}

func (a *app) sessionName(label, value, id string) (string, error) {
	for {
		name, err := a.prompt(label, value, nil)
		if err != nil {
			return "", err
		}
		if err = a.checkName(name, id); err == nil {
			return name, nil
		}
		fmt.Fprint(a.out, "\x1b[A\r\x1b[J  ", a.style(clean(err.Error()), "33"), "\r\n")
		value = name
	}
}

func (a *app) createSession() (session, error) {
	name, err := a.sessionName("name", "", "")
	if err != nil {
		return session{}, err
	}
	s := session{Name: name}
	if err = a.editSelection(&s, "", true); err != nil {
		return session{}, err
	}
	return a.newSession(name, s.Accounts, s.Repositories)
}

func (a *app) loading(title string) {
	if a.terminal() {
		a.clearHeading(title)
		a.out.Write([]byte("  " + a.style("loading accounts…", "2") + "\r\n"))
	}
}

// What an edit screen row stands for.
type target struct {
	login  int
	scope  string
	add    bool
	repo   bool
	expand bool
}

// Editing an existing session saves each change before redrawing. A new
// session collects its selections until the user creates it.
func (a *app) editSelection(s *session, focus string, launch bool) error {
	a = a.admin()
	creating := s.ID == ""
	repos := s.Repositories
	chosen, ticked := map[string]bool{}, map[string]bool{}
	routes := map[string]string{}
	for _, m := range s.Accounts {
		chosen[m.id()] = true
		for _, repo := range m.Repos {
			routes[strings.ToLower(repo)] = m.id()
		}
	}
	for _, r := range repos {
		ticked[strings.ToLower(r)] = true
	}
	owners := map[string][]string{}
	var logins []account
	var failed map[string]string
	notice, tone, at, reload := "", "", 0, true
	showScope := !creating
selection:
	for {
		aliases, err := newStorage(a.root).loginNames()
		if err != nil {
			return err
		}
		if reload {
			a.loading(s.Name)
			if showScope {
				logins, failed = a.logins()
			} else {
				logins, failed = a.logins("codex", "claude", "litellm")
			}
			known := map[string]bool{}
			for _, r := range logins {
				known[r.id()] = true
			}
			for _, m := range s.Accounts {
				if !known[m.id()] {
					state := "Missing account"
					if failed[m.Service] != "" {
						state = failed[m.Service]
					}
					logins = append(logins, account{member: m, State: state})
				}
			}
			reload = false
		}
		scopes := []string{}
		add := func(scope string) {
			for _, s := range scopes {
				if strings.EqualFold(s, scope) {
					return
				}
			}
			scopes = append(scopes, scope)
		}
		for _, r := range logins {
			if r.Service != "github" || !chosen[r.id()] {
				continue
			}
			if _, ok := owners[r.id()]; !ok && ready(r.State) {
				a.loading(s.Name)
				found, err := a.githubOwners(r.member)
				if err != nil {
					_, user := r.github()
					notice, tone = "could not load the organizations of "+user, ""
				}
				owners[r.id()] = found
			}
			for _, owner := range owners[r.id()] {
				add(owner)
			}
		}
		for _, r := range repos {
			add(r)
		}
		githubSelected := func() []member {
			var members []member
			for _, r := range logins {
				if r.Service == "github" && chosen[r.id()] {
					members = append(members, r.member)
				}
			}
			return members
		}
		gitLogins := githubSelected()
		route := func(scope string) string {
			if id := routes[strings.ToLower(scope)]; chosen[id] {
				return id
			}
			if len(gitLogins) == 1 {
				return gitLogins[0].id()
			}
			single := ""
			owner, _, _ := strings.Cut(strings.ToLower(scope), "/")
			if id := routes[owner+"/*"]; ticked[owner+"/*"] && chosen[id] {
				return id
			}
			for _, m := range gitLogins {
				for _, candidate := range owners[m.id()] {
					if strings.EqualFold(candidate, owner+"/*") {
						if single != "" && single != m.id() {
							return ""
						}
						single = m.id()
					}
				}
			}
			return single
		}
		chooseRoute := func(scope string) error {
			names := make([]string, len(gitLogins))
			current, id := 0, route(scope)
			for i, m := range gitLogins {
				names[i] = aliases.item(m).plain()
				if id == m.id() {
					current = i
				}
			}
			pick, err := a.choose("github · "+scope, names, current)
			if err == nil {
				routes[strings.ToLower(scope)] = gitLogins[pick].id()
			}
			return err
		}
		back, addLabel := "[esc] back", "add account"
		if !showScope {
			addLabel = "add agent"
		}
		if creating {
			back = "[esc] cancel"
		}
		hasAgent := slices.ContainsFunc(logins, func(r account) bool {
			return codingService(r.Service) && chosen[r.id()]
		})
		quickStart := func(r account) bool {
			return creating && !hasAgent && codingService(r.Service) && ready(r.State)
		}
		primary := func(agent bool) string {
			if !creating {
				return "[space] toggle"
			}
			if launch && (hasAgent || agent) {
				return "[enter] start  [space] toggle"
			}
			return "[enter] create  [space] toggle"
		}
		keys := primary(false) + "  " + back
		rows, targets := []row{}, []target{}
		header := func(text string) {
			rows, targets = append(rows, row{line: uiLine{{text, "1"}}}), append(targets, target{login: -1})
		}
		names, contexts := 0, 0
		for _, r := range logins {
			name, context := aliases.display(r.member)
			names, contexts = max(names, min(32, textWidth(name))), max(contexts, min(28, textWidth(context)))
		}
		for _, service := range services {
			first := true
			for i, r := range logins {
				if r.Service != service {
					continue
				}
				if first {
					header(menuService(service))
					first = false
				}
				name, context := aliases.display(r.member)
				line := uiLine{mark(chosen[r.id()]), {" " + pad(name, names) + "  ", ""}, {pad(context, contexts), "2"}}
				if !ready(r.State) {
					status, color := statusLabel(r.State)
					line = append(line, uiSpan{"  " + status, color})
				}
				rowKeys := primary(quickStart(r)) + "  [a] " + addLabel
				if r.canReconnect() && (!creating || !ready(r.State)) {
					rowKeys += "  [l] sign in again"
				}
				if !creating {
					rowKeys += "  [r] rename login"
					if ready(r.State) || r.State == "Sign in again" {
						rowKeys += "  [d] delete login"
					}
				}
				rendered := row{indent: 2, pick: true, line: line, keys: rowKeys + "  " + back}
				if focus == r.id() {
					at, focus = len(rows), ""
				}
				rows, targets = append(rows, rendered), append(targets, target{login: i})
			}
			if failed[service] != "" {
				if first {
					header(menuService(service))
				}
				status, color := statusLabel(failed[service])
				rows, targets = append(rows, row{indent: 4, line: uiLine{{status, color}}}), append(targets, target{login: -1})
			}
			if service == "github" && (len(scopes) > 0 || len(gitLogins) > 0) {
				header("repositories")
				for _, scope := range scopes {
					line := uiLine{mark(ticked[strings.ToLower(scope)]), {" " + scope, ""}}
					r := row{indent: 2, pick: true, line: line}
					if len(gitLogins) > 1 {
						label := "choose login"
						for _, m := range gitLogins {
							if route(scope) == m.id() {
								label = aliases.item(m).plain()
								break
							}
						}
						r.line = append(r.line, uiSpan{"  · " + label, "2"})
						r.keys = primary(false) + "  [g] github login  " + back
					}
					rows, targets = append(rows, r), append(targets, target{login: -1, scope: scope})
				}
				rows, targets = append(rows, row{indent: 2, pick: true, line: uiLine{{"+ add repo", "36"}}, keys: "[enter] add repo  " + back}), append(targets, target{login: -1, repo: true})
			}
		}
		if len(logins) == 0 {
			label := "no accounts yet"
			if !showScope {
				label = "no agent accounts yet"
			}
			rows, targets = append(rows, row{line: uiLine{{label, "2"}}}), append(targets, target{login: -1})
		}
		rows, targets = append(rows, row{pick: true, line: uiLine{{"+ " + addLabel, "36"}}, keys: "[enter] " + addLabel + "  " + back}), append(targets, target{login: -1, add: true})
		if !showScope {
			rows = append(rows, row{pick: true, line: uiLine{{"accounts & repos", ""}}, keys: "[enter] show all  [esc] cancel"})
			targets = append(targets, target{login: -1, expand: true})
		} else if creating && len(logins) == 0 {
			rows = append(rows, row{pick: true, line: uiLine{{"create empty session", ""}}, keys: "[enter] create  " + back})
			targets = append(targets, target{login: -1})
		}
		issues := 0
		for _, r := range logins {
			if !ready(r.State) {
				issues++
			}
		}
		info := ""
		if issues > 0 {
			info = "! " + attentionLabel(issues)
		}
		key, i, err := a.list(view{title: s.Name, info: info, keys: keys, notice: notice, tone: tone, rows: rows}, at)
		if err != nil {
			return err
		}
		notice, tone, at = "", "", i
		t := targets[i]
		if key == "enter" && t.expand {
			showScope, reload = true, true
			if len(logins) == 0 {
				at = 0
			}
			continue
		}
		if key == "enter" && t.repo {
			key = "add-repo"
		}
		var oldChosen, oldTicked map[string]bool
		var oldRoutes map[string]string
		oldRepos := repos
		if !creating {
			oldChosen, oldTicked, oldRoutes = maps.Clone(chosen), maps.Clone(ticked), maps.Clone(routes)
		}
		changed := false
		switch {
		case key == "esc" || key == "q":
			if creating {
				return errCancelled
			}
			return nil
		case (key == "r" || key == "R") && t.login >= 0:
			m := logins[t.login].member
			current, _ := aliases.display(m)
			name, err := a.prompt("rename login", current, nil)
			if err == nil && name != current {
				if err = a.renameLogin(m, current, name); err == nil {
					notice, tone = "login renamed to "+name, "32"
				}
			}
			if err != nil && !errors.Is(err, errCancelled) {
				notice = err.Error()
			}
		case key == "l" && t.login >= 0 && logins[t.login].canReconnect():
			r := logins[t.login]
			err = a.reconnect(r.member)
			if err == nil {
				name, _ := aliases.display(r.member)
				notice, tone = name+" connected", "32"
			} else if !errors.Is(err, errCancelled) {
				notice = err.Error()
			}
			focus, reload, owners = r.id(), true, map[string][]string{}
		case key == "a" || key == "enter" && t.add:
			added, err := a.addLogin(!showScope)
			if err != nil && !errors.Is(err, errCancelled) {
				notice = err.Error()
			}
			for _, m := range added {
				addedLogin := account{member: m, State: "Ready"}
				if i := slices.IndexFunc(logins, func(r account) bool { return r.id() == m.id() }); i >= 0 {
					logins[i] = addedLogin
				} else {
					logins = append(logins, addedLogin)
				}
				chosen[m.id()] = true
				focus = m.id()
				if !codingService(m.Service) {
					showScope = true
				}
			}
			reload = len(added) > 0 || err == nil
			changed = len(added) > 0
		case key == "enter" && creating:
			if t.login >= 0 && quickStart(logins[t.login]) {
				chosen[logins[t.login].id()] = true
			}
		case key == "add-repo":
			scope, e := a.prompt("repo or org/*", "", nil)
			if e == nil {
				if validRepositoryScope(scope) {
					if len(gitLogins) > 1 && route(scope) == "" && chooseRoute(scope) != nil {
						continue
					}
					repos = append(repos, scope)
					ticked[strings.ToLower(scope)] = true
					scopes = append(scopes, scope)
					changed = true
				} else {
					notice = "use owner/repo or owner/*"
				}
			}
		case key == "g" && t.scope != "" && len(gitLogins) > 1:
			if chooseRoute(t.scope) == nil {
				ticked[strings.ToLower(t.scope)] = true
				changed = true
			}
		case key == "space" && t.login >= 0:
			id := logins[t.login].id()
			chosen[id] = !chosen[id]
			changed = true
		case key == "space" && t.scope != "":
			k := strings.ToLower(t.scope)
			if !ticked[k] && len(gitLogins) > 1 && route(t.scope) == "" && chooseRoute(t.scope) != nil {
				continue
			}
			ticked[k] = !ticked[k]
			changed = true
		case key == "d" && t.login >= 0:
			r := logins[t.login]
			err = a.removeLogin(r, logins, aliases)
			if err == nil {
				for _, login := range logins {
					if loginMatchesRemoval(login.member, r.member) {
						delete(chosen, login.id())
					}
				}
				s.Accounts = without(s.Accounts, func(m member) bool { return loginMatchesRemoval(m, r.member) })
				notice, tone, reload = "login deleted", "32", true
			} else if !errors.Is(err, errCancelled) {
				notice = err.Error()
			}
		}
		finish := creating && key == "enter" && !t.add
		if !finish && (creating || !changed) {
			continue
		}
		gitLogins = githubSelected()
		selected, scoped := []member{}, []string{}
		for _, r := range logins {
			if chosen[r.id()] {
				selected = append(selected, r.member)
			}
		}
		for _, scope := range scopes {
			if !ticked[strings.ToLower(scope)] || contains(scoped, scope) {
				continue
			}
			if len(gitLogins) > 1 && route(scope) == "" {
				if err := chooseRoute(scope); err != nil {
					if !creating {
						chosen, ticked, routes, repos = oldChosen, oldTicked, oldRoutes, oldRepos
					}
					if !errors.Is(err, errCancelled) {
						notice = err.Error()
					}
					continue selection
				}
			}
			scoped = append(scoped, scope)
		}
		for i, m := range selected {
			if m.Service == "github" {
				selected[i].Repos = nil
				for _, scope := range scoped {
					if route(scope) == m.id() && len(gitLogins) > 1 {
						selected[i].Repos = append(selected[i].Repos, scope)
					}
				}
			}
		}
		if !creating {
			if err := a.saveSelection(*s, selected, scoped); err != nil {
				chosen, ticked, routes, repos = oldChosen, oldTicked, oldRoutes, oldRepos
				notice = err.Error()
				continue
			}
		}
		s.Accounts, s.Repositories = selected, scoped
		if finish {
			return nil
		}
		notice, tone = "saved", "32"
	}
}

func without(members []member, drop func(member) bool) []member {
	kept := []member{}
	for _, m := range members {
		if !drop(m) {
			kept = append(kept, m)
		}
	}
	return kept
}

// GitHubOwners lists the login itself and its organizations as owner/*.
func (a *app) githubOwners(m member) ([]string, error) {
	host, user := m.github()
	owners := []string{user + "/*"}
	extra, finish, err := a.accountRuntime(m)
	if err != nil {
		return owners, err
	}
	data, runErr := a.run("gh", []string{"api", "--hostname", host, "--paginate", "user/orgs", "--jq", ".[].login"}, true, extra)
	if err = errors.Join(runErr, finish()); err != nil {
		return owners, err
	}
	for _, org := range strings.Fields(string(data)) {
		if validRepositoryScope(org + "/*") {
			owners = append(owners, org+"/*")
		}
	}
	return owners, nil
}

// AddLogin signs in to a service and returns the accounts it added.
func (a *app) addLogin(agentsOnly bool) ([]member, error) {
	var choices []menuAction
	for _, service := range services {
		if !agentsOnly || codingService(service) {
			choices = append(choices, menuAction{service, menuService(service)})
		}
	}
	title := "add agent"
	if !agentsOnly {
		title = "add account"
		choices = append(choices, menuAction{"office setup", "microsoft 365 · new organization"}, menuAction{"office repair", "microsoft 365 · repair permissions"})
	}
	action, err := a.actions(title, choices)
	if err != nil {
		return nil, err
	}
	service, mode, _ := strings.Cut(action, " ")
	a.clearHeading(menuService(service))
	var google tokenLogin
	if service == "google" {
		if google, err = a.signInGoogle(nil); err != nil {
			return nil, err
		}
	}
	unlock, err := a.lock("native")
	if err != nil {
		return nil, err
	}
	defer unlock()
	if codingService(service) {
		m, e := a.connectCoding(service, "")
		if e != nil {
			return nil, e
		}
		return []member{m}, nil
	}
	before, _ := a.queryAccounts(service)
	switch mode {
	case "repair":
		_, err = a.run("m365", []string{"cli", "app", "reconsent", "--output", "text"}, false, nil)
		return nil, err
	case "setup":
		if err = a.officeOrganization(); err != nil {
			return nil, err
		}
	}
	if service == "google" {
		err = a.saveGoogle(google)
	} else {
		err = a.login(service)
	}
	if err != nil {
		return nil, err
	}
	// The native lock already excludes status checks and account runtimes.
	after, err := a.queryAccounts(service)
	if err != nil {
		return nil, err
	}
	if len(after) == 0 {
		return nil, errors.New("sign in returned no account")
	}
	known := map[string]bool{}
	for _, r := range before {
		known[r.id()+r.Account] = true
	}
	added := []member{}
	for _, r := range after {
		if !known[r.id()+r.Account] {
			added = append(added, r.member)
		}
	}
	return added, nil
}

func (m member) canReconnect() bool {
	return m.Service == "github" || codingService(m.Service) || tokenService(m.Service)
}

func (r account) canRepair() bool {
	return r.canReconnect() && (r.State == "Sign in again" || r.State == "Missing account")
}

func (a *app) reconnect(m member) error {
	a.clearHeading(menuService(m.Service))
	if m.Service == "github" {
		return a.reconnectGitHub(m)
	}
	var google tokenLogin
	var err error
	if m.Service == "google" {
		if google, err = a.signInGoogle(&m); err != nil {
			return err
		}
	}
	unlock, err := a.lock("native")
	if err != nil {
		return err
	}
	defer unlock()
	if m.Service == "google" {
		err = a.saveGoogle(google)
	} else if tokenService(m.Service) {
		err = a.loginToken(m.Service, &m)
	} else {
		_, err = a.connectCoding(m.Service, m.Account)
	}
	if err == nil {
		a.rememberHealth([]account{{member: m, State: "Ready"}})
	}
	return err
}

func loginMatchesRemoval(m, removed member) bool {
	return m.id() == removed.id() || m.Service == "azure" && removed.Service == "azure" && m.Account == removed.Account
}

// RemoveLogin deletes a saved login after confirmation and removes it from
// every session. Azure signs out all subscriptions of the same user.
func (a *app) removeLogin(r account, logins []account, aliases loginNames) error {
	if r.State == "Missing account" {
		return errors.New("this login is not connected; untick it instead")
	}
	if !ready(r.State) && r.State != "Sign in again" {
		return errors.New("cannot verify this login; sign in again first")
	}
	all, err := a.sessions()
	if err != nil {
		return err
	}
	match := func(m member) bool {
		return loginMatchesRemoval(m, r.member)
	}
	removed := map[string]bool{}
	for _, login := range logins {
		if match(login.member) {
			removed[login.id()] = true
		}
	}
	users := []string{}
	for _, s := range all {
		used := false
		for _, m := range s.Accounts {
			if match(m) {
				removed[m.id()] = true
				used = true
			}
		}
		if used {
			users = append(users, s.Name)
		}
	}
	name, _ := aliases.display(r.member)
	question := "delete login " + menuService(r.Service) + " " + name + "?"
	if len(users) > 0 {
		question += " used by " + strings.Join(users, ", ") + "."
	}
	if !a.ask(question) {
		return errCancelled
	}
	unlock, err := a.lock("native")
	if err != nil {
		return err
	}
	defer unlock()
	if err = a.deleteLogin(r.member); err != nil {
		return err
	}
	if err = a.editLoginNames(func(names loginNames) error {
		for id := range removed {
			delete(names, id)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, s := range all {
		err = a.updateSession(s.ID, func(current *session) error {
			current.Accounts = without(current.Accounts, match)
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}
