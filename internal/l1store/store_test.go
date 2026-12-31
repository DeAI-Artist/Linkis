package l1store

import (
	"bytes"
	"path/filepath"
	"testing"

	ics23 "github.com/cosmos/ics23/go"
)

func TestVersionProofRestartAndSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "iavl")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Set([]byte("records/a"), []byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := store.StageHeight(1); err != nil {
		t.Fatal(err)
	}
	root1, version, err := store.Commit()
	if err != nil || version != 1 {
		t.Fatalf("version=%d err=%v", version, err)
	}
	proofRaw, err := store.Proof([]byte("records/a"), 1)
	if err != nil {
		t.Fatal(err)
	}
	var proof ics23.CommitmentProof
	if err := proof.Unmarshal(proofRaw); err != nil {
		t.Fatal(err)
	}
	if !ics23.VerifyMembership(ics23.IavlSpec, root1, &proof, []byte("records/a"), []byte("one")) {
		t.Fatal("membership proof did not verify")
	}
	if err := store.Set([]byte("records/a"), []byte("two")); err != nil {
		t.Fatal(err)
	}
	if err := store.StageHeight(2); err != nil {
		t.Fatal(err)
	}
	root2, _, err := store.Commit()
	if err != nil || bytes.Equal(root1, root2) {
		t.Fatalf("roots did not change: %x %x err=%v", root1, root2, err)
	}
	old, err := store.Get([]byte("records/a"), 1)
	if err != nil || string(old) != "one" {
		t.Fatalf("historical value=%q err=%v", old, err)
	}
	snapshot, err := store.Export(2)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestStore(t, restarted)
	if restarted.LatestVersion() != 2 {
		t.Fatalf("restart version=%d", restarted.LatestVersion())
	}
	restored, _ := Open("")
	defer closeTestStore(t, restored)
	restoredRoot, restoredVersion, err := restored.Import(snapshot)
	if err != nil || restoredVersion != 2 || !bytes.Equal(restoredRoot, root2) {
		t.Fatalf("restored version=%d root=%x err=%v", restoredVersion, restoredRoot, err)
	}
}

