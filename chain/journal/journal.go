// Package journal is what the contracts that hold other tokens for clients of
// this chain have in common, whatever network they are on: a list, numbered
// from 1, of what stood behind an account after each change.
package journal

// Entry is one change.
type Entry struct {
	// Account is the Linkis account, an EVM address in lower case.
	Account string `json:"account"`
	// Total is all that is staked for it, in the token's smallest unit.
	Total string `json:"total"`
}
