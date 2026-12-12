package remote

import (
	"context"
	"crypto/tls"
	"embed"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/rpc"
	"net/rpc/jsonrpc"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"
	"golang.org/x/net/netutil"
	"golang.org/x/sys/unix"
)

//go:embed web/*
var assets embed.FS

// Only these methods are visible to the network process. Pairing decisions,
// key storage, session selection and process creation stay in the local UI.
type bridge struct{ h *Host }

func (b bridge) Auth(in AuthRequest, out *Answer) error { return b.h.authenticate(in, out) }
func (b bridge) Connect(r Request, out *string) error   { return b.h.connect(r, out) }
func (b bridge) Input(r Request, out *bool) error       { return b.h.input(r, out) }
func (b bridge) Read(r Request, out *Frame) error       { return b.h.read(r, out) }

func (b bridge) Status(status string, _ *bool) error {
	h := b.h
	h.mu.Lock()
	defer h.mu.Unlock()
	switch status {
	case "ready":
		h.ready = true
	case "requesting certificate", "certificate failed · check dns and tcp 443":
	default:
		return denied
	}
	if h.status == status {
		return nil
	}
	h.status = status
	h.wake()
	return nil
}

type CacheFile struct {
	Action, Key string
	Data        []byte
}

func (b bridge) Cache(f CacheFile, out *[]byte) error {
	switch f.Key {
	case b.h.domain, b.h.domain + "+rsa", b.h.domain + "+token", "acme_account+key", "acme_account.key":
	default:
		return denied
	}
	if len(f.Data) > 64<<10 {
		return denied
	}
	cache := autocert.DirCache(filepath.Join(b.h.dir, "tls"))
	ctx := context.Background()
	switch f.Action {
	case "get":
		data, err := cache.Get(ctx, f.Key)
		*out = data
		return err
	case "put":
		return cache.Put(ctx, f.Key, f.Data)
	case "delete":
		return cache.Delete(ctx, f.Key)
	}
	return denied
}

func (h *Host) Serve(ctx context.Context, listener *net.TCPListener) error {
	file, err := listener.File()
	if err != nil {
		return err
	}
	defer file.Close()
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	local := os.NewFile(uintptr(pair[0]), "host")
	defer local.Close()
	child := os.NewFile(uintptr(pair[1]), "web")
	defer child.Close()
	server := rpc.NewServer()
	if err = server.RegisterName("Host", bridge{h}); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "/proc/self/exe", "remote-web", h.domain)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	cmd.Dir = "/"
	cmd.ExtraFiles = []*os.File{child, file}
	if err = cmd.Start(); err != nil {
		return err
	}
	child.Close()
	go server.ServeCodec(jsonrpc.NewServerCodec(local))
	return cmd.Wait()
}

type client struct{ *rpc.Client }

func (c client) Get(_ context.Context, key string) ([]byte, error) {
	var data []byte
	err := c.Call("Host.Cache", CacheFile{Action: "get", Key: key}, &data)
	if err != nil && err.Error() == autocert.ErrCacheMiss.Error() {
		return nil, autocert.ErrCacheMiss
	}
	return data, err
}

func (c client) Put(_ context.Context, key string, data []byte) error {
	return c.Call("Host.Cache", CacheFile{Action: "put", Key: key, Data: data}, new([]byte))
}

func (c client) Delete(_ context.Context, key string) error {
	return c.Call("Host.Cache", CacheFile{Action: "delete", Key: key}, new([]byte))
}

// Web runs in a separate process with no working directory, account environment,
// terminal or inherited installation handles. Never serve as root.
func Web(domain string) error {
	if !ValidDomain(domain) {
		return denied
	}
	if os.Geteuid() == 0 {
		if syscall.Setgroups(nil) != nil || syscall.Setgid(65534) != nil || syscall.Setuid(65534) != nil || os.Geteuid() == 0 {
			return denied
		}
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	f := os.NewFile(3, "host")
	if f == nil {
		return denied
	}
	c := client{rpc.NewClientWithCodec(jsonrpc.NewClientCodec(f))}
	defer c.Close()
	report := func(state string) error { return c.Call("Host.Status", state, new(bool)) }
	if err := report("requesting certificate"); err != nil {
		return err
	}
	fd := os.NewFile(4, "https")
	if fd == nil {
		return denied
	}
	ln, err := net.FileListener(fd)
	fd.Close()
	if err != nil {
		return err
	}
	defer ln.Close()
	manager := &autocert.Manager{Prompt: autocert.AcceptTOS, HostPolicy: autocert.HostWhitelist(domain), Cache: c}
	config := &tls.Config{MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1", acme.ALPNProto},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if hello.ServerName != domain {
				return nil, denied
			}
			return manager.GetCertificate(hello)
		}}
	srv := &http.Server{Handler: handler(domain, c), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 12 * time.Second,
		WriteTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192, ErrorLog: log.New(io.Discard, "", 0)}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(tls.NewListener(netutil.LimitListener(ln, 64), config)) }()
	_, err = manager.GetCertificate(&tls.ClientHelloInfo{ServerName: domain, CipherSuites: []uint16{tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256}, SignatureSchemes: []tls.SignatureScheme{tls.ECDSAWithP256AndSHA256}, SupportedCurves: []tls.CurveID{tls.CurveP256}})
	if err != nil {
		report("certificate failed · check dns and tcp 443")
		return err
	}
	if err = report("ready"); err != nil {
		return err
	}
	for {
		select {
		case err := <-done:
			return err
		case <-time.After(15 * time.Second):
			if err = report("ready"); err != nil {
				return err
			}
		}
	}
}

