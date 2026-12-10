package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestGoogleRequestsStayInsideTheAccount(t *testing.T) {
	const me = "alice@gmail.com"
	events := "/calendar/v3/calendars/primary/events"
	for _, tc := range []struct{ method, path, body, want string }{
		{"POST", "/gmail/v1/users/me/messages/Send", `{}`, ""},
		{"POST", events + "/quickadd", "", ""},
		{"POST", "/calendar/v3/calendars/primary/clear", "", ""},
		{"PATCH", events + "/e1?sendNotifications=true", `{"summary":"x"}`, events + "/e1?sendUpdates=none"},
		{"POST", events, `{"Attendees":[{"email":"bob@example.com"}]}`, ""},
		{"POST", events, `{"attendees":[{"email":"bob@example.com","Email":"alice@gmail.com"}]}`, ""},
		{"POST", events, `{"attendees":[{"displayName":"alice"}]}`, ""},
		{"POST", events, `{"attendees":"bob@example.com"}`, ""},
		{"POST", events, `{"visibility":"Public"}`, ""},
		{"POST", events, `{"visibility":"private"}`, events + "?sendUpdates=none"},
		{"POST", events, `{"eventType":"outOfOffice","outOfOfficeProperties":{"autoDeclineMode":"declineAllConflictingInvitations"}}`, ""},
		{"POST", events, `{"eventType":"focusTime","focusTimeProperties":{"autoDeclineMode":"declineNone","declineMessage":"busy"}}`, ""},
		{"POST", events, `{"eventType":"focusTime","focusTimeProperties":{"autoDeclineMode":"declineNone"}}`, events + "?sendUpdates=none"},
		{"POST", events, `{"summary":"a"} {"summary":"b"}`, ""},
		{"GET", "/gmail/v1/users/me/messages?q=is:unread", "", "/gmail/v1/users/me/messages?q=is%3Aunread"},
		// Agents write searches with plain spaces; Google rejects them unencoded.
		{"GET", "/gmail/v1/users/me/messages?q=from:bank newer_than:7d&maxResults=5", "", "/gmail/v1/users/me/messages?maxResults=5&q=from%3Abank+newer_than%3A7d"},
		{"DELETE", "/gmail/v1/users/me/messages/m1", "", ""},
		{"DELETE", "/gmail/v1/users/me/threads/t1", "", ""},
		{"POST", "/gmail/v1/users/me/messages/batchDelete", `{"ids":["m1"]}`, ""},
		{"POST", "/gmail/v1/users/me/messages/m1/trash", "", "/gmail/v1/users/me/messages/m1/trash"},
		{"DELETE", "/gmail/v1/users/me/drafts/d1", "", "/gmail/v1/users/me/drafts/d1"},
		{"POST", "/gmail/v1/users/me/drafts", `{"message":{"raw":"eA"}}`, "/gmail/v1/users/me/drafts"},
		{"POST", "/gmail/v1/users/me/messages/m1/modify", `{"removeLabelIds":["UNREAD"]}`, "/gmail/v1/users/me/messages/m1/modify"},
		{"POST", "/gmail/v1/users/me/labels", `{"name":"acl"}`, "/gmail/v1/users/me/labels"},
		{"POST", "/gmail/v1/users/me/messages/send", `{}`, ""},
		{"POST", "/gmail/v1/users/me/drafts/send", `{"id":"d1"}`, ""},
		{"POST", "/gmail/v1/users/me/watch", `{}`, ""},
		{"GET", "/calendar/v3/calendars/primary/acl", "", "/calendar/v3/calendars/primary/acl"},
		{"POST", events, `{"summary":"focus"}`, events + "?sendUpdates=none"},
		{"PATCH", events + "/e1?sendUpdates=all", `{"summary":"moved"}`, events + "/e1?sendUpdates=none"},
		{"DELETE", events + "/e1", "", events + "/e1?sendUpdates=none"},
		{"POST", events, `{"attendees":[{"email":"Alice@gmail.com"}]}`, events + "?sendUpdates=none"},
		{"POST", events, `{"attendees":[{"email":"bob@example.com"}]}`, ""},
		{"PUT", events + "/e1", `{"attendees":[{"email":"alice@gmail.com"},{"email":"bob@example.com"}]}`, ""},
		{"POST", events + "/import", `{"attendees":[{"displayName":"bob"}]}`, ""},
		{"POST", events, `not json`, ""},
		{"POST", events + "/quickAdd?text=lunch", "", ""},
		{"POST", events + "/watch", `{}`, ""},
		{"POST", "/calendar/v3/channels/stop", `{}`, ""},
		{"POST", "/calendar/v3/calendars/primary/acl", `{"role":"reader"}`, ""},
		{"DELETE", "/calendar/v3/calendars/primary/acl/user:bob@example.com", "", ""},
	} {
		path, err := apiEndpoint("google", tc.path)
		if err == nil {
			path, _, err = googleRequest(tc.method, path, []byte(tc.body), me)
		}
		if tc.want == "" && err == nil || tc.want != "" && (err != nil || path != tc.want) {
			t.Errorf("%s %s %s = %q, %v", tc.method, tc.path, tc.body, path, err)
		}
	}
	// Google receives exactly the event that was checked.
	_, body, err := googleRequest("POST", events, []byte(`{"attendees":[{"email":"bob@example.com"}],"attendees":[],"count":12345678901234567890}`), me)
	if err != nil || string(body) != `{"attendees":[],"count":12345678901234567890}` {
		t.Fatal("event body", string(body), err)
	}
	if _, _, err := googleRequest("DELETE", "/gmail/v1/users/me/messages/m1", nil, me); err == nil || !strings.Contains(err.Error(), "trash") {
		t.Fatal("permanent deletion does not point to trash", err)
	}
	for _, path := range []string{"/gmail/v1/users/me/messages?q=%zz", "/gmail/v1/users/me/messages/send/", "/gmail/v1/users/me/messages/send;x", "/gmail/v1/users/bob@example.com/messages", "/drive/v3/files", "/upload/gmail/v1/users/me/messages/send", "/gmail/v1/users/me/../../calendar", "/calendar/v3/%2e%2e/x", "https://evil.test/gmail/v1/users/me/"} {
		if _, err := apiEndpoint("google", path); err == nil {
			t.Error("accepted", path)
		}
	}
}

