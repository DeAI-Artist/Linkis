package l1store

import "testing"

func closeTestStore(t testing.TB, store *Store) {
	t.Helper()
	if err := store.Close(); err != nil {
		t.Errorf("close test store: %v", err)
	}
}
