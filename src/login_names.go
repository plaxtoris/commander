package main

import (
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
)

const loginNamesFile = "login-names.json"

// Login names are shared display preferences keyed by the provider login ID.
type loginNames map[string]string

func (s *storage) loginNames() (loginNames, error) {
	names := loginNames{}
	data, err := s.read(loginNamesFile)
	if err != nil || data == nil {
		return names, err
	}
	if json.Unmarshal(data, &names) != nil || names == nil {
		return nil, errors.New("could not read saved login names")
	}
	return names, nil
}

func (names loginNames) display(m member) (string, string) {
	name, context := m.display()
	if len(names) == 0 {
		return name, context
	}
	if alias := names[m.id()]; alias != "" && alias != name {
		if context != "" {
			name += " · " + context
		}
		return alias, name
	}
	return name, context
}

func (a *app) editLoginNames(change func(loginNames) error) error {
	unlock, err := a.waitLock("sessions")
	if err != nil {
		return err
	}
	defer unlock()
	names, err := newStorage(a.root).loginNames()
	if err != nil {
		return err
	}
	before := maps.Clone(names)
	if err := change(names); err != nil || maps.Equal(before, names) {
		return err
	}
	return atomicWrite(filepath.Join(a.root, ".secrets", loginNamesFile), encode(names), 0600)
}

func (a *app) renameLogin(m member, previous, name string) error {
	if !validName(name) {
		return errors.New("use a visible login name of at most 80 characters")
	}
	return a.editLoginNames(func(names loginNames) error {
		current, _ := names.display(m)
		if current == name {
			return nil
		}
		if current != previous {
			return errors.New("login name changed elsewhere; try again")
		}
		if original, _ := m.display(); name == original {
			delete(names, m.id())
		} else {
			names[m.id()] = name
		}
		return nil
	})
}
