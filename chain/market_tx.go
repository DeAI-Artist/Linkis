package chain

import (
	"errors"
	"fmt"
	"strings"
)

const (
	// KindPublishProfile puts a provider's metadata on the chain.
	KindPublishProfile TxKind = "PUBLISH_PROFILE"
	// KindProviderHeartbeat says a provider is up and able to serve.
	KindProviderHeartbeat TxKind = "PROVIDER_HEARTBEAT"
	// KindSignOff says a provider is going offline on purpose.
	KindSignOff TxKind = "SIGN_OFF"
	// KindRequestService asks for a piece of work.
	KindRequestService TxKind = "REQUEST_SERVICE"
	// KindCompleteService claims a piece of work as done.
	KindCompleteService TxKind = "COMPLETE_SERVICE"
	// KindDeclineService hands a piece of work back undone.
	KindDeclineService TxKind = "DECLINE_SERVICE"
	// KindReviewService rates a completed piece of work.
	KindReviewService TxKind = "REVIEW_SERVICE"
	// KindVoteRules is a seat's vote for a set of market rules.
	KindVoteRules TxKind = "VOTE_RULES"
)

// ProviderProfile is what a provider says about itself. The asset layer holds
// only its hash (see ProfileHash); the chain takes the text from whoever can
// produce the one that matches.
type ProviderProfile struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Website     string `json:"website"`
	Region      string `json:"region"`
	// Endpoint is where an assigned request's input is sent.
	Endpoint string   `json:"endpoint"`
	Models   []string `json:"models"`
	// Capacity is how many requests it takes at once.
	Capacity uint64 `json:"capacity"`
}

func (p ProviderProfile) Validate() error {
	if err := shortText("provider name", p.Name, 64); err != nil {
		return err
	}
	if p.Name == "" {
		return errors.New("a provider needs a name")
	}
	if err := shortText("provider description", p.Description, 512); err != nil {
		return err
	}
	if err := shortText("provider website", p.Website, 256); err != nil {
		return err
	}
	if err := shortText("provider region", p.Region, 64); err != nil {
		return err
	}
	if !strings.HasPrefix(p.Endpoint, "https://") && !strings.HasPrefix(p.Endpoint, "http://") {
		return errors.New("a provider's endpoint must be an http or https address")
	}
	if err := shortText("provider endpoint", p.Endpoint, 256); err != nil {
		return err
	}
	if err := nameList("provider models", p.Models, 64); err != nil {
		return err
	}
	if p.Capacity == 0 || p.Capacity > maxCapacity {
		return fmt.Errorf("a provider's capacity must be between 1 and %d", maxCapacity)
	}
	return nil
}

// ProfileHash is the metadata hash a provider registers on the asset layer:
// keccak256 of the profile's canonical JSON.
func ProfileHash(profile ProviderProfile) (Hash, error) { return keccakOf(profile) }

// PublishProfile installs a provider's profile.
type PublishProfile struct {
	Provider string          `json:"provider"`
	Profile  ProviderProfile `json:"profile"`
}

func (PublishProfile) Kind() TxKind { return KindPublishProfile }
func (p PublishProfile) Validate() error {
	if err := identifier("provider", p.Provider); err != nil {
		return err
	}
	return p.Profile.Validate()
}

// ProviderHeartbeat is signed by the provider's service key.
type ProviderHeartbeat struct {
	Provider string `json:"provider"`
}

func (ProviderHeartbeat) Kind() TxKind      { return KindProviderHeartbeat }
func (p ProviderHeartbeat) Validate() error { return identifier("provider", p.Provider) }

// SignOff is signed by the provider's service key.
type SignOff struct {
	Provider string `json:"provider"`
}

func (SignOff) Kind() TxKind      { return KindSignOff }
func (s SignOff) Validate() error { return identifier("provider", s.Provider) }

