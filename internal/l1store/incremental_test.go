package l1store

import (
	"fmt"
	"testing"
)

func TestEntriesAfterIsBoundedAndPrefixScoped(t *testing.T) {
	store, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestStore(t, store)
	for index := 0; index < 5; index++ {
		if err := store.Set([]byte(fmt.Sprintf("journal/%02d", index)), []byte{byte(index + 1)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Set([]byte("other/00"), []byte("outside")); err != nil {
		t.Fatal(err)
	}
	if err := store.StageHeight(1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Commit(); err != nil {
		t.Fatal(err)
	}
	first, more, err := store.EntriesAfter([]byte("journal/"), nil, 1, 2)
	if err != nil || !more || len(first) != 2 || string(first[0].Key) != "journal/00" || string(first[1].Key) != "journal/01" {
		t.Fatalf("first=%+v more=%v err=%v", first, more, err)
	}
	second, more, err := store.EntriesAfter([]byte("journal/"), first[1].Key, 1, 3)
	if err != nil || more || len(second) != 3 || string(second[0].Key) != "journal/02" || string(second[2].Key) != "journal/04" {
		t.Fatalf("second=%+v more=%v err=%v", second, more, err)
	}
	if _, _, err := store.EntriesAfter([]byte("journal/"), []byte("other/00"), 1, 1); err == nil {
		t.Fatal("out-of-prefix cursor accepted")
	}
}

func BenchmarkEntriesAfterBoundedJournalPage(b *testing.B) {
	store, err := Open("")
	if err != nil {
		b.Fatal(err)
	}
	defer closeTestStore(b, store)
	for index := 0; index < 4096; index++ {
		if err := store.Set([]byte(fmt.Sprintf("journal/%08d", index)), []byte{1}); err != nil {
			b.Fatal(err)
		}
	}
	if err := store.StageHeight(1); err != nil {
		b.Fatal(err)
	}
	if _, _, err := store.Commit(); err != nil {
		b.Fatal(err)
	}
	after := []byte("journal/00004090")
	b.ReportAllocs()
	b.ResetTimer()
	for index := 0; index < b.N; index++ {
		entries, more, err := store.EntriesAfter([]byte("journal/"), after, 1, 4)
		if err != nil || !more || len(entries) != 4 {
			b.Fatalf("entries=%d more=%v err=%v", len(entries), more, err)
		}
	}
}
