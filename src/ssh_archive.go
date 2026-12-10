package main

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

type sshArchive struct {
	Entries []sshEntry `json:"entries"`
}

type sshEntry struct {
	Name   string      `json:"name"`
	Mode   fs.FileMode `json:"mode"`
	Data   []byte      `json:"data,omitempty"`
	Target string      `json:"target,omitempty"`
}

const sshStagePrefix = ".commander-ssh-import-"

var errSSHRestored = errors.New("SSH files restored")

func (a *app) sshDir() string {
	if !filepath.IsAbs(a.accountHome) {
		return ""
	}
	return filepath.Join(a.accountHome, ".ssh")
}

func (a *app) hasSSH() bool {
	_, err := os.Lstat(a.sshDir())
	return !os.IsNotExist(err)
}

// Pin and lock the actual directory, including across Commander installations.
func openSSH(dir string, lock int) (*os.Root, *os.File, error) {
	file, err := os.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open ~/.ssh as a directory: %w", err)
	}
	if err = unix.Flock(int(file.Fd()), lock|unix.LOCK_NB); err != nil {
		file.Close()
		return nil, nil, fmt.Errorf("cannot lock ~/.ssh for transfer: %w", err)
	}
	root, err := os.OpenRoot(fmt.Sprintf("/proc/self/fd/%d", file.Fd()))
	if err != nil {
		file.Close()
	}
	return root, file, err
}

func localSSHLink(name, target string) bool {
	return target != "" && utf8.ValidString(target) && !strings.ContainsRune(target, 0) && !path.IsAbs(target) && filepath.IsLocal(path.Join(path.Dir(name), target))
}

// A relative link can reach another link on its way to the target.
// Root.Stat checks the whole chain without opening anything outside ~/.ssh.
func confinedSSHLink(root *os.Root, name string) bool {
	_, err := root.Stat(name)
	return err == nil || errors.Is(err, fs.ErrNotExist)
}

func (s *sshArchive) validate() error {
	seen := map[string]fs.FileMode{".": fs.ModeDir}
	for _, entry := range s.Entries {
		mode, parent := seen[path.Dir(entry.Name)]
		_, duplicate := seen[entry.Name]
		if !fs.ValidPath(entry.Name) || strings.ContainsRune(entry.Name, 0) || strings.HasPrefix(entry.Name, sshStagePrefix) || duplicate || !parent || !mode.IsDir() {
			return errors.New("invalid SSH archive path")
		}
		if entry.Mode != fs.ModeSymlink && entry.Target != "" {
			return errFormat
		}
		switch entry.Mode {
		case fs.ModeSymlink:
			if !localSSHLink(entry.Name, entry.Target) || len(entry.Data) != 0 {
				return errFormat
			}
		case fs.ModeDir | 0700:
			if len(entry.Data) != 0 {
				return errFormat
			}
		case 0600, 0700:
		default:
			return errFormat
		}
		seen[entry.Name] = entry.Mode
	}
	return nil
}

func readSSH(dir string) (*sshArchive, int, error) {
	root, lock, err := openSSH(dir, unix.LOCK_SH)
	if err != nil {
		return nil, 0, err
	}
	defer lock.Close()
	defer root.Close()
	s := &sshArchive{}
	var skipped int
	budget := int64(maxArchive)
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if strings.HasPrefix(name, sshStagePrefix) {
			return errors.New("unfinished SSH import in ~/.ssh; recover it before exporting")
		}

		budget -= int64(len(name) + 64)
		if budget < 0 {
			return errors.New("SSH files exceed archive limits")
		}
		entry := sshEntry{Name: name, Mode: fs.ModeDir | 0700}
		switch {
		case d.IsDir():
		case d.Type() == fs.ModeSymlink:
			target, err := root.Readlink(name)
			if err != nil {
				return err
			}
			if !localSSHLink(name, target) || !confinedSSHLink(root, name) {
				skipped++
				return nil
			}
			budget -= int64(len(target))
			entry.Mode, entry.Target = fs.ModeSymlink, target
		case d.Type().IsRegular():
			f, err := root.OpenFile(name, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
			if err != nil {
				return err
			}
			defer f.Close()
			info, err := f.Stat()
			if err != nil {
				return err
			}
			// File data is stored as base64 in the encrypted JSON.
			available := budget / 4 * 3
			if !info.Mode().IsRegular() || info.Size() > available {
				return errors.New("SSH file changed type or exceeds archive limits")
			}
			entry.Mode = 0600 | (info.Mode() & 0100)
			entry.Data, err = io.ReadAll(io.LimitReader(f, available+1))
			if err != nil {
				return err
			}
			budget -= (int64(len(entry.Data)) + 2) / 3 * 4
		default:
			skipped++
			return nil
		}
		if budget < 0 {
			return errors.New("SSH files exceed archive limits")
		}
		s.Entries = append(s.Entries, entry)
		return nil
	})
	if err == nil {
		err = s.validate()
	}
	return s, skipped, err
}

