package main

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func (a *app) replaceInstallation(p profileArchive) error {
	p, err := normalizeArchive(p)
	if err != nil {
		return err
	}
	return a.restoreArchive(p)
}

func (a *app) sessionArchive(s session) (profileArchive, error) {
	return a.archiveSessions([]session{s}, nil)
}

func TestSessionExportIncludesSharedMemoryAndOnlySelectedLogins(t *testing.T) {
	source := testApp(t)
	members := fixtureLogins(t, source)
	work, err := source.newSession("work", []member{members[0], members[3]}, []string{"company/*"})
	if err != nil {
		t.Fatal(err)
	}
	addSession(t, source, "private", members...)
	if err := source.renameLogin(members[0], "alice", "work code"); err != nil {
		t.Fatal(err)
	}
	if err := source.renameLogin(members[1], "project", "private cloud"); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(source.root, "MEMORY.md"), []byte("* Keep replies concise.\n"))
	payload, err := source.exportSnapshot([]string{work.ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	if payload.Memory == nil || *payload.Memory != "* Keep replies concise.\n" || len(payload.Profile.Profiles) != 1 || len(payload.Logins) != 2 || !bytes.Equal(encode(payload.Accounts), encode(work.Accounts)) {
		t.Fatal("archive lost shared memory or changed the session selection")
	}
	if !reflect.DeepEqual(payload.LoginNames, loginNames{members[0].id(): "work code"}) {
		t.Fatal("export included the wrong login names", payload.LoginNames)
	}
	stale := session{Name: "stale", Accounts: []member{members[0], ghMember("gone")}, Repositories: []string{}}
	if _, err = source.sessionArchive(stale); err == nil || !strings.Contains(err.Error(), "gone @ github.com has no saved login") {
		t.Fatal("export did not name the missing login", err)
	}
}

// Leftovers lists planted local data that an import must remove.
func leftovers(t *testing.T, root string) []string {
	t.Helper()
	var found []string
	filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		data, _ := os.ReadFile(path)
		for _, mark := range []string{"other-secret", "other-refresh", "project-secret", "fixture-secret-bob", "old chat", "Old preference", "old-model", "old name"} {
			if bytes.Contains(data, []byte(mark)) {
				found = append(found, mark+" in "+path)
			}
		}
		return nil
	})
	return found
}

