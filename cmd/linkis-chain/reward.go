package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/P-HOW/linkis/chain"
	"github.com/P-HOW/linkis/internal/merkle"
	"github.com/P-HOW/linkis/internal/rewardepoch"
)

// rewardRoot is what an operator needs to settle and publish one epoch: the
// root and entries hash to settle on this chain, and a proof for every entry
// so each recipient can claim on the asset layer.
type rewardRoot struct {
	Root        string                        `json:"root"`
	EntriesHash chain.Hash                    `json:"entries_hash"`
	Entries     []rewardepoch.Entry           `json:"entries"`
	Proofs      []rewardepoch.MembershipProof `json:"proofs"`
}

// runRewardRoot builds an epoch's Merkle root and claim proofs from its
// entries, with the same leaf encoding RewardRootManager.claim checks.
func runRewardRoot(args []string) error {
	flags := flag.NewFlagSet("reward-root", flag.ExitOnError)
	entriesPath := flags.String("entries", "", "JSON file holding the epoch's entries")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *entriesPath == "" {
		return errors.New("--entries is required")
	}
	raw, err := os.ReadFile(*entriesPath)
	if err != nil {
		return err
	}
	var entries []rewardepoch.Entry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return fmt.Errorf("decoding entries: %w", err)
	}
	built, err := buildRewardRoot(entries)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(built)
}

func buildRewardRoot(entries []rewardepoch.Entry) (rewardRoot, error) {
	if len(entries) == 0 {
		return rewardRoot{}, errors.New("an epoch needs at least one entry")
	}
	ordered := append([]rewardepoch.Entry(nil), entries...)
	for index := range ordered {
		ordered[index].Recipient = strings.ToLower(ordered[index].Recipient)
		ordered[index].RewardContract = strings.ToLower(ordered[index].RewardContract)
		ordered[index].BatchID = strings.ToLower(ordered[index].BatchID)
	}
	// One claim per recipient and reward type: the contract marks a leaf
	// claimed, so a second identical leaf could never be paid.
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].Recipient != ordered[j].Recipient {
			return ordered[i].Recipient < ordered[j].Recipient
		}
		return ordered[i].RewardType < ordered[j].RewardType
	})
	leaves := make([][]byte, len(ordered))
	for index, entry := range ordered {
		if index > 0 && entry.Recipient == ordered[index-1].Recipient && entry.RewardType == ordered[index-1].RewardType {
			return rewardRoot{}, fmt.Errorf("%s has two entries of reward type %d", entry.Recipient, entry.RewardType)
		}
		if err := rewardepoch.ValidateClaimAmount(entry.Amount); err != nil {
			return rewardRoot{}, fmt.Errorf("entry for %s: %w", entry.Recipient, err)
		}
		leaf, err := rewardepoch.Leaf(entry)
		if err != nil {
			return rewardRoot{}, fmt.Errorf("entry for %s: %w", entry.Recipient, err)
		}
		leaves[index] = leaf
	}
	tree, err := merkle.New(leaves)
	if err != nil {
		return rewardRoot{}, err
	}
	digest, err := chain.HashOf(ordered)
	if err != nil {
		return rewardRoot{}, err
	}
	root := "0x" + hex.EncodeToString(tree.Root())
	out := rewardRoot{Root: root, EntriesHash: digest, Entries: ordered}
	for index, entry := range ordered {
		siblings, err := tree.Proof(index)
		if err != nil {
			return rewardRoot{}, err
		}
		if !merkle.Verify(tree.Root(), leaves[index], siblings) {
			return rewardRoot{}, fmt.Errorf("the proof for %s does not verify against the root", entry.Recipient)
		}
		proof := make([]string, len(siblings))
		for position, sibling := range siblings {
			proof[position] = "0x" + hex.EncodeToString(sibling)
		}
		out.Proofs = append(out.Proofs, rewardepoch.MembershipProof{
			Entry: entry, Root: root, Leaf: "0x" + hex.EncodeToString(leaves[index]), Proof: proof,
		})
	}
	return out, nil
}
