package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/P-HOW/linkis/chain"
	"github.com/P-HOW/linkis/internal/geoip"
)

const recordsKey = "test-key"

// testUsageDesk knows where its addresses are without a database.
func testUsageDesk(t *testing.T, now time.Time) *usageDesk {
	t.Helper()
	hash := sha256.Sum256([]byte(recordsKey))
	return &usageDesk{dir: t.TempDir(), geo: &geoip.DB{Name: "Test-City"}, keyHash: hash[:], now: func() time.Time { return now },
		seen: map[chain.Hash]bool{}, read: map[string]int64{},
		places: map[string]geoip.Place{
			"203.0.113.1": {City: "Abu Dhabi (Al Reem Island)", Region: "Abu Dhabi", Country: "United Arab Emirates", Code: "AE", Lat: 24.4992, Lon: 54.4043},
			"203.0.113.2": {City: "Abu Dhabi (Yas Island)", Region: "Abu Dhabi", Country: "United Arab Emirates", Code: "AE", Lat: 24.4672, Lon: 54.6031},
			"203.0.113.3": {City: "Perth", Region: "Western Australia", Country: "Australia", Code: "AU", Lat: -31.9523, Lon: 115.8613},
			"203.0.113.4": {},
		}}
}

func wallet(n int) string { return fmt.Sprintf("0x%040x", n+1) }

func record(t *testing.T, u *usageDesk, node string, lines ...string) {
	t.Helper()
	path := filepath.Join(u.dir, node, "usage-2026-12-25.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for _, line := range lines {
		if _, err := io.WriteString(file, line); err != nil {
			t.Fatal(err)
		}
	}
	if err := u.scan(); err != nil {
		t.Fatal(err)
	}
}

func used(at time.Time, ip string, who, tx int) string {
	raw, _ := json.Marshal(chain.Usage{At: at, IP: ip, Address: wallet(who), Service: "chat", Tx: chain.HashBytes([]byte{byte(tx)}), Height: uint64(tx)})
	return string(raw) + "\n"
}

func asked(t *testing.T, u *usageDesk, path, key string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	if key != "" {
		request.Header.Set("Authorization", "Bearer "+key)
	}
	recorder := httptest.NewRecorder()
	u.ServeHTTP(recorder, request)
	return recorder
}

func theMap(t *testing.T, u *usageDesk) usageMap {
	t.Helper()
	answer := asked(t, u, "/usage", "")
	var out usageMap
	if err := json.Unmarshal(answer.Body.Bytes(), &out); err != nil || answer.Code != http.StatusOK {
		t.Fatalf("%d %s: %v", answer.Code, answer.Body, err)
	}
	return out
}

func TestTheMapCountsPeopleByCity(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	u := testUsageDesk(t, now)
	u.tests = map[string]bool{wallet(9): true}
	hour := time.Hour
	first := used(now.Add(-time.Hour), "203.0.113.1", 1, 1)
	record(t, u, "a", first,
		used(now.Add(-2*hour), "203.0.113.2", 1, 2), // the same person, elsewhere in the same city
		used(now.Add(-3*hour), "203.0.113.2", 2, 3),
		used(now.Add(-3*24*hour), "203.0.113.3", 3, 4),
		used(now.Add(-9*24*hour), "203.0.113.4", 4, 5),        // nobody knows from where
		used(now.Add(-time.Minute), "203.0.113.3", 9, 6),      // our own test
		`{"at":"2026-12-25T11:59:00Z","ip":"203.0.113.3","ad`) // still being written
	record(t, u, "b", first) // its sender asked two nodes
	got := theMap(t, u)
	want := mapSpans[mapTotal]{
		Day:  mapTotal{mapCount{Users: 2, Requests: 3}, 1, 1},
		Week: mapTotal{mapCount{Users: 3, Requests: 4}, 2, 2},
		All:  mapTotal{mapCount{Users: 4, Requests: 5}, 2, 2},
	}
	if got.Totals != want || got.Since != "2026-12-16" {
		t.Fatalf("totals %+v since %s, want %+v", got.Totals, got.Since, want)
	}
	if len(got.Places) != 2 || got.Places[0].City != "Abu Dhabi" || got.Places[0].Use.All != (mapCount{2, 3}) || got.Places[0].Lat != 24.47 && got.Places[0].Lat != 24.5 {
		t.Fatalf("places %+v", got.Places)
	}
	if len(got.Days) != 10 || got.Days[9].Day != "2026-12-25" || got.Days[9].mapCount != (mapCount{2, 3}) || got.Days[8].Requests != 0 {
		t.Fatalf("days %+v", got.Days)
	}
	// The rest of the unfinished line arrives.
	record(t, u, "a", strings.TrimPrefix(used(now.Add(-time.Minute), "203.0.113.3", 5, 7), `{"at":"2026-12-25T11:59:00Z","ip":"203.0.113.3","ad`))
	if got := theMap(t, u).Totals.Day.mapCount; got != (mapCount{3, 4}) {
		t.Fatalf("after the line was finished: %+v", got)
	}
}

