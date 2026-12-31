package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/P-HOW/linkis/chain"
)

// What a provider hands over it signs for, and keeps for as long as its client
// may challenge it.
//
// An answer is on the disk before anybody is given it and before the chain is
// told of it. A provider that loses power in between therefore says the same
// afterwards, instead of asking its upstream again and ending up with two
// receipts for two answers, which is what a lie looks like.

// receiptHeader carries the signed receipt of an answer, as JSON in base64.
const receiptHeader = "X-Linkis-Receipt"

// answersKeptFor is a day, the longest a client has, and an hour to spare.
const answersKeptFor = 25 * time.Hour

// keptAnswer is one answer as it is on the disk.
type keptAnswer struct {
	// Input is the hash of the question, which whoever asks for it has to know.
	Input   chain.Hash           `json:"input"`
	Kind    string               `json:"kind"`
	Result  []byte               `json:"result"`
	Receipt chain.ServiceReceipt `json:"receipt"`
}

type answerShelf struct{ dir string }

func openAnswerShelf(dir string) (*answerShelf, error) {
	if dir == "" {
		return nil, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	shelf := &answerShelf{dir}
	shelf.clear(time.Now())
	return shelf, nil
}

func (s *answerShelf) path(id chain.Hash) string {
	return filepath.Join(s.dir, strings.TrimPrefix(id.String(), "0x")+".json")
}

// put writes an answer down so that it survives the power going.
func (s *answerShelf) put(id chain.Hash, answer keptAnswer) error {
	if s == nil {
		return nil
	}
	raw, err := json.Marshal(answer)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(s.dir, "new-*")
	if err != nil {
		return err
	}
	_, err = file.Write(raw)
	if err == nil {
		err = file.Sync()
	}
	if closed := file.Close(); err == nil {
		err = closed
	}
	if err == nil {
		err = os.Rename(file.Name(), s.path(id))
	}
	if err != nil {
		_ = os.Remove(file.Name())
	}
	return err
}

func (s *answerShelf) get(id chain.Hash) (keptAnswer, bool) {
	var answer keptAnswer
	if s == nil {
		return answer, false
	}
	raw, err := os.ReadFile(s.path(id))
	if err != nil || json.Unmarshal(raw, &answer) != nil || answer.Receipt.Request != id ||
		chain.HashBytes(answer.Result) != answer.Receipt.ResultHash {
		return keptAnswer{}, false
	}
	return answer, true
}

// clear removes what nobody can ask for any more.
func (s *answerShelf) clear(now time.Time) {
	if s == nil {
		return
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		info, err := entry.Info()
		ours := strings.HasSuffix(entry.Name(), ".json") || strings.HasPrefix(entry.Name(), "new-")
		if err == nil && ours && info.Mode().IsRegular() && now.Sub(info.ModTime()) > answersKeptFor {
			_ = os.Remove(filepath.Join(s.dir, entry.Name()))
		}
	}
}

// sign makes the receipt for an answer.
func (p *providerDaemon) sign(id chain.Hash, result []byte, used *chain.TokenUsage) (chain.ServiceReceipt, error) {
	receipt := chain.ServiceReceipt{Request: id, ResultHash: chain.HashBytes(result), Usage: used}
	message, err := receipt.SignBytes(p.chainID)
	if err != nil {
		return receipt, err
	}
	receipt.Signature = ed25519.Sign(p.key, message)
	return receipt, nil
}

// handOver gives a client its answer and the receipt for it.
func handOver(w http.ResponseWriter, kind string, result []byte, receipt chain.ServiceReceipt) {
	if len(receipt.Signature) != 0 {
		if raw, err := json.Marshal(receipt); err == nil {
			w.Header().Set(receiptHeader, base64.StdEncoding.EncodeToString(raw))
		}
	}
	w.Header().Set("Content-Type", kind)
	_, _ = w.Write(result)
}

// resume claims what was answered before a stop that left no time to claim it.
func (p *providerDaemon) resume() {
	if p.answers == nil {
		return
	}
	var open struct {
		Jobs []chain.Job `json:"jobs"`
	}
	if p.get("/jobs?provider="+url.QueryEscape(p.id), &open) != nil {
		return
	}
	for _, job := range open.Jobs {
		p.mu.Lock()
		_, busy := p.work[job.ID]
		p.mu.Unlock()
		if busy {
			continue
		}
		if _, kept := p.takeUp(job.ID); kept {
			p.log.Info("claiming an answer from before this start", "request", job.ID.Short())
		}
	}
}

// takeUp puts an answer from the disk back among the work done here, and claims
// it in case that had not been done.
func (p *providerDaemon) takeUp(id chain.Hash) (*piece, bool) {
	answer, kept := p.answers.get(id)
	if !kept {
		return nil, false
	}
	p.mu.Lock()
	item, known := p.work[id]
	if !known {
		item = &piece{done: make(chan struct{}), input: answer.Input, result: answer.Result, kind: answer.Kind, receipt: answer.Receipt}
		close(item.done)
		p.work[id] = item
	}
	p.mu.Unlock()
	if known {
		return item, true
	}
	p.forgetLater(id)
	var found jobAnswer
	if p.get("/job?id="+id.String(), &found) == nil && found.Job.Status == chain.JobAssigned && found.Job.Provider == p.id {
		p.send(&chain.CompleteService{Request: id, ResultHash: answer.Receipt.ResultHash, Usage: answer.Receipt.Usage})
	}
	return item, true
}

// showMissing hands the seats every answer a client says it never got. The
// provider has a day to; not doing it costs it the pay and a strike.
func (p *providerDaemon) showMissing() {
	var open struct {
		Challenges []chain.Challenge `json:"challenges"`
	}
	if p.get("/challenges?open=1&provider="+url.QueryEscape(p.id), &open) != nil {
		return
	}
	for _, challenge := range open.Challenges {
		if challenge.Ground != chain.GroundDelivery {
			p.log.Warn("a client disputes a count of tokens; the seats are counting", "request", challenge.Request.Short())
			continue
		}
		answer, kept := p.answers.get(challenge.Request)
		if !kept {
			p.log.Error("a client says it never got an answer, and it is not here to show", "request", challenge.Request.Short())
			continue
		}
		if err := p.showSeats(chain.ServiceTexts{Request: challenge.Request, Result: answer.Result}); err != nil {
			p.log.Warn("showing an answer that never arrived", "request", challenge.Request.Short(), "error", err.Error())
			continue
		}
		p.log.Info("showed the seats an answer that never arrived", "request", challenge.Request.Short())
	}
}

// showSeats seals texts to every seat and has a node pass them on. One seat that
// takes them is enough: the seats pass them to each other.
func (p *providerDaemon) showSeats(texts chain.ServiceTexts) error {
	last := errors.New("no node to speak to")
	for _, node := range p.nodes {
		var held struct {
			Keys []chain.TextKey `json:"keys"`
		}
		if last = getJSON(node+"/challenge/keys", &held); last != nil {
			continue
		}
		taken := 0
		last = errors.New("no seat could be reached")
		for _, key := range held.Keys {
			sealed, err := chain.SealTexts(p.chainID, key, texts)
			if err == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				err = httpJSON(ctx, http.MethodPost, node+"/challenge/sealed", sealed, nil)
				cancel()
			}
			if err != nil {
				last = err
				continue
			}
			taken++
		}
		if taken > 0 {
			return nil
		}
	}
	return last
}
