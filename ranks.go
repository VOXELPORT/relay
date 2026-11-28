package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type rankStore struct {
	mu      sync.Mutex
	path    string
	entries map[string]string
}

func loadRankStore(path string) (*rankStore, error) {
	s := &rankStore{path: path, entries: map[string]string{}}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &s.entries); err != nil {
		return nil, err
	}
	if s.entries == nil {
		return nil, errors.New("ranks must be an object")
	}
	for id, tier := range s.entries {
		if !validRankID(id) || !validTier(tier) {
			return nil, errors.New("invalid saved rank")
		}
	}
	return s, nil
}

func validRankID(id string) bool {
	return len(id) >= 12 && len(id) <= 64 && strings.Trim(id, "0123456789abcdef") == ""
}
func validTier(tier string) bool {
	return tier == "free" || tier == "supporter" || tier == "supporter_plus"
}

func (s *rankStore) lookup(id string) (string, bool) {
	if s == nil {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	longest, tier := 0, ""
	for prefix, value := range s.entries {
		if len(prefix) > longest && strings.HasPrefix(id, prefix) {
			longest, tier = len(prefix), value
		}
	}
	return tier, longest > 0
}

func (s *rankStore) list() map[string]string {
	out := map[string]string{}
	if s == nil {
		return out
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, tier := range s.entries {
		out[id] = tier
	}
	return out
}

func (s *rankStore) set(id, tier string) error {
	if !validRankID(id) {
		return errors.New("use the 12–64 character VoxelPort ID, never a device token")
	}
	if !validTier(tier) {
		return errors.New("rank must be free, supporter or supporter_plus")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := map[string]string{}
	for old, value := range s.entries {
		if !strings.HasPrefix(old, id) && !strings.HasPrefix(id, old) {
			next[old] = value
		}
	}
	next[id] = tier
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(s.path), ".ranks-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), s.path); err != nil {
		return err
	}
	s.entries = next
	return nil
}

func (r *relay) supporterRank(id, name string) string {
	if tier, ok := r.ranks.lookup(id); ok {
		return tier
	}
	if r.supporters.has(id, name) {
		return "supporter"
	}
	return "free"
}

func (r *relay) hasSupporter(id, name string) bool { return r.supporterRank(id, name) != "free" }
func (r *relay) hasVoice(id string) bool           { return r.supporterRank(id, "") == "supporter_plus" }
