# linkis-api

An API in OpenAI's format on your own computer. Programs that speak to OpenAI can
use Linkis with it, and your stake pays. Your key never leaves the computer.

1. Install [Node.js](https://nodejs.org) 20 or newer.
2. Start `start.command` on a Mac, `start.cmd` on Windows, or `npm install && npm start`.
3. Give it your private key, or the password you use on linkis.chat. It is not shown.
4. Put the address and the API key it prints into your program:

```python
from openai import OpenAI
client = OpenAI(base_url="http://127.0.0.1:8377/v1", api_key="sk-linkis-…")
print(client.chat.completions.create(model="catgpt-browser-medium", messages=[{"role": "user", "content": "Hello"}]).choices[0].message.content)
```

`/v1/chat/completions`, also with `stream`, and `/v1/models` are there. It takes
text only, up to 95,000 characters a question. An answer usually takes half a
minute, so set long timeouts, above all for High.

What a model costs and how often you may use it are rules of the chain, which the
program reads each time. `LINKIS_KEY`, `LINKIS_PASSWORD`, `LINKIS_PORT` and
`LINKIS_NODES` can be set in the environment.
