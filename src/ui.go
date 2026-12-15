package main

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

var errTerminal = errors.New("this action needs an interactive terminal")

func (a *app) terminal() bool {
	f, ok := a.out.(*os.File)
	return ok && term.IsTerminal(int(a.in.Fd())) && term.IsTerminal(int(f.Fd()))
}

func (a *app) inputReady(wait time.Duration) (bool, error) {
	fds := []unix.PollFd{{Fd: int32(a.in.Fd()), Events: unix.POLLIN}}
	deadline := time.Now().Add(wait)
	for wait > 0 {
		n, err := unix.Poll(fds, int((wait+time.Millisecond-1)/time.Millisecond))
		if err != unix.EINTR {
			return n > 0, err
		}
		wait = time.Until(deadline)
	}
	return false, nil
}

func (a *app) key() (string, error) {
	b := make([]byte, 1)
	if _, err := a.in.Read(b); err != nil {
		return "", err
	}
	if b[0] != 27 {
		return string(b), nil
	}
	ready, err := a.inputReady(50 * time.Millisecond)
	if err != nil {
		return "", err
	}
	if !ready {
		return "escape", nil
	}
	if _, err := a.in.Read(b); err != nil {
		return "", err
	}
	if b[0] != '[' && b[0] != 'O' {
		return "escape", nil
	}
	// Read through the final byte, including parameters such as 3~ for delete.
	// An unknown sequence must not type its suffix into a field.
	var seq [32]byte
	for i := range seq {
		if ready, err := a.inputReady(50 * time.Millisecond); err != nil || !ready {
			return "", err
		}
		if _, err := a.in.Read(seq[i : i+1]); err != nil {
			return "", err
		}
		if seq[i] < 0x40 || seq[i] > 0x7e {
			continue
		}
		switch string(seq[:i+1]) {
		case "A", "Z":
			return "up", nil
		case "B":
			return "down", nil
		case "C":
			return "right", nil
		case "D":
			return "left", nil
		case "H", "1~", "7~":
			return "home", nil
		case "F", "4~", "8~":
			return "end", nil
		case "3~":
			return "delete", nil
		case "5~":
			return "pageup", nil
		case "6~":
			return "pagedown", nil
		}
		break
	}
	return "", nil
}

func (a *app) dimensions() (int, int) {
	if f, ok := a.out.(*os.File); ok {
		if width, height, err := term.GetSize(int(f.Fd())); err == nil && width > 0 && height > 0 {
			return width, height
		}
	}
	return 80, 24
}

