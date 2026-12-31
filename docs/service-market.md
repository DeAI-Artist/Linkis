# The service market

How providers join, get work, are paid, are reviewed, and leave. Joining,
leaving and money live on the asset layer (Sepolia); everything in between is
ordinary transactions on linkis-3 that every seat executes. No seat routes or
judges: the next provider follows from state.

Code: `chain/market*.go`, `chain/l2/providers.go`, `cmd/linkis-chain/provide.go`,
and `ProviderRegistry`, `ServiceRegistry`, `RewardRootManager`,
`ServiceWeightReward`, `RewardDistributorV1`, `RewardAccounts` in
`contracts/contracts`.

## Joining and leaving

| step | where | what |
|---|---|---|
| join | `ProviderRegistry.register` | locks at least 5,000 LINKIS; names the services, the reward address, the service key and the hash of the profile |
| profile | `PUBLISH_PROFILE` on linkis-3 | name, endpoint, models, capacity; must hash to what was registered |
| leave | `ProviderRegistry.deregister` | routing stops and the review record is deleted once the chain has read it |
| get the bond back | `ProviderRegistry.withdraw` | seven days after `deregister` |

A registration, a new profile or an added bond counts after about three
minutes. The seats read the registry twelve Sepolia blocks behind the head and
report what it holds of a provider, and as of which block hash
(`SIGHT_PROVIDERS`); once seats with more than two thirds of the power have
reported the same, the provider is taken on. The anchor, 96 blocks (about 20
minutes) behind the head, has the last word: when it reaches the block, its
account replaces the seats', so a provider whose registration a fork took back
is put out then. A departure waits for the anchor; sign off first. Code:
`chain/provider_sighting.go`; in force on linkis-3 since 2026-12-24T08:53Z.

A provider that leaves and joins again starts with no record.

## Services and weights

| service | weight | deadline | cost to the client's day |
|---|---|---|---|
| chat | 1 | 2 min | 1 |
| image | 10 | 5 min | 10 |
| video | 100 | 30 min | 100 |

The weight is a request's share of the epoch's reward, not a price: an image
earns ten times what a chat earns in the same epoch.

Weights are set by governance in `ServiceRegistry` (`registerService`,
`setWeight`) and apply to epochs published afterwards. Deadlines and costs are
`ServiceRules` in state and change by a vote of the seats (`VOTE_RULES`).

## A request

1. `REQUEST_SERVICE {service, input_hash, input_bytes, model}`, signed by the client's
   wallet. Any bandwidth at all (one unit is 10 LINKIS staked) lets it ask as
   often as it likes.
2. The next block gives it to a serving provider with room, drawn at random by
   trust. If all of them are busy it waits in line; see below.
   Every request is drawn by itself, from its own hash, the votes that decided
   its block and how many providers have had it, so every seat makes the same
   draw and no seat, website or client can know or choose it. A quiet chain
   makes that block at once, so this costs two to four seconds. Clean providers are equally likely; one with strikes
   is less so, by its trust. A follow-up question in the same conversation may
   go to someone else, so it has to carry what was said before it. On
   2026-12-23, 4,503 requests to six providers went 726, 775, 767, 788, 734 and
   710.
3. The client posts the input to the provider's endpoint. The provider checks
   that it hashes to `input_hash`, answers, and sends
   `COMPLETE_SERVICE {request, result_hash}`. This is what is counted.
4. The client may send `REVIEW_SERVICE {request, score}` (1 to 5), once.

A client's new stake counts within about a minute. The seats read Sepolia two
blocks behind its head and report what an account now holds, and as of which
block hash (`SIGHT_STAKE`); once seats with more than two thirds of the power
have reported the same, the client may spend it. That lasts until the anchor
reaches the block, 96 blocks behind the head, and the settled record takes
over. If a fork took the stake back, what was lost is a few requests: voting
power, bonds, cashouts and rewards never read these reports. `GET /client?address=`
shows what a wallet may spend. Code: `chain/sighting.go`; in force on linkis-3
since 2026-12-23T18:50Z.

A provider that cannot do a request, or never gets the input, sends
`DECLINE_SERVICE`; the request goes to the next provider at no cost to it. A
request is given to at most three providers.

