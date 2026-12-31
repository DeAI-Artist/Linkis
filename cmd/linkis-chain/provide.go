package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/P-HOW/linkis/chain"
	tokencount "github.com/P-HOW/linkis/internal/tokens"
)

// runProvide serves a provider's work: it keeps the provider present on the
// chain, takes the input of the requests it is assigned, has an upstream API
// answer them, and claims them as done.
//
// It is what makes the difference between failing and leaving. When it is
// stopped, by a signal or by -stop-file, or finds its upstream down, it signs
// off first, so the provider is not punished; when the upstream is back it
// returns by itself. Only a provider that vanishes without a word is. A power
// cut is that, unless the machine is back before the chain has noticed: then
// what was left unsaid is said first.
func runProvide(args []string) error {
	flags := flag.NewFlagSet("provide", flag.ContinueOnError)
	nodes := flags.String("node", "http://127.0.0.1:26701", "nodes to speak to, comma separated, tried in order")
	name := flags.String("id", "", "the provider's name, as registered on the asset layer")
	keyPath := flags.String("key", "", "service key file, as keygen writes it")
	profilePath := flags.String("profile", "", "the provider's profile, JSON; its hash is the registered metadata hash")
	listen := flags.String("listen", ":8080", "where clients send the input of their requests")
	model := flags.String("model", "", "model named to a chat upstream; default the profile's first")
	stopFile := flags.String("stop-file", "", "stop, signing off first, when this file appears; it is removed then")
	proxies := flags.String("proxies", "", "addresses of reverse proxies whose X-Real-IP is believed, comma separated")
	answers := flags.String("answers", "", "directory that keeps answers for the day their clients may challenge them; default answers beside the key")
	conduct := flags.String("conduct-file", "", "file that remembers the networks whose questions content review refused")
	upstreams := map[string]string{}
	flags.Func("upstream", "service=url of the API that answers it; repeat for each service", func(value string) error {
		service, address, found := strings.Cut(value, "=")
		if _, err := url.ParseRequestURI(address); !found || err != nil {
			return errors.New("want service=url")
		}
		upstreams[service] = address
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *name == "" || *keyPath == "" || *profilePath == "" || len(upstreams) == 0 {
		return errors.New("-id, -key, -profile and at least one -upstream are required")
	}
	key, err := loadConsensusKey(*keyPath)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(*profilePath)
	if err != nil {
		return err
	}
	profile, err := readProfile(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", *profilePath, err)
	}
	if *model == "" && len(profile.Models) > 0 {
		*model = profile.Models[0]
	}
	p := &providerDaemon{
		id: *name, key: key, signer: chain.Ed25519Signer(key.Public().(ed25519.PublicKey)),
		nodes: strings.Split(*nodes, ","), profile: profile, upstreams: upstreams, model: *model,
		secret: os.Getenv("LINKIS_UPSTREAM_KEY"), log: slog.New(slog.NewTextHandler(os.Stdout, nil)),
		work: map[chain.Hash]*piece{}, sends: make(chan chain.TxBody, 1024), pause: 2 * time.Second,
	}
	if *answers == "" {
		*answers = filepath.Join(filepath.Dir(*keyPath), "answers")
	}
	if p.answers, err = openAnswerShelf(*answers); err != nil {
		return fmt.Errorf("-answers: %w", err)
	}
	if p.proxies, err = proxyList(*proxies); err != nil {
		return fmt.Errorf("-proxies: %w", err)
	}
	if p.conduct, err = openConductBook(*conduct); err != nil {
		return fmt.Errorf("-conduct-file: %w", err)
	}
	for _, node := range p.nodes {
		if p.chainID, err = resolveChainID(node, ""); err == nil {
			break
		}
	}
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *stopFile != "" {
		go func() {
			for ctx.Err() == nil {
				if os.Remove(*stopFile) == nil {
					stop()
				}
				time.Sleep(time.Second)
			}
		}()
	}
	return p.run(ctx, *listen)
}

// piece is one request being answered here.
type piece struct {
	done   chan struct{}
	result []byte
	kind   string
	err    error
	// input is the hash of the question. A request's id is on the chain for
	// everybody to see, so knowing it is not enough to be given the answer.
	input chain.Hash
	// receipt is this provider's word for what it handed over.
	receipt chain.ServiceReceipt
	// network is where the question came from, as far as is known.
	network string
}

type providerDaemon struct {
	id        string
	key       ed25519.PrivateKey
	signer    chain.Signer
	chainID   string
	nodes     []string
	profile   chain.ProviderProfile
	upstreams map[string]string
	model     string
	secret    string
	log       *slog.Logger
	// conduct is what is held against the networks questions come from, and
	// proxies whose word is taken for which that is.
	conduct *conductBook
	proxies []netip.Addr
	// answers are on the disk for as long as they may be challenged.
	answers *answerShelf

	mu   sync.Mutex
	work map[chain.Hash]*piece
	// silent is when each request assigned was first seen. Only declineSilent
	// uses it.
	silent map[chain.Hash]time.Time

	sends    chan chain.TxBody
	pause    time.Duration
	stopping atomic.Bool
}

const (
	beatEvery = 30 * time.Second
	// inputWait is how long an assigned request may be without its input, or
	// half its time if that is less. It holds up everyone in line until then,
	// and a client that is still there sends it within a second or two.
	inputWait = 20 * time.Second
)

func (p *providerDaemon) run(ctx context.Context, listen string) error {
	sending := make(chan struct{})
	go func() { defer close(sending); p.sendAll() }()

	mux := http.NewServeMux()
	mux.HandleFunc("OPTIONS /serve", func(w http.ResponseWriter, _ *http.Request) { allowPages(w) })
	mux.HandleFunc("POST /serve", p.serve)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	server := &http.Server{Addr: listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	// A provider nobody can reach does not serve. The address can be missing
	// for a while after a start, when it is that of a tunnel.
	online := p.leftOnline()
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		if online {
			p.send(&chain.SignOff{Provider: p.id})
		}
		p.stopping.Store(true)
		close(p.sends)
		<-sending
		return err
	}
	failed := make(chan error, 1)
	go func() { failed <- server.Serve(listener) }()

	// Until it serves, a provider looks again every few seconds; the reason
	// is only logged when it is another one.
	said := ""
	waiting := func(what string, err error) {
		if said != err.Error() {
			said = err.Error()
			p.log.Info(what, "reason", said)
		}
	}
	beat := func() {
		down := p.upstreamDown(ctx)
		switch {
		case down == nil:
			if err := p.introduce(); err != nil {
				waiting("not serving yet", err)
				return
			}
			p.send(&chain.ProviderHeartbeat{Provider: p.id})
			online, said = true, ""
		case online && ctx.Err() == nil:
			p.log.Warn("the upstream does not answer; signing off until it does", "error", down.Error())
			p.send(&chain.SignOff{Provider: p.id})
			online = false
		case ctx.Err() == nil:
			waiting("not serving: the upstream does not answer", down)
		}
	}
	p.resume()
	beat()
	beats, sweeps := time.NewTicker(beatEvery), time.NewTicker(5*time.Second)
	tidy := time.NewTicker(time.Hour)
	defer tidy.Stop()
	defer beats.Stop()
	defer sweeps.Stop()
	for {
		select {
		case err := <-failed:
			return err
		case <-beats.C:
			beat()
			p.showMissing()
		case <-tidy.C:
			p.answers.clear(time.Now())
		case <-sweeps.C:
			p.declineSilent()
			if !online {
				beat()
			}
		case <-ctx.Done():
			if online {
				p.log.Info("stopping: signing off, then finishing what is open")
				p.send(&chain.SignOff{Provider: p.id})
			}
			p.stopping.Store(true)
			p.finishOpen()
			_ = server.Close()
			close(p.sends)
			<-sending
			return nil
		}
	}
}

// leftOnline says whether the chain still counts on this provider from before
// this start, because the last run ended without signing off.
func (p *providerDaemon) leftOnline() bool {
	var held struct {
		Found bool           `json:"found"`
		Value chain.Operator `json:"value"`
	}
	return p.get("/state?key=operators/"+url.QueryEscape(p.id), &held) == nil && held.Found &&
		held.Value.Online && !held.Value.Leaving && "ed25519:"+held.Value.ServiceKey == string(p.signer)
}

// introduce makes sure the chain has this provider's profile. It is asked before
// every heartbeat, because the seats confirm a registration some three minutes
// after its block: a provider that has only just registered is not there to be
// described yet, and one that has changed its registration needs describing
// again.
func (p *providerDaemon) introduce() error {
	var held struct {
		Found bool           `json:"found"`
		Value chain.Operator `json:"value"`
	}
	if err := p.get("/state?key=operators/"+url.QueryEscape(p.id), &held); err != nil {
		return err
	}
	if !held.Found || held.Value.Leaving {
		return errors.New("the chain has not seen this registration yet; the seats confirm one about 3 minutes after its block")
	}
	if key := "ed25519:" + held.Value.ServiceKey; key != string(p.signer) {
		return errors.New("another service key is registered for this provider")
	}
	digest, err := chain.ProfileHash(p.profile)
	if err != nil {
		return err
	}
	if digest != held.Value.MetadataHash {
		return fmt.Errorf("the profile hashes to %s, but %s is registered", digest, held.Value.MetadataHash)
	}
	if held.Value.Profile == nil {
		p.send(&chain.PublishProfile{Provider: p.id, Profile: p.profile})
	}
	return nil
}

// finishOpen waits for the requests still being answered.
func (p *providerDaemon) finishOpen() {
	p.mu.Lock()
	open := make([]*piece, 0, len(p.work))
	for _, item := range p.work {
		open = append(open, item)
	}
	p.mu.Unlock()
	deadline := time.After(2 * time.Minute)
	for _, item := range open {
		select {
		case <-item.done:
		case <-deadline:
			return
		}
	}
}

// upstreamDown says why a provider could not serve now, by opening a
// connection to each upstream.
func (p *providerDaemon) upstreamDown(ctx context.Context) error {
	for service, address := range p.upstreams {
		parsed, err := url.Parse(address)
		if err != nil {
			return err
		}
		host := parsed.Host
		if parsed.Port() == "" {
			port := "80"
			if parsed.Scheme == "https" {
				port = "443"
			}
			host = net.JoinHostPort(parsed.Hostname(), port)
		}
		dialer := net.Dialer{Timeout: 5 * time.Second}
		connection, err := dialer.DialContext(ctx, "tcp", host)
		if err != nil {
			return fmt.Errorf("%s upstream: %w", service, err)
		}
		_ = connection.Close()
	}
	return nil
}

func allowPages(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Headers", "content-type")
	w.Header().Set("Access-Control-Expose-Headers", receiptHeader)
}

type jobAnswer struct {
	Job             chain.Job `json:"job"`
	RemainingMillis int64     `json:"remaining_millis"`
}

// serve takes the input of a request. Whoever sends it has to hold the text
// that hashes to what the client signed, which only the client does.
func (p *providerDaemon) serve(w http.ResponseWriter, r *http.Request) {
	allowPages(w)
	refuse := func(code int, err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
	}
	// refuseFor is a refusal a page tells apart by its code, not its words.
	refuseFor := func(code, message string, until time.Time) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		answer := map[string]any{"code": code, "error": message}
		if !until.IsZero() {
			answer["suspended_until"] = until.UnixMilli()
		}
		_ = json.NewEncoder(w).Encode(answer)
	}
	network, err := networkOf(r, p.proxies)
	if err != nil {
		p.log.Warn("a question from nobody knows where", "error", err.Error())
	}
	var ask struct {
		Request chain.Hash `json:"request"`
		// Salt is what the hash of the input begins with, if it was salted.
		Salt  string `json:"salt"`
		Input string `json:"input"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&ask); err != nil {
		refuse(http.StatusBadRequest, err)
		return
	}
	p.mu.Lock()
	item, known := p.work[ask.Request]
	p.mu.Unlock()
	digest, err := chain.InputHash(ask.Salt, ask.Input)
	if err != nil {
		refuse(http.StatusBadRequest, err)
		return
	}
	if !known {
		var found jobAnswer
		if err := p.get("/job?id="+ask.Request.String(), &found); err != nil {
			refuse(http.StatusNotFound, err)
			return
		}
		if digest == found.Job.InputHash {
			// Answered before, and lost on the way or by this machine.
			item, known = p.takeUp(ask.Request)
		}
		switch {
		case known:
		case found.Job.Status != chain.JobAssigned || found.Job.Provider != p.id:
			refuse(http.StatusConflict, fmt.Errorf("request %s is %s and not with %s", ask.Request, found.Job.Status, p.id))
			return
		case digest != found.Job.InputHash:
			refuse(http.StatusBadRequest, errors.New("the input is not the one the request was signed for"))
			return
		case found.Job.InputBytes != 0 && found.Job.InputBytes != uint64(len(ask.Input)):
			refuse(http.StatusBadRequest, fmt.Errorf("the input has %d bytes and the request was signed for %d", len(ask.Input), found.Job.InputBytes))
			return
		}
		p.mu.Lock()
		if item, known = p.work[ask.Request]; !known {
			item = &piece{done: make(chan struct{}), input: digest, network: network}
			p.work[ask.Request] = item
			if until := p.conduct.until(network); until.IsZero() {
				go p.answer(ask.Request, found, ask.Input, item)
			} else {
				// Handed on at once, so that nobody waits behind it.
				item.err = networkSuspended{until}
				close(item.done)
				p.send(&chain.DeclineService{Request: ask.Request})
				p.forgetLater(ask.Request)
			}
		}
		p.mu.Unlock()
	}
	if item.input != digest && !item.input.IsZero() {
		refuse(http.StatusBadRequest, errors.New("the input is not the one the request was signed for"))
		return
	}
	select {
	case <-item.done:
	case <-r.Context().Done():
		return
	}
	var suspended networkSuspended
	switch {
	case errors.As(item.err, &suspended):
		refuseFor("network_suspended", item.err.Error(), suspended.until)
		return
	case errors.Is(item.err, errContent):
		refuseFor("content_policy_violation", item.err.Error(), p.conduct.until(network))
		return
	case item.err != nil:
		refuse(http.StatusBadGateway, item.err)
		return
	}
	handOver(w, item.kind, item.result, item.receipt)
}

// answer has the upstream do the work, and claims it.
func (p *providerDaemon) answer(id chain.Hash, found jobAnswer, input string, item *piece) {
	defer close(item.done)
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(found.RemainingMillis)*time.Millisecond)
	defer cancel()
	item.result, item.kind, item.err = p.upstream(ctx, found.Job, input)
	switch {
	case errors.Is(item.err, errContent):
		p.log.Warn("content review refused a request", "request", id.Short(), "client", found.Job.Client, "network", item.network)
		if item.network != "" {
			if err := p.conduct.refuse(item.network); err != nil {
				p.log.Error("a refusal was not written down", "error", err.Error())
			}
		}
		p.send(&chain.DeclineService{Request: id, Blocked: true})
	case item.err != nil:
		p.log.Warn("the upstream failed; handing the request on", "request", id.Short(), "error", item.err.Error())
		p.send(&chain.DeclineService{Request: id})
	default:
		used := usageOf(found.Job.Service, input, item.result)
		if used == nil {
			p.log.Warn("no words were found in this answer to count", "request", id.Short())
		} else {
			p.log.Info("answered", "request", id.String(), "model", found.Job.Model, "input_tokens", used.InputTokens, "output_tokens", used.OutputTokens)
		}
		if receipt, err := p.sign(id, item.result, used); err != nil {
			p.log.Error("an answer goes out without a receipt", "request", id.Short(), "error", err.Error())
		} else if item.receipt = receipt; used != nil {
			if err := p.answers.put(id, keptAnswer{Input: item.input, Kind: item.kind, Result: item.result, Receipt: receipt}); err != nil {
				p.log.Error("an answer was not written down", "request", id.Short(), "error", err.Error())
			}
		}
		p.send(&chain.CompleteService{Request: id, ResultHash: chain.HashBytes(item.result), Usage: used})
	}
	p.forgetLater(id)
}

// forgetLater keeps an answer for a while, for a client that lost it on the way.
func (p *providerDaemon) forgetLater(id chain.Hash) {
	time.AfterFunc(10*time.Minute, func() {
		p.mu.Lock()
		delete(p.work, id)
		p.mu.Unlock()
	})
}

// usageOf counts the tokens of a chat request: those of the text its client
// signed and of the text it gets, which is all that both sides see. What an
// upstream says it used is left alone: it counts prompts of its own and what its
// model thought, and nobody else could check it. Nil is an answer without the
// text of a chat completion, which includes the other services.
func usageOf(service, input string, result []byte) *chain.TokenUsage {
	if service != chain.ServiceChat {
		return nil
	}
	used, found := chain.CountTokens(input, result)
	if !found {
		return nil
	}
	return &used
}

// runCountTokens prints how many tokens a file has, or what is piped in, so
// that anybody can check a provider's count.
func runCountTokens(args []string) error {
	var raw []byte
	var err error
	switch len(args) {
	case 0:
		raw, err = io.ReadAll(os.Stdin)
	case 1:
		raw, err = os.ReadFile(args[0])
	default:
		return errors.New("usage: count-tokens [file]")
	}
	if err != nil {
		return err
	}
	fmt.Println(tokencount.Count(string(raw)))
	return nil
}

func (p *providerDaemon) upstream(ctx context.Context, job chain.Job, input string) ([]byte, string, error) {
	address, offered := p.upstreams[job.Service]
	if !offered {
		return nil, "", fmt.Errorf("no upstream answers %s", job.Service)
	}
	model := job.Model
	if model == "" {
		model = p.model
	}
	body := map[string]any{"model": model, "prompt": input}
	if job.Service == chain.ServiceChat {
		body = map[string]any{"model": model, "messages": []map[string]string{{"role": "user", "content": input}}}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, "", err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(raw))
	if err != nil {
		return nil, "", err
	}
	request.Header.Set("Content-Type", "application/json")
	if p.secret != "" {
		request.Header.Set("Authorization", "Bearer "+p.secret)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, "", err
	}
	defer response.Body.Close()
	result, err := io.ReadAll(io.LimitReader(response.Body, 256<<20))
	if err != nil {
		return nil, "", err
	}
	if response.StatusCode/100 != 2 {
		if refusedContent(result) {
			return nil, "", errContent
		}
		return nil, "", fmt.Errorf("the upstream answered %s", response.Status)
	}
	return result, response.Header.Get("Content-Type"), nil
}

// declineSilent hands on the requests whose client has not sent its input, so
// that whoever is next in line is served and this provider does not miss a
// deadline it could do nothing about.
func (p *providerDaemon) declineSilent() {
	var open struct {
		Jobs  []chain.Job `json:"jobs"`
		Clock int64       `json:"clock"`
	}
	var market struct {
		Rules chain.ServiceRules `json:"rules"`
	}
	if p.get("/jobs?provider="+url.QueryEscape(p.id), &open) != nil || len(open.Jobs) == 0 || p.get("/market", &market) != nil {
		return
	}
	allowed := map[string]int64{}
	for _, term := range market.Rules.Services {
		allowed[term.ID] = term.DeadlineMillis
	}
	// Timed here from when it was first seen: the chain's clock moves with its
	// blocks, which may be a minute apart. It has the last word all the same,
	// for a request from before this process started.
	silent := map[chain.Hash]time.Time{}
	for _, job := range open.Jobs {
		seen, before := p.silent[job.ID]
		if !before {
			seen = time.Now()
		}
		silent[job.ID] = seen
		half := allowed[job.Service] / 2
		if limit := time.Duration(half) * time.Millisecond; time.Since(seen) < min(limit, inputWait) && job.Deadline-open.Clock > half {
			continue
		}
		p.mu.Lock()
		_, busy := p.work[job.ID]
		if !busy {
			// Remembered, so it is declined once and its input, should it
			// come now, is turned away.
			item := &piece{done: make(chan struct{}), err: errors.New("the input came too late; the request was handed on")}
			close(item.done)
			p.work[job.ID] = item
		}
		p.mu.Unlock()
		if !busy {
			p.log.Info("no input came; handing the request on", "request", job.ID.Short())
			p.send(&chain.DeclineService{Request: job.ID})
		}
	}
	p.silent = silent
}

// ---- Sending, in order.

func (p *providerDaemon) send(body chain.TxBody) { p.sends <- body }

// maxTogether is how many transactions are put to the chain at once. They go
// into the same block or the next, so a provider's pace is set by its work and
// not by how fast it can claim it.
const maxTogether = 64

// errChainAway is every node being out of reach, or up and making no blocks.
var errChainAway = errors.New("the chain is away")

// sendAll signs and submits what the daemon has to say, in order, and sees
// each one onto the chain. What the chain refuses is let go after a few tries.
// While the chain is away everything is kept: work in hand is still owed when
// it comes back.
func (p *providerDaemon) sendAll() {
	for body := range p.sends {
		batch := []chain.TxBody{body}
		for more := true; more && len(batch) < maxTogether; {
			select {
			case next, ok := <-p.sends:
				if more = ok; ok && !(isBeat(next) && isBeat(batch[len(batch)-1])) {
					batch = append(batch, next)
				}
			default:
				more = false
			}
		}
		for tries := 0; len(batch) > 0 && tries < 10; {
			left, err := p.submit(batch)
			batch = left
			if err == nil {
				continue
			}
			if !errors.Is(err, errChainAway) || p.stopping.Load() {
				tries++
			}
			p.log.Warn("sending", "waiting", len(batch), "tries", tries, "error", err.Error())
			time.Sleep(p.pause)
		}
		for _, lost := range batch {
			p.log.Error("gave up sending", "kind", lost.Kind())
		}
	}
}

func isBeat(body chain.TxBody) bool {
	_, beat := body.(*chain.ProviderHeartbeat)
	return beat
}

// submit sends a run of transactions and waits for them to be in a block. It
// returns those that are not.
func (p *providerDaemon) submit(batch []chain.TxBody) ([]chain.TxBody, error) {
	var last error
	refused := false
	for _, node := range p.nodes {
		nonce, err := nextNonce(node, p.signer)
		if err != nil {
			last = err
			continue
		}
		var left, unsent []chain.TxBody
		sent := map[chain.Hash]chain.TxBody{}
		var order []chain.Hash
		for index, body := range batch {
			tx, err := chain.NewTx(p.chainID, p.signer, nonce, body, chain.SignWithEd25519(p.key))
			if err != nil {
				return batch, err
			}
			var accepted struct {
				Hash chain.Hash `json:"hash"`
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err = httpJSON(ctx, http.MethodPost, node+"/tx", tx, &accepted)
			cancel()
			var unreachable *url.Error
			if errors.As(err, &unreachable) {
				last = err
				unsent = batch[index:]
				break
			}
			if err != nil {
				refused = true
				// Turned away for what it says: a completion of a request that
				// has gone to someone else, say. Sending it again changes
				// nothing, so it is dropped unless nothing got through at all.
				last = fmt.Errorf("%s: %w", body.Kind(), err)
				if len(order) == 0 && len(batch) > 1 || len(batch) == 1 {
					left = append(left, body)
				} else {
					p.log.Warn("turned away", "kind", body.Kind(), "error", err.Error())
				}
				continue
			}
			sent[accepted.Hash] = body
			order = append(order, accepted.Hash)
			nonce++
		}
		for waited := time.Duration(0); len(sent) > 0 && waited < 30*time.Second; waited += 250 * time.Millisecond {
			for _, hash := range order {
				body, waiting := sent[hash]
				if !waiting {
					continue
				}
				var result chain.TxResult
				if getJSON(node+"/result?hash="+hash.String(), &result) != nil {
					break
				}
				delete(sent, hash)
				p.log.Info("on chain", "kind", body.Kind(), "height", result.Height, "ok", result.OK, "tx", hash.Short())
			}
			if len(sent) > 0 {
				time.Sleep(250 * time.Millisecond)
			}
		}
		for _, hash := range order {
			if body, waiting := sent[hash]; waiting {
				left = append(left, body)
				last = fmt.Errorf("%s was not in a block after 30 seconds", hash.Short())
			}
		}
		if batch = append(left, unsent...); len(batch) == 0 {
			return nil, nil
		}
	}
	if !refused {
		last = fmt.Errorf("%w: %w", errChainAway, last)
	}
	return batch, last
}

func (p *providerDaemon) get(path string, into any) error {
	var last error
	for _, node := range p.nodes {
		if last = getJSON(node+path, into); last == nil {
			return nil
		}
	}
	return last
}

// runProfileHash prints what a provider registers on the asset layer for a
// profile.
func runProfileHash(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: profile-hash <profile.json>")
	}
	raw, err := os.ReadFile(args[0])
	if err != nil {
		return err
	}
	profile, err := readProfile(raw)
	if err != nil {
		return err
	}
	digest, err := chain.ProfileHash(profile)
	if err != nil {
		return err
	}
	fmt.Println(digest)
	return nil
}