func TestImportReplacesEverything(t *testing.T) {
	source := testApp(t)
	members := fixtureLogins(t, source)
	google := tokenFixture("google", "alice")
	saveTokenFixture(t, source, "google", google)
	work, err := source.newSession("work", []member{members[0], members[3], google.member("google")}, []string{"company/*"})
	if err != nil {
		t.Fatal(err)
	}
	if err = source.renameLogin(members[0], "alice", "work code"); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(source.root, "MEMORY.md"), []byte("* Keep replies concise.\n"))
	if err = writeAgentConfig(t, source, "pi", `{"defaultModel":"new-model"}`); err != nil {
		t.Fatal(err)
	}
	payload, err := source.exportSnapshot([]string{work.ID}, true)
	if err != nil {
		t.Fatal(err)
	}

	target := testApp(t)
	fixtureLogins(t, target)
	saveTokenFixture(t, target, "dockerhub", tokenFixture("dockerhub", "bob"))
	mustWrite(t, filepath.Join(target.root, ".secrets/coding/claude/local/account.json"), encode(object{"type": "native"}))
	mustWrite(t, filepath.Join(target.root, ".secrets/coding/claude/local/native/history.jsonl"), []byte("old chat"))
	for _, cache := range []string{
		".secrets/.config/gcloud/access_tokens.db",
		".secrets/.runtime/.run-abandoned/.secrets/credentials.db",
		".sessions/0123456789abcdef01234567/codex/history.jsonl",
	} {
		mustWrite(t, filepath.Join(target.root, cache), []byte("other-secret"))
	}
	project := filepath.Join(target.root, "workspaces/work/project/uncommitted.txt")
	mustWrite(t, project, []byte("project file"))
	staleCheck := target.healthRecorder()
	old := addSession(t, target, "work", ghMember("other"))
	addSession(t, target, "private", hMember("project"))
	mustWrite(t, filepath.Join(target.root, ".sessions", old.ID, "codex", "history.jsonl"), []byte("old chat"))
	mustWrite(t, filepath.Join(target.root, "MEMORY.md"), []byte("* Old preference.\n"))
	if err = target.renameLogin(ghMember("other"), "other", "old name"); err != nil {
		t.Fatal(err)
	}
	if err = writeAgentConfig(t, target, "codex", `model = "old-model"`); err != nil {
		t.Fatal(err)
	}
	if len(leftovers(t, target.root)) == 0 {
		t.Fatal("fixture planted no local data")
	}

	if err = target.replaceInstallation(payload); err != nil {
		t.Fatal(err)
	}
	staleCheck([]account{{member: ghMember("other"), State: "Ready"}})
	if len(target.health()) != 0 {
		t.Fatal("an earlier account check recreated old profile data")
	}
	if data, err := os.ReadFile(project); err != nil || string(data) != "project file" {
		t.Fatal("import touched a workspace", err)
	}
	if found := leftovers(t, target.root); len(found) > 0 {
		t.Fatal("import kept local data", found)
	}
	all, err := target.sessions()
	if err != nil || len(all) != 1 || all[0].Name != "work" || all[0].ID == old.ID || !bytes.Equal(encode(all[0].Accounts), encode(work.Accounts)) || !reflect.DeepEqual(all[0].Repositories, []string{"company/*"}) {
		t.Fatal("sessions were not replaced", all, err)
	}
	for _, m := range work.Accounts {
		state, err := newStorage(target.root).state(m.Service)
		if err != nil {
			t.Fatal(err)
		}
		want, _ := selectLogins(m.Service, payload.Logins[m.Service], []member{m})
		got, err := selectLogins(m.Service, state, []member{m})
		if err != nil || !reflect.DeepEqual(want, got) {
			t.Fatal("login was not imported", m.Service, err)
		}
	}
	if names, err := newStorage(target.root).loginNames(); err != nil || !reflect.DeepEqual(names, payload.LoginNames) {
		t.Fatal("login names were not replaced", names, err)
	}
	if got, err := os.ReadFile(filepath.Join(target.root, "MEMORY.md")); err != nil || string(got) != *payload.Memory {
		t.Fatal("memory was not replaced", err)
	}
	if got, err := newStorage(target.root).codingConfigs(); err != nil || !reflect.DeepEqual(got, payload.CodingConfigs) {
		t.Fatal("agent settings were not replaced", got, err)
	}
	if _, err = os.Stat(filepath.Join(target.root, ".secrets/coding/claude/local")); !os.IsNotExist(err) {
		t.Fatal("kept a local agent login", err)
	}

	// An archive without memory or settings leaves none behind.
	payload.Memory, payload.CodingConfigs = nil, nil
	if err = target.replaceInstallation(payload); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(target.root, "MEMORY.md")); !os.IsNotExist(err) {
		t.Fatal("kept memory", err)
	}
	if got, err := newStorage(target.root).codingConfigs(); err != nil || len(got) != 0 {
		t.Fatal("kept agent settings", got, err)
	}
}

