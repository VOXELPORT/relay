package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// portStore permanently binds a hashed device identity to a port. Access is
// serialized by relay.regSerialize; disconnected identities retain ownership.
type portStore struct {
	path   string
	byID   map[string]int
	byPort map[int]string
}

func loadPortStore(path string, min, max int, reserved []int) (*portStore, error) {
	s := &portStore{path: path, byID: make(map[string]int), byPort: make(map[int]string)}
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err == nil {
		if err := json.Unmarshal(raw, &s.byID); err != nil {
			return nil, fmt.Errorf("parse port ownership: %w", err)
		}
		if s.byID == nil {
			return nil, errors.New("port ownership must be an object")
		}
	}
	for id, port := range s.byID {
		decoded, err := hex.DecodeString(id)
		if err != nil || len(decoded) != 32 {
			return nil, errors.New("invalid port owner identity")
		}
		if port < min || port > max {
			return nil, fmt.Errorf("owned port %d outside configured range", port)
		}
		for _, p := range reserved {
			if p == port {
				return nil, fmt.Errorf("owned port %d is reserved", port)
			}
		}
		if _, exists := s.byPort[port]; exists {
			return nil, fmt.Errorf("duplicate ownership of port %d", port)
		}
		s.byPort[port] = id
	}
	return s, nil
}

func (s *portStore) claim(id string, port int) error {
	if previous, ok := s.byID[id]; ok {
		if previous != port {
			return errors.New("identity already owns another port")
		}
		return nil
	}
	if _, ok := s.byPort[port]; ok {
		return errors.New("port already owned")
	}
	s.byID[id] = port
	if err := s.save(); err != nil {
		delete(s.byID, id)
		return err
	}
	s.byPort[port] = id
	return nil
}

func (s *portStore) save() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0700); err != nil {
		return err
	}
	data, err := json.Marshal(s.byID)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(s.path), ".ports-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), s.path)
}
