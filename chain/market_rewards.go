package chain

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"sort"
	"strings"

	"github.com/P-HOW/linkis/internal/attestation"
	"github.com/P-HOW/linkis/internal/canonicaljson"
	"github.com/P-HOW/linkis/internal/evmtx"
	"github.com/P-HOW/linkis/internal/l1store"
	"github.com/P-HOW/linkis/internal/merkle"
)

// What everyone is owed.
//
// This chain counts work and the asset layer prices it. Each completed request
// adds to its provider's tally for the epoch, and to every seat's by its share
// of the voting power. When the epoch ends the tallies become leaves of a
// Merkle tree whose root the seats sign, and a seat hands root and leaves to
// RewardRootManager, which prices them through whatever reward function is
// installed there and writes each reward into its owner's account, all in one
// transaction. Nobody claims anything: an account lets go of a part of what it
// holds every day, and its owner withdraws what is out. Changing how rewards
// are calculated is an upgrade on the asset layer alone: the facts published
// here stay the same.
//
// What there is to share is decided by time: the asset layer gives an epoch
// everything its schedule released from the epoch's start to its end. Epochs
// join up, and one without work is not closed, so nothing released is skipped
// and whoever works first after a quiet spell earns for all of it.

const (
	tallyPrefix     = "tally/"
	workTallyPrefix = tallyPrefix + "work/"
	seatTallyPrefix = tallyPrefix + "seat/"
	epochPrefix     = "epochs/"
	claimPrefix     = "claims/"

	// ClaimProvider and ClaimCoordinator are ServiceWeightReward's kinds.
	ClaimProvider    = uint64(1)
	ClaimCoordinator = uint64(2)
)

// shareUnit is ServiceWeightReward.SHARE_UNIT: a seat's part of a credit is a
// fraction, counted in this unit.
var shareUnit = new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)

// providerTally is one registration's completed work in the open epoch.
type providerTally struct {
	Provider  string            `json:"provider"`
	Recipient string            `json:"recipient"`
	Credits   map[string]uint64 `json:"credits"`
	// Full is what the same work would have earned without strikes.
	Full map[string]uint64 `json:"full,omitempty"`
}

// seatTally is one stake account's part of the open epoch's work.
type seatTally struct {
	Shares map[string]string `json:"shares"`
}

// EpochRecord is a finished reward epoch.
type EpochRecord struct {
	Epoch uint64 `json:"epoch"`
	// Start and End are unix milliseconds: the time whose rewards it shares.
	Start int64 `json:"start"`
	End   int64 `json:"end"`
	// Credits is all the work of the epoch, by service. A clean provider earns
	// fullTrust credits for each completed request.
	Credits map[string]uint64 `json:"credits"`
	// Full is what the same work would have earned without strikes. Rewards
	// are divided over it, and the difference goes to the next epoch.
	Full   map[string]uint64 `json:"full,omitempty"`
	Root   Hash              `json:"root"`
	Claims int               `json:"claims"`
}

// RewardClaim is one recipient's leaf in an epoch.
type RewardClaim struct {
	Kind      uint64 `json:"kind"`
	Recipient string `json:"recipient"`
	// Provider names whose work it is, for a provider's claim.
	Provider string `json:"provider,omitempty"`
	// Facts is what the reward function is given, ABI-encoded, in hex.
	Facts string `json:"facts"`
}

func epochKey(epoch uint64) string { return fmt.Sprintf("%s%020d", epochPrefix, epoch) }
func claimsOf(epoch uint64) string { return fmt.Sprintf("%s%020d/", claimPrefix, epoch) }

// credit counts one completed request. It is worth what is left of the
// provider's trust, so a provider with strikes earns less for the same work,
// and it counts as cost/each requests of its service; see ModelTerm and
// TokenTerms. It returns what was earned.
func (m *market) credit(operator *Operator, service string, cost, each uint64) (uint64, error) {
	earned := operator.trust(m.rules) * cost / each
	if earned == 0 {
		return 0, nil
	}
	tally, err := m.tallyOf(operator.ID, operator.Registration)
	if err != nil {
		return 0, err
	}
	tally.Provider, tally.Recipient = operator.ID, operator.RewardAddress
	tally.Credits[service] += earned
	if m.rollsOver() {
		if tally.Full == nil {
			tally.Full = map[string]uint64{}
		}
		tally.Full[service] += fullTrust * cost / each
	}
	m.credits[service] += earned
	return earned, nil
}