func TestGoogleCLIRefreshesAccessAndKeepsMailInside(t *testing.T) {
	a := testApp(t)
	c, other := tokenFixture("google", "alice"), tokenFixture("google", "other")
	saveTokenFixture(t, a, "google", c, other)
	useSession(t, a, "work", c.member("google"))
	var lock sync.Mutex
	calls := []string{}
	useServiceFixture(t, func(w http.ResponseWriter, r *http.Request) {
		lock.Lock()
		calls = append(calls, r.Method+" "+r.Host+r.URL.Path)
		lock.Unlock()
		if r.URL.Path != "/token" && r.Header.Get("Authorization") != "Bearer fixture-access" {
			t.Error("wrong Google authorization", r.URL.Path)
		}
		switch r.Host + r.URL.Path {
		case "oauth2.googleapis.com/token":
			r.ParseForm()
			if r.PostForm.Get("grant_type") != "refresh_token" || r.PostForm.Get("refresh_token") != c.Token || r.PostForm.Get("client_id") != c.Client || r.PostForm.Get("client_secret") != c.Secret {
				t.Error("wrong refresh", r.PostForm)
			}
			fmt.Fprint(w, `{"access_token":"fixture-access","expires_in":3599,"token_type":"Bearer"}`)
		case "gmail.googleapis.com/gmail/v1/users/me/profile":
			fmt.Fprint(w, `{"emailAddress":"alice@gmail.com"}`)
		case "gmail.googleapis.com/gmail/v1/users/me/messages":
			if r.URL.Query().Get("q") != "is:unread from:bob" {
				t.Error("changed query", r.URL.RawQuery)
			}
			fmt.Fprint(w, `{"messages":[]}`)
		case "www.googleapis.com/calendar/v3/calendars/primary/events/shared":
			if r.Method != "GET" {
				t.Error("changed an event with guests")
			}
			fmt.Fprint(w, `{"attendees":[{"email":"alice@gmail.com","self":true},{"email":"bob@example.com"}]}`)
		case "www.googleapis.com/calendar/v3/calendars/primary/events/own":
			if r.Method == "PATCH" && r.URL.Query().Get("sendUpdates") != "none" {
				t.Error("own event change notifies", r.URL.RawQuery)
			}
			fmt.Fprint(w, `{"attendees":[{"email":"alice@gmail.com"},{"email":"room@resource.calendar.google.com","resource":true}]}`)
		case "www.googleapis.com/calendar/v3/calendars/primary/events":
			body, _ := io.ReadAll(r.Body)
			if r.Method != "POST" || r.URL.Query().Get("sendUpdates") != "none" || string(body) != `{"summary":"focus"}` {
				t.Error("changed event request", r.Method, r.URL.RawQuery, string(body))
			}
			fmt.Fprint(w, `{"id":"e1"}`)
		default:
			t.Error("unexpected request", r.Host, r.URL.Path)
			w.WriteHeader(404)
		}
	})
	output := func() string {
		out := a.out.(*bytes.Buffer).String()
		a.out = &bytes.Buffer{}
		return out
	}
	if err := a.command([]string{"exec", "--", "google", "whoami"}); err != nil {
		t.Fatal(err)
	}
	if got := output(); !strings.Contains(got, "alice@gmail.com") || strings.Contains(got, "secret") || strings.Contains(got, "fixture-access") {
		t.Fatal("unsafe identity output", got)
	}
	if err := a.command([]string{"exec", "--", "google", "api", "/gmail/v1/users/me/messages?q=is:unread%20from:bob"}); err != nil {
		t.Fatal(err)
	}
	if got := output(); got != `{"messages":[]}` {
		t.Fatal("polluted stdout", got)
	}
	input := filepath.Join(t.TempDir(), "event.json")
	mustWrite(t, input, []byte(`{"summary":"focus"}`))
	if err := a.command([]string{"exec", "--", "google", "api", "/calendar/v3/calendars/primary/events", "-X", "POST", "--input", input}); err != nil {
		t.Fatal(err)
	}
	if got := output(); got != `{"id":"e1"}` {
		t.Fatal("polluted stdout", got)
	}
	before := len(calls)
	err := a.command([]string{"exec", "--", "google", "api", "/gmail/v1/users/me/messages/send", "-X", "POST", "--input", input})
	if err == nil || !strings.Contains(err.Error(), "sending mail is turned off") {
		t.Fatal("sent mail", err)
	}
	if err = a.command([]string{"exec", "--", "google", "whoami", "--account", other.member("google").selector()}); err == nil {
		t.Fatal("used an unselected account")
	}
	if len(calls) != before || before != 8 {
		t.Fatal("unexpected Google requests", calls)
	}
	err = a.command([]string{"exec", "--", "google", "api", "/calendar/v3/calendars/primary/events/shared", "-X", "PATCH", "--input", input})
	if err == nil || !strings.Contains(err.Error(), "read only") || len(calls) != before+3 {
		t.Fatal("changed an event with guests", err, calls)
	}
	if err = a.command([]string{"exec", "--", "google", "api", "/calendar/v3/calendars/primary/events/own", "-X", "PATCH", "--input", input}); err != nil || len(calls) != before+7 {
		t.Fatal("own event", err, calls)
	}
}

