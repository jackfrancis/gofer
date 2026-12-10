package worksession

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
)

// MemoryStore is the in-memory Store (DATA_DIR unset, tests): a restart loses it.
// Sessions are kept encoded, so a caller never shares a thread with the store.
type MemoryStore struct {
	mu   sync.Mutex
	docs map[string]map[string][]byte // owner -> id -> encoded Session
}

// NewMemoryStore returns an empty MemoryStore.
func NewMemoryStore() *MemoryStore { return &MemoryStore{docs: map[string]map[string][]byte{}} }

var _ Store = (*MemoryStore)(nil)

func decode(doc []byte) (Session, error) {
	var s Session
	err := json.Unmarshal(doc, &s)
	return s, err
}

// Get implements Store.
func (m *MemoryStore) Get(_ context.Context, ownerID, id string) (Session, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	doc, ok := m.docs[ownerID][id]
	if !ok {
		return Session{}, false, nil
	}
	s, err := decode(doc)
	return s, err == nil, err
}

// List implements Store.
func (m *MemoryStore) List(_ context.Context, ownerID string) ([]Summary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Summary, 0, len(m.docs[ownerID]))
	for _, doc := range m.docs[ownerID] {
		s, err := decode(doc)
		if err != nil {
			return nil, err
		}
		out = append(out, s.Summary())
	}
	SortSummaries(out)
	return out, nil
}

// SortSummaries orders sessions most recently active first (then by ID, for a stable
// order).
func SortSummaries(out []Summary) {
	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].ID < out[j].ID
	})
}

// Update implements Store.
func (m *MemoryStore) Update(_ context.Context, ownerID, id string, fn func(*Session, bool) (bool, error)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var s Session
	doc, exists := m.docs[ownerID][id]
	if exists {
		var err error
		if s, err = decode(doc); err != nil {
			return err
		}
	}
	changed, err := fn(&s, exists)
	if err != nil || !changed {
		return err
	}
	s.ID = id
	out, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if m.docs[ownerID] == nil {
		m.docs[ownerID] = map[string][]byte{}
	}
	m.docs[ownerID][id] = out
	if !exists {
		m.evict(ownerID, id)
	}
	return nil
}

// evict drops the owner's least recently active sessions other than keep past
// MaxSessions.
func (m *MemoryStore) evict(ownerID, keep string) {
	if len(m.docs[ownerID]) <= MaxSessions {
		return
	}
	var all []Summary
	for id, doc := range m.docs[ownerID] {
		if id == keep {
			continue
		}
		if s, err := decode(doc); err == nil {
			all = append(all, s.Summary())
		}
	}
	SortSummaries(all)
	for len(m.docs[ownerID]) > MaxSessions && len(all) > 0 {
		delete(m.docs[ownerID], all[len(all)-1].ID)
		all = all[:len(all)-1]
	}
}

// Delete implements Store.
func (m *MemoryStore) Delete(_ context.Context, ownerID, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.docs[ownerID], id)
	return nil
}