func workTallyKey(provider string, registration uint64) string {
	return fmt.Sprintf("%s%s/%020d", workTallyPrefix, provider, registration)
}

// tallyOf is one registration's work in the open epoch, written back when the
// block closes.
func (m *market) tallyOf(provider string, registration uint64) (*providerTally, error) {
	key := workTallyKey(provider, registration)
	if tally, loaded := m.tallies[key]; loaded {
		return tally, nil
	}
	record, _, err := getRecord[providerTally](m.state, key)
	if err != nil {
		return nil, err
	}
	if record.Credits == nil {
		record.Credits = map[string]uint64{}
	}
	m.tallies[key] = &record
	return &record, nil
}

// shareWithSeats divides this block's work between the seats by voting power,
// which is their stake. The coordinators' two percent is paid on it.
func (m *market) shareWithSeats() error {
	if len(m.credits) == 0 || m.seats == nil || m.seats.Total() == 0 {
		return nil
	}
	services := sortedKeys(m.credits)
	total := new(big.Int).SetUint64(m.seats.Total())
	// Two seats may draw on one stake account, so shares are summed by account.
	power := map[string]uint64{}
	for _, seat := range m.seats.Seats() {
		power[seat.L2Address] += seat.Power
	}
	for _, address := range sortedKeys(power) {
		if power[address] == 0 {
			continue
		}
		key := seatTallyPrefix + address
		tally, _, err := getRecord[seatTally](m.state, key)
		if err != nil {
			return err
		}
		if tally.Shares == nil {
			tally.Shares = map[string]string{}
		}
		for _, service := range services {
			share := new(big.Int).SetUint64(m.credits[service])
			share.Mul(share, shareUnit).Mul(share, new(big.Int).SetUint64(power[address])).Quo(share, total)
			held, err := decimalOrZero(tally.Shares[service])
			if err != nil {
				return fmt.Errorf("decoding %s: %w", key, err)
			}
			tally.Shares[service] = held.Add(held, share).String()
		}
		if err := putRecord(m.state, key, tally); err != nil {
			return err
		}
	}
	return nil
}

