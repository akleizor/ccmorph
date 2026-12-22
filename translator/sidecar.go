package translator

import (
	"container/list"
	"sync"
)

// Metadata never crosses the Messages boundary. Values are immutable after
// publication, including the turn-level reasoning shared by parallel calls.
type metadata struct {
	model, id string
	extra     object
	details   []any
	reasoning []object
}

type sidecar struct {
	mu      sync.Mutex
	recent  list.List
	entries map[[2]string]*list.Element
}

func (s *sidecar) save(m metadata) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[[2]string]*list.Element)
	}
	key := [2]string{m.model, m.id}
	if e := s.entries[key]; e != nil {
		e.Value = m
		s.recent.MoveToFront(e)
		return
	}
	s.entries[key] = s.recent.PushFront(m)
	if s.recent.Len() > 4096 {
		old := s.recent.Remove(s.recent.Back()).(metadata)
		delete(s.entries, [2]string{old.model, old.id})
	}
}

func (s *sidecar) get(model, id string) metadata {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.entries[[2]string{model, id}]; e != nil {
		s.recent.MoveToFront(e)
		return e.Value.(metadata)
	}
	return metadata{}
}
