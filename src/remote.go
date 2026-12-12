package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/plaxtoris/commander/src/remote"
	"github.com/skip2/go-qrcode"
)

func runWeb(domain string) error { return remote.Web(domain) }

func (a *app) remoteMenu() error {
	unlock, err := a.lock("remote")
	if err != nil {
		return err
	}
	defer unlock()
	root := filepath.Join(a.root, ".remote")
	path := filepath.Join(root, "hostname")
	if err = noSymlinks(a.root, path); err != nil {
		return err
	}
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	domain := string(b)
	if !remote.ValidDomain(domain) {
		domain = ""
	}
	all, err := a.sessions()
	if err != nil {
		return err
	}
	var choices []remote.Entry
	for _, s := range all {
		var names []string
		for _, m := range s.Accounts {
			if agent := agents[m.Service]; agent != "" && !slices.Contains(names, agent) {
				names = append(names, agent)
			}
		}
		if len(names) > 0 {
			choices = append(choices, remote.Entry{ID: s.ID, Name: s.Name, Agent: strings.Join(names, " / ")})
		}
	}
	selected := map[string]bool{}
	launch := func(e remote.Entry) *exec.Cmd {
		id, _, _ := strings.Cut(e.ID, "/")
		s, err := a.readSession(id)
		if err != nil || !slices.ContainsFunc(all, func(orig session) bool { return reflect.DeepEqual(orig, s) }) {
			return nil
		}
		return a.remoteCommand(e)
	}
	mode := remote.WindowsMode()
	windows := mode != ""
	auto, shell := windows, false
	at, notice := 0, ""
	for {
		host := domain
		if host == "" {
			host = "set hostname"
		}
		rows := []row{
			{pick: true, line: uiLine{{"start", "1;36"}, {"    https · public port 443", "2"}}},
			{pick: true, line: uiLine{{"address  ", "2"}, {host, ""}}},
			{pick: true, line: uiLine{mark(shell), {" allow shell", ""}}},
		}
		if windows {
			rows = append(rows, row{pick: true, line: uiLine{mark(auto), {" windows forwarding  443 → 8443", ""}, {"   " + mode, "2"}}})
		}
		rows = append(rows, row{}, row{line: uiLine{{"share sessions", "2"}}})
		first := len(rows)
		var entries []remote.Entry
		for _, item := range choices {
			rows = append(rows, row{pick: true, line: uiLine{mark(selected[item.ID]), {" " + item.Name, ""}, {"   " + item.Agent, "2"}}})
			if selected[item.ID] {
				entries = append(entries, item)
				if shell {
					entries = append(entries, remote.Entry{ID: item.ID + "/shell", Name: item.Name, Agent: "shell"})
				}
			}
		}
		if len(choices) == 0 {
			rows = append(rows, row{line: uiLine{{"connect a coding agent first", "33"}}})
		}
		var devices []remote.Device
		dir := filepath.Join(root, domain)
		if domain != "" {
			for _, file := range []string{"devices.json", "tls"} {
				if err := noSymlinks(a.root, filepath.Join(dir, file)); err != nil {
					return err
				}
			}
			devices, err = remote.Devices(dir)
			if err != nil {
				return err
			}
		}
		deviceStart := len(rows)
		for _, d := range devices {
			rows = append(rows, row{pick: true, line: uiLine{{"passkey   ", "2"}, {d.Name, ""}}, keys: "[d] revoke  [s] start  [esc] back"})
		}
		key, i, err := a.list(view{title: "remote control", info: "off", keys: "[enter] select  [space] toggle  [s] start  [esc] back", notice: notice, rows: rows}, at)
		if err != nil || key == "esc" || key == "q" {
			return err
		}
		notice, at = "", i
		if key == "d" && i >= deviceStart {
			d := devices[i-deviceStart]
			if a.ask("revoke " + clean(d.Name) + "?") {
				h, err := remote.New(domain, dir, nil, nil)
				if err != nil {
					return err
				}
				err = h.Revoke(d.ID)
				h.Close()
				if err != nil {
					return err
				}
			}
			continue
		}
		if key == "s" {
			i = 0
		} else if key != "enter" && key != "space" {
			continue
		}
		switch {
		case i == 1 || i == 0 && domain == "":
			value, err := a.prompt("public hostname", domain, nil)
			if err != nil {
				continue
			}
			value = strings.ToLower(strings.TrimSpace(value))
			if !remote.ValidDomain(value) {
				notice = "enter a DNS name without https:// or a port"
				continue
			}
			if err = os.MkdirAll(root, 0700); err != nil {
				return err
			}
			if err = atomicWrite(filepath.Join(root, ".gitignore"), []byte("*\n"), 0600); err != nil {
				return err
			}
			if err = atomicWrite(path, []byte(value), 0600); err != nil {
				return err
			}
			domain = value
			if len(entries) == 0 && len(choices) > 0 {
				at = first
			} else {
				at = 0
			}
		case i == 2:
			shell = !shell
		case windows && i == 3:
			auto = !auto
		case i >= first && i < deviceStart:
			id := choices[i-first].ID
			selected[id] = !selected[id]
		case i == 0:
			if len(entries) == 0 {
				notice = "select a session with space"
				at = first
				continue
			}
			forward := ""
			if auto {
				forward = mode
			}
			if err = a.runRemote(dir, domain, forward, shell, entries, launch); err != nil {
				notice = err.Error()
			}
			at = 0
		}
	}
}