A request the client had a hand in placing is served like any other and earns
its provider nothing: one that names a model without terms of its own (see
below), and one that a provider has handed
back, which a client could bring about by keeping the input to itself. The
second still uses up its share of the day's rewarded work. Otherwise a provider
could send itself requests until they counted. `job.cost` is 0 for all of these.
Code: `pick` in `chain/market.go`; in force on linkis-3 since 2026-12-25T12:58Z.

### Prices by the token

Since block 24295, 2026-12-26T20:3xZ, a chat request costs what its tokens do:

    points = base + 0.4 per 1,000 input tokens + 2 per 1,000 output tokens

`base` is 0.2 for Instant and for a request that names no model, 1.2 for Medium
and 19.2 for High. Input and output are priced 1 to 5, as every GPT-6 model is on
OpenAI's list; a point is worth $0.005 of GPT-6.2 Sol. A picture stays at 50. The
prices are `tokens` in `rules.services` and `rules.models`, in thousandths of a
point (`point` in `GET /market` is 1000), and the seats vote them. The code and its reasons are in `chain/market_tokens.go`.

The provider counts: o200k_base over the text the client signed and the first
choice's `message.content`, reported as `usage` in `COMPLETE_SERVICE`. Until then
a request takes what is usual for its model, or its input alone if that is more;
then its client's place in line, its day and its provider's credits are put
right. Without `usage` the usual price stands, and once a term says `required`
the provider earns nothing for it. `input_bytes` in `REQUEST_SERVICE` bounds the
input tokens. An output counted too high is not seen by the chain; its client can
challenge it, as below.

### Challenges

Since block 25332 the client of a request may dispute the tokens it was charged
for, once, within 24 hours (`CHALLENGE_SERVICE {request, ground: count}`), with 1
LINKIS of its stake as a deposit. It shows the question and the answer to the
seats, sealed to each of them; both have to match the hashes on the chain. Each
seat counts for itself and says what it counted (`JUDGE_CHALLENGE`), and what more
than two thirds of the voting power agree on stands. The texts are never on the
chain and never on a seat's disk.

A count too high by more than 1% and more than 16 tokens is a lie: the request is
free, and the provider loses 100 LINKIS of its bond, 500 the second time, all of it
and its place the third. A tenth goes to the client, the rest to the reward
treasury. Within that margin only the charge is put right. If the provider was
right, the deposit goes to the treasury. If an hour passes without a ruling, nobody
loses anything. The seats sign the penalty and carry it to Sepolia:
`ProviderRegistry.penalize` and `StakeVault.forfeit`.

Since block 25477 there are three more: a salt in `input_hash`, signed receipts
(`ground: receipt`, two different ones are a lie by themselves), and `ground:
delivery`, which makes a provider show within a day an answer that never
arrived. A program from before them refuses a salted question, so linkis.chat
salts only when every serving provider is seen to know salts. Code:
`chain/market_challenge.go`, `chain/challenge_texts.go`,
`cmd/linkis-chain/provide_answers.go`.

### Models

`model` in a request may name one from `rules.models` (`GET /market`). Each entry
has `times`, how many requests of the service it counts as (with prices by the
token, below, how many one usually comes to), and a deadline of its own. `times` applies everywhere alike: the client's turn in line moves back by
that much more, that much of its rewarded work for the day is used, and the
provider is credited that much. So nobody gains by asking for one model rather
than another. `of` names a model in providers' profiles: whoever lists that
offers this one too, without changing its registration. `serving_models` in
`GET /market` says how many providers could take each one now.

| model | counts as | deadline | bandwidth needed |
|---|---|---|---|
| `catgpt-browser-instant`, `gpt-6-instant`, or none named | 1 | 120 s | any |
| `catgpt-browser-medium` (default on linkis.chat), `gpt-6-medium` | 2 | 240 s | any |
| `catgpt-browser-high`, `gpt-6-high` | 20 | 600 s | any; 5 requests a day for each unit |
| `catgpt-image`, a picture, since block 24174 | 50 | 600 s | 50 of the day's points |

`min_units` is the bandwidth a client has to hold to ask for a model. A request
from a client with less is refused by the node before it reaches a block, and by
the block itself. No model has it now: High needed 10 units from block 21467 until
its `quota` took the place of that around block 37182, 2026-12-31T05:32Z.

