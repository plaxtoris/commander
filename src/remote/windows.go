package remote

import (
	"bufio"
	"context"
	_ "embed"
	"errors"
	"net"
	"os"
	"os/exec"
	"strings"
	"time"
)

//go:embed forward.ps1
var forwardScript string

const powerShell = "/mnt/c/Windows/System32/WindowsPowerShell/v1.0/powershell.exe"

func Windows() bool {
	_, err := os.Stat(powerShell)
	return err == nil && os.Getenv("WSL_INTEROP") != ""
}

// Reserve the endpoint before requesting elevated forwarding. Keep it
// bound until Windows has removed the mapping.
func Listen(auto bool) (*net.TCPListener, error) {
	addr := &net.TCPAddr{Port: 8443}
	if !auto {
		return net.ListenTCP("tcp", addr)
	}
	if out, err := exec.Command("wslinfo", "--networking-mode").Output(); err == nil && strings.TrimSpace(string(out)) != "nat" {
		return nil, errors.New("automatic forwarding needs WSL NAT · use manual forwarding")
	}
	nic, err := net.InterfaceByName("eth0")
	if err != nil {
		return nil, err
	}
	addrs, err := nic.Addrs()
	if err != nil {
		return nil, err
	}
	for _, a := range addrs {
		if ip, _, e := net.ParseCIDR(a.String()); e == nil && ip.To4() != nil && ip.IsPrivate() {
			addr.IP = ip
			return net.ListenTCP("tcp4", addr)
		}
	}
	return nil, errors.New("no private WSL IPv4 address")
}

// Closing the pipe releases the Windows helper, including after a crash.
func Forward(ctx context.Context, listener *net.TCPListener, cancel context.CancelFunc) (func() error, error) {
	target := listener.Addr().(*net.TCPAddr).IP.String()
	cmd := exec.Command(powerShell, "-NoProfile", "-NonInteractive", "-Command", strings.ReplaceAll(forwardScript, "WSL_ADDRESS", target))
	cmd.Dir = "/mnt/c/Windows/System32"
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	ready := make(chan bool, 1)
	go func() {
		line, _ := bufio.NewReader(out).ReadString('\n')
		ready <- strings.TrimSpace(line) == "ready"
		done <- cmd.Wait()
		cancel()
	}()
	select {
	case ok := <-ready:
		if ok {
			return func() error {
				in.Close()
				select {
				case e := <-done:
					if e == nil {
						return nil
					}
				case <-time.After(12 * time.Second):
				}
				return errors.New("check Windows · port 443 cleanup not confirmed")
			}, nil
		}
	case <-ctx.Done():
	case <-time.After(90 * time.Second):
	}
	in.Close()
	return nil, errors.New("forwarding failed · check approval, private Windows network and free port 443")
}
