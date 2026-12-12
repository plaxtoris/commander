package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/creack/pty"
	"github.com/plaxtoris/commander/src/remote"
)

func TestInteractiveRemoteControl(t *testing.T) {
	a := testApp(t)
	s := addSession(t, a, "work", member{Service: "codex", Account: "work", Key: jsonKey("work")})
	ui := openUI(t, a.root, &pty.Winsize{Rows: 18, Cols: 48})
	ui.wait(t, "[w] remote control")
	ui.send(t, "w")
	ui.wait(t, "[ ] allow shell")
	ui.send(t, "\r")
	ui.wait(t, "public hostname:")
	ui.send(t, "example.test:443\r")
	ui.wait(t, "without https://")
	ui.send(t, "\r")
	ui.wait(t, "public hostname:")
	ui.send(t, "Phone.Example.Test\r")
	ui.wait(t, "phone.example.test")
	ui.send(t, " ")
	ui.wait(t, "[x] work")
	ui.send(t, "s")
	ui.wait(t, "accept terms and start?")
	ui.send(t, "n")
	ui.wait(t, "share sessions")
	ui.send(t, "q")
	ui.wait(t, "[q] quit")
	ui.send(t, "q")
	if err := ui.command.Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(a.root, ".remote", "phone.example.test", "tls")); !os.IsNotExist(err) {
		t.Fatal("started before confirmation")
	}
	t.Setenv("UNRELATED_SECRET", "not for agents")
	cmd := a.remoteCommand(remote.Entry{ID: s.ID})
	if cmd == nil || cmd.Args[len(cmd.Args)-1] != "remote-agent" || strings.Contains(strings.Join(cmd.Env, "\n"), "UNRELATED_SECRET") {
		t.Fatal("wrong launcher or leaked environment")
	}
	if a.remoteCommand(remote.Entry{ID: "../outside"}) != nil {
		t.Fatal("accepted invalid id")
	}
}