func decimalOrZero(value string) (*big.Int, error) {
	if value == "" {
		return new(big.Int), nil
	}
	return decimalAmount("share", value)
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// turnEpoch ends the open epoch once its time has passed, publishing what was
// earned in it, and opens the next. It runs before anything else in the block,
// so work belongs to the epoch it was completed in. An epoch in which nothing
// was completed is not published: it stays open, start and number, until the
// next boundary after somebody has worked.
func (m *market) turnEpoch() error {
	if m.now < m.clock.EpochEnd || m.clock.ResumedAt != 0 {
		return nil
	}
	published, err := m.publishEpoch()
	if err != nil {
		return fmt.Errorf("closing reward epoch %d: %w", m.clock.Epoch, err)
	}
	if published {
		m.clock.Epoch++
	}
	boundary := m.now - m.now%m.rules.EpochMillis
	switch {
	case !m.rollsOver():
		m.clock.EpochStart = boundary
	case published:
		m.clock.EpochStart = m.clock.EpochEnd
	}
	m.clock.EpochEnd = boundary + m.rules.EpochMillis
	return nil
}

func (m *market) rollsOver() bool { return m.now >= m.schedule.RolloverFrom }

func (m *market) publishEpoch() (bool, error) {
	entries := m.state.store.WorkingEntries([]byte(tallyPrefix))
	if len(entries) == 0 {
		return false, nil
	}
	epoch := m.clock.Epoch
	contract, err := normalizeEVMAddress(m.schedule.RootManager)
	if err != nil {
		return false, err
	}
	credits, full := map[string]uint64{}, map[string]uint64{}
	var claims []RewardClaim
	for _, entry := range entries {
		key := string(entry.Key)
		switch {
		case strings.HasPrefix(key, workTallyPrefix):
			var tally providerTally
			if err := json.Unmarshal(entry.Value, &tally); err != nil {
				return false, fmt.Errorf("decoding %s: %w", key, err)
			}
			services := sortedKeys(tally.Credits)
			amounts := make([]*big.Int, len(services))
			for index, service := range services {
				credits[service] += tally.Credits[service]
				full[service] += tally.Full[service]
				amounts[index] = new(big.Int).SetUint64(tally.Credits[service])
			}
			name := bytes32Text(tally.Provider)
			claims = append(claims, RewardClaim{Kind: ClaimProvider, Recipient: tally.Recipient, Provider: tally.Provider,
				Facts: "0x" + hex.EncodeToString(encodeQuantities(name[:], services, amounts))})
		case strings.HasPrefix(key, seatTallyPrefix):
			var tally seatTally
			if err := json.Unmarshal(entry.Value, &tally); err != nil {
				return false, fmt.Errorf("decoding %s: %w", key, err)
			}
			services := sortedKeys(tally.Shares)
			amounts := make([]*big.Int, len(services))
			for index, service := range services {
				if amounts[index], err = decimalAmount("share", tally.Shares[service]); err != nil {
					return false, fmt.Errorf("decoding %s: %w", key, err)
				}
			}
			claims = append(claims, RewardClaim{Kind: ClaimCoordinator, Recipient: strings.TrimPrefix(key, seatTallyPrefix),
				Facts: "0x" + hex.EncodeToString(encodeQuantities(nil, services, amounts))})
		default:
			return false, fmt.Errorf("unknown tally %s", key)
		}
		if err := m.remove(key); err != nil {
			return false, err
		}
	}
	leaves := make([][]byte, len(claims))
	for index, claim := range claims {
		if leaves[index], err = m.schedule.leaf(epoch, claim); err != nil {
			return false, err
		}
		if err := putRecord(m.state, fmt.Sprintf("%s%08d", claimsOf(epoch), index), claim); err != nil {
			return false, err
		}
	}
	tree, err := merkle.New(leaves)
	if err != nil {
		return false, err
	}
	services := sortedKeys(credits)
	earned, whole := make([]*big.Int, len(services)), make([]*big.Int, len(services))
	for index, service := range services {
		// Work from before the rule started has no full figure.
		full[service] = max(full[service], credits[service])
		earned[index] = new(big.Int).SetUint64(credits[service])
		whole[index] = new(big.Int).SetUint64(full[service])
	}
	totals := encodeQuantities(nil, services, earned)
	record := EpochRecord{Epoch: epoch, Start: m.clock.EpochStart, End: m.clock.EpochEnd, Credits: credits, Claims: len(claims)}
	if m.rollsOver() {
		totals = encodeQuantities(nil, services, earned, whole)
		record.Full = full
	}
	copy(record.Root[:], tree.Root())
	if err := putRecord(m.state, epochKey(epoch), record); err != nil {
		return false, err
	}
	publication := RootPublication{
		Epoch: epoch, Root: record.Root, EpochID: epoch, Nonce: epoch,
		EpochStart: uint64(record.Start / 1000), EpochEnd: uint64(record.End / 1000),
		ProtocolVersion: "1", SourceNetworkID: m.schedule.SourceNetworkID,
		DestinationChainID: m.schedule.DestinationChainID, DestinationContract: contract,
		Expiry: m.now + publicationLifetimeMillis, SourceL1Height: m.at,
		Totals: "0x" + hex.EncodeToString(totals),
	}
	copy(publication.BatchID[:], Keccak256(totals))
	digest, err := attestation.RewardRootDigest(publication.Message())
	if err != nil {
		return false, fmt.Errorf("reward-root digest: %w", err)
	}
	copy(publication.MessageHash[:], digest)
	return true, putRecord(m.state, PublicationKey(epoch), publication)
}

// leaf is RewardRootManager.leaf for a claim.
func (s MarketSchedule) leaf(epoch uint64, claim RewardClaim) ([]byte, error) {
	contract, err := addressWordOf(s.RootManager)
	if err != nil {
		return nil, err
	}
	recipient, err := addressWordOf(claim.Recipient)
	if err != nil {
		return nil, err
	}
	facts, err := hex.DecodeString(strings.TrimPrefix(claim.Facts, "0x"))
	if err != nil {
		return nil, fmt.Errorf("claim facts: %w", err)
	}
	encoded := append([]byte{}, uintWord(s.SourceNetworkID)...)
	encoded = append(encoded, uintWord(s.DestinationChainID)...)
	encoded = append(encoded, contract...)
	encoded = append(encoded, uintWord(epoch)...)
	encoded = append(encoded, uintWord(claim.Kind)...)
	encoded = append(encoded, recipient...)
	encoded = append(encoded, uintWord(7*32)...)
	encoded = append(encoded, uintWord(uint64(len(facts)))...)
	encoded = append(encoded, facts...)
	encoded = append(encoded, make([]byte, (32-len(facts)%32)%32)...)
	return Keccak256(Keccak256(encoded)), nil
}

// epochClaims are an epoch's leaves in the order its root was built from.
func epochClaims(store *l1store.Store, epoch uint64) ([]RewardClaim, error) {
	stored, err := store.Entries([]byte(claimsOf(epoch)), 0)
	if err != nil {
		return nil, err
	}
	claims := make([]RewardClaim, len(stored))
	for index, entry := range stored {
		if err := json.Unmarshal(entry.Value, &claims[index]); err != nil {
			return nil, fmt.Errorf("decoding %s: %w", string(entry.Key), err)
		}
	}
	return claims, nil
}

// Call is the call to RewardRootManager that settles this epoch: it publishes
// the root and pays everybody under it. Anyone may send it. The claims are all
// of the epoch's; the contract refuses any that do not make the root.
func (p RootPublication) Call(claims []RewardClaim) ([]byte, error) {
	totals, err := hex.DecodeString(strings.TrimPrefix(p.Totals, "0x"))
	if err != nil {
		return nil, fmt.Errorf("totals of epoch %d: %w", p.Epoch, err)
	}
	leaves := make([]evmtx.EpochClaim, len(claims))
	for index, claim := range claims {
		facts, err := hex.DecodeString(strings.TrimPrefix(claim.Facts, "0x"))
		if err != nil {
			return nil, fmt.Errorf("facts of claim %d in epoch %d: %w", index, p.Epoch, err)
		}
		leaves[index] = evmtx.EpochClaim{Kind: uint8(claim.Kind), Recipient: claim.Recipient, Facts: facts}
	}
	return evmtx.PublishEpoch(p.Message(), signatureBytes(p.Signatures), totals, leaves)
}

// RewardAccount is an account of RewardAccounts, on the asset layer, where
// somebody's rewards are held and released.
type RewardAccount struct {
	Account      string `json:"account"`
	Kind         uint64 `json:"kind"`
	Provider     string `json:"provider,omitempty"`
	Registration uint64 `json:"registration,omitempty"`
}

// providerRewardAccount is ProviderRegistry.rewardAccountOf.
func providerRewardAccount(provider string, registration uint64) RewardAccount {
	name := bytes32Text(provider)
	return RewardAccount{Account: "0x" + hex.EncodeToString(Keccak256(append(name[:], uintWord(registration)...))),
		Kind: ClaimProvider, Provider: provider, Registration: registration}
}

// ---- ABI encoding, for the one shape the reward function takes.

func uintWord(value uint64) []byte {
	word := make([]byte, 32)
	binary.BigEndian.PutUint64(word[24:], value)
	return word
}

func addressWordOf(address string) ([]byte, error) {
	normalized, err := normalizeEVMAddress(address)
	if err != nil {
		return nil, err
	}
	raw, err := hex.DecodeString(normalized[2:])
	if err != nil {
		return nil, err
	}
	return append(make([]byte, 12), raw...), nil
}

// bytes32Text is a short string as Solidity's bytes32: left-aligned.
func bytes32Text(value string) [32]byte {
	var out [32]byte
	copy(out[:], value)
	return out
}

// encodeQuantities is abi.encode(bytes32[] services, uint256[] quantities...),
// with a leading bytes32 when one is given. Every list is as long as services.
func encodeQuantities(leading []byte, services []string, quantities ...[]*big.Int) []byte {
	list := 32 + uint64(len(services))*32
	head := uint64(len(leading)) + 32 + uint64(len(quantities))*32
	out := append([]byte{}, leading...)
	for index := range len(quantities) + 1 {
		out = append(out, uintWord(head+uint64(index)*list)...)
	}
	out = append(out, uintWord(uint64(len(services)))...)
	for _, service := range services {
		word := bytes32Text(service)
		out = append(out, word[:]...)
	}
	for _, amounts := range quantities {
		out = append(out, uintWord(uint64(len(amounts)))...)
		for _, amount := range amounts {
			out = append(out, amount.FillBytes(make([]byte, 32))...)
		}
	}
	return out
}

// keccakOf is keccak256 of a value's canonical JSON.
func keccakOf(value any) (Hash, error) {
	raw, err := canonicaljson.Marshal(value)
	if err != nil {
		return Hash{}, err
	}
	var out Hash
	copy(out[:], Keccak256(raw))
	return out, nil
}
