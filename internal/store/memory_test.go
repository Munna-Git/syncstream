package store

import "testing"

func TestMemoryContract(t *testing.T) {
	m := NewMemory()
	runContract(t, m, "mem-", func(roomID string) int {
		m.mu.Lock()
		defer m.mu.Unlock()
		return len(m.room(roomID).ops)
	})
}

func TestMemoryAccountsContract(t *testing.T) {
	runAccountsContract(t, NewMemory(), "m")
}
