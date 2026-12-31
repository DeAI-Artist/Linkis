package stellar

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/P-HOW/linkis/chain/journal"
)

// The first entry of a contract on Stellar's test network, as it answers.
const (
	realContract = "CDVT6FEVHFRV4JDAA3Q4EXDBD33OS5SAYFISAEXPCVE4SOC3DTZF33NY"
	realKey      = "AAAABgAAAAHrPxSVOWNeJGAG4cJcYR726XZAwVEgEu8VSck4WxzyXQAAABAAAAABAAAAAgAAAA8AAAAFRW50cnkAAAAAAAAFAAAAAAAAAAEAAAAB"
	realEntry    = "AAAABgAAAAAAAAAB6z8UlTljXiRgBuHCXGEe9ul2QMFRIBLvFUnJOFsc8l0AAAAQAAAAAQAAAAIAAAAPAAAABUVudHJ5AAAAAAAABQAAAAAAAAABAAAAAQAAABEAAAABAAAAAgAAAA8AAAAHYWNjb3VudAAAAAANAAAAFLdlOyjKo/e4D9f5WyPRggqtHk6FAAAADwAAAAV0b3RhbAAAAAAAAAoAAAAAAAAAAAAAAABZaC8A"
)

func TestDecodesARealEntry(t *testing.T) {
	id, err := ParseContract(realContract)
	if err != nil {
		t.Fatal(err)
	}
	key := entryKey(id, 1)
	if got := base64.StdEncoding.EncodeToString(key); got != realKey {
		t.Fatalf("the key is %s", got)
	}
	raw, _ := base64.StdEncoding.DecodeString(realEntry)
	account, total, err := decodeEntry(raw, key)
	if err != nil || account != "0xb7653b28caa3f7b80fd7f95b23d1820aad1e4e85" || total != "1500000000" {
		t.Fatalf("%s has %s (%v)", account, total, err)
	}
	// Whatever is wrong with it, it is refused and nothing panics.
	for cut := range raw {
		if _, _, err := decodeEntry(raw[:cut], key); err == nil {
			t.Fatalf("an entry cut off after %d bytes was read", cut)
		}
	}
	for at := range raw {
		bad := append([]byte{}, raw...)
		bad[at] ^= 0xff
		if a, sum, err := decodeEntry(bad, key); err == nil && a == account && sum == total {
			t.Fatalf("byte %d can be anything", at)
		}
	}
	if _, _, err := decodeEntry(append(raw, 0, 0, 0, 0), key); err == nil {
		t.Fatal("more than an entry was read")
	}
	if _, _, err := decodeEntry(raw, entryKey(id, 2)); err == nil {
		t.Fatal("entry 1 was taken for entry 2")
	}
}

func TestContractsAreSpelledRight(t *testing.T) {
	for _, bad := range []string{"", "C", realContract[:55], realContract + "A", strings.ToLower(realContract),
		"G" + realContract[1:], realContract[:20] + "A" + realContract[21:]} {
		if _, err := ParseContract(bad); err == nil {
			t.Fatalf("%q was taken for a contract", bad)
		}
	}
}

// ledger answers for the entries it has.
func ledger(t *testing.T, has map[uint64]string) *httptest.Server {
	id, _ := ParseContract(realContract)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ask struct {
			Params struct {
				Keys []string `json:"keys"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&ask)
		entries := []map[string]any{}
		for number, value := range has {
			for _, key := range ask.Params.Keys {
				if key == base64.StdEncoding.EncodeToString(entryKey(id, number)) {
					entries = append(entries, map[string]any{"key": key, "xdr": value})
				}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"entries": entries}})
	}))
	t.Cleanup(server.Close)
	return server
}

func TestReadsUpToTheFirstGapAndMovesOnFromAnEndpointThatFails(t *testing.T) {
	id, _ := ParseContract(realContract)
	raw, _ := base64.StdEncoding.DecodeString(realEntry)
	as := func(number uint64) string {
		out := append([]byte{}, raw...)
		key := entryKey(id, number)
		copy(out[8:], key[4:])
		return base64.StdEncoding.EncodeToString(out)
	}
	good := ledger(t, map[uint64]string{1: as(1), 2: as(2), 4: as(4)})
	var asked int
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked++
		if asked == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"message":"busy"}}`)
	}))
	defer bad.Close()
	reader, err := NewReader(bad.URL + ", " + good.URL)
	if err != nil {
		t.Fatal(err)
	}
	want := journal.Entry{Account: "0xb7653b28caa3f7b80fd7f95b23d1820aad1e4e85", Total: "1500000000"}
	for _, one := range []struct {
		first uint64
		most  int
		count int
	}{{1, 32, 2}, {1, 1, 1}, {2, 32, 1}, {3, 32, 0}, {4, 1000, 1}, {5, 32, 0}} {
		got, err := reader.Entries(context.Background(), realContract, one.first, one.most)
		if err != nil || len(got) != one.count {
			t.Fatalf("from %d there are %v (%v)", one.first, got, err)
		}
		for _, entry := range got {
			if entry != want {
				t.Fatalf("an entry reads %+v", entry)
			}
		}
	}
	if asked != 1 {
		t.Fatalf("the endpoint that failed was asked %d times", asked)
	}
	alone, _ := NewReader(bad.URL)
	if _, err := alone.Entries(context.Background(), realContract, 1, 32); err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("an endpoint's refusal reads %v", err)
	}
	for _, none := range []string{"", " , ", "ftp://x"} {
		if _, err := NewReader(none); err == nil {
			t.Fatalf("%q was taken for an endpoint", none)
		}
	}
}