const cookieName = "__Host-commander"

func handler(domain string, c client) http.Handler {
	files := http.FileServerFS(assets)
	// All clients share the same small budget. Port forwarding can hide the peer address.
	var mu sync.Mutex
	next := time.Now()
	allow := func() bool {
		mu.Lock()
		defer mu.Unlock()
		now := time.Now()
		if next.After(now.Add(15 * time.Second)) {
			return false
		}
		if next.Before(now) {
			next = now
		}
		next = next.Add(time.Second)
		return true
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.Host != domain || r.URL.RawQuery != "" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self'; font-src 'self'; connect-src 'self' wss://"+domain+"; manifest-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Strict-Transport-Security", "max-age=86400")
		w.Header().Set("Cache-Control", "no-store")
		path := r.URL.Path
		if r.Method == "GET" && path != "/live" {
			switch path {
			case "/", "/app.js", "/app.css", "/icon.svg", "/LICENSE.txt":
			case "/app.webmanifest":
				w.Header().Set("Content-Type", "application/manifest+json")
			case "/terminal.js", "/terminal.css":
				w.Header().Set("Content-Encoding", "gzip")
				if path == "/terminal.js" {
					w.Header().Set("Content-Type", "text/javascript")
				} else {
					w.Header().Set("Content-Type", "text/css")
				}
				path += ".gz"
			default:
				http.NotFound(w, r)
				return
			}
			r.URL.Path = "/web" + path
			files.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("Origin") != "https://"+domain {
			w.WriteHeader(403)
			return
		}
		var token string
		if cookie, err := r.Cookie(cookieName); err == nil {
			token = cookie.Value
		}
		if r.Method == "GET" && path == "/live" {
			if len(token) != 43 || c.Call("Host.Auth", AuthRequest{Action: "check", Cookie: token}, new(Answer)) != nil {
				w.WriteHeader(401)
				return
			}
			c.live(w, r, token)
			return
		}
		if r.Method != "POST" || !strings.HasPrefix(path, "/auth/") || r.Header.Get("Content-Type") != "application/json" {
			w.WriteHeader(400)
			return
		}
		action := strings.TrimPrefix(path, "/auth/")
		if (action == "begin" || action == "pair") && !allow() {
			w.WriteHeader(429)
			return
		}
		if action != "begin" && action != "pair" && action != "lock" && len(token) != 43 {
			w.WriteHeader(401)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		if err != nil {
			w.WriteHeader(413)
			return
		}
		var out Answer
		if err = c.Call("Host.Auth", AuthRequest{action, token, r.UserAgent(), body}, &out); err != nil {
			w.WriteHeader(401)
			return
		}
		if out.Cookie != "" || action == "lock" {
			cookie := &http.Cookie{Name: cookieName, Value: out.Cookie, Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode}
			if action == "lock" {
				cookie.MaxAge = -1
			}
			http.SetCookie(w, cookie)
		}
		w.Header().Set("Content-Type", "application/json")
		if len(out.Data) == 0 {
			out.Data = json.RawMessage(`{}`)
		}
		w.Write(out.Data)
	})
}

func (c client) live(w http.ResponseWriter, r *http.Request, token string) {
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(48 << 10)
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	_, id, err := ws.Read(ctx)
	cancel()
	if err != nil || len(id) > 64 {
		return
	}
	req := Request{Cookie: token, ID: string(id)}
	var stream string
	if err = c.Call("Host.Connect", req, &stream); err != nil {
		ws.Close(websocket.StatusPolicyViolation, "locked")
		return
	}
	req.Stream = stream
	ctx, cancel = context.WithCancel(r.Context())
	defer cancel()
	write := func(frame Frame) error {
		data, err := json.Marshal(frame)
		if err != nil {
			return err
		}
		timeout, stop := context.WithTimeout(ctx, 8*time.Second)
		defer stop()
		return ws.Write(timeout, websocket.MessageText, data)
	}
	go func(req Request) {
		defer cancel()
		for {
			_, data, err := ws.Read(ctx)
			if err != nil {
				return
			}
			var input Input
			if json.Unmarshal(data, &input) != nil {
				return
			}
			req.Input = input
			if err = c.Call("Host.Input", req, new(bool)); err != nil {
				if write(Frame{Error: "action unavailable · check session"}) != nil {
					return
				}
			}
		}
	}(req)
	for ctx.Err() == nil {
		var frame Frame
		if err = c.Call("Host.Read", req, &frame); err != nil {
			ws.Close(websocket.StatusPolicyViolation, "locked")
			return
		}
		req.Run, req.Revision, req.Offset = frame.Run, frame.Revision, frame.Offset
		if err = write(frame); err != nil {
			return
		}
		// Coalesce bursts from busy terminals before the next snapshot.
		time.Sleep(20 * time.Millisecond)
	}
}