`quota: {id, per_unit}` holds a client to a number of requests a day that grows
with its stake. High has 5 a unit: 10 LINKIS staked are 5 a UTC day, 1,000 are 500.
Models with the same quota id share one count, so both Highs together are 5. Only
LINKIS counts, not other coins, and a request that fails is not counted. Past it
the node and the block refuse: "has used 5 of the 5 requests for
catgpt-browser-high that its stake is good for a day". `GET /client` has
`quotas: [{id, limit, used, left, day, resets_at}]`.

`catgpt-browser` is ChatGPT's newest model, GPT-6.2 on 2026-12-25. The answer's
`system_fingerprint` says what really answered. When nobody else is waiting, a
question on High is answered as soon as any other; what it costs is the place in
line afterwards, for up to ten minutes.

`daily` holds a model to the client's bandwidth of the day. A unit has
100 points a UTC day (`daily_cost_per_unit` over `point`), every request takes
what it costs out of them, and a `daily` model is refused when too few are left. Other requests are
never refused for it: they go on with nothing left. A request that fails gives
its points back. So 10 LINKIS staked are two pictures a day, or one after some
questions. While a model in the rules is `daily`, `GET /client` has
`today: {limit, used, left, day, resets_at}`; without one nothing is counted.

A picture is asked for in the `chat` service, with the description as the input,
and comes back as a `data:` address in `choices[0].message.images`.
The cost of the `image` service, which nobody serves, is the same 50.

The seats change the list by vote (`VOTE_RULES`). No new program is needed. A model that only one
of several providers lists should be taken out, since a provider could then send
itself paid requests. In force on linkis-3 since block 21352, 2026-12-25T21:1xZ.
Code: `ModelTerm` in `chain/market_rules.go`.

### The line

Bandwidth decides who goes first when providers are busy. It is weighted fair
queueing: a request takes the turn `start + cost / bandwidth`, where `start` is
the later of the line's own turn and the client's last one, and the lowest turn
goes next. So more bandwidth goes first; whoever has just asked goes behind
others with as much, and stays ahead only with more than twice theirs; a line
that is always full is shared in proportion to bandwidth; and splitting a stake
over many wallets gains nothing. A last turn is forgotten after ten minutes.

A client may have 5 requests waiting or being answered. One waits at most 10
minutes and then fails, at no cost to its client. The line holds 512; when it
is full the last in it makes way for a request with an earlier turn. Requests
of one block are ordered by their turns, not by where the proposer put them.
A request handed back by one provider keeps its turn and waits for another.

Asking has no daily limit, but earning has, and it grows with the client's
bandwidth: in a day, one unit of it makes 100 chats, 10 pictures and 1 video
count towards the reward epoch (`daily_cost_per_unit` 100 over each service's
cost, voted by the seats on 2026-12-25). Each service is counted by itself. The
rest are served and pay their provider nothing. Without that a provider could
ask itself all day from one small stake and take the whole of a day's reward.

`GET /job` gives `ahead` for a waiting request, `GET /market` counts them by
service, and `GET /client` shows a wallet's open requests and cooldown. Code:
`chain/market_queue.go`; in force on linkis-3 since 2026-12-25T03:25Z.

### Other coins

XLM, WBTC, ETH and USDC can be staked beside LINKIS. They add to a client's
place in the line and to its points for the day, and to nothing else: votes,
bonds, reviews, challenges, provider rewards and the High model look at LINKIS.

| coin | one unit | contract |
|---|---|---|
| XLM | 100 | `CAGGIUZAREOX2MWSIRYMDYD6VWIZ2CUGOVOSCRTZLVW32XGG7P4YONCT` on Stellar testnet |
| WBTC | 0.0005 | `0xb264522e5201bf9986C56F5a63f57F73925c4371` on Sepolia |
| ETH | 0.01 | `0xC2ce71fC7717B2daedFBf76E1eF8f57ff8245dd2` on Sepolia |
| USDC | 20 | `0x5E40cBf8331A9500aaa649E826C6330c12dc3246` on Sepolia |

All of them together count for at most four times the account's own LINKIS units
(`pledges.per_unit`), and for nothing without any. The faucet gives its LINKIS
to one address per IP, so more wallets on one IP gain nothing here either.