func TestGoogleRevokedOrChangedLoginStopsBeforeActing(t *testing.T) {
	for _, mode := range []string{"revoked", "identity"} {
		t.Run(mode, func(t *testing.T) {
			a := testApp(t)
			c := tokenFixture("google", "alice")
			saveTokenFixture(t, a, "google", c)
			useSession(t, a, "work", c.member("google"))
			var calls atomic.Int32
			useServiceFixture(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				switch {
				case mode == "revoked":
					w.WriteHeader(400)
					fmt.Fprintf(w, `{"error":"invalid_grant","error_description":%q}`, c.Token)
				case r.URL.Path == "/token":
					fmt.Fprint(w, `{"access_token":"fixture-access"}`)
				case r.URL.Path == "/gmail/v1/users/me/profile":
					fmt.Fprint(w, `{"emailAddress":"bob@gmail.com"}`)
				default:
					t.Error("acted before verifying the login", r.URL.Path)
				}
			})
			err := a.command([]string{"exec", "--", "google", "api", "/gmail/v1/users/me/labels/l1", "-X", "DELETE"})
			want, state, requests := "reconnect", "Sign in again", int32(1)
			if mode == "identity" {
				want, state, requests = "identity changed", "Check identity", 2
			}
			if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), c.Token) || calls.Load() != requests {
				t.Fatal(err, calls.Load())
			}
			if rows := a.resolve([]member{c.member("google")}); rows[0].State != state {
				t.Fatal("health state", rows[0].State)
			}
		})
	}
}

