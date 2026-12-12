package remote

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestRemoteTerminal(t *testing.T) {
	h := testHost(t, func(item Entry) *exec.Cmd {
		if item.ID != "one" {
			return nil
		}
		return exec.Command("/bin/sh", "-c", "printf ready; while read -r line; do echo got:$line; done")
	})
	newGrant := func(token string) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.grants[token] = &grant{device: token, expires: time.Now().Add(idle), deadline: time.Now().Add(time.Hour)}
	}
	newGrant("phone")
	newGrant("tablet")
	var stream string
	for _, req := range []Request{{Cookie: "phone", ID: "not-shared"}, {Cookie: "phone", ID: "one/shell"}, {Cookie: "bad", ID: "one"}} {
		if h.connect(req, &stream) == nil {
			t.Fatal("connected without permission")
		}
	}
	connect := func(key string) Request {
		t.Helper()
		req := Request{Cookie: key, ID: "one"}
		if err := h.connect(req, &req.Stream); err != nil {
			t.Fatal(err)
		}
		return req
	}
	phone := connect("phone")
	frame := func(req Request) Frame {
		t.Helper()
		var f Frame
		if err := h.read(req, &f); err != nil {
			t.Fatal(err)
		}
		return f
	}
	action := func(req Request, kind, value string, allowed bool) {
		t.Helper()
		req.Input.Action, req.Input.Text = kind, value
		if err := h.input(req, nil); (err == nil) != allowed {
			t.Fatalf("%s expected success %v, got %v", kind, allowed, err)
		}
	}
	if f := frame(phone); len(f.Items) != 2 || f.Items[0].Running {
		t.Fatal("connection started a terminal")
	}
	action(phone, "start", "", true)
	action(phone, "start", "", false)
	started := frame(phone)
	if !started.Owned || !started.Reset || started.Run == "" {
		t.Fatal("missing terminal ownership")
	}
	phone.Input.Run = started.Run
	stale := phone
	phone = connect("phone")
	phone.Input.Run = started.Run
	action(stale, "input", "stale", false)
	other := phone
	other.ID = "two"
	if h.read(other, new(Frame)) == nil {
		t.Fatal("socket changed target")
	}
	action(phone, "input", strings.Repeat("x", 33<<10), false)
	action(phone, "input", "hello\r", true)
	until := time.Now().Add(4 * time.Second)
	for !bytes.Contains(frame(phone).Data, []byte("got:hello")) {
		if time.Now().After(until) {
			t.Fatal("no command output")
		}
		time.Sleep(10 * time.Millisecond)
	}
	tablet := connect("tablet")
	tablet.Input.Run = started.Run
	action(tablet, "input", "no", false)
	action(tablet, "take", "", true)
	action(phone, "stop", "", false)
	if err := h.Revoke("tablet"); err != nil {
		t.Fatal(err)
	}
	action(tablet, "input", "no", false)
	if h.read(tablet, new(Frame)) == nil {
		t.Fatal("reading after revoke")
	}
	action(phone, "take", "", true)
	h.mu.Lock()
	h.grants["phone"].expires = time.Now()
	h.mu.Unlock()
	if h.read(phone, new(Frame)) == nil {
		t.Fatal("reading after expiry")
	}
	action(phone, "input", "no", false)
	h.Close()
	if h.Entries()[0].Running {
		t.Fatal("terminal left running")
	}
}

func TestSnapshot(t *testing.T) {
	s := screen{Entry: Entry{Run: "current"}, history: []byte("last"), total: 100}
	for _, tc := range []struct {
		run    string
		offset int64
		reset  bool
		data   string
	}{
		{"current", 98, false, "st"}, {"current", 100, false, ""}, {"old", 100, true, "last"},
		{"current", -1, true, "last"}, {"current", 200, true, "last"},
	} {
		var f Frame
		s.snapshot(tc.run, tc.offset, &f)
		if string(f.Data) != tc.data || f.Offset != 100 || f.Reset != tc.reset {
			t.Errorf("%+v => %+v", tc, f)
		}
	}
}