Each contract holds one coin, has no owner and cannot be upgraded. A stake
names the Linkis account it is for and is locked for seven days from the last
addition. Every change is an entry in the contract's journal, numbered from 1:
an account and what now stands behind it. Each seat reads the journals itself,
from Stellar's ledger or five Sepolia blocks behind the head, and signs the
entries it sees (`SIGHT_PLEDGES`). The chain takes the next entry once seats
with more than two thirds of the power report the same one. There is no bridge
and no relayer. An XLM stake counts about 4 seconds after Stellar confirms it,
the others after about a minute.

Coins, contracts and units are rules, changed by a vote of the seats. A coin that moves to another contract
starts again from that contract's journal, and the old records are cleared.

`GET /market` shows for each coin how far its journal is read, the accounts and
the total; `GET /client` shows `pledged` (units counted) and `pledges` (what is
staked). Code: `chain/pledge.go`, `chain/journal`, `chain/stellar`,
`chain/l2/journal.go`, `contracts/contracts/PledgeVault.sol`, `stellar/stake`.

### Refused content

A provider reviews what it is asked. When it refuses a request for its content
it says so with `DECLINE_SERVICE {"request": "0x…", "blocked": true}`: the
request fails there and then, goes to nobody else, and is not given back.

A wallet with three of those within 24 hours is refused service by every seat
for three days, and what it has in line is dropped. Its stake is not touched,
and afterwards it starts with a clean slate. `GET /client` shows `blocked` and
`suspended_until`. A provider can only report a request the chain gave it.

The chain knows wallets, not networks. `linkis-chain provide` holds the IP
address (IPv6: the /64) that sent the input to the same rule by itself, in
`-conduct-file`, and answers it 403 with `code` `network_suspended`. Behind a
reverse proxy it needs `-proxies` with the proxy's address, and the proxy has
to set `X-Real-IP`; a site that relays its users' questions through its own
backend shares one address, and one suspension, between all of them. It takes
an upstream's error code `content_policy_violation` or `content_filter` for a
refusal; any other error only hands the request on.

Code: `chain/market_conduct.go`, `cmd/linkis-chain/provide_conduct.go`; in
force on linkis-3 since 2026-12-25T04:25Z.

## The faucet

`linkis-chain faucet` stakes the first 10 LINKIS for a wallet that has neither
LINKIS nor ETH and pays the gas: `POST /faucet {"address": "0x…"}`. The stake is
the wallet's own and can leave after the usual lock. `TestFaucet.grant` gives
each address one grant ever, and only the service may call it; the service ties
each IPv4 address or IPv6 /64 to the first address it asked for, for good. `claim`, which
handed LINKIS to anyone as often as they asked, is shut.

`GET /app` on any node is a page that does all of this from a browser wallet.
Pages served from anywhere may call a node's public endpoints; what a front end
needs is in [frontend/linkis-site.md](frontend/linkis-site.md) and
[frontend/chat-site.md](frontend/chat-site.md).

## Signing in with Google or Apple

A Google or Apple account opens one wallet, always the same one, on any site
and device. Its key is a hash of `s·H(account)`, where `s` is a secret split
over four machines (the follower and the three seat VMs), three of which are
needed. Each runs `linkis-chain login`, verifies the ID token itself, and
returns `s_i·H(account)` encrypted to the browser that asked, whose key the
token's nonce commits to, with a proof that it used its share. The browser
combines three. No machine, and not the entrance in between, sees a key; a
wrong answer is caught instead of leading to another address.

Client IDs are in `/etc/linkis-login/providers.json` on each machine and take
effect at once. The shares were dealt once (`linkis-chain login-deal`); dealing
again would give every account another address, and losing two of the four with
no copy would lose all of them. Code: `internal/login`,
`internal/login/client.js`. The two sites do not offer it now: they sign in with
a password.

## Signing in with a password

The private key is `scrypt(password)` with a fixed salt, worked out in the
browser (`sites/linkis-chat/lib/linkis-password.js`). No machine of ours takes part, one
password is one address everywhere, and there is nothing to reset: a password
that is lost, guessed or shared is an account that is lost, taken or shared.
The sites warn about weak ones.

## Reviews

