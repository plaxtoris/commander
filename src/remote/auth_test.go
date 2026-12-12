package remote

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/rpc"
	"net/rpc/jsonrpc"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
	"golang.org/x/crypto/acme/autocert"
)

const domain = "commander.test"

func testHost(t *testing.T, launch Launcher) *Host {
	t.Helper()
	h, err := New(domain, t.TempDir(), []Entry{{ID: "one", Name: "first"}, {ID: "two", Name: "second"}}, launch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	return h
}

func TestInvitation(t *testing.T) {
	h := testHost(t, nil)
	for _, bad := range []string{"localhost", "https://host.example", "one.example:443", "127.0.0.1", "../path.test", "x.example/", "*.example", "a..test", "-a.example", "a.test\n"} {
		if ValidDomain(bad) {
			t.Errorf("accepted %q", bad)
		}
	}
	invite := func() string { return strings.TrimPrefix(h.Invite(), "https://"+domain+"/#") }
	pair := func(s string) error { return h.authenticate(AuthRequest{Action: "pair", Body: []byte(s)}, new(Answer)) }
	token := invite()
	if len(token) != 43 || pair("bad") == nil || pair(token) != nil || pair(token) == nil {
		t.Fatal("invitation must be single use")
	}
	token = invite()
	h.pair.expires = time.Now().Add(-1)
	if pair(token) == nil {
		t.Fatal("expired invitation accepted")
	}
	old := invite()
	token = invite()
	if pair(old) == nil {
		t.Fatal("replaced invitation accepted")
	}
	h.CancelInvitation()
	if pair(token) == nil {
		t.Fatal("cancelled invitation accepted")
	}
}

// Exercise real signatures, origins, authenticator flags and both stages of
// the local approval without a browser or an external certificate provider.
func TestPasskey(t *testing.T) {
	h := testHost(t, nil)
	request := func(action, cookie string, body []byte, success bool) Answer {
		t.Helper()
		var out Answer
		err := h.authenticate(AuthRequest{action, cookie, "iPhone", body}, &out)
		if (err == nil) != success {
			t.Fatalf("%s expected success %v, got %v", action, success, err)
		}
		return out
	}
	encode := base64.RawURLEncoding.EncodeToString
	mustJSON := func(v any) []byte {
		b, e := json.Marshal(v)
		if e != nil {
			t.Fatal(e)
		}
		return b
	}
	toCBOR := func(v any) []byte {
		b, e := cbor.Marshal(v)
		if e != nil {
			t.Fatal(e)
		}
		return b
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := []byte("test credential")
	rp := sha256.Sum256([]byte(domain))
	var handle string
	response := func(start Answer, origin string, flags, counter byte) []byte {
		ch := h.challenges[start.Cookie]
		ceremony := "webauthn.get"
		create := flags&64 != 0
		if create {
			ceremony = "webauthn.create"
			handle = encode(ch.device.WebAuthnID())
		}
		data := mustJSON(map[string]string{"type": ceremony, "challenge": ch.data.Challenge, "origin": origin})
		auth := append(rp[:], flags, 0, 0, 0, counter)
		fields := map[string]string{"clientDataJSON": encode(data)}
		if create {
			auth = append(auth, make([]byte, 17)...)
			auth = append(auth, byte(len(id)))
			auth = append(auth, id...)
			auth = append(auth, toCBOR(map[int]any{1: 2, 3: -7, -1: 1, -2: key.X.FillBytes(make([]byte, 32)), -3: key.Y.FillBytes(make([]byte, 32))})...)
			fields["attestationObject"] = encode(toCBOR(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": auth}))
		} else {
			hash := sha256.Sum256(data)
			msg := sha256.Sum256(append(auth, hash[:]...))
			signature, e := ecdsa.SignASN1(rand.Reader, key, msg[:])
			if e != nil {
				t.Fatal(e)
			}
			fields["authenticatorData"] = encode(auth)
			fields["signature"] = encode(signature)
			fields["userHandle"] = handle
		}
		return mustJSON(map[string]any{"id": encode(id), "rawId": encode(id), "type": "public-key", "response": fields})
	}
	const origin = "https://" + domain
	register := func(flags byte, success bool) Answer {
		token := strings.Split(h.Invite(), "#")[1]
		start := request("pair", "", []byte(token), true)
		return request("finish", start.Cookie, response(start, origin, flags, 0), success)
	}
	register(65, false)
	ticket := register(69, true)
	code := h.State().Code
	if len(code) != 6 || h.Confirm("wrong") == nil {
		t.Fatal("missing code check")
	}
	request("confirm", "other", nil, false)
	waiting := request("confirm", ticket.Cookie, nil, true)
	if waiting.Cookie != "" || len(h.grants) != 0 {
		t.Fatal("granted before approval")
	}
	if h.Confirm(code) != nil || h.Confirm(code) == nil {
		t.Fatal("approval must be single use")
	}
	h.CancelInvitation()
	grant := request("confirm", ticket.Cookie, nil, true)
	request("confirm", ticket.Cookie, nil, false)
	request("check", grant.Cookie, nil, true)
	request("lock", grant.Cookie, nil, true)
	request("check", grant.Cookie, nil, false)
	if st, err := os.Stat(filepath.Join(h.dir, "devices.json")); err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("unsafe key file")
	}
	h, err = New(domain, h.dir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	login := func(site string, flags, count byte, success bool) Answer {
		t.Helper()
		start := request("begin", "", nil, true)
		body := response(start, site, flags, count)
		out := request("finish", start.Cookie, body, success)
		request("finish", start.Cookie, body, false)
		return out
	}
	login("https://other.test", 5, 1, false)
	login(origin, 1, 1, false)
	login(origin, 5, 1, true)
	login(origin, 5, 1, false)
	grant = login(origin, 5, 2, true)
	request("check", grant.Cookie, nil, true)
	if err = h.Revoke(h.devices[0].ID); err != nil {
		t.Fatal(err)
	}
	request("check", grant.Cookie, nil, false)
	login(origin, 5, 3, false)
	if keys, err := Devices(h.dir); err != nil || len(keys) != 0 {
		t.Fatal("revocation not saved")
	}
}

func TestPublicSurface(t *testing.T) {
	h := testHost(t, nil)
	local, web := net.Pipe()
	defer local.Close()
	srv := rpc.NewServer()
	if err := srv.RegisterName("Host", bridge{h}); err != nil {
		t.Fatal(err)
	}
	go srv.ServeCodec(jsonrpc.NewServerCodec(local))
	c := client{jsonrpc.NewClient(web)}
	defer c.Close()
	if c.Call("Host.Confirm", "", new(bool)) == nil || c.Put(t.Context(), "../devices.json", nil) == nil {
		t.Fatal("bridge exposed local operations")
	}
	if err := c.Put(t.Context(), domain, []byte("mock certificate")); err != nil {
		t.Fatal(err)
	}
	if data, err := c.Get(t.Context(), domain); err != nil || string(data) != "mock certificate" {
		t.Fatal("certificate cache read", err)
	}
	if err := c.Delete(t.Context(), domain); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(t.Context(), domain); err != autocert.ErrCacheMiss {
		t.Fatal("certificate cache miss", err)
	}
	serve := handler(domain, c)
	for _, tc := range []struct {
		method, url, origin string
		status              int
	}{
		{"GET", "https://commander.test/", "", 200},
		{"GET", "http://commander.test/", "", 404},
		{"GET", "https://other.test/", "", 404},
		{"GET", "https://commander.test/.remote/devices.json", "", 404},
		{"GET", "https://commander.test/?token=bad", "", 404},
		{"GET", "https://commander.test/live", "https://other.test", 403},
		{"GET", "https://commander.test/live", "https://commander.test", 401},
		{"POST", "https://commander.test/auth/begin", "", 403},
		{"POST", "https://commander.test/auth/begin", "https://other.test", 403},
		{"POST", "https://commander.test/auth/begin", "https://commander.test", 200},
	} {
		r := httptest.NewRequest(tc.method, tc.url, nil)
		r.Header.Set("Origin", tc.origin)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		serve.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Errorf("%s %s => %d", tc.method, tc.url, w.Code)
		}
		if w.Code == 200 {
			if w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
				t.Fatal("unsafe headers")
			}
			if tc.method == "POST" {
				cookies := w.Result().Cookies()
				if len(cookies) != 1 || cookies[0].Name != cookieName || !cookies[0].HttpOnly || !cookies[0].Secure || cookies[0].SameSite != http.SameSiteStrictMode || cookies[0].Path != "/" {
					t.Fatal("unsafe cookie")
				}
			}
		}
	}
}
