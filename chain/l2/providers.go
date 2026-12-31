package l2

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"strings"
)

// ProviderRecord is ProviderRegistry's account of one provider at one block.
type ProviderRecord struct {
	ID       string `json:"id"`
	Operator string `json:"operator"`
	// Registration numbers the registration; zero once the bond is withdrawn.
	Registration  uint64 `json:"registration"`
	Leaving       bool   `json:"leaving"`
	RewardAddress string `json:"reward_address"`
	// Bond is in wei, decimal.
	Bond       string `json:"bond"`
	ServiceKey string `json:"service_key"`
	// MetadataHash is hex, like every hash on the asset layer.
	MetadataHash string   `json:"metadata_hash"`
	Services     []string `json:"services"`
}

var selectorChangesSince = selector("changesSince(uint256,uint256)")

// ProviderChanges reads the present state of every provider the registry's
// changes after the first from name, at a block, at most limit changes at a
// time, and how many changes that makes in all. A registry from before it kept
// such a list has none.
func (r *Reader) ProviderChanges(ctx context.Context, registry string, from, limit, height uint64) (uint64, []ProviderRecord, error) {
	data := selectorChangesSince + fmt.Sprintf("%064x%064x", from, limit)
	raw, err := r.callContract(ctx, registry, data, height)
	if err != nil {
		if missingFunction(err) {
			return from, nil, nil
		}
		return 0, nil, err
	}
	upTo, records, err := decodeProviderChanges(raw)
	if err != nil {
		return 0, nil, fmt.Errorf("decoding changesSince(%d): %w", from, err)
	}
	return upTo, records, nil
}

// ProviderPlace is where a provider's registration last changed.
type ProviderPlace struct {
	ID        string
	Block     uint64
	BlockHash string
}

// registryTopics are the events the registry reports a change to a provider
// with. Taking a bond back is none: the provider had left before.
var registryTopics = func() []string {
	topics := make([]string, 0, 4)
	for _, signature := range []string{
		"ProviderRegistered(bytes32,address,uint64,address,uint256)",
		"ProviderUpdated(bytes32,address,bytes32,bytes32)",
		"BondAdded(bytes32,uint256,uint256)",
		"ProviderDeregistered(bytes32,uint256,uint64)",
	} {
		topics = append(topics, "0x"+hex.EncodeToString(keccak256([]byte(signature))))
	}
	return topics
}()