A provider's rating is the average of its reviewers' averages, each weighed by
that client's bandwidth when it last reviewed. A client counts once however
often it reviews. Reviews never change what a provider earns.

## Staying online

Providers send `PROVIDER_HEARTBEAT` every 30 seconds. `linkis-chain provide`
sends it only while the API behind it accepts connections. Silence for three minutes is an
outage, and so are three missed deadlines in a row. Signing off first
(`SIGN_OFF`, or stopping the program) is free.

An outage without signing off costs no tokens. It costs work:

| strike | suspension, counted from the return | trust afterwards |
|---|---|---|
| 1 | 2 h | 80% |
| 2 | 4 h | 60% |
| 3 | 8 h | 40% |
| 4 | 16 h | 20% |
| 5 | put out: must deregister (7 days) and start again without a record | |

A suspension is served online and in one stretch: a provider that leaves while
suspended, announced or not, starts it again when it returns.

Trust scales both how often a provider is drawn and what each completed request
earns. Seven clean days online take one strike away.

Time in which the chain itself stood still never counts against anyone. When
more than 90 seconds pass between two blocks, the service clock stops for that
gap and for the minute after it, and `linkis-chain provide` keeps finished work
until a node takes it. A shorter stall does count towards deadlines.

## Rewards

### How much

`EmissionController` releases 10% a year of the LINKIS outside the reward
treasury, evenly by the second and compounding once a year. It started at
2026-12-23T06:20Z with 600,000,149 LINKIS outside: 60,000,015 in the first
year, 164,383.6 a day. Nothing is minted. The treasury's 40% (400 million)
lasts at least 5.4 years at that rate. Governance changes the rate from now on with
`setAnnualRate(bps)`; what has been released stays released.

### Epochs, and days nobody works

An epoch is one UTC day. Whatever was released in it is the most that the work
done in it can be paid; the 10% a year is a ceiling, not a promise.

A day in which no provider completed anything does not close. It keeps its
number and its start, and the next day is added to it, until there is work. That
epoch then holds the reward of every day it covers. Epochs join up end to end,
so no time is left out or paid twice, even if the chain itself stood still.

    a request's share = weight x trust / sum over all requests of (weight)

98% is for the providers and 2% for the seats, divided by voting power (stake).

### At most 1% a day of what a provider has to lose

A provider is paid the lesser of its share and

    1% a day x (its bond + its rewards that are still locked)

so 5,000 LINKIS of bond earn at most 50 a day, and a whole day's 164,384 is only
paid out once the providers together have some 16 million at stake. An epoch
that covers several days counts as one. The seats get 2/98 of what the providers
are actually paid. What is held back, by this or by strikes, is paid to nobody:
it stays in the treasury and is not added to later days. More bond
(`addBond`) raises the limit from the next epoch settled on.

Without the limit a single provider with 5,000 LINKIS at stake would take the
whole day, and no fine could matter to it.

### The seats' vote

When an epoch closes, every seat works out the same facts from the chain,
builds their Merkle root and votes for it by signing it with its stake key
(`SIGN_ROOT_PUBLICATION`). The facts are credits per provider and service, and
each seat's share. A seat carries the root and the votes to
`RewardRootManager.publish`, which counts them again on Sepolia: seats holding
more than two thirds of the voting power must have signed exactly this epoch,
this time range and these totals, or it reverts. The contract also refuses an
epoch that is not over and one it has already paid.

### Paying

Nobody claims. The same call carries every leaf of the epoch; the contract
builds the root again from them, prices them and writes each reward into its
owner's account in `RewardAccounts`, all in one transaction that a seat sends
and pays, about a minute after the epoch closes. If the seats could not, anybody
may: `GET /claims?epoch=n` on any node has the call, and `linkis-submit -root n`
sends it. On Sepolia it costs about 0.8 million gas for one provider and four
seats, 50,000 for each further provider and 500,000 for one that is paid for the
first time. One transaction has room for some 350 providers.

`RewardRootManager.rewardFunction` turns facts into amounts. Governance can
replace it with any contract implementing `IRewardFunction`
(`setRewardFunction`). The present one is `ServiceWeightReward(registry, 100)`,
where 100 is the 1% a day in basis points. No function can pay more than the
time the epoch covers released.

