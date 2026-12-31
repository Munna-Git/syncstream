package store

import "testing"

func TestMemoryContract(t *testing.T) {
	runContract(t, NewMemory(), "mem-")
}