// Agents read help before first use, so it must name the recipes and limits.
func TestGoogleHelpListsRecipesAndLimits(t *testing.T) {
	a := testApp(t)
	out, err := a.tokenRun("google", []string{"help"}, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"api PATH", "format=raw", "/drafts", "/trash", "settings/timezone", "sending mail", "read only"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("help lacks %q:\n%s", want, out)
		}
	}
	out, _ = a.tokenRun("dockerhub", []string{"help"}, true)
	if !strings.Contains(string(out), "DOCKER_ARGS\n\nuses the session selection") {
		t.Fatalf("docker command is not listed with the other commands:\n%s", out)
	}
}

func TestGooglePastedClientIsChecked(t *testing.T) {
	const id, secret = "123456789012-abc.apps.googleusercontent.com", "GOCSPX-fixture"
	if googleClientIDError(id) != nil || googleSecretError(secret) != nil {
		t.Fatal("rejected a valid client")
	}
	if err := googleClientIDError(secret); err == nil || !strings.Contains(err.Error(), "client secret") {
		t.Fatal("secret accepted or unexplained in the id field", err)
	}
	if err := googleSecretError(id); err == nil || !strings.Contains(err.Error(), "client id") {
		t.Fatal("id accepted or unexplained in the secret field", err)
	}
	for _, value := range []string{"evil.example.com", "123-abc.apps.googleusercontent.com.evil", ""} {
		if googleClientIDError(value) == nil {
			t.Error("accepted client id", value)
		}
	}
	for _, value := range []string{"two words", "bad\x1b[31m"} {
		if googleSecretError(value) == nil {
			t.Error("accepted client secret", value)
		}
	}
}

func TestGoogleLoginRecordsAreValidated(t *testing.T) {
	if c := tokenFixture("google", "alice"); !c.valid("google") {
		t.Fatal("rejected a valid login")
	}
	for i, change := range []func(*tokenLogin){
		func(c *tokenLogin) { c.Client = "evil.example.com" },
		func(c *tokenLogin) { c.Secret = "" },
		func(c *tokenLogin) { c.User, c.Identity = "Alice@gmail.com", "Alice@gmail.com" },
		func(c *tokenLogin) { c.Identity = "bob@gmail.com" },
		func(c *tokenLogin) { c.API = "https://evil.test" },
	} {
		c := tokenFixture("google", "alice")
		change(&c)
		if c.valid("google") {
			t.Error("accepted invalid login", i)
		}
	}
	hub := tokenFixture("dockerhub", "alice")
	hub.Client, hub.Secret = tokenFixture("google", "alice").Client, "x"
	if hub.valid("dockerhub") {
		t.Fatal("accepted Google client fields for Docker Hub")
	}
}