### Withdrawing

An account lets go of 1/182 of what is still locked in it every day, counted from
the end of the epoch a reward was earned in: 15% after 30 days, 39% after 90, 63%
after half a year, 87% after a year. Only the owner withdraws, whenever it likes,
and gets everything that is out:

    RewardAccounts.accountsOf(owner) -> (account, locked, available)[]
    RewardAccounts.withdraw(accounts)

The page at `/app` has a button for it. A provider has one account for each time
it registered, a seat one in its own name. An account belongs to the reward
address of the latest reward in it, so changing the reward address takes the
account along. Governance can change the speed for the time ahead
(`setReleaseDays`, up to 3,650), never what is already out.

A fine takes locked rewards first and the bond after that, and being put out
takes all of both. What is already out of the lock cannot be taken.

`GET /rewards?address=` names the accounts of an address and its credits in the
open epoch. `GET /epochs`, and the page at `/app`, show each epoch's work and who
voted for it.

Before 2026-12-27 rewards were claimed one by one into `RewardEscrow` for 52
weeks. The 78,343 LINKIS there stay under those terms (`vest(ids)`). The 535,959
that epochs 12 to 15 still owed were written into the accounts, released from
the end of each epoch.

## Running a provider

    linkis-chain register-provider -id <name> -key service.key -profile profile.json \
        -services chat -wallet wallet.key -node <node> -rpc <sepolia>[,<sepolia>]
    linkis-chain provide -id <name> -key service.key -profile profile.json \
        -node <node>[,<node>] -listen :8080 -upstream chat=https://…/v1/chat/completions

`register-provider` makes the two keys if they are not there, locks the bond and
registers; run again it carries over a changed profile. The wallet has to hold
the bond: the faucet no longer hands out LINKIS. `remove-provider`
deregisters, and run again after seven days takes the bond back.
`LINKIS_UPSTREAM_KEY` is sent to the upstream as a bearer token.

## Who uses it, and from where

A node started with `--usage <dir>` notes every request it was asked for
directly: time, network address, wallet, service, transaction and block. The
line is written once a block took the request in and it succeeded, to
`usage-YYYY-MM-DD.jsonl`, readable by the node's own user only. Nothing of it
is on the chain, sent to other nodes or served by the node. `--proxies` names
the addresses whose `X-Real-IP` the node believes; for everyone else the
connection's own address counts.

`linkis-chain usage` serves the collected files. The public answer has cities
and counts, no network address and no wallet:

    GET https://chat.linkis.world/usage

With `Authorization: Bearer <key>` it also answers `/usage/ips`, every address
with its wallets and counts, and `/usage/export`, all records as a zip. Places
come from the DB-IP city database (CC BY 4.0, so the page that shows them has
to link to db-ip.com), which is approximate and has a new edition every month.
Wallets given with `-tests` stay in the records, marked, and out of the public
numbers.

## Limits worth knowing

- A client can be its own provider, and an epoch's whole reward goes to whoever
  worked in it. A provider alone on the network takes all of it, and everything
  waiting from earlier days, for one chat. What stands against that is the 5000
  LINKIS bond, the limit of 1% of it a day, the time rewards stay locked, and competition: the more others do, the less
  a made-up request is worth. It is not prevented.
- Nobody can steer a paid request to a provider, but the draw is only among
  those with room. Someone who keeps the others busy raises their own chances,
  at five open requests per wallet.
- The chain records the hash of a result, not whether it was any good. Reviews
  are the only judgement of quality. A challenge finds a wrong count, not an
  answer that is long for the sake of its tokens.
- The seats pay the Sepolia gas for publishing epochs: about 1.7 to 2.2 million
  gas a day, shared between them. Their accounts need some ETH.
- `REQUEST_CASHOUT` now needs the same request from seats holding a quorum of
  the voting power. Before the market, one seat could make it.
- Stellar wipes its test network from time to time. The XLM stakes go with it; a
  new contract is then deployed and voted in.
- Five Sepolia blocks can still be undone. An account whose stake a deeper fork
  moved is counted wrongly until its next entry. That only ever changes a place
  in the line and the day's points.
- Bitcoin here is Aave's test WBTC on Sepolia, which anyone may mint, not
  Bitcoin's own test network.