func (a *app) remoteCommand(e remote.Entry) *exec.Cmd {
	id, kind, _ := strings.Cut(e.ID, "/")
	if !sessionID.MatchString(id) {
		return nil
	}
	args := []string{"--session", id, "remote-agent"}
	if kind == "shell" {
		args = []string{"session", "shell", id}
	}
	cmd := exec.Command(filepath.Join(a.root, "commander"), args...)
	cmd.Env = []string{"TERM=xterm-256color", "COLORTERM=truecolor", "COMMANDER_HOME=" + a.root}
	for _, key := range []string{"HOME", "USER", "LOGNAME", "SHELL", "LANG", "LC_ALL", "PATH", "TZ", "XDG_RUNTIME_DIR"} {
		if value, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	cmd.Dir = filepath.Join(a.root, "workspaces")
	return cmd
}

func (a *app) runRemote(dir, domain, forward string, shell bool, entries []remote.Entry, launch remote.Launcher) (result error) {
	h, err := remote.New(domain, dir, entries, launch)
	if err != nil {
		return err
	}
	defer h.Close()
	a.clearHeading("remote control")
	fmt.Fprintln(a.out, "  https://"+domain+"  →  tcp 8443")
	if forward != "" {
		fmt.Fprintln(a.out, "  WSL "+forward+" · temporary Windows forwarding on private networks")
	}
	fmt.Fprintln(a.out, "  trusted devices can run code with your account permissions")
	if os.Geteuid() == 0 {
		fmt.Fprintln(a.out, a.style("  warning · this account is root", "33"))
	}
	if shell {
		fmt.Fprintln(a.out, a.style("  full shell access enabled", "33"))
	}
	fmt.Fprintln(a.out, "  existing passkeys:", len(h.State().Devices))
	for _, e := range entries {
		if e.Agent != "shell" {
			fmt.Fprintln(a.out, "  · "+e.Name+"   "+e.Agent)
		}
	}
	fmt.Fprintln(a.out, "  certificate from Let's Encrypt · letsencrypt.org/repository")
	if !a.ask("accept terms and start?") {
		return nil
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGHUP, syscall.SIGTERM, os.Interrupt)
	defer cancel()
	listener, err := remote.Listen(forward)
	if err != nil {
		return err
	}
	defer listener.Close()
	if forward != "" {
		fmt.Fprintln(a.out, "  checking Windows connection · approve the firewall prompt…")
		cleanup, err := remote.Forward(ctx, listener, cancel)
		if err != nil {
			return err
		}
		defer func() { result = errors.Join(result, cleanup()) }()
	}
	done := make(chan struct{})
	var serveErr error
	go func() {
		defer close(done)
		serveErr = h.Serve(ctx, listener)
		h.Close()
	}()
	defer func() {
		cancel()
		<-done
		if result != nil && serveErr != nil && !errors.Is(serveErr, context.Canceled) {
			result = errors.Join(result, serveErr)
		}
	}()
	timeout := time.AfterFunc(3*time.Minute, cancel)
	defer timeout.Stop()
	for {
		state := h.State()
		if state.Closed {
			return fmt.Errorf("remote stopped · %s", state.Status)
		}
		if state.Ready {
			timeout.Stop()
			break
		}
		a.clearHeading("remote control")
		fmt.Fprintln(a.out, "  "+state.Status+"…  [esc] cancel")
		restore, e := a.raw()
		if e != nil {
			return e
		}
		key, e := a.keyUntil(state.Changed)
		restore()
		if key == "escape" || key == "\x03" || key == "q" {
			return nil
		}
		if e != nil && !errors.Is(e, errWoken) {
			return e
		}
	}
	at, notice := 0, ""
	if len(h.State().Devices) == 0 {
		if err = a.showPair(h); err != nil {
			notice = err.Error()
		}
	}
	for {
		state := h.State()
		if state.Closed {
			return errors.New("remote control disconnected")
		}
		rows := []row{{pick: true, line: uiLine{{"+ pair device", "36"}}}}
		items := h.Entries()
		for _, e := range items {
			symbol := "○ "
			if e.Running {
				symbol = "● "
			}
			rows = append(rows, row{pick: true, line: uiLine{{symbol, "36"}, {e.Name, ""}, {"   " + e.Agent, "2"}}, keys: "[enter] open  [ctrl+]] detach  [p] pair  [q] stop"})
		}
		for _, d := range state.Devices {
			rows = append(rows, row{pick: true, line: uiLine{{"passkey   ", "2"}, {d.Name, ""}}, keys: "[d] revoke  [q] stop"})
		}
		rows = append(rows, row{pick: true, line: uiLine{{"stop remote control", "33"}}})
		key, i, e := a.list(view{title: "remote · " + domain, info: fmt.Sprintf("%d signed in", state.Online), keys: "[enter] select  [p] pair  [q] stop", notice: notice, rows: rows, refresh: state.Changed}, at)
		if e != nil {
			return e
		}
		select {
		case <-done:
			return errors.New("remote control disconnected")
		default:
		}
		at, notice = i, ""
		switch {
		case key == "q" || key == "esc" || key == "enter" && i == len(rows)-1:
			if a.ask("stop sharing and end remote terminals?") {
				return nil
			}
		case key == "p" || key == "enter" && i == 0:
			e = a.showPair(h)
		case key == "enter" && i > 0 && i <= len(items):
			a.clear()
			e = h.Attach(items[i-1].ID, a.in, a.out)
		case key == "d" && i > len(items) && i < len(rows)-1:
			d := state.Devices[i-len(items)-1]
			if a.ask("revoke " + clean(d.Name) + "?") {
				e = h.Revoke(d.ID)
			}
		}
		if e != nil {
			notice = e.Error()
		}
	}
}

func (a *app) showPair(h *remote.Host) error {
	restore, err := a.raw()
	if err != nil {
		return err
	}
	defer restore()
	defer a.clear()
	url := h.Invite()
	defer h.CancelInvitation()
	for {
		state := h.State()
		a.clear()
		if state.Code != "" {
			fmt.Fprintf(a.out, "\r\n  allow %s?\r\n\r\n  %s\r\n\r\n  [y] codes match   [esc] deny", state.Device, a.style(state.Code[:3]+" "+state.Code[3:], "1;36"))
		} else if state.Device != "" {
			fmt.Fprint(a.out, "  create a passkey on your phone…  [p] retry  [esc] cancel")
		} else {
			qr, err := qrcode.New(url, qrcode.Low)
			if err != nil {
				return err
			}
			image := strings.TrimSuffix(qr.ToSmallString(false), "\n")
			w, l := a.dimensions()
			if w <= len(qr.Bitmap()) || l < strings.Count(image, "\n")+2 {
				fmt.Fprintf(a.out, "  enlarge to %d × %d · [r] retry", len(qr.Bitmap())+1, strings.Count(image, "\n")+2)
			} else {
				fmt.Fprint(a.out, "\x1b[97;40m", strings.ReplaceAll(image, "\n", "\r\n"), "\x1b[0m\r\nscan to pair · 60s   [r] new   [esc] cancel")
			}
		}
		for {
			if state.Closed {
				return nil
			}
			if !time.Now().Before(state.Until) {
				return errors.New("pairing expired · press p to retry")
			}
			ready, err := a.inputReady(100 * time.Millisecond)
			if err != nil {
				return err
			}
			if ready {
				key, err := a.key()
				if err != nil {
					return err
				}
				switch key {
				case "escape", "q", "\x03", "n":
					return nil
				case "y":
					if state.Code != "" {
						return h.Confirm(state.Code)
					}
				case "r", "p":
					url = h.Invite()
				default:
					continue
				}
				break
			}
			select {
			case <-state.Changed:
			default:
				continue
			}
			break
		}
	}
}
