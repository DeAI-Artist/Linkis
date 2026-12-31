package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/P-HOW/linkis/chain"
	"github.com/P-HOW/linkis/internal/geoip"
)

// usageDesk turns what the nodes wrote down about who asks them for work into
// a map of the network's users. See chain/usage.go for the records.
//
// Anyone may have the map: how many people asked how often, city by city. The
// records behind it, with network addresses and wallets, go only to whoever
// holds the key.
type usageDesk struct {
	dir     string // one directory per node, each with its usage-*.jsonl files
	node    string
	geo     *geoip.DB
	locate  func(ip string) geoip.Place
	keyHash []byte
	// tests are the operator's own wallets. Their use is kept and handed
	// out, marked, but the map does not pass it off as somebody's.
	tests map[string]bool
	// entrances are the addresses users reach the nodes through.
	entrances []netip.Addr
	now       func() time.Time

	mu     sync.RWMutex
	seen   map[chain.Hash]bool
	read   map[string]int64 // how far into each file
	uses   []chain.Usage
	places map[string]geoip.Place // by network address; no country means unknown
	nodes  []mapNode

	made    []byte // the map, as last made
	madeAt  time.Time
	madeFor int
}

// mapNode is where the network itself runs.
type mapNode struct {
	Role    string  `json:"role"`
	City    string  `json:"city"`
	Country string  `json:"country"`
	Code    string  `json:"code"`
	Lat     float64 `json:"lat"`
	Lon     float64 `json:"lon"`
	Count   int     `json:"count"`
}

type mapCount struct {
	Users    int `json:"users"`
	Requests int `json:"requests"`
}

type mapTotal struct {
	mapCount
	Cities    int `json:"cities"`
	Countries int `json:"countries"`
}

// mapSpans are the stretches of time the map can be asked about.
type mapSpans[T any] struct {
	Day  T `json:"day"`
	Week T `json:"week"`
	All  T `json:"all"`
}

type mapPlace struct {
	City    string             `json:"city"`
	Region  string             `json:"region,omitempty"`
	Country string             `json:"country"`
	Code    string             `json:"code"`
	Lat     float64            `json:"lat"`
	Lon     float64            `json:"lon"`
	Use     mapSpans[mapCount] `json:"use"`
}

type mapDay struct {
	Day string `json:"day"`
	mapCount
}

type usageMap struct {
	UpdatedAt time.Time          `json:"updated_at"`
	Since     string             `json:"since,omitempty"` // the first day with a record
	Totals    mapSpans[mapTotal] `json:"totals"`
	Places    []mapPlace         `json:"places"`
	Days      []mapDay           `json:"days"`
	Nodes     []mapNode          `json:"nodes"`
	Geo       string             `json:"geo"`
}

const (
	usageScan = 20 * time.Second
	// usageFresh is how old an answer may get; the spans move even when
	// nobody asks for anything.
	usageFresh = time.Minute
	usageDays  = 30
)