func (a *app) style(s, code string) string {
	if !a.terminal() || os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

// Link marks an address as one hyperlink, so it stays clickable when the
// terminal wraps it. Terminals without hyperlinks show the plain address.
func (a *app) link(address string) string {
	if !a.terminal() || os.Getenv("TERM") == "dumb" {
		return address
	}
	return "\x1b]8;;" + address + "\x1b\\" + address + "\x1b]8;;\x1b\\"
}

func (a *app) clear() {
	if a.terminal() {
		fmt.Fprint(a.out, "\x1b[H\x1b[2J")
	}
}

func (a *app) raw() (func(), error) {
	if !a.terminal() {
		return nil, errTerminal
	}
	fd := int(a.in.Fd())
	state, err := term.MakeRaw(fd)
	if err != nil {
		return nil, err
	}
	return func() { term.Restore(fd, state) }, nil
}

// A row is one selectable line, or a header when pick is false. A selected
// row may describe itself below the list, wrapped to the given width.
type row struct {
	line   uiLine
	label  func(width int) uiLine
	detail func(width int) []uiLine
	keys   string
	indent int
	pick   bool
}

type view struct {
	title, info, keys     string
	notice, tone, preview string
	rows                  []row
	refresh               <-chan struct{}
	updates               func() menuUpdates
	live                  bool
}

func heading(title string) uiLine {
	line := uiLine{{"commander", "1;36"}}
	if title != "" {
		line = append(line, uiSpan{" · " + title, "1"})
	}
	return line
}

// Use the existing divider for the build stamp, leaving the controls their full width.
func buildDivider(width int) uiLine {
	label := buildVersion
	if len(label) > width && strings.HasPrefix(label, "v.") && len(label) == len("v.2006.01.02_15:04") {
		label = label[4:] // A short year keeps the date and time on narrow terminals.
	}
	if gap := width - len(label); gap > 0 {
		label = strings.Repeat("─", gap-1) + " " + label
	}
	return uiLine{{label, "2"}}
}

func (a *app) clearHeading(title string) {
	a.clear()
	columns, _ := a.dimensions()
	width := max(1, min(120, columns-4))
	fmt.Fprint(a.out, "  ", a.renderLine(heading(title), width), "\r\n  ", a.renderLine(buildDivider(width), width), "\r\n")
}

type menuUpdates struct {
	restart bool
	agents  []string
	steps   []step
}

func (a *app) menuUpdates(showCommanderUpdate bool) menuUpdates {
	u := menuUpdates{restart: showCommanderUpdate && a.restartReady(), steps: a.activity()}
	for _, service := range services {
		if tool := agents[service]; tool != "" {
			if version := a.pendingAgentVersion(tool); version != "" {
				u.agents = append(u.agents, tool+" "+version)
			}
		}
	}
	return u
}

// Releases and tool packages are published by renaming complete directories or files.
func watchUpdates(root string) int {
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		return -1
	}
	for _, dir := range []string{root, filepath.Join(root, "tools")} {
		if _, err := unix.InotifyAddWatch(fd, dir, unix.IN_MOVED_TO|unix.IN_MOVED_FROM|unix.IN_DELETE); err != nil {
			unix.Close(fd)
			return -1
		}
	}
	return fd
}

func quietHint(text string, width int) uiLine {
	return uiLine{{strings.Repeat(" ", max(0, width-textWidth(text))) + text, "2"}}
}

func restartHint(width int) uiLine {
	hint := "commander update ready  [u] restart"
	if len(hint) > width {
		hint = "update ready  [u] restart"
	}
	if len(hint) > width {
		hint = "update [u] restart"
	}
	if len(hint) > width {
		hint = "[u] restart"
	}
	return quietHint(hint, width)
}

func (u menuUpdates) lines(width, rows int) []uiLine {
	var lines []uiLine
	if u.restart {
		lines = append(lines, restartHint(width))
	}
	if len(u.agents) > 0 {
		items := make([]string, 0, len(u.agents)+1)
		for _, agent := range u.agents {
			items = append(items, agent+" ready")
		}
		action := "close all chats for the agent, then reopen"
		if len(u.agents) == 1 {
			action = "close all its chats, then reopen"
		}
		if len(action) > width {
			action = "reopen agent chats"
		}
		items = append(items, action)
		wrapped := hints(strings.Join(items, "  "), width)
		if len(lines)+len(wrapped) <= rows {
			for _, line := range wrapped {
				lines = append(lines, quietHint(line.plain(), width))
			}
		} else if len(lines) < rows {
			hint := items[0]
			if len(u.agents) > 1 {
				hint = count(len(u.agents), "update") + " ready"
			}
			lines = append(lines, quietHint(hint, width))
		}
	}
	if len(lines) < rows && slices.ContainsFunc(u.steps, step.active) {
		lines = append(lines, progressLine(u.steps, width))
	} else if len(lines) < rows && slices.ContainsFunc(u.steps, step.failed) {
		lines = append(lines, uiLine{{"! check [t] tools", "33"}})
	}
	if len(lines) == 0 {
		return []uiLine{nil}
	}
	return lines
}