// RequestService is signed by the client's wallet. The request is known by
// this transaction's hash. Its input stays off the chain: the client sends it
// to the provider it is assigned, which checks it against InputHash.
type RequestService struct {
	Service   string `json:"service"`
	InputHash Hash   `json:"input_hash"`
	// Model narrows the providers to those whose profile lists it. Empty
	// means any.
	Model string `json:"model"`
	// InputBytes is the length of the input, which has no more tokens than
	// that. A provider checks it against the input as it does the hash, and is
	// not paid for more; see market_tokens.go. Zero is not saying.
	InputBytes uint64 `json:"input_bytes,omitempty"`
}

func (RequestService) Kind() TxKind { return KindRequestService }
func (r RequestService) Validate() error {
	if err := identifier("service", r.Service); err != nil {
		return err
	}
	if r.InputHash.IsZero() {
		return errors.New("a request needs the hash of its input")
	}
	if r.InputBytes > maxInputBytes {
		return fmt.Errorf("an input has at most %d bytes", maxInputBytes)
	}
	if r.Model != "" {
		return identifier("model", r.Model)
	}
	return nil
}

// maxInputBytes bounds what a client says of its input.
const maxInputBytes = uint64(1 << 30)

// CompleteService is signed by the service key of the provider the request is
// assigned to.
type CompleteService struct {
	Request    Hash `json:"request"`
	ResultHash Hash `json:"result_hash"`
	// Usage is the tokens of the input and the result; see market_tokens.go.
	Usage *TokenUsage `json:"usage,omitempty"`
}

func (CompleteService) Kind() TxKind { return KindCompleteService }
func (c CompleteService) Validate() error {
	if c.Request.IsZero() || c.ResultHash.IsZero() {
		return errors.New("a completion needs the request and the hash of the result")
	}
	if c.Usage != nil {
		return c.Usage.validate()
	}
	return nil
}

// DeclineService hands a request on to the next provider, signed by the service
// key of the one that has it. It is how a provider says that the client never
// sent the input, or that it cannot do this one. It earns nothing and costs
// nothing: like signing off, it is what the network wants to be told, and
// without it a client that asks and then says nothing would leave the provider
// to answer for the missed deadline.
type DeclineService struct {
	Request Hash `json:"request"`
	// Blocked says that content review refused the input. The request goes to
	// nobody else and counts against its client; see market_conduct.go.
	Blocked bool `json:"blocked,omitempty"`
}

func (DeclineService) Kind() TxKind { return KindDeclineService }
func (d DeclineService) Validate() error {
	if d.Request.IsZero() {
		return errors.New("declining needs the request that is declined")
	}
	return nil
}

// ReviewService is signed by the client that asked for the work.
type ReviewService struct {
	Request Hash `json:"request"`
	// Score is from 1 to 5.
	Score uint64 `json:"score"`
}

func (ReviewService) Kind() TxKind { return KindReviewService }
func (r ReviewService) Validate() error {
	if r.Request.IsZero() {
		return errors.New("a review needs the request it is about")
	}
	if r.Score < 1 || r.Score > 5 {
		return errors.New("a review scores from 1 to 5")
	}
	return nil
}

// VoteRules is one seat's vote. Rules take effect in the block in which seats
// holding a quorum of the voting power have voted for the very same ones.
type VoteRules struct {
	Rules ServiceRules `json:"rules"`
}

func (VoteRules) Kind() TxKind      { return KindVoteRules }
func (VoteRules) Roles() []Role     { return []Role{RoleCoordinator} }
func (v VoteRules) Validate() error { return v.Rules.Validate() }

// retiredByMarket are the kinds the market replaces. They let one coordinator
// name providers, report their work and settle what they are paid; with the
// market open that follows from what providers and clients themselves signed.
// They still decode and apply below the height it opened at, so the chain's
// history replays.
var retiredByMarket = map[TxKind]bool{
	KindSetService: true, KindSetProvider: true, KindSetWorker: true, KindHeartbeat: true,
	KindOpenSession: true, KindCloseSession: true, KindSubmitRequest: true,
	KindReserveExecution: true, KindResolveExecution: true, KindCancelRequest: true,
	KindSubmitRating: true, KindCommitCloseout: true, KindSettleRewards: true,
	KindRequestRootPublication: true,
}