// Keep unrelated SSH files in place. A failed transfer restores every replaced
// file, including its original permissions, before releasing the directory lock.
func (s *sshArchive) restore(dir string) (err error) {
	created := false
	if err = os.Mkdir(dir, 0700); err == nil {
		created = true
	} else if !errors.Is(err, fs.ErrExist) {
		return err
	}
	if created {
		defer func() {
			if err != nil {
				os.Remove(dir) // Only remove an empty directory.
			}
		}()
	}
	root, lock, err := openSSH(dir, unix.LOCK_EX)
	if err != nil {
		return err
	}
	defer lock.Close()
	defer root.Close()
	stage := sshStagePrefix + rand.Text()
	if err = root.Mkdir(stage, 0700); err != nil {
		return err
	}
	var undo []func() error
	defer func() {
		if err != nil {
			var rollback error
			for _, revert := range slices.Backward(undo) {
				rollback = errors.Join(rollback, revert())
			}
			if rollback != nil {
				err = errors.Join(err, fmt.Errorf("SSH recovery files in %s: %w", filepath.Join(dir, stage), rollback))
				return
			}
		}
		if cleanup := root.RemoveAll(stage); cleanup != nil {
			if err == nil {
				err = errSSHRestored
			}
			err = errors.Join(err, fmt.Errorf("remove SSH staging files in %s: %w", filepath.Join(dir, stage), cleanup))
		}
	}()
	for i, entry := range s.Entries {
		name := entry.Name
		info, err := root.Lstat(name)
		exists := err == nil
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if entry.Mode.IsDir() {
			if exists {
				if !info.IsDir() {
					return fmt.Errorf("expected a directory at ~/.ssh/%s", clean(name))
				}
				continue
			}
			if err = root.Mkdir(name, 0700); err != nil {
				return err
			}
			undo = append(undo, func() error { return root.Remove(name) })
			continue
		}
		if exists && !info.Mode().IsRegular() && info.Mode().Type() != fs.ModeSymlink {
			return fmt.Errorf("cannot replace special file or directory at ~/.ssh/%s", clean(name))
		}
		tmp := path.Join(stage, "new")
		if entry.Mode == fs.ModeSymlink {
			err = root.Symlink(entry.Target, tmp)
		} else {
			err = root.WriteFile(tmp, entry.Data, entry.Mode)
		}
		if err != nil {
			return err
		}
		if exists {
			backup := path.Join(stage, strconv.Itoa(i))
			if err = root.Link(name, backup); err != nil {
				return err
			}
			if err = root.Rename(tmp, name); err != nil {
				return err
			}
			undo = append(undo, func() error { return root.Rename(backup, name) })
		} else {
			if err = root.Link(tmp, name); err != nil {
				return err
			}
			undo = append(undo, func() error { return root.Remove(name) })
			if err = root.Remove(tmp); err != nil {
				return err
			}
		}
	}
	for _, entry := range s.Entries {
		if entry.Mode == fs.ModeSymlink && !confinedSSHLink(root, entry.Name) {
			return fmt.Errorf("cannot resolve link within ~/.ssh: %s", clean(entry.Name))
		}
	}
	return nil
}