func TestImportWaitsForOpenSessions(t *testing.T) {
	source := testApp(t)
	members := fixtureLogins(t, source)
	payload, err := source.sessionArchive(session{Name: "work", Accounts: members[:1], Repositories: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	target := testApp(t)
	busy := addSession(t, target, "busy")
	mustWrite(t, filepath.Join(target.root, "MEMORY.md"), []byte("* Old preference.\n"))
	unlock, err := target.sessionLock(busy.ID, true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err = target.replaceInstallation(payload); err == nil || !strings.Contains(err.Error(), "session busy is in use") {
		t.Fatal("replaced an open session", err)
	}
	if all, _ := target.sessions(); len(all) != 1 || all[0].ID != busy.ID {
		t.Fatal("failed import changed sessions", all)
	}
	if got, _ := os.ReadFile(filepath.Join(target.root, "MEMORY.md")); string(got) != "* Old preference.\n" {
		t.Fatal("failed import changed memory")
	}
}

func TestImportDoesNotReplaceAnActiveToolProfile(t *testing.T) {
	a := testApp(t)
	fixtureLogins(t, a)
	_, finish, err := a.accountRuntime(ghMember("alice"))
	if err != nil {
		t.Fatal(err)
	}
	memory := "* New preference.\n"
	p, err := a.archiveSessions(nil, &memory)
	if err != nil {
		t.Fatal(err)
	}
	if err = a.replaceInstallation(p); err == nil {
		t.Fatal("replaced a running tool's profile")
	}
	if err = finish(); err != nil {
		t.Fatal("could not finish the running tool", err)
	}
	if err = a.replaceInstallation(p); err != nil {
		t.Fatal("retry after closing the tool failed", err)
	}
	if state, err := newStorage(a.root).state("github"); err != nil || len(state) != 0 {
		t.Fatal("memory only import kept old logins", err)
	}
}

func TestOlderArchiveImportsOnlySessionLogins(t *testing.T) {
	source := testApp(t)
	members := fixtureLogins(t, source)
	payload, err := source.sessionArchive(session{Name: "work", Accounts: members, Repositories: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	// Older archives could hold loose accounts beside sessions.
	payload.Profile.Profiles["work"] = members[:1]
	target := testApp(t)
	if err = target.replaceInstallation(payload); err != nil {
		t.Fatal(err)
	}
	if state, _ := newStorage(target.root).state("hetzner"); len(list(state["contexts"])) != 0 {
		t.Fatal("imported a loose account")
	}
	delete(payload.Profile.Profiles, "work")
	if err = target.replaceInstallation(payload); err == nil {
		t.Fatal("accepted an archive without a session")
	}
	if all, _ := target.sessions(); len(all) != 1 {
		t.Fatal("an empty archive removed sessions")
	}
}

func TestExportSnapshotWithAnotherSessionRunning(t *testing.T) {
	a := testApp(t)
	members := fixtureLogins(t, a)
	useSession(t, a, "running", members[0])
	work := addSession(t, a, "exported", members[3])
	unlockSession, err := a.sessionLock(a.session.ID, true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer unlockSession()
	unlockNative, err := a.installationLock("native", true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer unlockNative()

	payload, err := a.exportSnapshot([]string{work.ID}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(payload.Accounts, work.Accounts) || len(payload.Profile.Profiles) != 1 {
		t.Fatal("export captured the wrong session")
	}
}

func TestSSHArchiveRoundTrip(t *testing.T) {
	source, target := testApp(t), testApp(t)
	dir := source.sshDir()
	mustWrite(t, filepath.Join(dir, "keys", "work"), []byte{0, 0xff, 10})
	mustWrite(t, filepath.Join(dir, "helper"), []byte("fixture script"))
	if err := os.Chmod(filepath.Join(dir, "helper"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "empty"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("keys/work", filepath.Join(dir, "current")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../outside", filepath.Join(dir, "external")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(dir, "pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	s, skipped, err := readSSH(dir)
	if err != nil || skipped != 2 {
		t.Fatal("SSH snapshot", skipped, err)
	}
	p, err := source.archiveSessions(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	p.SSH = s
	archive := filepath.Join(t.TempDir(), "migration.zip")
	if err = writeArchive(archive, p, "migration fixture", false); err != nil {
		t.Fatal(err)
	}
	p, err = readArchive(archive, "migration fixture")
	if err != nil {
		t.Fatal(err)
	}

	mustWrite(t, filepath.Join(target.accountHome, "outside"), []byte("untouched"))
	mustWrite(t, filepath.Join(target.root, "MEMORY.md"), []byte("* Local preference.\n"))
	for i := 0; i < 2; i++ {
		if err = target.restoreArchive(p); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(target.sshDir(), "local"), []byte("local"))
	}
	assertFile := func(path string, want []byte, mode os.FileMode) {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(data, want) {
			t.Fatalf("incorrect contents of %s: %v", path, err)
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != mode {
			t.Errorf("incorrect mode on %s: %v", path, err)
		}
	}
	assertFile(filepath.Join(target.sshDir(), "current"), []byte{0, 0xff, 10}, 0600)
	assertFile(filepath.Join(target.sshDir(), "helper"), []byte("fixture script"), 0700)
	assertFile(filepath.Join(target.sshDir(), "local"), []byte("local"), 0600)
	assertFile(filepath.Join(target.root, "MEMORY.md"), []byte("* Local preference.\n"), 0600)
	if link, err := os.Readlink(filepath.Join(target.sshDir(), "current")); err != nil || link != "keys/work" {
		t.Fatal("relative link", link, err)
	}
	for _, name := range []string{"", "keys", "empty"} {
		info, err := os.Stat(filepath.Join(target.sshDir(), name))
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
			t.Fatal("directory mode", name, err)
		}
	}
	for _, name := range []string{"external", "pipe"} {
		if _, err := os.Lstat(filepath.Join(target.sshDir(), name)); !os.IsNotExist(err) {
			t.Fatal("unexpected SSH file", name, err)
		}
	}
}

func TestSSHImportRollsBackProfileAndFiles(t *testing.T) {
	a := testApp(t)
	old := addSession(t, a, "local")
	mustWrite(t, filepath.Join(a.root, "MEMORY.md"), []byte("* Local preference.\n"))
	existing := filepath.Join(a.sshDir(), "config")
	mustWrite(t, existing, []byte("local config"))
	outside := filepath.Join(a.accountHome, "outside")
	mustWrite(t, filepath.Join(outside, "key"), []byte("outside"))
	if err := os.Symlink(outside, filepath.Join(a.sshDir(), "keys")); err != nil {
		t.Fatal(err)
	}
	incoming := "* Incoming preference.\n"
	p, err := a.archiveSessions(nil, &incoming)
	if err != nil {
		t.Fatal(err)
	}
	p.SSH = &sshArchive{Entries: []sshEntry{
		{Name: "config", Mode: 0600, Data: []byte("imported config")},
		{Name: "new", Mode: os.ModeDir | 0700}, {Name: "new/file", Mode: 0600},
		{Name: "keys", Mode: os.ModeDir | 0700}, {Name: "keys/key", Mode: 0600},
	}}
	if err = a.replaceInstallation(p); err == nil {
		t.Fatal("accepted a symlink as a destination directory")
	}
	for path, want := range map[string]string{existing: "local config", filepath.Join(outside, "key"): "outside", filepath.Join(a.root, "MEMORY.md"): "* Local preference.\n"} {
		data, err := os.ReadFile(path)
		if err != nil || string(data) != want {
			t.Fatal("failed import changed", path, err)
		}
	}
	if got, err := a.sessions(); err != nil || len(got) != 1 || got[0].ID != old.ID {
		t.Fatal("changed session", err)
	}
	if entries, err := os.ReadDir(a.sshDir()); err != nil || len(entries) != 2 {
		t.Fatal("left SSH staging data", err)
	}

	lock, err := os.Open(a.sshDir())
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if _, _, err = readSSH(a.sshDir()); err == nil {
		t.Fatal("snapshot during active SSH restore")
	}
	if err = a.replaceInstallation(p); err == nil || !strings.Contains(err.Error(), "lock ~/.ssh") {
		t.Fatal("concurrent SSH restore", err)
	}
}

func TestSSHArchiveRejectsInvalidEntries(t *testing.T) {
	dir := sshEntry{Name: "dir", Mode: os.ModeDir | 0700}
	file := sshEntry{Name: "file", Mode: 0600}
	for _, entries := range [][]sshEntry{
		{{Name: "../file", Mode: 0600}}, {{Name: "/outside", Mode: 0600}}, {{Name: ".", Mode: 0600}},
		{{Name: "missing/child", Mode: 0600}}, {file, file}, {file, {Name: "file/child", Mode: 0600}},
		{{Name: sshStagePrefix + "fixture", Mode: 0600}}, {{Name: "file", Mode: 0777}},
		{dir, {Name: "dir/link", Mode: os.ModeSymlink, Target: "../../outside"}},
		{{Name: "link", Mode: os.ModeSymlink, Target: "/outside"}},
		{{Name: "link", Mode: os.ModeSymlink, Target: "file"}, {Name: "link/child", Mode: 0600}},
	} {
		s := sshArchive{Entries: entries}
		if err := s.validate(); err == nil {
			t.Fatalf("accepted invalid entries %#v", entries)
		}
	}
}

func TestSSHRejectsExternalLinkChainsAndLargeFiles(t *testing.T) {
	a := testApp(t)
	mustWrite(t, filepath.Join(a.accountHome, "outside"), []byte("external fixture"))
	mustWrite(t, filepath.Join(a.sshDir(), "config"), []byte("local"))
	if err := os.Symlink("../outside", filepath.Join(a.sshDir(), "indirect")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("indirect", filepath.Join(a.sshDir(), "link")); err != nil {
		t.Fatal(err)
	}
	archive, skipped, err := readSSH(a.sshDir())
	if err != nil || skipped != 2 || len(archive.Entries) != 1 {
		t.Fatal("did not skip external links", err)
	}
	if err = os.Remove(filepath.Join(a.sshDir(), "link")); err != nil {
		t.Fatal(err)
	}
	archive.Entries = append(archive.Entries, sshEntry{Name: "link", Mode: os.ModeSymlink, Target: "indirect"})
	if err = archive.restore(a.sshDir()); err == nil {
		t.Fatal("restored a link through an existing external link")
	}
	if _, err = os.Lstat(filepath.Join(a.sshDir(), "link")); !os.IsNotExist(err) {
		t.Fatal("left an unsafe link", err)
	}
	if err = os.Truncate(filepath.Join(a.sshDir(), "config"), maxArchive); err != nil {
		t.Fatal(err)
	}
	if _, _, err = readSSH(a.sshDir()); err == nil || !strings.Contains(err.Error(), "archive limits") {
		t.Fatal("accepted oversized SSH data", err)
	}

	link := filepath.Join(a.accountHome, "ssh-link")
	if err = os.Symlink(a.sshDir(), link); err != nil {
		t.Fatal(err)
	}
	if _, _, err = readSSH(link); err == nil {
		t.Fatal("followed the top level symlink on export")
	}
	if err = archive.restore(link); err == nil {
		t.Fatal("followed the top level symlink on import")
	}
}

func TestEncryptedAgentLoginsBetweenInstallations(t *testing.T) {
	from, to := testApp(t), testApp(t)
	claude := member{Service: "claude", Key: jsonKey("work"), Account: "work"}
	codex := member{Service: "codex", Key: jsonKey("work"), Account: "work"}
	s := addSession(t, from, "tablet", claude, codex)
	dir, _ := from.codingDir(claude)
	mustWrite(t, filepath.Join(dir, "account.json"), encode(claudeAccount{Type: "native"}))
	login := claudeOAuth{Access: "fictional-access", Refresh: "fictional-refresh", Expires: 2300000000000, Scopes: []string{"user:inference"}, Subscription: "pro", Tier: "standard"}
	id := claudeIdentity{ID: "test-id", Organization: "fixture-org", Email: "fixture@example.invalid"}
	native := filepath.Join(dir, "native")
	mustWrite(t, filepath.Join(native, ".credentials.json"), encode(object{"claudeAiOauth": login, "unrelated": "excluded"}))
	mustWrite(t, filepath.Join(native, ".claude.json"), encode(object{"oauthAccount": id, "hasCompletedOnboarding": true, "projects": object{"excluded": true}, "device": "excluded"}))
	mustWrite(t, filepath.Join(native, "history.jsonl"), []byte("excluded"))
	mustWrite(t, filepath.Join(from.root, ".secrets/coding/claude/other/native/.credentials.json"), []byte("excluded"))
	cache := object{"auth_mode": "chatgpt", "tokens": object{"access_token": "fictional-codex", "refresh_token": "fictional-codex-refresh", "id_token": "fixture", "account_id": "account"}}
	codexDir, _ := from.codingDir(codex)
	mustWrite(t, filepath.Join(codexDir, "auth.json"), encode(cache))
	p, err := from.exportSnapshot([]string{s.ID}, false)
	if err != nil || len(p.Claude) != 1 || bytes.Contains(encode(p), []byte("excluded")) {
		t.Fatal("wrong export scope", err)
	}
	path := filepath.Join(t.TempDir(), "tablet.zip")
	if err = writeArchive(path, p, "fixture password", false); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || bytes.Contains(raw, []byte("fictional")) {
		t.Fatal("unencrypted data", err)
	}
	if _, err = readArchive(path, "incorrect"); err == nil {
		t.Fatal("incorrect password accepted")
	}
	read, err := readArchive(path, "fixture password")
	if err != nil {
		t.Fatal(err)
	}
	if err = to.restoreArchive(read); err != nil {
		t.Fatal(err)
	}
	restored, err := to.findSession("tablet")
	if err != nil {
		t.Fatal(err)
	}
	out, err := to.exportSnapshot([]string{restored.ID}, false)
	if err != nil || !reflect.DeepEqual(out.Claude["work"], claudeSession{OAuth: login, claudeProfile: claudeProfile{Identity: &id, Onboarded: true}}) || !reflect.DeepEqual(out.Logins["codex"]["work"], cache) {
		t.Fatal("lost native login fields", err)
	}
	for _, file := range []string{"claude/work/native/.credentials.json", "claude/work/native/.claude.json", "codex/work/auth.json"} {
		info, err := os.Stat(filepath.Join(to.root, ".secrets/coding", file))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal("incorrect login permissions", err)
		}
	}
	for _, bad := range []string{"other", "../work"} {
		read.Claude[bad] = p.Claude["work"]
		if _, err = normalizeArchive(read); err == nil {
			t.Fatal("accepted out of scope subscription")
		}
		delete(read.Claude, bad)
	}
	read.Claude["work"] = claudeSession{}
	if _, err = normalizeArchive(read); err == nil {
		t.Fatal("accepted empty session")
	}
	read.Claude = nil
	if _, err = normalizeArchive(read); err != nil || !strings.Contains(read.preview(), "sign in again") {
		t.Fatal("legacy subscription needs a clear sign in hint", err)
	}
	if err = os.Rename(filepath.Join(native, ".credentials.json"), filepath.Join(native, "other")); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink("other", filepath.Join(native, ".credentials.json")); err != nil {
		t.Fatal(err)
	}
	if _, err = from.exportSnapshot([]string{s.ID}, false); err == nil {
		t.Fatal("export followed a credential link")
	}
}

func TestAgentSnapshotRejectsRotation(t *testing.T) {
	a := testApp(t)
	path := "coding/codex/work/auth.json"
	file := filepath.Join(a.root, ".secrets", path)
	mustWrite(t, file, []byte("previous"))
	store := newStorage(a.root)
	if _, err := store.read(path); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, file, []byte("changed"))
	if err := store.checkAgentSnapshot(); err == nil {
		t.Fatal("overlapping refresh ignored")
	}
}
