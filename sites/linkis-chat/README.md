# linkis.chat

A chat on the Linkis network. There is no backend of its own: the password, the key
and the chats stay in the browser, which speaks to linkis-3, the faucet and the
providers directly.

| folder | what |
|---|---|
| `lib/linkis-password.js` | opens a wallet from a password. Its constants must never change |
| `lib/api.js`, `session.js` | the chain, the faucet, signing in |
| `lib/ask.js` | asking, waiting in line, fetching the answer |
| `lib/models.js` | the words for the models; which there are and what they cost are rules of the chain |
| `lib/coins.js`, `stellar.js`, `sepolia.js`, `stake.js` | staking XLM, WBTC, ETH and USDC |
| `lib/files/` | reading attachments, and making files out of answers |
| `components/` | the interface |

`public/lab/index.html` runs Python that an answer brought along. That code is not
trusted, so `next.config.mjs` puts the page in a sandbox of its own. Do not add
`allow-same-origin` and do not widen its `connect-src`.

```sh
npm install
npm run build
npm start
```
