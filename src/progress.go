package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Only tool names, fixed states and public versions go to the background display.
type step struct {
	Name    string
	State   string
	Version string
}

func (s step) active() bool {
	switch s.State {
	case "waiting", "checking", "preparing", "installing", "updating", "restoring", "saving", "opening", "downloading":
		return true
	}
	return false
}

func (s step) failed() bool {
	return s.State == "failed" || s.State == "check failed"
}

func (s step) line(width int) uiLine {
	icon, tone := "✓ ", "32"
	switch {
	case s.State == "waiting":
		icon, tone = "· ", "2"
	case s.failed():
		icon, tone = "! ", "33"
	case s.State == "pending" || s.active():
		icon, tone = "◐ ", "36"
	}
	name := toolLabel(s.Name)
	state := s.State
	if width < textWidth(name)+textWidth(state)+3 && textWidth(s.Name) < textWidth(name) {
		name = s.Name
	}
	if width < textWidth(name)+textWidth(state)+3 && state == "check failed" {
		state = "retry"
	}
	space := min(15, max(textWidth(name), width-textWidth(state)-textWidth(s.Version)-4))
	line := uiLine{{icon, tone}, {pad(name, space) + " ", ""}, {state, tone}}
	if s.Version != "" && textWidth(line.plain())+1+textWidth(s.Version) <= width {
		line = append(line, uiSpan{" " + s.Version, "2"})
	}
	return line
}

type progress struct {
	app   *app
	title string
	items []step
	share bool
}

func (a *app) progress(title string, names ...string) *progress {
	p := &progress{app: a, title: title}
	for _, name := range names {
		p.items = append(p.items, step{Name: name, State: "waiting"})
	}
	return p
}

func (p *progress) set(name, state, version string) {
	for i := range p.items {
		if p.items[i].Name == name {
			p.items[i] = step{name, state, version}
			p.show(i)
			return
		}
	}
}

// Use completed steps rather than a timer or an estimated download size.
func progressLine(items []step, width int) uiLine {
	done, failed := 0, 0
	for _, s := range items {
		if !s.active() {
			done++
		}
		if s.failed() {
			failed++
		}
	}
	label := fmt.Sprintf("%d/%d done", done, len(items))
	if failed > 0 {
		label += fmt.Sprintf(" · %d failed", failed)
	}
	n := min(28, width-textWidth(label)-2)
	if n < 5 {
		return uiLine{{label, "2"}}
	}
	full := n * done / max(1, len(items))
	return uiLine{{strings.Repeat("━", full), "36"}, {strings.Repeat("─", n-full) + "  " + label, "2"}}
}

func (p *progress) show(at int) {
	a := p.app
	if p.share {
		// Reporting cannot invalidate a successful installation.
		items := p.items
		if items[0].Name == "profile" {
			items = items[1:]
		}
		_ = atomicWrite(a.activityPath(), encode(items), 0600)
	}
	if a.errOut == io.Discard {
		return
	}
	if !a.terminal() {
		s := p.items[at]
		if s.State == "preparing" {
			fmt.Fprintln(a.errOut, "preparing "+toolLabel(s.Name)+"…")
		} else if s.State != "checking" || s.Name == "commander" {
			fmt.Fprintln(a.errOut, strings.Join(strings.Fields(s.line(80).plain()), " "))
		}
		return
	}
	columns, height := a.dimensions()
	width := max(1, min(120, columns-4))
	room := max(1, height-5)
	start := min(max(0, at-room+1), max(0, len(p.items)-room))
	var screen strings.Builder
	screen.WriteString("\x1b[H")
	put := func(line uiLine) { screen.WriteString("\x1b[2K  " + a.renderLine(line, width) + "\r\n") }
	put(heading(p.title))
	put(buildDivider(width))
	for _, item := range p.items[start:min(len(p.items), start+room)] {
		put(item.line(width))
	}
	put(nil)
	put(progressLine(p.items, width))
	screen.WriteString("\x1b[J")
	fmt.Fprint(a.out, screen.String())
}

func (a *app) activityPath() string { return filepath.Join(a.root, "tools", ".activity.json") }

func (a *app) activity() []step {
	var items []step
	path := a.activityPath()
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 16384 {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &items) != nil || len(items) > len(managedTools)+1 {
		return nil
	}
	for _, item := range items {
		if item.Name != "commander" && !slices.Contains(managedTools, item.Name) {
			return nil
		}
	}
	// A killed worker releases its lock even when it cannot update the screen.
	if slices.ContainsFunc(items, step.active) {
		if release, err := a.lock("tool-refresh"); err == nil {
			release()
			for i, s := range items {
				if s.active() {
					items[i].State = "failed"
				}
			}
		}
	}
	return items
}

func (a *app) toolStatus() []step {
	items := a.activity()
	if len(items) == 0 || items[0].Name != "commander" {
		items = append([]step{{"commander", "ready", buildVersion}}, items...)
	}
	if !items[0].active() {
		items[0].Version = buildVersion
		if a.restartReady() {
			items[0].State = "pending"
		} else if items[0].State == "pending" {
			items[0].State = "updated"
		}
	}
	current := a.installed()
	for _, name := range a.usedTools() {
		i := slices.IndexFunc(items, func(s step) bool { return s.Name == name })
		s := step{name, "ready", current.catalog.version(name)}
		if i >= 0 {
			if items[i].active() || items[i].failed() {
				continue
			}
			s.State = items[i].State
			if s.State == "pending" {
				s.State = "updated"
			}
		}
		if version := a.pendingAgentVersion(name); version != "" {
			s.State, s.Version = "pending", version
		} else if !current.dependenciesReady(toolDependencies[name]) {
			s.State, s.Version = "failed", ""
		}
		if i < 0 {
			items = append(items, s)
		} else {
			items[i] = s
		}
	}
	return items
}

func (a *app) toolsMenu() error {
	at := 0
	for {
		items := a.toolStatus()
		columns, _ := a.dimensions()
		rows := []row{}
		for _, s := range items {
			rows = append(rows, row{pick: true, label: s.line, detail: func(width int) []uiLine {
				message := ""
				switch s.State {
				case "failed":
					message = "install failed · retry with r"
				case "check failed":
					message = "check connection and retry with r"
				case "pending":
					message = "close open chats and start again"
					if s.Name == "commander" {
						message = "restart from the home screen"
					}
				}
				if s.Version != "" && !strings.Contains(s.line(width).plain(), s.Version) {
					message = strings.TrimSpace(s.Version + " " + message)
				}
				if message == "" {
					return nil
				}
				return uiLine{{message, "2"}}.wrap(width)
			}})
		}
		keys := "[r] check and repair  [esc] back"
		if slices.ContainsFunc(items, step.failed) {
			keys = "[r] retry  [esc] back"
		} else if columns < 32 {
			keys = "[r] check  [esc] back"
		}
		busy := slices.ContainsFunc(items, step.active)
		if busy {
			keys = "[esc] back"
		}
		key, i, err := a.list(view{title: "tools", rows: rows, keys: keys, updates: func() menuUpdates { return menuUpdates{steps: a.toolStatus()} }, live: true}, at)
		if err != nil {
			return err
		}
		at = max(i, 0)
		switch key {
		case "esc", "q":
			return nil
		case "r":
			if !busy {
				if err := a.launchUpdate(true); err != nil {
					return err
				}
			}
		}
	}
}