func TestStoreQueriesPruningAndValidation(t *testing.T) {
	store, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestStore(t, store)
	if err := store.Set(nil, []byte("x")); err == nil {
		t.Fatal("empty key accepted")
	}
	if err := store.StageHeight(0); err == nil {
		t.Fatal("zero height accepted")
	}
	if _, _, err := store.Commit(); err == nil {
		t.Fatal("unstaged commit accepted")
	}
	if err := store.Set([]byte("a/1"), []byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := store.Set([]byte("a/2"), []byte("two")); err != nil {
		t.Fatal(err)
	}
	if err := store.StageHeight(5); err != nil {
		t.Fatal(err)
	}
	working := store.WorkingHash()
	root5, version, err := store.Commit()
	if err != nil || version != 5 || !bytes.Equal(working, root5) {
		t.Fatalf("commit=%d %x/%x %v", version, working, root5, err)
	}
	if root, err := store.Root(5); err != nil || !bytes.Equal(root, root5) {
		t.Fatalf("root=%x err=%v", root, err)
	}
	entries, err := store.Entries([]byte("a/"), 5)
	if err != nil || len(entries) != 2 {
		t.Fatalf("entries=%v err=%v", entries, err)
	}
	nonMembership, err := store.Proof([]byte("a/missing"), 5)
	if err != nil || len(nonMembership) == 0 {
		t.Fatalf("proof=%x err=%v", nonMembership, err)
	}
	if err := store.StageHeight(7); err == nil {
		t.Fatal("height gap accepted")
	}
	if err := store.StageHeight(6); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Root(5); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteVersionsTo(5); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteVersionsTo(0); err != nil {
		t.Fatal(err)
	}
	if got := prefixEnd([]byte{0x01, 0xff}); !bytes.Equal(got, []byte{0x02}) {
		t.Fatalf("prefix end=%x", got)
	}
	if got := prefixEnd([]byte{0xff}); got != nil {
		t.Fatalf("max prefix end=%x", got)
	}
}

func TestSnapshotImportRejectsCorruption(t *testing.T) {
	store, _ := Open("")
	defer closeTestStore(t, store)
	if _, _, err := store.Import([]byte("not-json")); err == nil {
		t.Fatal("invalid JSON accepted")
	}
	if _, _, err := store.Import([]byte(`{"version":1}`)); err == nil {
		t.Fatal("incomplete snapshot accepted")
	}
	_ = store.Set([]byte("x"), []byte("y"))
	_ = store.StageHeight(1)
	_, _, _ = store.Commit()
	snapshot, _ := store.Export(1)
	if _, _, err := store.Import(snapshot); err == nil {
		t.Fatal("import into non-empty store accepted")
	}
}

func TestSnapshotPreservesMultiVersionTreeShape(t *testing.T) {
	source, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestStore(t, source)

	for height := int64(1); height <= 12; height++ {
		key := []byte{byte('a' + height%7)}
		value := []byte{byte(height), byte(height * 3)}
		if err := source.Set(key, value); err != nil {
			t.Fatal(err)
		}
		if err := source.StageHeight(height); err != nil {
			t.Fatal(err)
		}
		if _, _, err := source.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	wantRoot, err := source.Root(12)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := source.Export(12)
	if err != nil {
		t.Fatal(err)
	}
	target, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestStore(t, target)
	gotRoot, version, err := target.Import(snapshot)
	if err != nil || version != 12 || !bytes.Equal(gotRoot, wantRoot) {
		t.Fatalf("multi-version restore version=%d root=%x want=%x err=%v", version, gotRoot, wantRoot, err)
	}
}

func TestEntriesOnEmptyStore(t *testing.T) {
	store, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestStore(t, store)
	entries, err := store.Entries([]byte("coordinator/events/"), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected empty entries, got %d", len(entries))
	}
}

func TestWorkingEntriesIncludesUncommittedWrites(t *testing.T) {
	store, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestStore(t, store)
	if err := store.Set([]byte("votes/c2"), []byte("two")); err != nil {
		t.Fatal(err)
	}
	if err := store.Set([]byte("votes/c1"), []byte("one")); err != nil {
		t.Fatal(err)
	}
	if committed, err := store.Entries([]byte("votes/"), 0); err != nil || len(committed) != 0 {
		t.Fatalf("committed entries=%v err=%v", committed, err)
	}
	working := store.WorkingEntries([]byte("votes/"))
	if len(working) != 2 || string(working[0].Key) != "votes/c1" || string(working[1].Key) != "votes/c2" {
		t.Fatalf("working entries=%+v", working)
	}
}

func TestRemoveCommitsNonMembershipAndPreservesHistoricalProof(t *testing.T) {
	path := filepath.Join(t.TempDir(), "remove-iavl")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	key := []byte("records/a")
	value := []byte("one")
	if err := store.Set(key, value); err != nil {
		t.Fatal(err)
	}
	if err := store.Set([]byte("records/z"), []byte("neighbor")); err != nil {
		t.Fatal(err)
	}
	if err := store.StageHeight(1); err != nil {
		t.Fatal(err)
	}
	root1, _, err := store.Commit()
	if err != nil {
		t.Fatal(err)
	}
	if removed, err := store.Remove(nil); err == nil || removed {
		t.Fatalf("empty removal removed=%t err=%v", removed, err)
	}
	if removed, err := store.Remove([]byte("records/missing")); err != nil || removed {
		t.Fatalf("missing removal removed=%t err=%v", removed, err)
	}
	removalKey := append([]byte(nil), key...)
	if removed, err := store.Remove(removalKey); err != nil || !removed {
		t.Fatalf("removal removed=%t err=%v", removed, err)
	}
	copy(removalKey, []byte("records/x"))
	if removed, err := store.Remove(key); err != nil || removed {
		t.Fatalf("idempotent removal removed=%t err=%v", removed, err)
	}
	if entries := store.WorkingEntries([]byte("records/")); len(entries) != 1 || string(entries[0].Key) != "records/z" {
		t.Fatalf("working entries after removal=%+v", entries)
	}
	if err := store.StageHeight(2); err != nil {
		t.Fatal(err)
	}
	root2, _, err := store.Commit()
	if err != nil || bytes.Equal(root1, root2) {
		t.Fatalf("removed root=%x original=%x err=%v", root2, root1, err)
	}
	if latest, err := store.Get(key, 2); err != nil || latest != nil {
		t.Fatalf("latest removed value=%q err=%v", latest, err)
	}
	if historical, err := store.Get(key, 1); err != nil || !bytes.Equal(historical, value) {
		t.Fatalf("historical value=%q err=%v", historical, err)
	}
	for _, check := range []struct {
		version int64
		root    []byte
		present bool
	}{{1, root1, true}, {2, root2, false}} {
		raw, proofErr := store.Proof(key, check.version)
		var proof ics23.CommitmentProof
		if proofErr != nil || proof.Unmarshal(raw) != nil {
			t.Fatalf("version %d proof error=%v", check.version, proofErr)
		}
		valid := ics23.VerifyNonMembership(ics23.IavlSpec, check.root, &proof, key)
		if check.present {
			valid = ics23.VerifyMembership(ics23.IavlSpec, check.root, &proof, key, value)
		}
		if !valid {
			t.Fatalf("version %d proof did not verify", check.version)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestStore(t, restarted)
	if value, err := restarted.Get(key, 0); err != nil || value != nil {
		t.Fatalf("restart restored removed value=%q err=%v", value, err)
	}
	raw, err := restarted.Proof(key, 0)
	var proof ics23.CommitmentProof
	if err != nil || proof.Unmarshal(raw) != nil || !ics23.VerifyNonMembership(ics23.IavlSpec, root2, &proof, key) {
		t.Fatalf("restart non-membership proof err=%v", err)
	}
}

func BenchmarkCommitAndProof(b *testing.B) {
	key := []byte("records/a")
	value := []byte("one")
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		store, err := Open("")
		if err != nil {
			b.Fatal(err)
		}
		if err := store.Set(key, value); err != nil {
			b.Fatal(err)
		}
		if err := store.StageHeight(1); err != nil {
			b.Fatal(err)
		}
		root, version, err := store.Commit()
		if err != nil || version != 1 || len(root) == 0 {
			b.Fatalf("commit version=%d root=%x err=%v", version, root, err)
		}
		raw, err := store.Proof(key, 1)
		if err != nil {
			b.Fatal(err)
		}
		var proof ics23.CommitmentProof
		if err := proof.Unmarshal(raw); err != nil {
			b.Fatal(err)
		}
		if !ics23.VerifyMembership(ics23.IavlSpec, root, &proof, key, value) {
			b.Fatal("membership proof did not verify")
		}
		if err := store.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSnapshotRoundTrip(b *testing.B) {
	source, err := Open("")
	if err != nil {
		b.Fatal(err)
	}
	defer closeTestStore(b, source)
	var expectedRoot []byte
	for height := int64(1); height <= 10; height++ {
		if err := source.Set([]byte{byte('a' + height%5)}, []byte{byte(height)}); err != nil {
			b.Fatal(err)
		}
		if err := source.StageHeight(height); err != nil {
			b.Fatal(err)
		}
		root, version, err := source.Commit()
		if err != nil || version != height {
			b.Fatalf("commit version=%d want=%d err=%v", version, height, err)
		}
		expectedRoot = root
	}
	snapshot, err := source.Export(10)
	if err != nil || len(snapshot) == 0 {
		b.Fatalf("empty snapshot=%t err=%v", len(snapshot) == 0, err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		target, openErr := Open("")
		if openErr != nil {
			b.Fatal(openErr)
		}
		root, version, importErr := target.Import(snapshot)
		if importErr != nil || version != 10 || !bytes.Equal(root, expectedRoot) {
			b.Fatalf("version=%d root=%x want=%x err=%v", version, root, expectedRoot, importErr)
		}
		if err := target.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWorkingEntriesQuorum(b *testing.B) {
	store, err := Open("")
	if err != nil {
		b.Fatal(err)
	}
	defer closeTestStore(b, store)
	for index := byte('1'); index <= '5'; index++ {
		if err := store.Set([]byte{'v', 'o', 't', 'e', 's', '/', 'c', index}, []byte("digest")); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if entries := store.WorkingEntries([]byte("votes/")); len(entries) != 5 {
			b.Fatal(len(entries))
		}
	}
}

func BenchmarkRemoveAndNonMembershipProof(b *testing.B) {
	key := []byte("stake_accounts/0x1111111111111111111111111111111111111111")
	b.ReportAllocs()
	for range b.N {
		store, err := Open("")
		if err != nil {
			b.Fatal(err)
		}
		if err := store.Set(key, []byte(`{"staked":"1"}`)); err != nil {
			b.Fatal(err)
		}
		if err := store.Set([]byte("stake_accounts/0x2222222222222222222222222222222222222222"), []byte(`{"staked":"2"}`)); err != nil {
			b.Fatal(err)
		}
		if err := store.StageHeight(1); err != nil {
			b.Fatal(err)
		}
		if root, version, err := store.Commit(); err != nil || version != 1 || len(root) == 0 {
			b.Fatalf("initial commit version=%d root=%x err=%v", version, root, err)
		}
		removed, removeErr := store.Remove(key)
		if removeErr != nil || !removed {
			b.Fatalf("removed=%t err=%v", removed, removeErr)
		}
		if err := store.StageHeight(2); err != nil {
			b.Fatal(err)
		}
		root, version, commitErr := store.Commit()
		if commitErr != nil || version != 2 {
			b.Fatalf("removal commit version=%d err=%v", version, commitErr)
		}
		raw, proofErr := store.Proof(key, 2)
		if proofErr != nil {
			b.Fatal(proofErr)
		}
		var proof ics23.CommitmentProof
		if err := proof.Unmarshal(raw); err != nil {
			b.Fatal(err)
		}
		if !ics23.VerifyNonMembership(ics23.IavlSpec, root, &proof, key) {
			b.Fatal("non-membership proof did not verify")
		}
		if value, err := store.Get(key, 2); err != nil || value != nil {
			b.Fatalf("removed value=%q err=%v", value, err)
		}
		if err := store.Close(); err != nil {
			b.Fatal(err)
		}
	}
}