// Keep the current row on screen. Decorative lines and secondary shortcuts
// give way first when the terminal gets shorter.
func (v view) layout(keys string, width, height int, updates menuUpdates) (top, foot []uiLine, room int) {
	var notice []uiLine
	if v.notice != "" {
		tone := v.tone
		if tone == "" {
			tone = "33"
		}
		notice = uiLine{{v.notice, tone}}.wrap(width)
	}
	if v.preview != "" {
		notice = append(notice, uiLine{{v.preview, ""}}.wrap(width)...)
	}
	top = []uiLine{heading(v.title)}
	foot = hints(keys, width)
	if v.preview != "" && 1+len(notice)+len(v.rows)+len(foot) > height {
		return nil, nil, 0
	}
	minRows := max(1, min(3, len(v.rows)))
	if n := max(1, height-1-minRows-len(notice)); len(foot) > n {
		// Keep the way back beside the first actions when space permits.
		back := keys[strings.LastIndex(keys, "  ")+2:]
		last := foot[n-1].plain()
		if textWidth(last)+2+textWidth(back) <= width {
			foot[n-1] = hints(last+"  "+back, width)[0]
		} else if n > 1 {
			foot[n-1] = hints(back, width)[0]
		}
		foot = foot[:n]
	}
	if height < 3 {
		return nil, foot[:height-1], 1
	}
	if n := height - 2 - len(foot); len(notice) > n {
		notice = notice[:n]
		if n > 0 {
			notice[n-1] = append(notice[n-1], uiSpan{"…", ""})
		}
	}
	extra := height - 1 - len(foot) - len(notice) - minRows
	if extra > 0 {
		top = append(top, buildDivider(width))
	}
	if extra > 1 {
		if v.live {
			top = append(top, progressLine(updates.steps, width))
		} else {
			top = append(top, updates.lines(width, max(1, extra-2))...)
		}
	}
	top = append(top, notice...)
	room = height - len(top) - len(foot)
	if len(notice) > 0 && room > minRows+1 {
		top = append(top, nil)
		room--
	}
	if room > minRows {
		room--
	}
	return top, foot, room
}