func runUsage(args []string) error {
	flags := flag.NewFlagSet("usage", flag.ContinueOnError)
	dir := flags.String("dir", "", "directory with one directory per node, each holding what that node wrote with start --usage")
	geo := flags.String("geo", "", "city database, a MaxMind DB file such as DB-IP's IP to City Lite")
	node := flags.String("node", "http://127.0.0.1:26701", "node to ask where the seats are")
	keyHash := flags.String("key-sha256", "", "SHA-256, in hex, of the key that opens the records; without it nobody gets them")
	tests := flags.String("tests", "", "the operator's own test wallets, comma separated, left out of the map")
	entrances := flags.String("entrances", "", "addresses of the reverse proxies users come in through, comma separated, to show on the map")
	listen := flags.String("listen", ":26705", "address to serve on")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *dir == "" || *geo == "" {
		return errors.New("-dir and -geo are required")
	}
	u := &usageDesk{dir: *dir, node: strings.TrimRight(*node, "/"), tests: map[string]bool{}, now: time.Now}
	var err error
	if u.keyHash, err = hex.DecodeString(*keyHash); err != nil || (len(u.keyHash) != 0 && len(u.keyHash) != sha256.Size) {
		return errors.New("-key-sha256 has to be 64 hex digits")
	}
	if u.entrances, err = proxyList(*entrances); err != nil {
		return fmt.Errorf("-entrances: %w", err)
	}
	for _, one := range strings.Split(*tests, ",") {
		if one = strings.TrimSpace(one); one == "" {
			continue
		}
		address, err := parseAccount(one)
		if err != nil {
			return fmt.Errorf("-tests: %w", err)
		}
		u.tests[address] = true
	}
	if u.geo, err = geoip.Open(*geo); err != nil {
		return err
	}
	u.locate = u.placeOf
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := u.scan(); err != nil {
		return err
	}
	u.findNodes(ctx)
	go u.follow(ctx)
	server := &http.Server{Addr: *listen, Handler: u, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 20 * time.Second, WriteTimeout: 2 * time.Minute, IdleTimeout: 2 * time.Minute}
	go func() {
		<-ctx.Done()
		closing, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(closing)
	}()
	slog.Info("usage map open", "listen", *listen, "records", len(u.uses), "database", u.geo.Name, "built", time.Unix(int64(u.geo.Built), 0).UTC().Format(time.DateOnly))
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (u *usageDesk) follow(ctx context.Context) {
	ticker := time.NewTicker(usageScan)
	defer ticker.Stop()
	for round := 1; ; round++ {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if err := u.scan(); err != nil {
			slog.Warn("reading the nodes' records", "error", err)
		}
		if round%30 == 0 {
			u.findNodes(ctx)
		}
	}
}

// scan takes in what the nodes have written since the last time. A request
// two nodes wrote down, because its sender asked both, counts once.
func (u *usageDesk) scan() error {
	files, err := filepath.Glob(filepath.Join(u.dir, "*", "usage-*.jsonl"))
	if err != nil {
		return err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.seen == nil {
		u.seen, u.read, u.places = map[chain.Hash]bool{}, map[string]int64{}, map[string]geoip.Place{}
	}
	before := len(u.uses)
	for _, path := range files {
		if err := u.take(path); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	if len(u.uses) != before {
		// A new array: the one before may be on its way out to somebody.
		u.uses = slices.Clone(u.uses)
		slices.SortStableFunc(u.uses, func(a, b chain.Usage) int { return a.At.Compare(b.At) })
	}
	return nil
}

func (u *usageDesk) take(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	from := u.read[path]
	if info.Size() < from { // replaced: what is known already is skipped below
		from = 0
	}
	if info.Size() == from {
		return nil
	}
	raw, err := io.ReadAll(io.NewSectionReader(file, from, info.Size()-from))
	if err != nil {
		return err
	}
	end := bytes.LastIndexByte(raw, '\n') + 1
	u.read[path] = from + int64(end)
	for _, line := range bytes.Split(raw[:end], []byte{'\n'}) {
		var one chain.Usage
		if json.Unmarshal(line, &one) != nil || one.Tx.IsZero() || u.seen[one.Tx] {
			continue // an empty line, or one a crash cut short
		}
		if one.Address, err = parseAccount(one.Address); err != nil {
			continue
		}
		u.seen[one.Tx] = true
		u.uses = append(u.uses, one)
		if _, known := u.places[one.IP]; !known {
			u.places[one.IP] = u.locate(one.IP)
		}
	}
	return nil
}

func (u *usageDesk) placeOf(text string) geoip.Place {
	address, err := netip.ParseAddr(text)
	if err != nil {
		return geoip.Place{}
	}
	place, found, err := u.geo.Find(address)
	if err != nil {
		slog.Warn("looking an address up", "error", err)
	}
	if !found {
		return geoip.Place{}
	}
	return place
}

// findNodes places the seats and the entrances. It keeps what it knew when
// the node does not answer.
func (u *usageDesk) findNodes(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, u.node+"/seats", nil)
	if err != nil {
		return
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		slog.Warn("asking the node for the seats", "error", err)
		return
	}
	defer response.Body.Close()
	var set struct {
		Seats []struct {
			Endpoint string `json:"endpoint"`
		} `json:"seats"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&set); err != nil || response.StatusCode != http.StatusOK {
		slog.Warn("asking the node for the seats", "status", response.StatusCode, "error", err)
		return
	}
	var out []mapNode
	add := func(role, address string) {
		place := u.locate(address)
		if place.Code == "" {
			return
		}
		one := mapNode{Role: role, City: cityOf(place), Country: place.Country, Code: place.Code, Lat: near(place.Lat), Lon: near(place.Lon), Count: 1}
		for i := range out {
			if out[i].Role == role && out[i].City == one.City && out[i].Code == one.Code {
				out[i].Count++
				return
			}
		}
		out = append(out, one)
	}
	for _, seat := range set.Seats {
		endpoint := strings.TrimPrefix(strings.TrimPrefix(seat.Endpoint, "http://"), "https://")
		if host, _, err := net.SplitHostPort(endpoint); err == nil {
			add("coordinator", host)
		}
	}
	for _, entrance := range u.entrances {
		add("entrance", entrance.String())
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.nodes, u.made = out, nil
}

// cityOf is the city without the district some records name with it, "Abu
// Dhabi (Al Reem Island)": the map says no more than the city.
func cityOf(place geoip.Place) string {
	city, _, _ := strings.Cut(place.City, " (")
	return city
}

// near rounds to about a kilometre.
func near(degrees float64) float64 {
	rounded, _ := strconv.ParseFloat(strconv.FormatFloat(degrees, 'f', 2, 64), 64)
	return rounded
}

// spread counts requests and the wallets behind them.
type spread struct {
	users    map[string]bool
	requests int
}

func (s *spread) add(user string) {
	if s.users == nil {
		s.users = map[string]bool{}
	}
	s.users[user] = true
	s.requests++
}

func (s *spread) count() mapCount { return mapCount{Users: len(s.users), Requests: s.requests} }

// drawn is the map, made again when there is news or it has grown old.
func (u *usageDesk) drawn() ([]byte, error) {
	now := u.now()
	u.mu.RLock()
	made, fresh := u.made, u.made != nil && u.madeFor == len(u.uses) && now.Sub(u.madeAt) < usageFresh
	u.mu.RUnlock()
	if fresh {
		return made, nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	raw, err := json.Marshal(u.draw(now))
	if err != nil {
		return nil, err
	}
	u.made, u.madeAt, u.madeFor = raw, now, len(u.uses)
	return raw, nil
}

func (u *usageDesk) draw(now time.Time) usageMap {
	type sums struct {
		place mapPlace
		spans [3]spread
	}
	out := usageMap{UpdatedAt: now.UTC().Truncate(time.Second), Places: []mapPlace{}, Days: []mapDay{}, Nodes: slices.Clone(u.nodes), Geo: u.geo.Name}
	if out.Nodes == nil {
		out.Nodes = []mapNode{}
	}
	var whole [3]spread
	byPlace, byDay := map[string]*sums{}, map[string]*spread{}
	for _, use := range u.uses {
		if u.tests[use.Address] {
			continue
		}
		day := use.At.UTC().Format(time.DateOnly)
		if out.Since == "" {
			out.Since = day
		}
		if byDay[day] == nil {
			byDay[day] = &spread{}
		}
		byDay[day].add(use.Address)
		age := now.Sub(use.At)
		spans := []bool{age < 24*time.Hour, age < 7*24*time.Hour, true}
		place := u.places[use.IP]
		key := place.Code + "/" + place.Region + "/" + cityOf(place)
		if place.Code != "" && byPlace[key] == nil {
			byPlace[key] = &sums{place: mapPlace{City: cityOf(place), Region: place.Region, Country: place.Country, Code: place.Code, Lat: near(place.Lat), Lon: near(place.Lon)}}
		}
		for i, within := range spans {
			if !within {
				continue
			}
			whole[i].add(use.Address)
			if at := byPlace[key]; at != nil {
				at.spans[i].add(use.Address)
			}
		}
	}
	totals := [3]*mapTotal{&out.Totals.Day, &out.Totals.Week, &out.Totals.All}
	for i, total := range totals {
		total.mapCount = whole[i].count()
		countries := map[string]bool{}
		for _, at := range byPlace {
			if at.spans[i].requests > 0 {
				total.Cities++
				countries[at.place.Code] = true
			}
		}
		total.Countries = len(countries)
	}
	for _, at := range byPlace {
		at.place.Use = mapSpans[mapCount]{Day: at.spans[0].count(), Week: at.spans[1].count(), All: at.spans[2].count()}
		out.Places = append(out.Places, at.place)
	}
	slices.SortFunc(out.Places, func(a, b mapPlace) int {
		if a.Use.All.Requests != b.Use.All.Requests {
			return b.Use.All.Requests - a.Use.All.Requests
		}
		return strings.Compare(a.Code+a.Region+a.City, b.Code+b.Region+b.City)
	})
	for back := usageDays - 1; back >= 0 && out.Since != ""; back-- {
		day := now.UTC().AddDate(0, 0, -back).Format(time.DateOnly)
		if day < out.Since {
			continue
		}
		one := mapDay{Day: day}
		if at := byDay[day]; at != nil {
			one.mapCount = at.count()
		}
		out.Days = append(out.Days, one)
	}
	return out
}

// ---- What the key opens.

// ipRecord is everything the nodes know of one network address.
type ipRecord struct {
	IP string `json:"ip"`
	geoip.Place
	Requests int         `json:"requests"`
	Wallets  []ipsWallet `json:"wallets"`
	First    time.Time   `json:"first"`
	Last     time.Time   `json:"last"`
}

type ipsWallet struct {
	Address  string `json:"address"`
	Requests int    `json:"requests"`
	Test     bool   `json:"test,omitempty"`
}

type usageBooks struct {
	uses   []chain.Usage
	places map[string]geoip.Place
	tests  map[string]bool
}

func (u *usageDesk) books() usageBooks {
	u.mu.RLock()
	defer u.mu.RUnlock()
	places := make(map[string]geoip.Place, len(u.places))
	for ip, place := range u.places {
		places[ip] = place
	}
	return usageBooks{uses: u.uses, places: places, tests: u.tests}
}

func (b usageBooks) ips() []*ipRecord {
	byIP, wallet := map[string]*ipRecord{}, map[[2]string]int{}
	out := []*ipRecord{}
	for _, use := range b.uses {
		at := byIP[use.IP]
		if at == nil {
			at = &ipRecord{IP: use.IP, Place: b.places[use.IP], First: use.At}
			byIP[use.IP], out = at, append(out, at)
		}
		at.Requests++
		at.Last = use.At
		who := [2]string{use.IP, use.Address}
		if _, known := wallet[who]; !known {
			wallet[who] = len(at.Wallets)
			at.Wallets = append(at.Wallets, ipsWallet{Address: use.Address, Test: b.tests[use.Address]})
		}
		at.Wallets[wallet[who]].Requests++
	}
	slices.SortStableFunc(out, func(a, b *ipRecord) int { return b.Requests - a.Requests })
	return out
}

// archive writes everything as spreadsheets, in one zip file.
func (b usageBooks) archive(w io.Writer) error {
	packed := zip.NewWriter(w)
	sheet := func(name string, head []string, rows func(add func(...any))) error {
		file, err := packed.Create(name)
		if err != nil {
			return err
		}
		// The mark tells Excel that the text is UTF-8.
		if _, err := io.WriteString(file, "\ufeff"); err != nil {
			return err
		}
		out := csv.NewWriter(file)
		_ = out.Write(head)
		rows(func(cells ...any) {
			row := make([]string, len(cells))
			for i, cell := range cells {
				switch cell := cell.(type) {
				case time.Time:
					row[i] = cell.UTC().Format("2006-01-02 15:04:05")
				case float64:
					row[i] = strconv.FormatFloat(cell, 'f', -1, 64)
				case bool:
					if cell {
						row[i] = "yes"
					}
				default:
					row[i] = fmt.Sprint(cell)
				}
			}
			_ = out.Write(row)
		})
		out.Flush()
		return out.Error()
	}
	ips := b.ips()
	if err := sheet("ips.csv", []string{"ip", "city", "region", "country", "latitude", "longitude", "requests", "wallets", "first_seen_utc", "last_seen_utc", "wallet_list"}, func(add func(...any)) {
		for _, at := range ips {
			var list []string
			for _, one := range at.Wallets {
				list = append(list, one.Address)
			}
			add(at.IP, at.City, at.Region, at.Country, at.Lat, at.Lon, at.Requests, len(at.Wallets), at.First, at.Last, strings.Join(list, " "))
		}
	}); err != nil {
		return err
	}
	if err := sheet("wallets.csv", []string{"wallet", "requests", "ips", "first_seen_utc", "last_seen_utc", "cities", "ip_list", "test_account"}, func(add func(...any)) {
		type walletSum struct {
			requests    int
			first, last time.Time
			ips, cities []string
		}
		byWallet, order := map[string]*walletSum{}, []string{}
		for _, use := range b.uses {
			at := byWallet[use.Address]
			if at == nil {
				at = &walletSum{first: use.At}
				byWallet[use.Address], order = at, append(order, use.Address)
			}
			at.requests++
			at.last = use.At
			if !slices.Contains(at.ips, use.IP) {
				at.ips = append(at.ips, use.IP)
			}
			if city := cityOf(b.places[use.IP]); city != "" && !slices.Contains(at.cities, city) {
				at.cities = append(at.cities, city)
			}
		}
		slices.SortStableFunc(order, func(x, y string) int { return byWallet[y].requests - byWallet[x].requests })
		for _, address := range order {
			at := byWallet[address]
			add(address, at.requests, len(at.ips), at.first, at.last, strings.Join(at.cities, "; "), strings.Join(at.ips, " "), b.tests[address])
		}
	}); err != nil {
		return err
	}
	if err := sheet("requests.csv", []string{"time_utc", "ip", "city", "region", "country", "latitude", "longitude", "wallet", "service", "transaction", "block", "test_account"}, func(add func(...any)) {
		for _, use := range b.uses {
			place := b.places[use.IP]
			add(use.At, use.IP, place.City, place.Region, place.Country, place.Lat, place.Lon, use.Address, use.Service, use.Tx.String(), use.Height, b.tests[use.Address])
		}
	}); err != nil {
		return err
	}
	raw, err := packed.Create("requests.jsonl")
	if err != nil {
		return err
	}
	lines := json.NewEncoder(raw)
	for _, use := range b.uses {
		if err := lines.Encode(use); err != nil {
			return err
		}
	}
	return packed.Close()
}

func (u *usageDesk) opens(r *http.Request) bool {
	key, given := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	hash := sha256.Sum256([]byte(strings.TrimSpace(key)))
	return given && len(u.keyHash) != 0 && subtle.ConstantTimeCompare(hash[:], u.keyHash) == 1
}

func (u *usageDesk) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	header.Set("Access-Control-Allow-Origin", "*")
	header.Set("X-Content-Type-Options", "nosniff")
	refuse := func(code int, text string) {
		header.Set("Content-Type", "application/json")
		header.Set("Cache-Control", "no-store")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": text})
	}
	if r.Method == http.MethodOptions {
		header.Set("Access-Control-Allow-Methods", "GET")
		header.Set("Access-Control-Allow-Headers", "authorization")
		header.Set("Access-Control-Max-Age", "86400")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		refuse(http.StatusMethodNotAllowed, "GET only")
		return
	}
	switch r.URL.Path {
	case "/usage":
		raw, err := u.drawn()
		if err != nil {
			slog.Error("drawing the map", "error", err)
			refuse(http.StatusInternalServerError, "the map could not be made")
			return
		}
		header.Set("Content-Type", "application/json")
		header.Set("Cache-Control", "public, max-age=20")
		_, _ = w.Write(raw)
	case "/usage/ips", "/usage/export":
		if !u.opens(r) {
			refuse(http.StatusUnauthorized, "this needs the key to the records")
			return
		}
		header.Set("Cache-Control", "no-store")
		books := u.books()
		if r.URL.Path == "/usage/ips" {
			header.Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"updated_at": u.now().UTC().Truncate(time.Second), "ips": books.ips()})
			return
		}
		header.Set("Content-Type", "application/zip")
		header.Set("Content-Disposition", `attachment; filename="linkis-usage-`+u.now().UTC().Format("20060102-1504")+`.zip"`)
		if err := books.archive(w); err != nil {
			slog.Warn("sending the records", "error", err)
		}
	default:
		refuse(http.StatusNotFound, "there is only /usage here")
	}
}
