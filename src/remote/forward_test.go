package remote

import (
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestMirroredForwarding(t *testing.T) {
	ip, err := windowsTarget("mirrored")
	if err != nil || ip.String() != "127.0.0.1" {
		t.Fatal("mirrored mode must stay on IPv4 loopback", ip, err)
	}
	if _, err := windowsTarget("unsupported"); err == nil {
		t.Fatal("unexpected fallback for unknown WSL mode")
	}
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: ip})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if forwardStatus(strings.NewReader("ready\r\n"), listener, "") == nil {
		t.Fatal("accepted a helper without a probe")
	}
	for _, tc := range []struct{ status, problem string }{
		{"unreachable", "8443"}, {"network", "private"}, {"occupied", "443"}, {"", "approval"}, {"ready", ""},
	} {
		proof := secret()
		conn, err := net.DialTimeout("tcp4", listener.Addr().String(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		result := forwardStatus(strings.NewReader("probe\r\n"+tc.status+"\r\n"), listener, proof)
		conn.SetReadDeadline(time.Now().Add(time.Second))
		got, err := io.ReadAll(conn)
		conn.Close()
		if err != nil || string(got) != proof {
			t.Fatal("wrong listener proof", err)
		}
		if tc.problem == "" && result != nil || tc.problem != "" && (result == nil || !strings.Contains(result.Error(), tc.problem)) {
			t.Errorf("%s returned %v", tc.status, result)
		}
	}
}
