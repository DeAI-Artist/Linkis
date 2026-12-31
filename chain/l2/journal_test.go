package l2

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/P-HOW/linkis/chain/journal"
)

func TestJournal(t *testing.T) {
	answer, asked := "", ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		asked = string(body)
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,`+answer+`}`)
	}))
	defer server.Close()
	const vault = "0x9b3c3adf100258a2e4d3f9fb45065dc528651a11"
	reader, err := NewReader(server.URL, vault)
	if err != nil {
		t.Fatal(err)
	}
	pad := func(text string) string { return strings.Repeat("0", 64-len(text)) + text }
	read := func(words ...string) ([]journal.Entry, error) {
		answer = `"result":"0x` + strings.Join(words, "") + `"`
		return reader.Journal(context.Background(), vault, 7, 32, 256)
	}
	account := "b7653b28caa3f7b80fd7f95b23d1820aad1e4e85"
	got, err := read(pad("20"), pad("2"), pad(account), pad("de0b6b3a7640000"), pad(account), pad("0"))
	if err != nil || len(got) != 2 || got[0] != (journal.Entry{Account: "0x" + account, Total: "1000000000000000000"}) || got[1].Total != "0" {
		t.Fatalf("read %v (%v)", got, err)
	}
	if !strings.Contains(asked, pad("7")+pad("20")) || !strings.Contains(asked, `"0x100"`) {
		t.Fatalf("asked %s", asked)
	}
	if got, err := read(pad("20"), pad("0")); err != nil || len(got) != 0 {
		t.Fatalf("an empty journal reads %v (%v)", got, err)
	}
	for _, bad := range [][]string{{pad("1")}, {pad("20"), pad("2"), pad(account), pad("1")}, {pad("40"), pad("0")}, {pad("20"), pad("1"), pad(account)}} {
		if got, err := read(bad...); err == nil {
			t.Fatalf("%v was read as %v", bad, got)
		}
	}
	// Before the contract was there, there was nothing in its journal; an
	// endpoint that does not answer is something else.
	if got, err := read(); err != nil || got != nil {
		t.Fatalf("no contract reads %v (%v)", got, err)
	}
	answer = `"error":{"code":-32000,"message":"header not found"}`
	if _, err := reader.Journal(context.Background(), vault, 1, 32, 256); err == nil {
		t.Fatal("a failure was read as an empty journal")
	}
}
