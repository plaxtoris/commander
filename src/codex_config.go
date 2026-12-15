package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/pelletier/go-toml/v2/unstable"
)

// Keep the original TOML, including comments and model keys inside tables.
// Only the two top level choices belong to the login.
func splitCodexSettings(data string) (choice, rest string, err error) {
	var p unstable.Parser
	p.Reset([]byte(data))
	var other strings.Builder
	start := 0
	for p.NextExpression() {
		n := p.Expression()
		if n.Kind != unstable.KeyValue {
			break
		}
		key := n.Key()
		if !key.Next() || !key.IsLast() || n.Value().Kind != unstable.String {
			continue
		}
		switch string(key.Node().Data) {
		case "model", "model_reasoning_effort":
			other.WriteString(data[start:n.Raw.Offset])
			choice += string(p.Raw(n.Raw)) + "\n"
			start = int(n.Raw.Offset + n.Raw.Length)
			if strings.HasPrefix(data[start:], "\r\n") {
				start += 2
			} else if strings.HasPrefix(data[start:], "\n") {
				start++
			}
		}
	}
	if p.Error() != nil {
		return "", "", errors.New("invalid codex TOML configuration")
	}
	other.WriteString(data[start:])
	return choice, other.String(), nil
}

func sharedCodexSettings(shared, before, after string) (string, error) {
	_, old, err := splitCodexSettings(before)
	if err != nil {
		return "", err
	}
	_, current, err := splitCodexSettings(after)
	if err != nil || old == current {
		return shared, err
	}
	defaults, base, err := splitCodexSettings(shared)
	if err != nil {
		return "", err
	}
	// An overlapping chat can still be editing an older configuration.
	if current == base {
		return shared, nil
	}
	if old != base {
		return "", errors.New("codex settings changed while the agent was running; reapply your latest changes")
	}
	return defaults + current, nil
}

type codexProfile struct {
	*os.File
	home, settings string
}

// Codex indexes conversations by their absolute rollout paths. Keep each
// session home stable, but let Codex save its choices directly in the login
// directory so even an interrupted chat leaves them ready for the next one.
func (a *app) openCodexProfile(m member, config string) (*codexProfile, error) {
	dir, err := a.codingDir(m)
	if err != nil {
		return nil, err
	}
	session, err := a.sessionPath(a.session.ID)
	if err != nil {
		return nil, err
	}
	home := filepath.Join(session, "codex", m.selector())
	if err = noSymlinks(a.root, home); err != nil {
		return nil, err
	}
	if err = os.MkdirAll(home, 0700); err != nil {
		return nil, err
	}
	if err = a.linkCodexLogin(m, home); err != nil {
		return nil, err
	}
	lease, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	profile := &codexProfile{lease, home, filepath.Join(dir, "config.toml")}
	// Only the first chat may refresh shared settings for this login.
	fd := int(lease.Fd())
	err = syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		err = a.syncCodexSettings(profile, &config)
	} else if errors.Is(err, syscall.EWOULDBLOCK) {
		err = a.syncCodexSettings(profile, nil)
	}
	if err == nil {
		err = syscall.Flock(fd, syscall.LOCK_SH)
	}
	if err != nil {
		lease.Close()
		return nil, err
	}
	return profile, nil
}

// Older versions left a regular file in each session. Editors can also
// replace a link when saving. Keep the latest file and restore the link.
func (a *app) syncCodexSettings(profile *codexProfile, shared *string) error {
	unlock, err := a.waitLock("coding-config")
	if err != nil {
		return err
	}
	defer unlock()
	if err := noSymlinks(a.root, profile.home); err != nil {
		return err
	}
	if err := noSymlinks(a.root, profile.settings); err != nil {
		return err
	}
	path := filepath.Join(profile.home, "config.toml")
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
		saved, err := os.Stat(profile.settings)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		latest := path
		if saved != nil && saved.ModTime().After(info.ModTime()) {
			latest = profile.settings
		}
		// Check the winning file before replacing the other copy.
		data, err := a.readNativeSettings(latest)
		if err != nil {
			return err
		}
		if data != "" {
			if err := (codingConfigs{"codex": data}).validate(); err != nil {
				return err
			}
		}
		if latest == path {
			err = os.Rename(path, profile.settings)
		} else {
			err = os.Remove(path)
		}
		if err != nil {
			return err
		}
	}
	if err := linkCodexFile(profile.home, profile.settings); err != nil {
		return err
	}
	if shared != nil {
		return a.refreshCodexSettings(profile, *shared)
	}
	return nil
}

func (a *app) refreshCodexSettings(profile *codexProfile, shared string) error {
	native, err := a.readNativeSettings(profile.settings)
	if err != nil {
		return err
	}
	choice, _, err := splitCodexSettings(native)
	if err != nil {
		return err
	}
	if choice != "" {
		defaults, rest, err := splitCodexSettings(shared)
		if err != nil {
			return err
		}
		if choice != defaults {
			shared = choice + rest
		}
	}
	return writeGenerated(profile.settings, []byte(shared), 0600)
}