// List draws a full height screen with the key hints at the bottom and
// returns the pressed key with the selected row. It handles movement itself.
// The cursor stays at the hints, so a prompt can replace them.
func (a *app) list(v view, at int) (string, int, error) {
	restore, err := a.raw()
	if err != nil {
		return "", -1, err
	}
	defer restore()
	fmt.Fprint(a.out, "\x1b[?25l\x1b[H\x1b[2J")
	defer fmt.Fprint(a.out, "\x1b[?25h")
	picks := []int{}
	cur := 0
	for i, r := range v.rows {
		if r.pick {
			if i <= at {
				cur = len(picks)
			}
			picks = append(picks, i)
		}
	}
	watchFD := -1
	var updates menuUpdates
	if v.updates != nil {
		watchFD = watchUpdates(a.root)
		if watchFD >= 0 {
			defer unix.Close(watchFD)
		}
		updates = v.updates()
	}
	offset := 0
	for {
		columns, height := a.dimensions()
		limit := max(1, min(120, columns-4))
		selected := -1
		if len(picks) > 0 {
			selected = picks[cur]
		}
		keys := v.keys
		if selected >= 0 && v.rows[selected].keys != "" {
			keys = v.rows[selected].keys
		}
		top, foot, room := v.layout(keys, limit, height, updates)
		if room == 0 {
			// A confirmation must keep the entire import preview visible.
			fmt.Fprint(a.out, "\x1b[H\x1b[2J  ", a.renderLine(uiLine{{"resize to review import", "33"}}, limit))
			key, err := a.listKey(v, watchFD, &updates)
			if err != nil || key == "escape" || key == "\x03" || key == "\x04" || key == "q" || key == "n" {
				return "esc", selected, err
			}
			continue
		}
		var detail []uiLine
		if selected >= 0 && v.rows[selected].detail != nil {
			indent := v.rows[selected].indent + 2
			lines := v.rows[selected].detail(limit - indent)
			if len(lines) > 0 && room-1-len(lines) >= min(len(v.rows), 3) {
				detail = append(detail, nil)
				for _, line := range lines {
					detail = append(detail, append(uiLine{{strings.Repeat(" ", indent), ""}}, line...))
				}
				room -= len(detail)
			}
		}
		if len(top) > 0 {
			info := v.info
			space := limit - textWidth(top[0].plain())
			if len(v.rows) > room && len(picks) > 1 {
				position := fmt.Sprintf("%d/%d", cur+1, len(picks))
				info = strings.TrimSpace(info + "  " + position)
				if textWidth(info)+2 > space {
					info = position
				}
			}
			if gap := space - textWidth(info); info != "" && gap >= 2 {
				top[0] = append(top[0], uiSpan{strings.Repeat(" ", gap) + info, "2"})
			}
		}
		at := max(0, selected)
		offset = max(0, min(offset, at, len(v.rows)-room), at-room+1)
		var screen strings.Builder
		screen.WriteString("\x1b[H")
		written := 0
		put := func(line uiLine) {
			if written > 0 {
				screen.WriteString("\r\n")
			}
			screen.WriteString("\x1b[2K  " + a.renderLine(line, limit))
			written++
		}
		for _, line := range top {
			put(line)
		}
		for i := offset; i < min(len(v.rows), offset+room); i++ {
			r := v.rows[i]
			line := uiLine{{strings.Repeat(" ", r.indent), ""}}
			if r.label != nil {
				r.line = r.label(limit - r.indent - 2)
			}
			if r.pick {
				mark := uiSpan{"  ", ""}
				if i == selected {
					mark = uiSpan{"› ", "1;36"}
					r.line = highlight(r.line)
				}
				line = append(line, mark)
			}
			put(append(line, r.line...))
		}
		for _, line := range detail {
			put(line)
		}
		for written < height-len(foot) {
			put(nil)
		}
		for _, line := range foot {
			put(line)
		}
		screen.WriteString("\x1b[J")
		if len(foot) > 1 {
			fmt.Fprintf(&screen, "\x1b[%dA", len(foot)-1)
		}
		screen.WriteString("\r")
		fmt.Fprint(a.out, screen.String())
		key, err := a.listKey(v, watchFD, &updates)
		if key == "redraw" {
			if v.live {
				return "refresh", selected, nil
			}
			continue
		}
		if err != nil {
			return "", -1, err
		}
		switch key {
		case "up", "k":
			cur = max(0, cur-1)
		case "down", "j", "\t":
			cur = min(max(0, len(picks)-1), cur+1)
		case "home":
			cur = 0
		case "end", "G":
			cur = max(0, len(picks)-1)
		case "pageup":
			cur = max(0, cur-room)
		case "pagedown":
			cur = min(max(0, len(picks)-1), cur+room)
		case "":
		default:
			if name := map[string]string{"\r": "enter", "\n": "enter", " ": "space", "escape": "esc", "\x03": "esc", "\x04": "esc"}[key]; name != "" {
				key = name
			}
			return key, selected, nil
		}
	}
}

// Wake the same poll that waits for keys, without polling the terminal size.
var resizeFD = sync.OnceValue(func() int {
	fd, err := unix.Eventfd(0, unix.EFD_NONBLOCK|unix.EFD_CLOEXEC)
	if err != nil {
		return -1
	}
	resizes := make(chan os.Signal, 1)
	signal.Notify(resizes, unix.SIGWINCH)
	go func() {
		for range resizes {
			unix.Write(fd, []byte{1, 0, 0, 0, 0, 0, 0, 0})
		}
	}()
	return fd
})

