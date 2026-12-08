# evm-proxy

Sends JSON-RPC requests to EVM chains through your own endpoints (Alchemy, QuickNode, Infura,
your nodes, ...) instead of public ones. A chain can have several endpoints: every request takes
the next one, and when one is rate limited, rejects the key or is down, the same request goes to
another.

## Install

```bash
brew trust --tap sxwebdev/tap   # once
brew install sxwebdev/tap/evm-proxy
```

The formula installs the pre-built binary of the release, for macOS and Linux, on arm64 and
x86_64: Go is not needed. The archives for Windows and the others are on the
[releases](https://github.com/sxwebdev/evm-proxy/releases) page.

From source: `go install github.com/sxwebdev/evm-proxy@latest`, or `make install` in a checkout.

## Endpoints

```bash
evm-proxy endpoints add                    # asks for the URLs: paste and press Enter
evm-proxy endpoints add < urls.txt         # or URL1 URL2 as arguments
evm-proxy endpoints list                   # config path and masked URLs
evm-proxy endpoints remove eth/2           # CHAIN/N as list shows it, or the URL
evm-proxy endpoints validate               # removes those that reject us, moves the misfiled
evm-proxy endpoints validate --dry-run     # only reports
evm-proxy chains                           # known chain names and ids
```

`add` asks each endpoint for `eth_chainId` and files it under that chain, so URLs of all chains can
be pasted at once. `--chain eth` accepts only endpoints of that chain; `--chain eth --no-check`
skips the question. The prompt hides the URLs and keeps them out of the shell history; they carry
your keys, so `list` and every message show only the host and the last 4 characters.

`validate` removes an endpoint only when it answers 401 or 402, or 403 about the key. One that
serves another chain than its own is moved there. One that is rate limited, refuses for another
reason (an IP allowlist, a challenge page) or could not be checked is reported as `unknown` and kept. The config before the change is kept as `config.yaml.bak`.

The config is `~/.config/evm-proxy/config.yaml` (`$XDG_CONFIG_HOME` is respected), mode 0600.
Another path: `--config` or `EVM_PROXY_CONFIG`. The `endpoints` commands rewrite the file, so
comments in it are lost.

```yaml
rps: 0 # optional; requests per second to one endpoint, 0: no limit
chains:
  eth:
    id: 1 # optional for a known name
    endpoints:
      - https://eth-mainnet.g.alchemy.com/v2/KEY
      - https://name.quiknode.pro/KEY/
  my-l2:
    id: 777777
    rps: 20 # optional; overrides the one above
    endpoints:
      - http://10.0.0.5:8545
```

A chain is named by its name in the config, a known name or alias (`evm-proxy chains`), or its id:
`eth`, `ethereum` and `1` are the same.

## Requests

```bash
evm-proxy rpc eth eth_blockNumber                       # "0x1406f40"
evm-proxy rpc bsc eth_getBalance 0x... latest
evm-proxy rpc eth eth_getBlockByNumber 0x1406f40 false
evm-proxy rpc eth eth_call '{"to":"0x...","data":"0x70a08231..."}' latest
evm-proxy rpc eth eth_getTransactionReceipt -p '["0x..."]'   # or -p @file, -p -
```

`rpc` prints the `result` as one line of JSON. Each parameter that is valid JSON goes as it is
(`false`, `{...}`, `5`), any other text as a string (`0x...`, `latest`).

Numbers come in hex, as nodes send them. `--dec` writes them in decimal (`rpc`, `batch`, `logs`):

```bash
evm-proxy rpc arbitrum eth_getBalance 0x... latest          # "0xc872b0ebaa870"
evm-proxy rpc --dec arbitrum eth_getBalance 0x... latest    # 3526318720985200 (wei)
evm-proxy rpc --dec eth eth_getBlockByNumber latest false   # "number": 26584908, "gasUsed": ...
```

It converts the result of methods that return a number, a 32-byte `eth_call` result (a `uint256`
such as `balanceOf`), and the number fields of blocks, transactions, receipts and logs: `number`,
`timestamp`, `value`, `gas*`, `nonce`, `blockNumber`, `logIndex`, `status`, ... Hashes, addresses,
`input` and the `data` of logs stay hex. The numbers are exact at any size, but `jq` rounds those
above 2^53.

`--unit` (`rpc`, `batch`) also divides a result that is one number by the unit, exactly:

```bash
evm-proxy rpc --unit ether arbitrum eth_getBalance 0x... latest     # 0.0035263187209852
evm-proxy rpc --unit gwei eth eth_gasPrice                          # 0.177915165
evm-proxy rpc --unit 6 eth eth_call '{"to":"0xdac17f958d2ee523a2206206994597c13d831ec7","data":"0x70a08231000000000000000000000000<address without 0x>"}' latest   # USDT: 40
```

`ether`, `gwei`, `wei`, or the decimals of a token (6 for USDT and USDC on most chains, 18 on BSC).
Objects such as blocks keep their fields as `--dec` writes them.

`raw` sends a request, or an array of them, and prints the answer unchanged:

```bash
evm-proxy raw eth -d '[{"jsonrpc":"2.0","id":1,"method":"eth_chainId"},{"jsonrpc":"2.0","id":2,"method":"eth_gasPrice"}]'
```

## Logs

`logs` fetches all logs of a block range, in block order, one per line:

```bash
evm-proxy logs eth --from 21000000 --to 21100000 \
  -a 0xdac17f958d2ee523a2206206994597c13d831ec7 -e 'Transfer(address,address,uint256)' \
  --topic2 0x28C6c06298d514Db089934071355E5743bf21d60 > usdt-in.jsonl
```

It asks for `--step` blocks at a time (2000), `-c` requests in parallel (4), and halves a range the
node finds too large. `--to` defaults to `latest`; `safe` and `finalized` work too. `-a` and every
`--topicN` are repeatable (any of them); an address as a topic is padded to 32 bytes. `-e` takes an
event signature, also with `indexed` and argument names, and becomes `topic0`.

When it stops early, the logs before the failed block are written and stderr names the way on:
`stopped before block N: continue with --from N --to M`.

## Many requests

`batch` reads one call per line and prints one result per line as they complete:

```bash
seq -f %.0f 21000000 21000999 | python3 -c 'import sys, json
for n in sys.stdin: print(json.dumps({"id": int(n), "method": "eth_getBlockReceipts", "params": [hex(int(n))]}))' |
  evm-proxy batch --chain eth -c 20 > receipts.jsonl
```

| Input field | Meaning                                       |
| ----------- | --------------------------------------------- |
| `method`    | required                                      |
| `params`    | array or object                               |
| `chain`     | name or id; default: `--chain`                |
| `id`        | any JSON, returned in the result; default: line number |

Result: `{"id":1,"chain":"eth","result":...}`, or `"error":{"kind","message","code","data"}` when it
failed. One run can mix chains.

## Proxy

```bash
evm-proxy serve                    # http://127.0.0.1:8545/<chain>
curl -s localhost:8545/eth -H 'content-type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}'
curl -s localhost:8545/            # the chains and their URLs
```

Point any SDK at `http://127.0.0.1:8545/eth` (or `/bsc`, `/56`, ...). There is no authentication:
anyone who can reach the address uses your endpoints. Requests with an `Origin` header or a `Host`
that is not an IP address or `localhost` are refused, so that web pages in a browser cannot use it.

## For scripts and agents

Results go to stdout. Errors go to stderr as one line: `{"error":{"kind":"refused","message":"execution reverted","code":3,"data":"0x08c3..."}}`.

| Exit code | Kind           | Meaning                                                        |
| --------- | -------------- | -------------------------------------------------------------- |
| 0         |                | success                                                        |
| 1         | `usage`        | wrong command line, config or input                            |
| 2         | `refused`      | the node answered with a JSON-RPC error or an HTTP 4xx          |
| 3         | `no_endpoints` | the chain has no endpoints, or all of them rejected us         |
| 4         | `rate_limited` | all endpoints are rate limited until the timeout               |
| 5         | `network`      | no endpoint answers, or they answer 5xx                        |
| 6         | `partial`      | some requests of a batch failed, or it was interrupted         |

Rate limits are waited out until `--timeout` (1m per request). Network errors, 5xx and errors such
as `header not found` or `missing trie node` are tried 3 times, on another endpoint when there is
one, except for methods that send a transaction (`eth_sendRawTransaction`, ...), which are never
repeated after them.
