// Package remote provides the optional web interface for a running Commander.
package remote

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	wa "github.com/go-webauthn/webauthn/webauthn"
)

const idle = 5 * time.Minute
const pairTTL = time.Minute

var denied = errors.New("access denied")
var label = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func ValidDomain(domain string) bool {
	if len(domain) > 160 || !strings.Contains(domain, ".") || net.ParseIP(domain) != nil {
		return false
	}
	for _, part := range strings.Split(domain, ".") {
		if !label.MatchString(part) {
			return false
		}
	}
	return true
}

type Device struct {
	ID   string
	Name string
	Key  wa.Credential
}

func (d Device) WebAuthnID() []byte          { return []byte(d.ID) }
func (d Device) WebAuthnName() string        { return d.Name }
func (d Device) WebAuthnDisplayName() string { return d.Name }
func (d Device) WebAuthnCredentials() []wa.Credential {
	if len(d.Key.ID) == 0 {
		return nil
	}
	return []wa.Credential{d.Key}
}

type challenge struct {
	expires time.Time
	data    wa.SessionData
	device  Device
}

type grant struct {
	device            string
	expires, deadline time.Time
	stream, target    string
}

type pairing struct {
	secret, code, ticket string
	expires              time.Time
	device               Device
	allowed              bool
}

// Only the local terminal can issue an invitation, approve a key or revoke one.
type Host struct {
	mu               sync.Mutex
	domain, dir      string
	auth             *wa.WebAuthn
	pair             pairing
	devices          []Device
	grants           map[string]*grant
	challenges       map[string]challenge
	changed, updates chan struct{}
	status           string
	ready, closed    bool
	screens          []*screen
	launch           Launcher
	revision         uint64
}

func New(domain, dir string, entries []Entry, launch Launcher) (*Host, error) {
	if !ValidDomain(domain) {
		return nil, errors.New("enter a hostname without a port or path")
	}
	auth, err := wa.New(&wa.Config{RPID: domain, RPDisplayName: "Commander", RPOrigins: []string{"https://" + domain},
		AuthenticatorSelection: protocol.AuthenticatorSelection{UserVerification: protocol.VerificationRequired, ResidentKey: protocol.ResidentKeyRequirementRequired, RequireResidentKey: protocol.ResidentKeyRequired()}})
	if err != nil {
		return nil, err
	}
	h := &Host{dir: dir, domain: domain, auth: auth, grants: map[string]*grant{}, challenges: map[string]challenge{}, changed: make(chan struct{}), updates: make(chan struct{}), launch: launch, status: "starting https"}
	for _, item := range entries {
		h.screens = append(h.screens, &screen{Entry: item})
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	h.devices, err = Devices(dir)
	return h, err
}

func Devices(dir string) ([]Device, error) {
	var devices []Device
	b, err := os.ReadFile(filepath.Join(dir, "devices.json"))
	if err == nil {
		err = json.Unmarshal(b, &devices)
	}
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return devices, nil
}

func secret() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func (h *Host) Invite() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pair = pairing{secret: secret(), expires: time.Now().Add(pairTTL)}
	return "https://" + h.domain + "/#" + h.pair.secret
}

func (h *Host) save(devices []Device) error {
	data, err := json.Marshal(devices)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(h.dir, ".devices-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(f.Name(), filepath.Join(h.dir, "devices.json")); err == nil {
		h.devices = devices
	}
	return err
}

func (h *Host) CancelInvitation() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.pair.allowed {
		h.pair = pairing{}
	}
}

func (h *Host) Confirm(code string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := &h.pair
	if h.closed || code == "" || p.code != code || p.allowed || time.Now().After(p.expires) {
		return denied
	}
	if err := h.save(append(slices.Clone(h.devices), p.device)); err != nil {
		return err
	}
	p.allowed = true
	p.expires = time.Now().Add(pairTTL)
	return nil
}

func (h *Host) Revoke(id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	for k, g := range h.grants {
		if g.device == id {
			delete(h.grants, k)
		}
	}
	if h.pair.device.ID == id {
		h.pair = pairing{}
	}
	h.wake()
	h.devices = slices.DeleteFunc(h.devices, func(d Device) bool { return d.ID == id })
	return h.save(h.devices)
}

type State struct {
	Status, Code, Device string
	Ready, Closed        bool
	Until                time.Time
	Devices              []Device
	Online               int
	Changed              <-chan struct{}
}

func (h *Host) State() State {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := State{Closed: h.closed, Status: h.status, Ready: h.ready, Devices: slices.Clone(h.devices), Changed: h.updates, Until: h.pair.expires}
	if time.Now().Before(h.pair.expires) && !h.pair.allowed {
		s.Code = h.pair.code
		s.Device = h.pair.device.Name
	}
	for _, g := range h.grants {
		if time.Now().Before(g.expires) {
			s.Online++
		}
	}
	return s
}

