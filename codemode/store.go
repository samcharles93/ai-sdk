package codemode

import (
	"encoding/json"
	"fmt"
	"maps"
	"sort"
)

// scriptStore is the per-execution key/value scratch scripts read with load()
// and write with store(). It is only touched from the VM goroutine.
//
// Writes are kept separately from the values scripts read, so a failed script's
// changes can be dropped without unpicking anything: writes() is only consulted
// when the script succeeded.
type scriptStore struct {
	values map[string]json.RawMessage
	total  int

	written map[string]json.RawMessage
	deleted map[string]bool

	valueChars int
	totalChars int
}

func newScriptStore(initial map[string]json.RawMessage, valueChars, totalChars int) *scriptStore {
	s := &scriptStore{
		values:     make(map[string]json.RawMessage, len(initial)),
		written:    make(map[string]json.RawMessage),
		deleted:    make(map[string]bool),
		valueChars: valueChars,
		totalChars: totalChars,
	}
	for k, v := range initial {
		s.values[k] = v
		s.total += len(v)
	}
	return s
}

// get returns a stored value by key.
func (s *scriptStore) get(key string) (json.RawMessage, bool) {
	v, ok := s.values[key]
	return v, ok
}

// set stores a value, enforcing the per-value and total caps.
func (s *scriptStore) set(key string, raw json.RawMessage) error {
	if len(raw) > s.valueChars {
		return fmt.Errorf("store: value for %q is %d characters, over the %d character limit", key, len(raw), s.valueChars)
	}
	replaced := len(s.values[key])
	if s.total-replaced+len(raw) > s.totalChars {
		return fmt.Errorf("store: %d characters of stored values are over the %d character limit", s.total-replaced+len(raw), s.totalChars)
	}
	s.values[key] = raw
	s.total = s.total - replaced + len(raw)
	s.written[key] = raw
	delete(s.deleted, key)
	return nil
}

// remove deletes a value, recording the deletion for a successful script.
func (s *scriptStore) remove(key string) {
	if _, ok := s.values[key]; !ok {
		return
	}
	s.total -= len(s.values[key])
	delete(s.values, key)
	delete(s.written, key)
	s.deleted[key] = true
}

// writes reports the changes the script made, in a stable order.
func (s *scriptStore) writes() *StoreWrites {
	if len(s.written) == 0 && len(s.deleted) == 0 {
		return nil
	}
	w := &StoreWrites{}
	if len(s.written) > 0 {
		w.Set = make(map[string]json.RawMessage, len(s.written))
		maps.Copy(w.Set, s.written)
	}
	if len(s.deleted) > 0 {
		w.Delete = make([]string, 0, len(s.deleted))
		for k := range s.deleted {
			w.Delete = append(w.Delete, k)
		}
		sort.Strings(w.Delete)
	}
	return w
}
