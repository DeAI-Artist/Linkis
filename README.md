# Linkis

A network where anyone can offer AI models and anyone can use them. Clients stake
LINKIS instead of paying per question, providers earn LINKIS for the questions
they answer, and a chain of its own decides who answers, counts what was used and
pays for it.

This is a test network. The tokens have no value.

- Ask something: [linkis.chat](https://www.linkis.chat)
- Stake, provide, look around: [linkis.network/app](https://www.linkis.network/app)
- [White paper](https://linkis.gitbook.io/whitepaper) ·
  [Discord](https://discord.com/invite/323nk4rzBb) ·
  [X](https://x.com/Linkis_Protocol)

## How it fits together

```text
 client ── signs a request: hash of the question, model ──> linkis-3 (L1)
   │                                                          │ draws a provider
   │                                                          v
   └── hands over the question, gets the answer ──────────> provider
                                                              │ reports hash and tokens
                                                              v
 Sepolia (L2): tokens, stakes, bonds, rewards <── signed by the seats ── linkis-3
```

- **L1, `linkis-3`.** A BFT chain written for this, without Tendermint or ABCI.
  Its seats vote with the weight of what is staked for them on L2, and the set can
  change at any height. A quiet chain makes one block a minute; work wakes it.
- **L2, contracts on Sepolia.** The token, stakes, provider bonds, the reward
  treasury and governance. The seats read it and sign what it has to know: reward
  epochs, seat sets, penalties. There is no bridge operator.
- **The service market.** Every 10 LINKIS staked are one unit of bandwidth. More
  units go first when providers are busy. Questions and answers never go on the
  chain, only their hashes and token counts, and a client can challenge a count.

Everything about the market is in [docs/service-market.md](docs/service-market.md),
the token's schedule in [docs/tokenomics.md](docs/tokenomics.md).

## What is where

| folder | what |
|---|---|
| `chain/` | consensus, state, the market, the node's API |
| `cmd/linkis-chain/` | the program: node, provider, tools |
| `cmd/linkis-submit/` | carries what the seats signed to L2 |
| `internal/` | storage, signatures, EVM transactions, token counting |
| `contracts/` | Solidity contracts and their tests |
| `stellar/stake/` | the contract that takes XLM stakes on Stellar |
| `clients/linkis-api/` | an OpenAI-format API on your own computer, paid by your stake |
| `sites/linkis-chat/` | linkis.chat, which runs in the browser alone |

## Build and test

Go 1.25 or newer:

```sh
go build -o linkis-chain ./cmd/linkis-chain
go test ./...
```

The contracts, with Node 22 or newer:

```sh
cd contracts && npm ci && npm test
```

## Follow the chain

A node without a key votes on nothing and checks everything.

```sh
curl -s https://chat.linkis.world/node/genesis | jq .genesis > genesis.json
curl -s https://chat.linkis.world/node/status | jq '{height, block_hash}'

./linkis-chain start --home ./node --genesis genesis.json --listen 127.0.0.1:26700 \
  --evm https://ethereum-sepolia-rpc.publicnode.com \
  --peer 16.176.72.41:26701 --peer 15.134.54.17:26701 --peer 54.252.221.115:26701 \
  --trust-height HEIGHT --trust-hash BLOCK_HASH
```

`HEIGHT` and `BLOCK_HASH` are what the second line printed. They are needed only
the first time: the node takes a snapshot of the state and checks it against that
block. It has caught up after a few minutes. The hash of the genesis is
`0x5c82dc0bb23a59234a48a5419d3508fb683bc2de718e7595cb41ff608198a151`.

`http://127.0.0.1:26700/app` then shows the market, and `/status`, `/market`,
`/providers`, `/client?address=` and `/job?id=` answer in JSON.

## Provide a model

A provider needs an API that speaks the OpenAI chat format, an address clients can
reach over https, and a bond of 5,000 LINKIS:

```sh
./linkis-chain register-provider -h
./linkis-chain provide -h
```

The steps are in [docs/service-market.md](docs/service-market.md#joining-and-leaving).

## The version before

Until 2024 this repository held a node built on Tendermint. It is still in the
history: `git checkout 52c2f7f`.

## License

[MIT](LICENSE). What is in the history before this version is under the GPLv3.
