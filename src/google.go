package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Gmail and Google Calendar share one OAuth login per Google account. A
// Personal mode client needs no app verification and keeps refresh tokens.
// The browser returns the sign in to a listener on this machine only.
const (
	googleScopes  = "https://www.googleapis.com/auth/gmail.modify https://www.googleapis.com/auth/calendar"
	googleSetup   = "https://console.cloud.google.com/auth/overview/personal?apis=ws,wsmcp,tasksmcp&clientType=desktop&isAgent=true"
	googleConsent = "https://accounts.google.com/o/oauth2/v2/auth"
	googleToken   = "https://oauth2.googleapis.com/token"
	gmailAPI      = "https://gmail.googleapis.com"
	calendarAPI   = "https://www.googleapis.com"
)

var googleClientID = regexp.MustCompile(`^[0-9]+-[a-z0-9]+\.apps\.googleusercontent\.com$`)

func (c tokenLogin) validGoogle() bool {
	return c.Site == "" && c.API == "" && c.Identity == c.User && strings.Contains(c.User, "@") &&
		strings.ToLower(c.User) == c.User && !strings.ContainsAny(c.User, " /:") &&
		googleClientID.MatchString(c.Client) && c.Secret != "" && printable(c.Secret, 1024)
}

// HostPath accepts a path copied from Windows, such as "C:\Users\a\x.json".
func hostPath(path string) string {
	path = strings.Trim(strings.TrimSpace(path), `"'`)
	if len(path) > 2 && path[1] == ':' && (path[2] == '\\' || path[2] == '/') {
		drive := strings.ToLower(path[:1])
		if drive[0] >= 'a' && drive[0] <= 'z' {
			return "/mnt/" + drive + strings.ReplaceAll(path[2:], `\`, "/")
		}
	}
	return path
}

// GoogleClientFile proposes the newest downloaded client file, so the usual
// setup needs only enter. WSL sees Windows downloads below /mnt.
func googleClientFile(patterns ...string) string {
	newest, when := "", time.Time{}
	for _, pattern := range patterns {
		matches, _ := filepath.Glob(pattern)
		for _, path := range matches {
			if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.ModTime().After(when) {
				newest, when = path, info.ModTime()
			}
		}
	}
	return newest
}

func readGoogleClient(path string) (string, string, error) {
	path, err := archivePath(hostPath(path))
	if err != nil {
		return "", "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", "", errors.New("could not open the client file")
	}
	defer f.Close()
	var file struct {
		Installed *struct {
			ID     string `json:"client_id"`
			Secret string `json:"client_secret"`
		} `json:"installed"`
		Web json.RawMessage `json:"web"`
	}
	if json.NewDecoder(io.LimitReader(f, 64<<10)).Decode(&file) != nil || file.Installed == nil {
		if file.Web != nil {
			return "", "", errors.New("create a desktop app client; this file belongs to a web client")
		}
		return "", "", errors.New("choose the client file downloaded from google")
	}
	c := file.Installed
	if !googleClientID.MatchString(c.ID) || c.Secret == "" || !printable(c.Secret, 1024) {
		return "", "", errors.New("the client file has no valid google client")
	}
	return c.ID, c.Secret, nil
}

// The OAuth client was deleted or replaced. Like a rejected login it asks to
// sign in again, which then asks for a new client file.
type googleClientError struct{}

func (googleClientError) Error() string {
	return "google rejected the client; sign in again and choose a new client file"
}
func (googleClientError) Unwrap() error { return serviceError(401) }

type googleGrant struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Scope   string `json:"scope"`
	Error   string `json:"error"`
}

// Like requestService, diagnostics never include URLs or response bodies.
func requestGoogleToken(form url.Values) (googleGrant, error) {
	var grant googleGrant
	req, err := http.NewRequest("POST", googleToken, strings.NewReader(form.Encode()))
	if err != nil {
		return grant, errors.New("invalid API request")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := serviceHTTP.Do(req)
	if err != nil {
		return grant, errors.New("service unavailable; check your connection")
	}
	defer resp.Body.Close()
	json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&grant)
	switch {
	case grant.Error == "invalid_grant":
		return grant, serviceError(401)
	case grant.Error == "invalid_client" || grant.Error == "unauthorized_client":
		return grant, googleClientError{}
	case resp.StatusCode != 200:
		return grant, serviceError(resp.StatusCode)
	case grant.Access == "" || !printable(grant.Access, 8192) || !printable(grant.Refresh, 8192):
		return grant, errors.New("google returned no valid access token")
	}
	return grant, nil
}

// GoogleIdentity also proves that the Gmail API answers for this project.
func googleIdentity(auth string) (string, error) {
	data, err := requestService("GET", gmailAPI+"/gmail/v1/users/me/profile", auth, nil)
	if err != nil {
		return "", err
	}
	var profile struct {
		Email string `json:"emailAddress"`
	}
	if json.Unmarshal(data, &profile) != nil {
		return "", errors.New("could not verify Google identity")
	}
	email := strings.ToLower(profile.Email)
	if !strings.Contains(email, "@") || !printable(email, 320) || strings.ContainsAny(email, " /:") {
		return "", errors.New("could not verify Google identity")
	}
	return email, nil
}

// GoogleAccess exchanges the saved refresh token for a short lived access
// token and confirms the account before any request uses it.
func (c tokenLogin) googleAccess() (string, error) {
	grant, err := requestGoogleToken(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {c.Token}, "client_id": {c.Client}, "client_secret": {c.Secret}})
	if err != nil {
		return "", err
	}
	auth := "Bearer " + grant.Access
	identity, err := googleIdentity(auth)
	if err != nil {
		return "", err
	}
	if identity != c.Identity {
		return "", errTokenIdentity
	}
	return auth, nil
}

func googleBase(path string) string {
	if strings.HasPrefix(path, "/gmail/") {
		return gmailAPI
	}
	return calendarAPI
}

// GoogleRequest lets agents read and change mail and their own events while
// nothing reaches other people: no sending, guests, sharing, public events,
// automatic replies or push channels, and event changes notify nobody. It
// returns the checked body, which is exactly what Google receives.
func googleRequest(method, path string, body []byte, account string) (string, []byte, error) {
	if method == "GET" || method == "HEAD" {
		return path, body, nil
	}
	u, err := url.Parse(path)
	if err != nil {
		return "", nil, errors.New("invalid API path")
	}
	parts := strings.Split(strings.ToLower(u.Path), "/")
	last := parts[len(parts)-1]
	switch {
	case parts[1] == "gmail" && last == "send":
		return "", nil, errors.New("sending mail is turned off; create a draft and send it in gmail")
	case contains(parts, "acl"):
		return "", nil, errors.New("calendar sharing is turned off")
	case last == "watch" || parts[1] == "calendar" && parts[3] == "channels":
		return "", nil, errors.New("push notifications are turned off")
	case last == "quickadd":
		return "", nil, errors.New("quick add is turned off; create events with a JSON body")
	case parts[1] == "calendar" && last == "clear":
		return "", nil, errors.New("clearing a calendar is turned off")
	case parts[1] != "calendar" || !contains(parts, "events"):
		return path, body, nil
	}
	if len(body) > 0 {
		if body, err = googleEvent(body, account); err != nil {
			return "", nil, err
		}
	}
	query := u.Query()
	for key := range query {
		if strings.EqualFold(key, "sendUpdates") || strings.EqualFold(key, "sendNotifications") {
			query.Del(key)
		}
	}
	query.Set("sendUpdates", "none")
	u.RawQuery = query.Encode()
	return u.String(), body, nil
}

// GoogleEvent checks keys without regard to case and sends the decoded event
// again, so duplicate or differently written keys cannot slip past.
func googleEvent(body []byte, account string) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var event map[string]any
	if decoder.Decode(&event) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return nil, errors.New("send events as one JSON object")
	}
	if err := checkGoogleEvent(event, account); err != nil {
		return nil, err
	}
	return json.Marshal(event)
}

func checkGoogleEvent(value any, account string) error {
	switch value := value.(type) {
	case []any:
		for _, item := range value {
			if err := checkGoogleEvent(item, account); err != nil {
				return err
			}
		}
	case map[string]any:
		for key, item := range value {
			text, _ := item.(string)
			switch strings.ToLower(key) {
			case "attendees":
				guests, ok := item.([]any)
				if !ok && item != nil {
					return errors.New("guest invitations are turned off; invite guests in google calendar")
				}
				for _, guest := range guests {
					if !googleSelf(guest, account) {
						return errors.New("guest invitations are turned off; invite guests in google calendar")
					}
				}
			case "visibility":
				if strings.EqualFold(text, "public") {
					return errors.New("public events are turned off")
				}
			case "autodeclinemode", "declinemessage":
				if text != "" && text != "declineNone" {
					return errors.New("automatic declines are turned off")
				}
			}
			if err := checkGoogleEvent(item, account); err != nil {
				return err
			}
		}
	}
	return nil
}

// GoogleSelf accepts a guest entry only when every email in it is the account.
func googleSelf(guest any, account string) bool {
	entry, ok := guest.(map[string]any)
	found := false
	for key, value := range entry {
		if strings.EqualFold(key, "email") {
			email, _ := value.(string)
			if !strings.EqualFold(email, account) {
				return false
			}
			found = true
		}
	}
	return ok && found
}

// GoogleShared keeps events with other guests read only, since changing or
// deleting them would reach those people. Rooms are not people.
func googleShared(method, path, account, auth string) error {
	u, err := url.Parse(path)
	if err != nil {
		return errors.New("invalid API path")
	}
	parts := strings.Split(u.Path, "/")
	lower := strings.Split(strings.ToLower(u.Path), "/")
	// /calendar/v3/calendars/CALENDAR/events/EVENT with an optional /move
	if len(parts) < 7 || lower[1] != "calendar" || lower[3] != "calendars" || lower[5] != "events" || method == "GET" || method == "HEAD" ||
		method == "POST" && (len(parts) != 8 || lower[7] != "move") {
		return nil
	}
	data, err := requestService("GET", calendarAPI+strings.Join(parts[:7], "/"), auth, nil)
	if err != nil {
		return err
	}
	var event struct {
		Attendees []struct {
			Email    string `json:"email"`
			Resource bool   `json:"resource"`
		} `json:"attendees"`
	}
	if json.Unmarshal(data, &event) != nil {
		return errors.New("could not read the event")
	}
	for _, guest := range event.Attendees {
		if !guest.Resource && !strings.EqualFold(guest.Email, account) {
			return errors.New("events with other guests are read only; change them in google calendar")
		}
	}
	return nil
}

// SignInGoogle runs the browser part without the native lock, so agents keep
// working meanwhile. SaveGoogle then stores the result under the lock.
func (a *app) signInGoogle(selected *member) (tokenLogin, error) {
	var c tokenLogin
	hint := ""
	if selected != nil {
		fmt.Fprintln(a.out, selected.label())
		records, err := a.tokenLogins("google")
		if err != nil {
			return c, err
		}
		c, hint = records[selected.selector()], selected.Account
		if c.Client != "" {
			_, err := requestGoogleToken(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {c.Token}, "client_id": {c.Client}, "client_secret": {c.Secret}})
			if errors.Is(err, googleClientError{}) {
				c.Client = ""
			}
		}
	}
	if c.Client == "" {
		fmt.Fprintf(a.out, "one time setup in your google account:\n  1. open %s\n  2. keep desktop app, create the client and download its file\n", a.link(googleSetup))
		home, _ := os.UserHomeDir()
		suggestion := googleClientFile(filepath.Join(home, "Downloads", "client_secret_*.json"), "/mnt/*/Users/*/Downloads/client_secret_*.json")
		path, err := a.prompt("client file", suggestion, nil)
		if err != nil {
			return c, err
		}
		if c.Client, c.Secret, err = readGoogleClient(path); err != nil {
			return c, err
		}
	}
	code, verifier, redirect, err := a.googleConsent(c.Client, hint)
	if err != nil {
		return c, err
	}
	fmt.Fprintln(a.errOut, "checking account…")
	grant, err := requestGoogleToken(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier}, "redirect_uri": {redirect}, "client_id": {c.Client}, "client_secret": {c.Secret}})
	if err != nil {
		return c, err
	}
	granted := strings.Fields(grant.Scope)
	for _, scope := range strings.Fields(googleScopes) {
		if !contains(granted, scope) {
			return c, errors.New("allow gmail and calendar access, then try again")
		}
	}
	if grant.Refresh == "" {
		return c, errors.New("google returned no lasting login; try again")
	}
	auth := "Bearer " + grant.Access
	for {
		c.User, err = googleIdentity(auth)
		if err == nil {
			_, err = requestService("GET", calendarAPI+"/calendar/v3/users/me/calendarList?maxResults=1", auth, nil)
		}
		if !errors.Is(err, serviceError(403)) {
			break
		}
		project, _, _ := strings.Cut(c.Client, "-")
		fmt.Fprintf(a.out, "turn on gmail and calendar for this google project:\n  %s\n", a.link("https://console.cloud.google.com/flows/enableapi?apiid=gmail.googleapis.com,calendar-json.googleapis.com&project="+project))
		if !a.ask("check again?") {
			return c, errCancelled
		}
	}
	if err != nil {
		return c, err
	}
	c.Token, c.Identity = grant.Refresh, c.User
	if selected != nil && c.member("google").id() != selected.id() {
		return c, errors.New("check the selected account identity")
	}
	return c, nil
}

func (a *app) saveGoogle(c tokenLogin) error {
	records, err := a.tokenLogins("google")
	if err != nil {
		return err
	}
	key := c.member("google").selector()
	if previous, ok := records[key]; ok && previous.Identity != c.Identity {
		return errors.New("account identity changed; remove the saved login first")
	}
	records[key] = c
	if err = a.writeTokenLogins("google", records); err != nil {
		return err
	}
	fmt.Fprintln(a.errOut, "connected.")
	return nil
}

// GoogleConsent prints the sign in link and waits for the browser to return
// to this machine. A pasted address covers browsers on another computer.
func (a *app) googleConsent(client, hint string) (code, verifier, redirect string, err error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", "", "", err
	}
	redirect = "http://" + listener.Addr().String() + "/"
	verifier, state := rand.Text()+rand.Text(), rand.Text()
	challenge := sha256.Sum256([]byte(verifier))
	query := url.Values{
		"client_id": {client}, "redirect_uri": {redirect}, "response_type": {"code"}, "scope": {googleScopes},
		"access_type": {"offline"}, "prompt": {"consent"}, "state": {state},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])}, "code_challenge_method": {"S256"},
	}
	if hint != "" {
		query.Set("login_hint", hint)
	}
	returned := make(chan url.Values, 1)
	done := make(chan struct{})
	var once sync.Once
	server := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		values := r.URL.Query()
		if r.URL.Path != "/" || values.Get("state") != state {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if values.Get("code") == "" {
			fmt.Fprintln(w, "sign in was cancelled. you can close this tab.")
		} else {
			fmt.Fprintln(w, "sign in received. you can close this tab and return to commander.")
		}
		once.Do(func() { returned <- values; close(done) })
	})}
	go server.Serve(listener)
	defer server.Close()
	fmt.Fprintf(a.out, "open this link and allow gmail and calendar:\n  %s\n\n", a.link(googleConsent+"?"+query.Encode()))
	var values url.Values
	for values == nil {
		pasted, err := a.promptUntil("or paste the browser address", "", nil, done)
		switch {
		case errors.Is(err, errWoken):
			values = <-returned
		case err != nil:
			return "", "", "", err
		default:
			u, e := url.Parse(strings.TrimSpace(pasted))
			if e != nil || u.Query().Get("state") != state {
				fmt.Fprintln(a.out, "  this address belongs to another sign in")
				continue
			}
			values = u.Query()
		}
	}
	if values.Get("code") == "" || values.Get("error") != "" {
		return "", "", "", errors.New("google sign in was cancelled")
	}
	return values.Get("code"), verifier, redirect, nil
}
