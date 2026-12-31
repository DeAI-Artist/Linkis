package l1store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestExportToStreamsWhatExportAlwaysWrote: the streamed snapshot is byte for
// byte the document a whole-tree json.Marshal produces, so every importer
// reads it, and it restores the same root.
func TestExportToStreamsWhatExportAlwaysWrote(t *testing.T) {
	store, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	for version := int64(1); version <= 3; version++ {
		if err := store.StageHeight(version); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 300; i++ {
			if err := store.Set([]byte(fmt.Sprintf("record/%03d/%04d", version, i)), []byte(fmt.Sprintf(`{"v":%d,"i":%d}`, version, i))); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := store.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	var streamed bytes.Buffer
	root, err := store.ExportTo(2, &streamed)
	if err != nil {
		t.Fatal(err)
	}
	var parsed Snapshot
	if err := json.Unmarshal(streamed.Bytes(), &parsed); err != nil {
		t.Fatalf("the streamed snapshot does not parse: %v", err)
	}
	whole, err := json.Marshal(parsed)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(whole, streamed.Bytes()) {
		t.Fatalf("streamed %d bytes differ from the %d json.Marshal writes", streamed.Len(), len(whole))
	}
	if parsed.Version != 2 || !bytes.Equal(parsed.Root, root) || len(parsed.Nodes) == 0 {
		t.Fatalf("snapshot names version %d root %x with %d nodes; want 2, %x", parsed.Version, parsed.Root, len(parsed.Nodes), root)
	}
	restored, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	got, version, err := restored.Import(streamed.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if version != 2 || !bytes.Equal(got, root) {
		t.Fatalf("restored version %d root %x, want 2 and %x", version, got, root)
	}
}

// writerThatUsesTheStore touches the store from inside the export, as the
// chain does while a snapshot is being written.
type writerThatUsesTheStore struct {
	store *Store
	used  bool
}

func (w *writerThatUsesTheStore) Write(p []byte) (int, error) {
	if !w.used {
		w.used = true
		if _, err := w.store.Get([]byte("record/003/0001"), 0); err != nil {
			return 0, err
		}
		if err := w.store.Set([]byte("written-during-export"), []byte("1")); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// TestExportToDoesNotHoldTheStore: the chain keeps reading and writing state
// while a snapshot streams out. An export that held the store's lock
// throughout would stall the node for as long as the state takes to write.
func TestExportToDoesNotHoldTheStore(t *testing.T) {
	store, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.StageHeight(1); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		if err := store.Set([]byte(fmt.Sprintf("record/003/%04d", i)), []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := store.Commit(); err != nil {
		t.Fatal(err)
	}
	writer := &writerThatUsesTheStore{store: store}
	done := make(chan error, 1)
	go func() {
		_, err := store.ExportTo(1, writer)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the export held the store: reading state from inside it never returned")
	}
	if !writer.used {
		t.Fatal("the export wrote nothing")
	}
}

// TestImportFromRestoresAStreamedSnapshot: a snapshot read node by node builds
// the same root as the document it came from; a stream that names the wrong
// root, puts its nodes before its version, or stops short is refused.
func TestImportFromRestoresAStreamedSnapshot(t *testing.T) {
	store, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	for version := int64(1); version <= 3; version++ {
		if err := store.StageHeight(version); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 200; i++ {
			if err := store.Set([]byte(fmt.Sprintf("record/%d/%04d", version, i)), []byte(fmt.Sprintf("value-%d-%d", version, i))); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := store.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	var streamed bytes.Buffer
	root, err := store.ExportTo(3, &streamed)
	if err != nil {
		t.Fatal(err)
	}
	restored, _ := Open("")
	got, version, err := restored.ImportFrom(bytes.NewReader(streamed.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if version != 3 || !bytes.Equal(got, root) {
		t.Fatalf("restored version %d root %x, want 3 and %x", version, got, root)
	}
	value, err := restored.Get([]byte("record/2/0150"), 0)
	if err != nil || string(value) != "value-2-150" {
		t.Fatalf("restored state reads %q (%v)", value, err)
	}
	if _, _, err := restored.ImportFrom(bytes.NewReader(streamed.Bytes())); err == nil {
		t.Fatal("a snapshot was imported over state already there")
	}

	var parsed Snapshot
	if err := json.Unmarshal(streamed.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	wrongRoot := parsed
	wrongRoot.Root = append([]byte(nil), parsed.Root...)
	wrongRoot.Root[0] ^= 1
	tampered := parsed
	tampered.Nodes = append([]SnapshotNode(nil), parsed.Nodes...)
	for i := range tampered.Nodes {
		if len(tampered.Nodes[i].Value) > 0 {
			tampered.Nodes[i].Value = []byte("forged")
			break
		}
	}
	bad := map[string][]byte{}
	for name, snapshot := range map[string]Snapshot{"a wrong root": wrongRoot, "a forged value": tampered} {
		raw, _ := json.Marshal(snapshot)
		bad[name] = raw
	}
	nodes, _ := json.Marshal(parsed.Nodes)
	encodedRoot, _ := json.Marshal(parsed.Root)
	bad["nodes before the version"] = []byte(fmt.Sprintf(`{"nodes":%s,"version":3,"root":%s}`, nodes, encodedRoot))
	bad["a stream cut short"] = streamed.Bytes()[:streamed.Len()/2]
	bad["no closing brace"] = streamed.Bytes()[:streamed.Len()-1]
	// An empty tree's own root, so only the count of nodes can refuse it.
	empty, _ := Open("")
	emptyRoot, _ := json.Marshal(empty.tree.Hash())
	bad["no nodes"] = []byte(fmt.Sprintf(`{"version":3,"root":%s,"nodes":[]}`, emptyRoot))
	for name, raw := range bad {
		fresh, _ := Open("")
		_, _, err := fresh.ImportFrom(bytes.NewReader(raw))
		if err == nil {
			t.Fatalf("a snapshot with %s was imported", name)
		}
		if name == "nodes before the version" && !strings.Contains(err.Error(), "before naming a version") {
			t.Fatalf("nodes before the version refused for another reason: %v", err)
		}
		if name == "no nodes" && !strings.Contains(err.Error(), "invalid IAVL snapshot") {
			t.Fatalf("a snapshot with no nodes refused for another reason: %v", err)
		}
	}
}
