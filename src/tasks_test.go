package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func taskFixture(t *testing.T) (*app, string) {
	t.Helper()
	a := testApp(t)
	origin := filepath.Join(t.TempDir(), "remote.git")
	cmd := exec.Command("git", "init", "--bare", "--initial-branch=main", origin)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(string(b), err)
	}
	project := filepath.Join(a.root, "workspaces", "project")
	if err := os.MkdirAll(project, 0700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "--initial-branch=main"}, {"config", "user.name", "Fixture"}, {"config", "user.email", "fixture@example.invalid"}, {"remote", "add", "origin", "https://github.com/company/project.git"}, {"config", "url." + origin + ".insteadOf", "https://github.com/company/project.git"}} {
		if _, err := a.gitAt(project, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(t, filepath.Join(project, "README.md"), []byte("fixture\n"))
	for _, args := range [][]string{{"add", "README.md"}, {"commit", "-m", "initial"}, {"push", "-u", "origin", "main"}} {
		if _, err := a.gitAt(project, args...); err != nil {
			t.Fatal(err)
		}
	}
	return a, project
}

func taskSession(t *testing.T, a *app, name string) *app {
	t.Helper()
	b := *a
	b.out = &bytes.Buffer{}
	b.errOut = &bytes.Buffer{}
	s, err := b.newSession(name, nil, []string{"company/project"})
	if err != nil {
		t.Fatal(err)
	}
	b.session = &s
	return &b
}

func taskCommit(t *testing.T, a *app, task task, file string) {
	t.Helper()
	mustWrite(t, filepath.Join(task.Path, file), []byte(file+"\n"))
	if _, err := a.gitAt(task.Path, "add", file); err != nil {
		t.Fatal(err)
	}
	if _, err := a.gitAt(task.Path, "commit", "-m", file); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentTasksIntegrateAndLeaveNoBranchesOrWorktrees(t *testing.T) {
	a, project := taskFixture(t)
	// An unrelated project used Docker earlier. Both Git tasks must still
	// finish if the engine is now offline.
	mustWrite(t, filepath.Join(a.root, "tools", ".requested", "docker"), nil)
	a.run = func(tool string, args []string, capture bool, extra map[string]string) ([]byte, error) {
		t.Errorf("local task invoked %s %v", tool, args)
		return nil, errors.New("offline")
	}
	first := taskSession(t, a, "one")
	second := taskSession(t, a, "two")
	one, err := first.newTask(project, "change", "main")
	if err != nil {
		t.Fatal(err)
	}
	two, err := second.newTask(project, "change", "main")
	if err != nil {
		t.Fatal(err)
	}
	taskCommit(t, first, one, "one.txt")
	taskCommit(t, second, two, "two.txt")
	if _, err = first.gitAt(one.Path, "push", "origin", one.Branch); err != nil {
		t.Fatal(err)
	}
	if err = first.sessionCommand([]string{"delete", first.session.Name}); err == nil {
		t.Fatal("closed session with unfinished task")
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, current := range []*app{first, second} {
		wg.Add(1)
		go func(a *app) { defer wg.Done(); results <- a.finishTask("change", []string{"git", "diff", "--check"}) }(current)
	}
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{"one.txt", "two.txt"} {
		if _, err = os.Stat(filepath.Join(project, file)); err != nil {
			t.Fatal("integration lost another task", err)
		}
	}
	branches, err := a.gitAt(project, "branch", "--list", "commander/*")
	if err != nil || branches != "" {
		t.Fatal("temporary branch left", branches, err)
	}
	remote, err := a.gitAt(project, "ls-remote", "--heads", "origin", "refs/heads/commander/*")
	if err != nil || remote != "" {
		t.Fatal("remote temporary branch left", remote, err)
	}
	worktrees, err := a.gitAt(project, "worktree", "list", "--porcelain")
	if err != nil || strings.Count(worktrees, "worktree ") != 1 {
		t.Fatal("worktree left", worktrees, err)
	}
	if _, err = os.Stat(filepath.Join(a.root, "workspaces", ".tasks")); !os.IsNotExist(err) {
		t.Fatal("task directory left", err)
	}
}

func TestTaskFailurePreservesWork(t *testing.T) {
	a, project := taskFixture(t)
	a = taskSession(t, a, "work")
	task, err := a.newTask(project, "change", "main")
	if err != nil {
		t.Fatal(err)
	}
	taskCommit(t, a, task, "change.txt")
	before, _ := a.gitAt(project, "rev-parse", "main")
	if a.finishTask("change", []string{"false"}) == nil {
		t.Fatal("ignored validation failure")
	}
	after, _ := a.gitAt(project, "rev-parse", "main")
	if before != after {
		t.Fatal("published unverified result")
	}
	if _, err = a.readTask("change"); err != nil {
		t.Fatal("lost failed task", err)
	}
	mustWrite(t, filepath.Join(task.Path, "unfinished.txt"), []byte("keep\n"))
	if a.finishTask("change", []string{"true"}) == nil {
		t.Fatal("discarded uncommitted work")
	}
	if data, err := os.ReadFile(filepath.Join(task.Path, "unfinished.txt")); err != nil || string(data) != "keep\n" {
		t.Fatal("lost unfinished work", err)
	}
}

func TestInterruptedTaskCreationCanResume(t *testing.T) {
	a, project := taskFixture(t)
	a = taskSession(t, a, "work")
	task, err := a.newTask(project, "change", "main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.gitAt(project, "worktree", "remove", task.Path); err != nil {
		t.Fatal(err)
	}
	resumed, err := a.newTask(project, "change", "main")
	if err != nil || resumed != task {
		t.Fatal(resumed, err)
	}
	if err = a.finishTask("change", []string{"true"}); err != nil {
		t.Fatal(err)
	}
}

func TestInterruptedIntegratedCleanupCanResume(t *testing.T) {
	for _, removeBranch := range []bool{false, true} {
		t.Run(map[bool]string{false: "worktree removed", true: "branch removed"}[removeBranch], func(t *testing.T) {
			a, project := taskFixture(t)
			a = taskSession(t, a, "work")
			task, err := a.newTask(project, "change", "main")
			if err != nil {
				t.Fatal(err)
			}
			taskCommit(t, a, task, "change.txt")
			if _, err = a.gitAt(task.Path, "push", "origin", "HEAD:main"); err != nil {
				t.Fatal(err)
			}
			task.Integrated, err = a.gitAt(task.Path, "rev-parse", "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			path, _ := a.taskFile(task.Name)
			if err = atomicWrite(path, encode(task), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err = a.gitAt(project, "worktree", "remove", task.Path); err != nil {
				t.Fatal(err)
			}
			if removeBranch {
				if _, err = a.gitAt(project, "branch", "-D", task.Branch); err != nil {
					t.Fatal(err)
				}
			}
			if err = a.finishTask(task.Name, []string{"true"}); err != nil {
				t.Fatal(err)
			}
			if _, err = os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("metadata remains", err)
			}
			branches, err := a.gitAt(project, "branch", "--list", "commander/*")
			if err != nil || branches != "" {
				t.Fatal("branch remains", branches, err)
			}
		})
	}
}

func TestTaskContainerCleanupResumesAfterEngineFailure(t *testing.T) {
	a, project := taskFixture(t)
	a = taskSession(t, a, "work")
	work, err := a.newTask(project, "change", "main")
	if err != nil {
		t.Fatal(err)
	}
	taskCommit(t, a, work, "result")
	id := containerProjectID(work.Path)
	record, err := a.containerFile(id)
	if err != nil {
		t.Fatal(err)
	}
	// Interrupted startup can leave a labelled container before its ID is saved.
	mustWrite(t, record, encode(containerProject{ID: id, Project: work.Path}))
	offline := true
	removed := false
	a.run = func(tool string, args []string, capture bool, extra map[string]string) ([]byte, error) {
		if tool != "docker" {
			t.Fatalf("unexpected tool %s", tool)
		}
		switch {
		case slices.Equal(args, []string{"ps", "-aq", "--filter", "label=commander.task=" + a.session.ID + "/change"}):
			if offline {
				return nil, errors.New("engine offline")
			}
			return []byte("123456789abc\n"), nil
		case slices.Equal(args, []string{"rm", "-f", "123456789abc"}):
			removed = true
			return nil, nil
		default:
			t.Fatalf("unexpected Docker command %v", args)
			return nil, nil
		}
	}
	if err = a.finishTask("change", []string{"true"}); err == nil || !strings.Contains(err.Error(), "container cleanup pending") {
		t.Fatal("missing recovery message", err)
	}
	if pending, err := a.readTask("change"); err != nil || pending.Integrated == "" {
		t.Fatal("lost integrated task", err)
	}
	if _, err := os.Stat(record); err != nil {
		t.Fatal("lost container record", err)
	}
	offline = false
	if err = a.finishTask("change", []string{"false"}); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(record); !os.IsNotExist(err) || !removed {
		t.Fatal("cleanup failed", err)
	}
}

func TestUpWithOfflineEngineLeavesLocalTaskUsable(t *testing.T) {
	a, project := taskFixture(t)
	a = taskSession(t, a, "work")
	work, err := a.newTask(project, "local", "main")
	if err != nil {
		t.Fatal(err)
	}
	docker := filepath.Join(a.root, "tools", "docker")
	executableFixture(t, filepath.Join(docker, "docker"), "exit 1")
	mustWrite(t, filepath.Join(docker, ".commander-version"), []byte(a.catalog.Archives["docker"].SHA256))
	if err = a.up(work.Path); err == nil || !strings.Contains(err.Error(), "engine unavailable") {
		t.Fatal("missing engine message", err)
	}
	record, err := a.containerFile(containerProjectID(work.Path))
	if err != nil {
		t.Fatal(err)
	}
	bridge, err := a.bridgeDirectory()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{record, bridge, filepath.Join(a.root, "tools", "devcontainer")} {
		if _, err = os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("offline up created %s: %v", path, err)
		}
	}
	taskCommit(t, a, work, "local")
	if err = a.finishTask(work.Name, []string{"git", "diff", "--check"}); err != nil {
		t.Fatal(err)
	}
}

func TestContainerCommandRequiresReadySelectedProject(t *testing.T) {
	a, project := taskFixture(t)
	a = taskSession(t, a, "work")
	id := containerProjectID(project)
	path, err := a.containerFile(id)
	if err != nil {
		t.Fatal(err)
	}
	record := containerProject{ID: id, Project: project}
	mustWrite(t, path, encode(record))
	command := []string{"--session", a.session.Name, "container", id, "--", "make", "test"}
	a.run = func(tool string, args []string, capture bool, extra map[string]string) ([]byte, error) {
		t.Fatalf("unexpected %s invocation %v", tool, args)
		return nil, nil
	}
	if err = a.command(command); err == nil || !strings.Contains(err.Error(), "setup is incomplete") {
		t.Fatal("incomplete project", err)
	}
	record.Container, record.Workspace = strings.Repeat("b", 64), "/project"
	mustWrite(t, path, encode(record))
	if err = a.updateSession(a.session.ID, func(s *session) error {
		s.Repositories = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = a.command(command); err == nil || !strings.Contains(err.Error(), "outside the session") {
		t.Fatal("selection change", err)
	}
}

func TestTaskListShowsValidTasksAfterAnUnavailableProject(t *testing.T) {
	a, project := taskFixture(t)
	a = taskSession(t, a, "work")
	for _, name := range []string{"archived", "current"} {
		work, err := a.newTask(project, name, "main")
		if err != nil {
			t.Fatal(err)
		}
		if name == "archived" {
			work.Project = filepath.Join(a.root, "workspaces", "old-project")
			path, err := a.taskFile(name)
			if err != nil {
				t.Fatal(err)
			}
			mustWrite(t, path, encode(work))
		}
	}
	var out bytes.Buffer
	a.out = &out
	for _, args := range [][]string{{"task"}, {"task", "list"}} {
		out.Reset()
		err := a.command(append([]string{"--session", a.session.Name}, args...))
		if err == nil || !strings.Contains(err.Error(), `task "archived": source project is missing`) {
			t.Fatal("expected a named error for the unavailable task", err)
		}
		if !strings.HasPrefix(out.String(), "current  ") {
			t.Fatalf("missing valid task in %q", out.String())
		}
	}
}
