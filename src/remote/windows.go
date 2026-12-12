package remote

import (
	"bufio"
	"context"
	_ "embed"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"time"
)

//go:embed forward.ps1
var forwardScript string

const powerShell = "/mnt/c/Windows/System32/WindowsPowerShell/v1.0/powershell.exe"

func WindowsMode() string {
	if _, err := os.Stat(powerShell); err != nil || os.Getenv("WSL_INTEROP") == "" {
		return ""
	}
	out, err := exec.Command("wslinfo", "--networking-mode").Output()
	if err != nil {
		// Older WSL installations predate wslinfo and use NAT.
		return "nat"
	}
	switch mode := strings.ToLower(strings.TrimSpace(string(out))); mode {
	case "mirrored", "nat":
		return mode
	default:
		return "unsupported"
	}
}

// Mirrored WSL shares localhost with Windows. In NAT mode Windows uses the
// separate guest address. Verify the actual path in both cases before UAC.
func windowsTarget(mode string) (net.IP, error) {
	switch mode {
	case "mirrored":
		return net.IPv4(127, 0, 0, 1), nil
	case "nat":
	default:
		return nil, errors.New("automatic forwarding needs WSL mirrored or NAT networking")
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
			return ip, nil
		}
	}
	return nil, errors.New("no private WSL IPv4 address")
}

func Listen(mode string) (*net.TCPListener, error) {
	addr := &net.TCPAddr{Port: 8443}
	if mode == "" {
		return net.ListenTCP("tcp", addr)
	}
	ip, err := windowsTarget(mode)
	if err != nil {
		return nil, err
	}
	addr.IP = ip
	return net.ListenTCP("tcp4", addr)
}

// This random value exists only during setup. Never send a credential or
// start HTTPS until Windows has identified the listener we reserved.
func proveListener(listener *net.TCPListener, proof string) error {
	if err := listener.SetDeadline(time.Now().Add(6 * time.Second)); err != nil {
		return err
	}
	defer listener.SetDeadline(time.Time{})
	conn, err := listener.AcceptTCP()
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetWriteDeadline(time.Now().Add(time.Second))
	_, err = io.WriteString(conn, proof)
	return err
}

func forwardError(status string) error {
	switch status {
	case "network":
		return errors.New("select one active private Windows network with an IPv4 gateway")
	case "occupied":
		return errors.New("Windows port 443 is busy · check existing HTTPS services and forwarding rules")
	case "unreachable":
		return errors.New("Windows could not verify Commander in WSL · check port 8443 and WSL networking")
	default:
		return errors.New("Windows forwarding failed · check administrator approval and firewall settings")
	}
}

func forwardStatus(out io.Reader, listener *net.TCPListener, proof string) error {
	lines := bufio.NewScanner(out)
	if !lines.Scan() || lines.Text() != "probe" {
		return forwardError("")
	}
	if proveListener(listener, proof) != nil {
		return forwardError("unreachable")
	}
	if !lines.Scan() {
		return forwardError("")
	}
	if status := lines.Text(); status != "ready" {
		return forwardError(status)
	}
	return nil
}

// Closing the pipe releases the Windows helper, including after a crash.
func Forward(ctx context.Context, listener *net.TCPListener, cancel context.CancelFunc) (func() error, error) {
	target := listener.Addr().(*net.TCPAddr).IP.String()
	proof := secret()
	script := strings.NewReplacer("WSL_ADDRESS", target, "WSL_PROOF", proof).Replace(forwardScript)
	cmd := exec.Command(powerShell, "-NoProfile", "-NonInteractive", "-Command", script)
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
	ready := make(chan error, 1)
	go func() {
		setupErr := forwardStatus(out, listener, proof)
		ready <- setupErr
		done <- cmd.Wait()
		if setupErr == nil {
			cancel()
		}
	}()
	select {
	case err := <-ready:
		if err != nil {
			in.Close()
			return nil, err
		}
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
	case <-ctx.Done():
		in.Close()
		return nil, ctx.Err()
	case <-time.After(90 * time.Second):
		in.Close()
		return nil, errors.New("Windows forwarding timed out · retry and approve the Windows prompt")
	}
}