func TestInteractiveGoogleLogin(t *testing.T) {
	const clientID = "123456789012-fixture.apps.googleusercontent.com"
	for _, mode := range []string{"callback", "swapped", "paste", "enable", "scope", "denied", "reconnect"} {
		t.Run(mode, func(t *testing.T) {
			a := testApp(t)
			if mode == "reconnect" {
				old := tokenFixture("google", "alice")
				old.Client = "123456789012-deleted.apps.googleusercontent.com"
				saveTokenFixture(t, a, "google", old)
				addSession(t, a, "work", old.member("google"))
			} else {
				addSession(t, a, "work")
			}
			var lock sync.Mutex
			consent := url.Values{}
			var profiles atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Host + r.URL.Path {
				case "oauth2.googleapis.com/token":
					r.ParseForm()
					if r.PostForm.Get("grant_type") == "refresh_token" && mode == "reconnect" {
						w.WriteHeader(401)
						fmt.Fprint(w, `{"error":"invalid_client","error_description":"The OAuth client was deleted."}`)
						return
					}
					lock.Lock()
					sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
					if r.PostForm.Get("grant_type") != "authorization_code" || r.PostForm.Get("code") != "fixture-code" || r.PostForm.Get("client_id") != clientID || r.PostForm.Get("client_secret") != "fixture-client-secret" || r.PostForm.Get("redirect_uri") != consent.Get("redirect_uri") || base64.RawURLEncoding.EncodeToString(sum[:]) != consent.Get("code_challenge") {
						t.Error("incorrect code exchange", r.PostForm)
					}
					lock.Unlock()
					scope := googleScopes
					if mode == "scope" {
						scope = "https://www.googleapis.com/auth/gmail.modify"
					}
					fmt.Fprintf(w, `{"access_token":"fixture-access","refresh_token":"fixture-refresh","scope":%q,"expires_in":3599}`, scope)
				case "gmail.googleapis.com/gmail/v1/users/me/profile":
					if r.Header.Get("Authorization") != "Bearer fixture-access" {
						t.Error("wrong authorization")
					}
					if mode == "enable" && profiles.Add(1) == 1 {
						w.WriteHeader(403)
						return
					}
					fmt.Fprint(w, `{"emailAddress":"Alice@gmail.com"}`)
				case "www.googleapis.com/calendar/v3/users/me/calendarList":
					fmt.Fprint(w, `{"items":[]}`)
				default:
					t.Error("unexpected service request", r.Host, r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			t.Setenv("COMMANDER_UI_SERVICE_URL", server.URL)
			s := openUI(t, a.root)
			s.wait(t, "[q] quit")
			s.send(t, "e")
			s.wait(t, "+ add account")
			if mode == "reconnect" {
				s.send(t, "l")
			} else {
				s.send(t, "a")
				s.wait(t, "gmail and calendar")
				s.send(t, strings.Repeat("\x1b[B", 10)+"\r")
			}
			s.wait(t, "client id:")
			if !strings.Contains(s.output, "https://console.cloud.google.com/auth/overview/personal?apis=ws,wsmcp,tasksmcp&clientType=desktop&isAgent=true") {
				t.Fatal("no setup link", s.output)
			}
			if mode == "swapped" {
				// Each value comes from its own copy button, so a mix up is likely.
				s.send(t, "GOCSPX-pasted-first\r")
				s.wait(t, "this is the client secret; paste the client id first")
				s.send(t, clientID+"\r")
				s.wait(t, "client secret:")
				s.send(t, clientID+"\r")
				s.wait(t, "this is the client id")
			} else {
				s.send(t, clientID+"\r")
				s.wait(t, "client secret:")
			}
			s.send(t, "fixture-client-secret\r")
			s.wait(t, "browser address:")
			if os.Getenv("SHOW_SCREEN") == mode {
				t.Log(s.output)
			}
			link := regexp.MustCompile(`https://accounts\.google\.com/o/oauth2/v2/auth\?[^\s\x1b]+`).FindString(s.output)
			u, err := url.Parse(link)
			if err != nil || link == "" {
				t.Fatal("no consent link", s.output)
			}
			q := u.Query()
			redirect := q.Get("redirect_uri")
			// Agents keep working while the browser part of the sign in runs.
			unlock, err := a.installationLock("native", true, false)
			if err != nil {
				t.Fatal("sign in blocked other Commander calls", err)
			}
			unlock()
			if mode == "reconnect" && q.Get("login_hint") != "alice@gmail.com" {
				t.Fatal("reconnect did not suggest the account", link)
			}
			if q.Get("client_id") != clientID || q.Get("scope") != googleScopes || q.Get("access_type") != "offline" || q.Get("prompt") != "consent" || q.Get("code_challenge_method") != "S256" || q.Get("state") == "" || !strings.HasPrefix(redirect, "http://127.0.0.1:") {
				t.Fatal("unexpected consent link", link)
			}
			lock.Lock()
			consent = q
			lock.Unlock()
			result := url.Values{"state": {q.Get("state")}, "code": {"fixture-code"}}
			if mode == "denied" {
				result = url.Values{"state": {q.Get("state")}, "error": {"access_denied"}}
			}
			back := redirect + "?" + result.Encode()
			if mode == "paste" {
				s.send(t, back+"\r")
			} else {
				resp, err := http.Get(redirect + "?state=other&code=fixture-code")
				if err != nil || resp.StatusCode != 404 {
					t.Fatal("accepted a foreign callback", err)
				}
				resp.Body.Close()
				resp, err = http.Get(back)
				if err != nil {
					t.Fatal(err)
				}
				page, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if !strings.Contains(string(page), "close this tab") {
					t.Fatal("browser page", string(page))
				}
			}
			switch mode {
			case "enable":
				s.wait(t, "check again?")
				if !strings.Contains(s.output, "https://console.cloud.google.com/flows/enableapi?apiid=gmail.googleapis.com,calendar-json.googleapis.com&project=123456789012") {
					t.Fatal("no link to turn on the APIs", s.output)
				}
				s.send(t, "y")
				s.wait(t, "[x] alice@gmail.com")
			case "scope":
				s.wait(t, "select all on the google page")
			case "denied":
				s.wait(t, "sign in was cancelled")
			case "reconnect":
				s.wait(t, "alice@gmail.com connected")
			default:
				s.wait(t, "[x] alice@gmail.com")
			}
			s.send(t, "\x1b")
			s.wait(t, "[q] quit")
			s.send(t, "q")
			if err := s.command.Wait(); err != nil {
				t.Fatal(err)
			}
			for chunk := range s.chunks {
				s.output += chunk
			}
			for _, secret := range []string{"fixture-refresh", "fixture-access", "fixture-client-secret", "GOCSPX-pasted-first"} {
				if strings.Contains(s.output, secret) {
					t.Fatal("terminal exposed", secret)
				}
			}
			records, err := a.tokenLogins("google")
			if err != nil {
				t.Fatal(err)
			}
			if mode == "scope" || mode == "denied" {
				if len(records) != 0 {
					t.Fatal("saved an incomplete login")
				}
				return
			}
			c := records["alice@gmail.com"]
			if len(records) != 1 || c.Token != "fixture-refresh" || c.Client != clientID || c.Secret != "fixture-client-secret" || c.Identity != "alice@gmail.com" {
				t.Fatal("saved login", records)
			}
		})
	}
}
