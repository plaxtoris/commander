package remote

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

const backlog = 512 << 10

// A launcher only receives an entry from the list selected on the host.
type Launcher func(Entry) *exec.Cmd

type Entry struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Agent   string `json:"agent"`
	Run     string `json:"run,omitempty"`
	Running bool   `json:"running,omitempty"`
	Busy    bool   `json:"busy,omitempty"`
}

type screen struct {
	Entry
	f        *os.File
	cmd      *exec.Cmd
	input    chan string
	done     chan struct{}
	history  []byte
	total    int64
	owner    string
	activity time.Time
}

type Input struct {
	Action     string `json:"action"`
	Run        string `json:"run"`
	Text       string `json:"text"`
	Cols, Rows uint16
}

type Request struct {
	Cookie, Stream, ID string
	Input              Input
	Revision           uint64
	Offset             int64
	Run                string
}

type Frame struct {
	Items    []Entry `json:"items,omitempty"`
	ID       string  `json:"id"`
	Revision uint64  `json:"revision"`
	Offset   int64   `json:"offset"`
	Data     []byte  `json:"data,omitempty"`
	Reset    bool    `json:"reset,omitempty"`
	Local    bool    `json:"local,omitempty"`
	Owned    bool    `json:"owned,omitempty"`
	Run      string  `json:"run,omitempty"`
	Error    string  `json:"error,omitempty"`
}

func (h *Host) wake() {
	close(h.updates)
	h.updates = make(chan struct{})
	h.output()
}

func (h *Host) output() {
	h.revision++
	close(h.changed)
	h.changed = make(chan struct{})
}

func (h *Host) find(id string) *screen {
	if id == "" && len(h.screens) > 0 {
		return h.screens[0]
	}
	for _, s := range h.screens {
		if s.ID == id {
			return s
		}
	}
	return nil
}

func (h *Host) entries() []Entry {
	items := make([]Entry, len(h.screens))
	for i, s := range h.screens {
		items[i] = s.Entry
		items[i].Busy = s.Running && time.Since(s.activity) < 3*time.Second
	}
	return items
}

func (h *Host) Entries() []Entry {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.entries()
}

func size(in Input) *pty.Winsize {
	return &pty.Winsize{Cols: min(300, max(20, in.Cols)), Rows: min(120, max(5, in.Rows))}
}

func (h *Host) start(s *screen, in Input) error {
	cmd := h.launch(s.Entry)
	if cmd == nil {
		return errors.New("session unavailable")
	}
	f, err := pty.StartWithSize(cmd, size(in))
	if err != nil {
		return errors.New("could not start terminal")
	}
	s.cmd, s.f, s.Run, s.Running = cmd, f, secret(), true
	s.total, s.history, s.activity = 0, nil, time.Now()
	queue, done := make(chan string, 16), make(chan struct{})
	s.input, s.done = queue, done
	go func() {
		for {
			select {
			case <-done:
				return
			case text := <-queue:
				if _, err := io.WriteString(f, text); err != nil {
					return
				}
			}
		}
	}()
	go func() {
		defer close(done)
		var buf [16 << 10]byte
		for {
			n, err := f.Read(buf[:])
			if n > 0 {
				h.mu.Lock()
				s.total += int64(n)
				s.history = append(s.history, buf[:n]...)
				if len(s.history) > backlog {
					s.history = s.history[len(s.history)-backlog:]
				}
				s.activity = time.Now()
				h.output()
				h.mu.Unlock()
			}
			if err != nil {
				break
			}
		}
		cmd.Wait()
		h.mu.Lock()
		// Resizing also uses the file descriptor under this lock.
		f.Close()
		s.Running = false
		s.owner = ""
		h.wake()
		h.mu.Unlock()
	}()
	return nil
}

func (s *screen) stop() {
	if !s.Running {
		return
	}
	pid, done := s.cmd.Process.Pid, s.done
	syscall.Kill(-pid, syscall.SIGHUP)
	go func() {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			syscall.Kill(-pid, syscall.SIGKILL)
		}
	}()
}

func (h *Host) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	h.pair = pairing{}
	clear(h.grants)
	h.wake()
	var waiting []chan struct{}
	for _, s := range h.screens {
		if s.Running {
			s.stop()
			waiting = append(waiting, s.done)
		}
	}
	h.mu.Unlock()
	timeout := time.After(3 * time.Second)
	for _, done := range waiting {
		select {
		case <-done:
		case <-timeout:
			return
		}
	}
}

// A socket can only write to its selected run. Reconnects never start a process.
func (h *Host) access(r Request) (*grant, *screen, error) {
	g := h.grants[r.Cookie]
	s := h.find(r.ID)
	if h.closed || g == nil || !time.Now().Before(g.expires) || r.Stream == "" || g.stream != r.Stream || g.target != r.ID || s == nil {
		return nil, nil, denied
	}
	return g, s, nil
}

