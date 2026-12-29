package books

import (
	"context"
	"sync"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

type memoryStore struct {
	mu    sync.Mutex
	items map[string][]byte
}

func (m *memoryStore) read(_ context.Context, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.items[key], nil
}

func (m *memoryStore) update(_ context.Context, key string, change func([]byte) ([]byte, error)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	next, err := change(m.items[key])
	if err == nil {
		m.items[key] = next
	}
	return err
}

// NewForDevelopment returns a server that runs without Silo: it keeps requests
// in memory and gives every account access.
func NewForDevelopment() *Server {
	s := New()
	s.ledger.store = &memoryStore{items: map[string][]byte{}}
	s.gate.list = func(context.Context, int) ([]*pluginv1.Library, error) {
		return []*pluginv1.Library{{Name: defaultLibrary}}, nil
	}
	return s
}