func TestOnlyTheKeyOpensTheRecords(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	u := testUsageDesk(t, now)
	u.tests = map[string]bool{wallet(9): true}
	record(t, u, "a", used(now.Add(-2*time.Hour), "203.0.113.1", 1, 1), used(now.Add(-time.Hour), "203.0.113.1", 2, 2), used(now, "203.0.113.3", 9, 3))
	for _, secret := range []string{"203.0.113", wallet(1)[2:]} {
		if strings.Contains(asked(t, u, "/usage", "").Body.String(), secret) {
			t.Fatalf("the open map gives %s away", secret)
		}
	}
	for _, path := range []string{"/usage/ips", "/usage/export"} {
		for _, key := range []string{"", "wrong", recordsKey + "x"} {
			if answer := asked(t, u, path, key); answer.Code != http.StatusUnauthorized || strings.Contains(answer.Body.String(), "203.0.113") {
				t.Fatalf("%s with the key %q: %d", path, key, answer.Code)
			}
		}
	}
	var ips struct{ IPs []ipRecord }
	if err := json.Unmarshal(asked(t, u, "/usage/ips", recordsKey).Body.Bytes(), &ips); err != nil || len(ips.IPs) != 2 {
		t.Fatalf("%+v %v", ips, err)
	}
	if at := ips.IPs[0]; at.IP != "203.0.113.1" || at.Requests != 2 || len(at.Wallets) != 2 || !at.Last.Equal(now.Add(-time.Hour)) || !ips.IPs[1].Wallets[0].Test {
		t.Fatalf("%+v", ips.IPs)
	}
	raw := asked(t, u, "/usage/export", recordsKey).Body.Bytes()
	packed, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]int{"ips.csv": 2, "wallets.csv": 3, "requests.csv": 3, "requests.jsonl": 3}
	for _, file := range packed.File {
		open, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		text, _ := io.ReadAll(open)
		if strings.HasSuffix(file.Name, ".csv") {
			lines, err := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(text, []byte("\ufeff")))).ReadAll()
			if err != nil || len(lines)-1 != rows[file.Name] {
				t.Fatalf("%s has %d rows, want %d: %v", file.Name, len(lines)-1, rows[file.Name], err)
			}
		} else if got := bytes.Count(text, []byte{'\n'}); got != rows[file.Name] {
			t.Fatalf("%s has %d lines, want %d", file.Name, got, rows[file.Name])
		}
		delete(rows, file.Name)
	}
	if len(rows) != 0 {
		t.Fatalf("missing from the archive: %v", rows)
	}
	// A desk without a key opens for nobody, the empty key included.
	u.keyHash = nil
	if asked(t, u, "/usage/ips", "").Code != http.StatusUnauthorized || asked(t, u, "/usage/ips", recordsKey).Code != http.StatusUnauthorized {
		t.Fatal("records without a lock")
	}
}

func TestTheMapShowsWhereTheNetworkRuns(t *testing.T) {
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"seats":[{"endpoint":"203.0.113.3:26701"},{"endpoint":"203.0.113.3:26709"},{"endpoint":"127.0.0.1:1"}]}`)
	}))
	u := testUsageDesk(t, time.Now())
	u.node = node.URL
	u.locate = func(ip string) geoip.Place { return u.places[ip] }
	u.findNodes(t.Context())
	want := mapNode{Role: "coordinator", City: "Perth", Country: "Australia", Code: "AU", Lat: -31.95, Lon: 115.86, Count: 2}
	if got := theMap(t, u).Nodes; len(got) != 1 || got[0] != want {
		t.Fatalf("%+v, want %+v", got, want)
	}
	node.Close()
	u.findNodes(t.Context())
	if got := theMap(t, u).Nodes; len(got) != 1 {
		t.Fatal("the seats are off the map because the node was away")
	}
}
