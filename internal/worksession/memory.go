package worksession

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
	"time"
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
	if len(s.Thread) == 0 {
		delete(m.docs[ownerID], id)
		return nil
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
	return nil
}

// Evict implements Store.
func (m *MemoryStore) Evict(_ context.Context, ownerID string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.docs[ownerID]) <= MaxSessions {
		return nil
	}
	all := make([]Summary, 0, len(m.docs[ownerID]))
	for _, doc := range m.docs[ownerID] {
		s, err := decode(doc)
		if err != nil {
			return err
		}
		all = append(all, s.Summary())
	}
	for _, id := range Evictable(all, now) {
		delete(m.docs[ownerID], id)
	}
	return nil
}

// Delete implements Store.
func (m *MemoryStore) Delete(_ context.Context, ownerID, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.docs[ownerID], id)
	return nil
}