// ProvidersChanged lists the providers whose registration changed in a range
// of blocks, in order of name, each with the last block it changed in.
func (r *Reader) ProvidersChanged(ctx context.Context, registry string, from, to uint64) ([]ProviderPlace, error) {
	latest := map[string]ProviderPlace{}
	err := r.eachLog(ctx, registry, registryTopics, from, to, func(entry RawLog) error {
		contract, err := address(entry.Address)
		if err != nil {
			return err
		}
		if entry.Removed || contract != registry || len(entry.Topics) < 2 {
			return fmt.Errorf("not a change to a provider of %s", registry)
		}
		name, err := hexBytes(entry.Topics[1])
		if err != nil || len(name) != 32 {
			return fmt.Errorf("provider name %q", entry.Topics[1])
		}
		block, err := quantity(entry.BlockNumber)
		if err != nil {
			return err
		}
		hash, err := hash32(entry.BlockHash)
		if err != nil {
			return err
		}
		if id := shortString(name); block >= latest[id].Block {
			latest[id] = ProviderPlace{ID: id, Block: block, BlockHash: hash}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	places := make([]ProviderPlace, 0, len(latest))
	for _, place := range latest {
		places = append(places, place)
	}
	sort.Slice(places, func(i, j int) bool { return places[i].ID < places[j].ID })
	return places, nil
}

// Provider reads what the registry holds under a name at a block, or at the
// latest one for zero, and for a provider that is leaving, when its bond can
// be taken back (Unix seconds). A name nobody holds has registration zero.
func (r *Reader) Provider(ctx context.Context, registry, name string, height uint64) (ProviderRecord, uint64, error) {
	if len(name) > 32 {
		return ProviderRecord{}, 0, fmt.Errorf("provider name %q is longer than 32 bytes", name)
	}
	data := selector("providers(bytes32)") + hex.EncodeToString(append([]byte(name), make([]byte, 32-len(name))...))
	raw, err := r.callContract(ctx, registry, data, height)
	if err != nil {
		return ProviderRecord{}, 0, err
	}
	item, err := words(raw).from(0, 0)
	if err != nil {
		return ProviderRecord{}, 0, err
	}
	record, err := decodeRegistration(name, item, 0)
	if err != nil {
		return ProviderRecord{}, 0, fmt.Errorf("decoding provider %s: %w", name, err)
	}
	until, err := item.number(2 * 32)
	return record, until, err
}

// callContract is an eth_call returning whatever the contract returned.
func (r *Reader) callContract(ctx context.Context, to, data string, height uint64) ([]byte, error) {
	block := "latest"
	if height > 0 {
		block = "0x" + strconv.FormatUint(height, 16)
	}
	var encoded string
	if err := r.call(ctx, "eth_call", []any{map[string]any{"to": to, "data": data}, block}, &encoded); err != nil {
		return nil, err
	}
	raw, err := hexBytes(encoded)
	if err != nil {
		return nil, fmt.Errorf("call returned invalid hex: %w", err)
	}
	if len(raw) == 0 {
		return nil, errors.New("call returned 0 bytes")
	}
	return raw, nil
}

// RootPublished reports whether a RewardRootManager holds a root, at the
// latest block.
func (r *Reader) RootPublished(ctx context.Context, manager string, root [32]byte) (bool, error) {
	value, err := r.ethCallTo(ctx, manager, selector("roots(bytes32)")+hex.EncodeToString(root[:]), 0)
	if err != nil {
		return false, err
	}
	return value.Sign() != 0, nil
}

// EpochUsed reports whether a RewardRootManager has settled the reward epoch
// of a number, at the latest block.
func (r *Reader) EpochUsed(ctx context.Context, manager string, epoch uint64) (bool, error) {
	value, err := r.ethCallTo(ctx, manager, selector("epochUsed(uint256)")+fmt.Sprintf("%064x", epoch), 0)
	if err != nil {
		return false, err
	}
	return value.Sign() != 0, nil
}

// EpochEnd is when a settled reward epoch ended, in Unix seconds. The contract
// does not keep it, so it is read from the transaction that settled the epoch,
// which is looked for between two blocks.
func (r *Reader) EpochEnd(ctx context.Context, manager string, epoch, from, to uint64) (uint64, error) {
	manager, err := normalizeAddress(manager)
	if err != nil {
		return 0, err
	}
	var settled string
	// RootAuthorized(root, epochId, nonce, relayer), the first three indexed.
	topics := []string{"0x" + hex.EncodeToString(keccak256([]byte("RootAuthorized(bytes32,uint256,uint256,address)")))}
	err = r.eachLog(ctx, manager, topics, from, to, func(entry RawLog) error {
		if len(entry.Topics) != 4 {
			return errors.New("an authorized root names its root, epoch and nonce")
		}
		if number, err := quantity(entry.Topics[2]); err == nil && number == epoch {
			settled = entry.TxHash
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if settled == "" {
		return 0, fmt.Errorf("no transaction in blocks %d-%d settled reward epoch %d", from, to, epoch)
	}
	var sent struct {
		To    string `json:"to"`
		Input string `json:"input"`
	}
	if err := r.call(ctx, "eth_getTransactionByHash", []any{settled}, &sent); err != nil {
		return 0, err
	}
	raw, err := hexBytes(sent.Input)
	if err != nil {
		return 0, fmt.Errorf("transaction %s: %w", settled, err)
	}
	if !strings.EqualFold(sent.To, manager) || len(raw) < 4 {
		return 0, fmt.Errorf("transaction %s does not call %s itself", settled, manager)
	}
	// publish(attestation, …): the attestation is eleven words in place, of
	// which the third is the epoch and the fifth its end.
	number, err := words(raw[4:]).number(2 * 32)
	if err != nil {
		return 0, fmt.Errorf("transaction %s: %w", settled, err)
	}
	if number != epoch {
		return 0, fmt.Errorf("transaction %s settled epoch %d, not %d", settled, number, epoch)
	}
	return words(raw[4:]).number(4 * 32)
}

// words reads ABI-encoded data a word at a time, refusing to run off its end.
type words []byte

func (w words) at(offset uint64) ([]byte, error) {
	if offset > uint64(len(w)) || uint64(len(w))-offset < 32 {
		return nil, fmt.Errorf("data ends before byte %d", offset)
	}
	return w[offset : offset+32], nil
}

func (w words) number(offset uint64) (uint64, error) {
	word, err := w.at(offset)
	if err != nil {
		return 0, err
	}
	value := new(big.Int).SetBytes(word)
	if !value.IsUint64() {
		return 0, fmt.Errorf("the number at byte %d does not fit 64 bits", offset)
	}
	return value.Uint64(), nil
}

// from is the data starting at an offset, itself read from the data.
func (w words) from(base, offset uint64) (words, error) {
	jump, err := w.number(offset)
	if err != nil {
		return nil, err
	}
	if jump > uint64(len(w)) || base > uint64(len(w))-jump {
		return nil, fmt.Errorf("an offset points to byte %d of %d", base+jump, len(w))
	}
	return w[base+jump:], nil
}

func decodeProviderChanges(raw []byte) (uint64, []ProviderRecord, error) {
	data := words(raw)
	upTo, err := data.number(0)
	if err != nil {
		return 0, nil, err
	}
	list, err := data.from(0, 32)
	if err != nil {
		return 0, nil, err
	}
	count, err := list.number(0)
	if err != nil {
		return 0, nil, err
	}
	if count > uint64(len(list))/32 {
		return 0, nil, fmt.Errorf("%d providers do not fit in %d bytes", count, len(list))
	}
	records := make([]ProviderRecord, 0, count)
	for index := uint64(0); index < count; index++ {
		item, err := list.from(32, 32+index*32)
		if err != nil {
			return 0, nil, err
		}
		record, err := decodeProvider(item)
		if err != nil {
			return 0, nil, fmt.Errorf("provider %d: %w", index, err)
		}
		records = append(records, record)
	}
	return upTo, records, nil
}

func decodeProvider(item words) (ProviderRecord, error) {
	id, err := item.at(0)
	if err != nil {
		return ProviderRecord{}, err
	}
	return decodeRegistration(shortString(id), item, 32)
}

// decodeRegistration reads what the registry holds of a provider, starting at
// a byte of the data its offsets count from.
func decodeRegistration(id string, item words, start uint64) (ProviderRecord, error) {
	var field [8][]byte
	for index := range field {
		word, err := item.at(start + uint64(index)*32)
		if err != nil {
			return ProviderRecord{}, err
		}
		field[index] = word
	}
	registration, err := item.number(start + 32)
	if err != nil {
		return ProviderRecord{}, err
	}
	record := ProviderRecord{
		ID: id, Operator: "0x" + hex.EncodeToString(field[0][12:]), Registration: registration,
		Leaving: new(big.Int).SetBytes(field[2]).Sign() != 0, RewardAddress: "0x" + hex.EncodeToString(field[3][12:]),
		Bond: new(big.Int).SetBytes(field[4]).String(), ServiceKey: "0x" + hex.EncodeToString(field[5]),
		MetadataHash: "0x" + hex.EncodeToString(field[6]), Services: []string{},
	}
	services, err := item.from(0, start+7*32)
	if err != nil {
		return ProviderRecord{}, err
	}
	count, err := services.number(0)
	if err != nil {
		return ProviderRecord{}, err
	}
	if count > uint64(len(services))/32 {
		return ProviderRecord{}, fmt.Errorf("%d services do not fit in %d bytes", count, len(services))
	}
	for index := uint64(0); index < count; index++ {
		word, err := services.at(32 + index*32)
		if err != nil {
			return ProviderRecord{}, err
		}
		record.Services = append(record.Services, shortString(word))
	}
	return record, nil
}

// shortString reads a bytes32 holding text. The registry only takes ids of
// a-z, 0-9 and '-', and services are named by governance; anything else is
// spelled in hex, so what goes into a state key is always plain.
func shortString(word []byte) string {
	end := len(word)
	for end > 0 && word[end-1] == 0 {
		end--
	}
	for _, c := range word[:end] {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return "0x" + hex.EncodeToString(word)
		}
	}
	return string(word[:end])
}