func (a *app) listKey(v view, watchFD int, shown *menuUpdates) (string, error) {
	fds := []unix.PollFd{
		{Fd: int32(a.in.Fd()), Events: unix.POLLIN},
		{Fd: int32(watchFD), Events: unix.POLLIN},
		{Fd: int32(resizeFD()), Events: unix.POLLIN},
	}
	for {
		timeout := -1
		if v.updates != nil && watchFD < 0 {
			timeout = 5000 // Fall back to an occasional stat if watches are unavailable.
		}
		if v.refresh != nil {
			select {
			case <-v.refresh:
				return "refresh", nil
			default:
			}
			timeout = 100
		}
		_, err := unix.Poll(fds, timeout)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return "", err
		}
		if fds[2].Revents != 0 {
			var changes [8]byte
			unix.Read(int(fds[2].Fd), changes[:])
			return "redraw", nil
		}
		if fds[0].Revents != 0 {
			return a.key()
		}
		if v.updates == nil || watchFD >= 0 && fds[1].Revents == 0 {
			continue
		}
		if watchFD >= 0 {
			var events [4096]byte
			if _, err := unix.Read(watchFD, events[:]); err != nil && err != unix.EAGAIN && err != unix.EINTR {
				watchFD, fds[1].Fd = -1, -1
			}
		}
		if next := v.updates(); next.restart != shown.restart || !slices.Equal(next.agents, shown.agents) || !slices.Equal(next.steps, shown.steps) {
			*shown = next
			return "redraw", nil
		}
	}
}

// The selected row turns its plain and bold text cyan; dim details stay dim.
func highlight(line uiLine) uiLine {
	out := make(uiLine, len(line))
	for i, span := range line {
		if span.tone == "" || span.tone == "1" {
			span.tone = "1;36"
		}
		out[i] = span
	}
	return out
}

func mark(on bool) uiSpan {
	if on {
		return uiSpan{"[x]", "32"}
	}
	return uiSpan{"[ ]", "2"}
}

var errWoken = errors.New("woken")

// KeyUntil reads a key, or returns errWoken once done closes first.
func (a *app) keyUntil(done <-chan struct{}) (string, error) {
	for done != nil {
		select {
		case <-done:
			return "", errWoken
		default:
		}
		ready, err := a.inputReady(100 * time.Millisecond)
		if err != nil {
			return "", err
		}
		if ready {
			break
		}
	}
	return a.key()
}

// Prompt edits one line in place of the key hints. Tab extends the line
// through complete when given. Escape or an empty line cancels.
func (a *app) prompt(label, value string, complete func(string) string) (string, error) {
	return a.promptUntil(label, value, complete, nil)
}

// PromptUntil is prompt that ends with errWoken when done closes.
func (a *app) promptUntil(label, value string, complete func(string) string, done <-chan struct{}) (string, error) {
	restore, err := a.raw()
	if err != nil {
		return "", err
	}
	defer restore()
	text := []byte(value)
	pos := len(text)
	for {
		columns, _ := a.dimensions()
		shown := []rune(clean(string(text)))
		cursor := utf8.RuneCount(text[:pos])
		if room := max(1, columns-6-textWidth(label)); len(shown) > room {
			start := min(len(shown)-room, max(0, cursor-room/2))
			if start > 0 {
				shown[start] = '…'
			}
			if start+room < len(shown) {
				shown[start+room-1] = '…'
			}
			shown, cursor = shown[start:start+room], cursor-start
		}
		fmt.Fprint(a.out, "\r\x1b[J  ", a.style(label+":", "1"), " ", string(shown), "\x1b[?25h")
		if back := len(shown) - cursor; back > 0 {
			fmt.Fprintf(a.out, "\x1b[%dD", back)
		}
		key, err := a.keyUntil(done)
		if errors.Is(err, errWoken) {
			fmt.Fprint(a.out, "\r\x1b[J")
			return "", err
		}
		if err != nil {
			return "", errCancelled
		}
		switch key {
		case "\r", "\n":
			fmt.Fprint(a.out, "\r\n")
			s := strings.TrimSpace(string(text))
			if s == "" || !utf8.ValidString(s) {
				return "", errCancelled
			}
			return s, nil
		case "escape", "\x03", "\x04":
			fmt.Fprint(a.out, "\r\n")
			return "", errCancelled
		case "home", "\x01":
			pos = 0
		case "end", "\x05":
			pos = len(text)
		case "left", "\x7f", "\b":
			_, size := utf8.DecodeLastRune(text[:pos])
			if key != "left" {
				text = slices.Delete(text, pos-size, pos)
			}
			pos -= size
		case "right", "delete":
			_, size := utf8.DecodeRune(text[pos:])
			if key == "delete" {
				text = slices.Delete(text, pos, pos+size)
			} else {
				pos += size
			}
		case "\x15":
			text, pos = text[:0], 0
		case "\t":
			if complete != nil {
				if next := complete(string(text)); len(next) <= 4096 {
					text, pos = []byte(next), len(next)
				}
			}
		default:
			if len(key) == 1 && key[0] >= 32 && len(text) < 4096 {
				text = slices.Insert(text, pos, key[0])
				pos++
			}
		}
	}
}

