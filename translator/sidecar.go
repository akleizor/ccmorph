package translator

import (
	"container/list"
	"sync"
)

type sidecarEntry struct {
	key   [2]string
	value any
}

// sidecar is an opaque bounded LRU keyed by (model, tool_use.id) so each
// dialect keeps its own replay metadata out of the Anthropic Messages stream.
type sidecar struct {
	mu      sync.Mutex
	recent  list.List
	entries map[[2]string]*list.Element
}

func (s *sidecar) save(model, id string, value any) {
	if value == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[[2]string]*list.Element)
	}
	key := [2]string{model, id}
	if e := s.entries[key]; e != nil {
		e.Value = sidecarEntry{key: key, value: value}
		s.recent.MoveToFront(e)
		return
	}
	s.entries[key] = s.recent.PushFront(sidecarEntry{key: key, value: value})
	if s.recent.Len() > 4096 {
		old := s.recent.Remove(s.recent.Back()).(sidecarEntry)
		delete(s.entries, old.key)
	}
}

func (s *sidecar) get(model, id string) any {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.entries[[2]string{model, id}]; e != nil {
		s.recent.MoveToFront(e)
		return e.Value.(sidecarEntry).value
	}
	return nil
}