func (h *Host) connect(r Request, out *string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	g := h.grants[r.Cookie]
	if h.closed || g == nil || time.Now().After(g.expires) || h.find(r.ID) == nil {
		return denied
	}
	g.stream, g.target = secret(), r.ID
	*out = g.stream
	h.wake()
	return nil
}

func (h *Host) input(r Request, _ *bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	g, s, err := h.access(r)
	if err != nil {
		return err
	}
	in := r.Input
	if in.Action != "active" && (in.Run != s.Run || s.owner == "local") {
		return errors.New("terminal changed")
	}
	switch in.Action {
	case "start":
		if s.Running {
			return errors.New("already running")
		}
		if err = h.start(s, in); err != nil {
			return err
		}
		s.owner = g.device
		h.wake()
	case "take":
		if !s.Running {
			return denied
		}
		s.owner = g.device
		pty.Setsize(s.f, size(in))
		h.wake()
	case "active":
	default:
		if !s.Running || s.owner != g.device {
			return errors.New("take control to type")
		}
		switch in.Action {
		case "resize":
			return pty.Setsize(s.f, size(in))
		case "input":
			if len(in.Text) > 32<<10 {
				return denied
			}
			select {
			case s.input <- in.Text:
			default:
				return errors.New("terminal busy")
			}
		case "stop":
			s.stop()
		default:
			return denied
		}
	}
	g.expires = minTime(time.Now().Add(idle), g.deadline)
	return nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (s *screen) snapshot(run string, offset int64, out *Frame) {
	from := s.total - int64(len(s.history))
	if run != s.Run || offset < from || offset > s.total {
		offset = from
		out.Reset = true
	}
	out.Offset = min(offset+64<<10, s.total)
	out.Data = append([]byte(nil), s.history[offset-from:out.Offset-from]...)
	out.ID, out.Run = s.ID, s.Run
}

func (h *Host) read(r Request, out *Frame) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	g, s, err := h.access(r)
	if err != nil {
		return err
	}
	if r.Revision == h.revision && r.Offset == s.total && r.Run == s.Run {
		wait := min(4*time.Second, time.Until(g.expires))
		changed := h.changed
		h.mu.Unlock()
		select {
		case <-changed:
		case <-time.After(wait):
		}
		h.mu.Lock()
		if _, _, err = h.access(r); err != nil {
			return err
		}
	}
	out.Items = h.entries()
	out.Revision = h.revision
	out.Owned = s.owner == g.device
	out.Local = s.owner == "local"
	s.snapshot(r.Run, r.Offset, out)
	return nil
}

// Attach takes the keyboard locally until ctrl + ] or process exit.
func (h *Host) Attach(id string, in *os.File, out io.Writer) error {
	fd := int(in.Fd())
	state, err := term.MakeRaw(fd)
	if err != nil {
		return err
	}
	defer term.Restore(fd, state)
	h.mu.Lock()
	s := h.find(id)
	if s == nil || h.closed {
		h.mu.Unlock()
		return denied
	}
	cols, rows, _ := term.GetSize(fd)
	initial := Input{Cols: uint16(cols), Rows: uint16(rows)}
	if !s.Running {
		if err = h.start(s, initial); err != nil {
			h.mu.Unlock()
			return err
		}
	}
	s.owner = "local"
	run := s.Run
	h.wake()
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		if s.Run == run {
			s.owner = ""
		}
		h.wake()
		h.mu.Unlock()
		io.WriteString(out, "\x1b[?1049l\x1b[?25h\x1b[0m")
	}()
	var offset int64
	var buf [4096]byte
	for {
		h.mu.Lock()
		if s.Run != run || h.closed {
			h.mu.Unlock()
			return nil
		}
		var frame Frame
		s.snapshot(run, offset, &frame)
		running := s.Running
		if w, l, e := term.GetSize(fd); running && e == nil && (w != cols || l != rows || offset == 0) {
			cols, rows = w, l
			pty.Setsize(s.f, size(Input{Cols: uint16(w), Rows: uint16(l)}))
		}
		h.mu.Unlock()
		if _, err = out.Write(frame.Data); err != nil {
			return err
		}
		offset = frame.Offset
		if !running {
			return nil
		}
		ready, err := pollInput(fd)
		if err != nil {
			return err
		}
		if ready {
			n, err := in.Read(buf[:])
			if err != nil {
				return err
			}
			for _, b := range buf[:n] {
				if b == 29 {
					return nil
				}
			}
			h.mu.Lock()
			if s.Run == run && s.Running {
				select {
				case s.input <- string(buf[:n]):
				default:
				}
			}
			h.mu.Unlock()
		}
	}
}

func pollInput(fd int) (bool, error) {
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	n, err := unix.Poll(fds, 25)
	if err == unix.EINTR {
		return false, nil
	}
	return n > 0, err
}