// Ask replaces the key hints with a yes or no question; only y confirms.
func (a *app) ask(question string) bool {
	restore, err := a.raw()
	if err != nil {
		return false
	}
	defer restore()
	fmt.Fprint(a.out, "\r\x1b[J  ", a.style(question, "1"), " ", a.style("[y/n]", "2"), " ")
	key, err := a.key()
	fmt.Fprint(a.out, "\r\n")
	return err == nil && (key == "y" || key == "Y")
}

func (a *app) password(label string, confirm bool) (string, error) {
	data, err := a.readHidden(label)
	if errors.Is(err, errCancelled) || errors.Is(err, errTerminal) {
		return "", err
	}
	if err != nil {
		return "", errors.New("hidden input is unavailable")
	}
	value := string(data)
	if value == "" || len(data) > 8192 || strings.ContainsAny(value, "\r\n\x00") {
		return "", errors.New("enter a nonempty value of at most 8192 bytes")
	}
	if confirm {
		if utf8.RuneCount(data) < 4 {
			return "", errors.New("use at least 4 characters for the password")
		}
		second, err := a.readHidden("repeat " + label)
		if err != nil || string(second) != value {
			return "", errors.New("passwords do not match")
		}
	}
	return value, nil
}

func (a *app) readHidden(label string) ([]byte, error) {
	restore, err := a.raw()
	if err != nil {
		return nil, err
	}
	defer restore()
	fmt.Fprint(a.out, "\r\x1b[J  ", a.style(label+":", "1"), " ")
	defer fmt.Fprint(a.out, "\r\n")
	value := []byte{}
	one := make([]byte, 1)
	for {
		if _, err := a.in.Read(one); err != nil {
			return nil, errCancelled
		}
		switch one[0] {
		case '\r', '\n':
			return value, nil
		case 3, 4, 27:
			return nil, errCancelled
		case 8, 127:
			if len(value) > 0 {
				_, size := utf8.DecodeLastRune(value)
				value = value[:len(value)-size]
			}
		default:
			if len(value) >= 8192 {
				return nil, errors.New("hidden input exceeds 8192 bytes")
			}
			value = append(value, one[0])
		}
	}
}

// Keep absolute paths readable in the menu and relative paths relative to cwd.
func archivePath(path string) (string, error) {
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, path[2:])
	}
	return filepath.Abs(path)
}

// CompletePath extends a typed path like a shell: to the only folder or zip
// archive that matches, or to the longest prefix all matches share. Hidden
// entries match only when the typed name starts with a dot.
func completePath(text string) string {
	if text == "~" {
		return "~/"
	}
	dir, prefix := filepath.Split(text)
	base, err := archivePath(dir)
	if err != nil {
		return text
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		return text
	}
	common, found := "", false
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, prefix) || (strings.HasPrefix(name, ".") && !strings.HasPrefix(prefix, ".")) {
			continue
		}
		folder := e.IsDir()
		if e.Type()&os.ModeSymlink != 0 {
			info, err := os.Stat(filepath.Join(base, name))
			folder = err == nil && info.IsDir()
		}
		if folder {
			name += "/"
		} else if !strings.EqualFold(filepath.Ext(name), ".zip") {
			continue
		}
		if !found {
			common, found = name, true
		}
		for !strings.HasPrefix(name, common) {
			_, size := utf8.DecodeLastRuneInString(common)
			common = common[:len(common)-size]
		}
	}
	if !found {
		return text
	}
	return dir + common
}