type AuthRequest struct {
	Action, Cookie, Platform string
	Body                     []byte
}

type Answer struct {
	Cookie string
	Data   json.RawMessage `json:",omitempty"`
}

func (h *Host) authenticate(in AuthRequest, out *Answer) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	if h.closed || len(in.Body) > 64<<10 {
		return denied
	}
	for id, c := range h.challenges {
		if !now.Before(c.expires) {
			delete(h.challenges, id)
		}
	}
	for k, g := range h.grants {
		if !now.Before(g.expires) {
			delete(h.grants, k)
		}
	}
	p := &h.pair
	var device Device
	switch in.Action {
	case "begin", "pair":
		if len(h.challenges) >= 64 {
			return denied
		}
		var opts any
		var data *wa.SessionData
		var err error
		if in.Action == "pair" {
			if len(h.devices) >= 16 || p.secret == "" || !now.Before(p.expires) || subtle.ConstantTimeCompare(in.Body, []byte(p.secret)) != 1 {
				return denied
			}
			p.secret = ""
			name := "browser"
			for _, kind := range []string{"iPhone", "iPad", "Android", "Windows", "Macintosh", "Linux"} {
				if strings.Contains(in.Platform, kind) {
					name = kind
					break
				}
			}
			device = Device{ID: secret(), Name: name + " · " + now.Format("02 Jan 15:04")}
			p.device = device
			h.wake()
			p.expires = now.Add(2 * time.Minute)
			opts, data, err = h.auth.BeginRegistration(device)
		} else {
			opts, data, err = h.auth.BeginDiscoverableLogin()
		}
		if err != nil {
			return denied
		}
		out.Cookie = secret()
		h.challenges[out.Cookie] = challenge{now.Add(2 * time.Minute), *data, device}
		out.Data, err = json.Marshal(opts)
		return err
	case "finish":
		c, ok := h.challenges[in.Cookie]
		delete(h.challenges, in.Cookie)
		if !ok {
			return denied
		}
		if c.device.ID != "" {
			if p.device.ID != c.device.ID || !now.Before(p.expires) {
				return denied
			}
			parsed, err := protocol.ParseCredentialCreationResponseBytes(in.Body)
			if err != nil {
				return denied
			}
			cred, err := h.auth.CreateCredential(c.device, c.data, parsed)
			if err != nil {
				return denied
			}
			for _, old := range h.devices {
				if bytes.Equal(old.Key.ID, cred.ID) {
					return denied
				}
			}
			p.device.Key = *cred
			var b [4]byte
			rand.Read(b[:])
			p.code = fmt.Sprintf("%06d", binary.BigEndian.Uint32(b[:])%1000000)
			p.ticket = secret()
			p.expires = now.Add(pairTTL)
			out.Cookie = p.ticket
			out.Data, _ = json.Marshal(map[string]string{"code": p.code})
			h.wake()
			return nil
		}
		parsed, err := protocol.ParseCredentialRequestResponseBytes(in.Body)
		if err != nil {
			return denied
		}
		user, cred, err := h.auth.ValidatePasskeyLogin(func(id, handle []byte) (wa.User, error) {
			for _, d := range h.devices {
				if bytes.Equal(d.Key.ID, id) && bytes.Equal(d.WebAuthnID(), handle) {
					return d, nil
				}
			}
			return nil, denied
		}, c.data, parsed)
		if err != nil || cred.Authenticator.CloneWarning {
			return denied
		}
		device = user.(Device)
		if cred.Authenticator.SignCount != device.Key.Authenticator.SignCount || cred.Flags.BackupState != device.Key.Flags.BackupState {
			updated := slices.Clone(h.devices)
			for i := range updated {
				if updated[i].ID == device.ID {
					updated[i].Key = *cred
				}
			}
			if err := h.save(updated); err != nil {
				return denied
			}
		}
	case "confirm":
		if p.ticket == "" || p.ticket != in.Cookie || !now.Before(p.expires) {
			return denied
		}
		if !p.allowed {
			out.Data = json.RawMessage(`{"waiting":true}`)
			return nil
		}
		device = p.device
		*p = pairing{}
	case "check":
		if h.grants[in.Cookie] == nil {
			return denied
		}
		return nil
	case "lock":
		if h.grants[in.Cookie] != nil {
			delete(h.grants, in.Cookie)
			h.wake()
		}
		return nil
	default:
		return denied
	}
	// A new sign in replaces the previous browser session for this passkey.
	for k, g := range h.grants {
		if g.device == device.ID {
			delete(h.grants, k)
		}
	}
	out.Cookie = secret()
	h.grants[out.Cookie] = &grant{device: device.ID, expires: now.Add(idle), deadline: now.Add(12 * time.Hour)}
	h.wake()
	return nil
}
