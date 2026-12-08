---
name: evm-proxy
description: Fetch any on-chain data from EVM chains — Ethereum, BSC, Polygon, Arbitrum, Optimism, Base, Avalanche and others — through the user's own paid RPC endpoints with the `evm-proxy` CLI, which moves to another endpoint when one is rate limited or down. Use this skill whenever a task needs real EVM data — blocks, transactions, receipts, native and ERC-20 balances, contract calls (eth_call), event logs and token transfers over block ranges, gas, nonces, chain heads — and especially for bulk exports, backfills and reconciliations over thousands of requests. Use it instead of curl against public RPC nodes (cloudflare-eth, publicnode, llamarpc, bsc-dataseed, ...), and when someone hits 429, "rate limit", "exceeded its compute units" or "query returned more than 10000 results", wants to add or check RPC endpoints, or needs a local RPC URL for an SDK, ethers, viem, web3 or cast. Triggers on "достань из эфира", "посмотри баланс в bsc", "выгрузи трансферы usdt", "логи контракта", "последний блок в арбитруме", "проверь эндпоинты". Not for Tron — T... addresses, TRX, TRC20 USDT, TronGrid, including Tron's EVM-like /jsonrpc — use trongrid-proxy; not for signing transactions.
---

# evm-proxy

EVM chains only: `0x...` addresses, ETH, BNB, ERC-20, BEP-20. For Tron (`T...` addresses, TRX,
TRC20 USDT, TronGrid) use the `trongrid-proxy` CLI and its skill instead. When a task says only
"USDT" or "the address", the address tells the chain: `T...` is Tron, `0x...` is an EVM chain, and
then the user's words or the balances (`batch` over the chains) tell which one.

A CLI that sends JSON-RPC requests to EVM chains through the user's own endpoints. You never handle
the endpoints: their URLs contain keys, so do not read or print the config file, and do not call
public RPC nodes when this tool is available.

Check that it is ready: `evm-proxy endpoints list` (exit code 0; URLs are masked). It shows which
chains have endpoints. If the command is missing, ask the user to install it:
`brew install sxwebdev/tap/evm-proxy` (no Go needed; once before it, `brew trust --tap sxwebdev/tap`),
or `go install github.com/sxwebdev/evm-proxy@latest`.
If a chain has none, ask the user to run `evm-proxy endpoints add` in their own terminal: it has a
hidden prompt, so the URLs stay out of this conversation.

A chain is a name (`eth`, `bsc`, `polygon`, `arbitrum`, `optimism`, `base`, `avalanche`, ... —
`evm-proxy chains` lists them) or a chain id (`1`, `56`, ...).

## Choose the command

| Task                                                  | Command                         |
| ----------------------------------------------------- | ------------------------------- |
| one call                                              | `rpc CHAIN METHOD [PARAM...]`   |
| several calls in one request, or the answer unchanged | `raw CHAIN -d JSON`             |
| event logs / token transfers over a block range       | `logs CHAIN --from N --to M`    |
| many independent calls (blocks, receipts, balances)   | `batch`                         |
| a script or SDK that wants an RPC URL                 | `serve` (in the background)     |

Do not loop over `rpc` in the shell: each call is a process that knows nothing of which endpoints are
limited. `batch` shares that between all its calls.

```bash
evm-proxy rpc eth eth_blockNumber                              # "0x1406f40"
evm-proxy rpc bsc eth_getBalance 0xADDRESS latest              # wei, hex
evm-proxy rpc eth eth_getTransactionByHash 0xTXHASH
evm-proxy rpc eth eth_getTransactionReceipt 0xTXHASH           # status, logs, gasUsed
evm-proxy rpc base eth_getBlockByNumber 0x1406f40 false        # true: with full transactions
evm-proxy rpc eth eth_getBlockReceipts 0x1406f40               # every receipt of a block
evm-proxy rpc eth eth_call '{"to":"0xTOKEN","data":"0x70a08231000000000000000000000000ADDRESS40HEX"}' latest
```

`rpc` prints the `result` as one line of JSON. A parameter that is valid JSON goes as it is (`false`,
`{...}`), anything else as a string (`0x...`, `latest`). **Block numbers and other quantities are hex
strings**: `0x1406f40`, not `21000000` (`printf '0x%x' 21000000`). Or pass all params at once:
`-p '["0x...", "latest"]'`.

Answers can be large (a block with transactions is megabytes), so send bulk output to a file and
look at it with `jq`.

## Logs and token transfers: `logs`

```bash
evm-proxy logs eth --from 21000000 --to 21010000 \
  -a 0xdac17f958d2ee523a2206206994597c13d831ec7 \
  -e 'Transfer(address,address,uint256)' \
  --topic2 0xRECIPIENT > transfers.jsonl
```

- One log per line, in block order. `--to` defaults to `latest`; `safe`, `finalized` and hex work.
- `-a` contract (repeatable), `-e` event signature → `topic0` (repeatable), `--topic1..3` (repeatable,
  any of them; an address is padded to 32 bytes). For ERC-20 `Transfer`, topic1 is the sender and
  topic2 the recipient; for "all transfers of an address" run it twice, with `--topic1` and with
  `--topic2`.
- The range is split into `--step` blocks (2000) fetched `-c` at a time (4); ranges the node finds
  too large are halved automatically. Do not split the range yourself.
- On success stderr says `blocks N-M: K logs`. If it stops early, the logs before the failed block are
  in the file and stderr says `continue with --from X --to M`: run that and append (`>>`).
- A log: `address`, `topics`, `data` (the non-indexed values, 32 bytes each), `blockNumber`,
  `transactionHash`, `logIndex` — numbers in hex. The amount of a Transfer is `data`.

There is no "transaction history of an address" in JSON-RPC: token movements come from `logs`;
native transfers need the blocks (`eth_getBlockByNumber ... true`) or traces.

## Many calls: `batch`

JSONL in (stdin or `-f FILE`), JSONL out in the order of completion. Match results by `id`.

```bash
seq -f %.0f 21000000 21000999 | python3 -c 'import sys, json
for n in sys.stdin: print(json.dumps({"id": int(n), "method": "eth_getBlockReceipts", "params": [hex(int(n))]}))' |
  evm-proxy batch --chain eth -c 20 > receipts.jsonl
```

- Call: `method` (required), `params` (array), `chain` (default `--chain`; one run can mix chains),
  `id` (any JSON, default: the line number).
- Result: `{"id":..,"chain":"eth","result":..}`, or `"error":{"kind","message","code","data"}`.
- `seq -f %.0f` matters: plain `seq` on macOS prints `2.1e+07`.
- Exit code 6 means some lines failed. Keep the rest and repeat only those:
  `jq -c 'select(.error) | .id' receipts.jsonl`.

For progress, `wc -l` the output file while it runs.

## Local endpoint: `serve`

`evm-proxy serve` listens on `http://127.0.0.1:8545` until stopped: POST JSON-RPC to
`/eth`, `/bsc`, `/56`, ...; `GET /` lists the chains. Use it for ethers, viem, web3.py, `cast --rpc-url`.
It has no authentication, so leave it on the loopback address.

## Errors

The result goes to stdout; the reason of a failure is one line of JSON on stderr:
`{"error":{"kind":"refused","message":"execution reverted","code":3,"data":"0x08c379a0..."}}`.

| Exit | Kind           | What to do                                                                  |
| ---- | -------------- | --------------------------------------------------------------------------- |
| 1    | `usage`        | fix the command or the input                                                |
| 2    | `refused`      | the node said no: read `message` (and `data` for a revert); retrying will not help |
| 3    | `no_endpoints` | the chain has no endpoints, or all rejected us: tell the user               |
| 4    | `rate_limited` | all endpoints are limited: wait, lower `-c`, or raise `--timeout`           |
| 5    | `network`      | retry later; after `eth_sendRawTransaction` first check if the tx got in    |
| 6    | `partial`      | some calls of a batch failed                                                |

Global flags go before the command: `evm-proxy --timeout 5m logs ...`. Rate limits and failing
endpoints are handled within `--timeout` (1m per request), so do not add your own sleeps or retries.

`endpoints validate` **deletes** endpoints that reject us. Run it only when the user asks;
`--dry-run` only reports.

## What exit code 0 still does not mean

- `null` — not found: an unknown tx hash, a receipt of a pending tx, a block beyond the head.
- `"0x"` from `eth_call` — the address has no code, or the function does not exist.
- A receipt with `"status":"0x0"` — the transaction is in a block but reverted.
- `eth_getBalance` of an address never used is `"0x0"`, not an error.

## Numbers

Everything is hex. When you show values to the user, `--dec` (on `rpc`, `batch`, `logs`) writes the
numbers in decimal: balances, block numbers, gas, `value`, `timestamp`, a 32-byte `eth_call` result;
hashes, addresses and log `data` stay hex. `--unit ether|gwei|wei|N` also divides a result that is one
number by the unit (`--unit 6` for a USDT `balanceOf`); objects keep their fields. `--dec` alone is still in base units (wei, token units), and `jq` rounds
decimal numbers above 2^53, so do arithmetic on hex in Python. Convert with Python, not `jq`, which loses precision above 2^53:

```bash
python3 -c 'import sys; print(int(sys.argv[1], 16))' 0x74bd3af8e9e167e647da0     # wei
python3 -c 'import sys; print(int(sys.argv[1], 16) / 10**18)' 0x74bd3af8e9e167e647da0
```

Native coins have 18 decimals; tokens their own (`decimals()` = `0x313ce567`; USDT and USDC have 6 on
Ethereum, 18 on BSC). Common selectors for `eth_call`: `balanceOf(address)` `0x70a08231`,
`totalSupply()` `0x18160ddd`, `symbol()` `0x95d89b41`. An address argument is padded to 32 bytes:
`000000000000000000000000` + its 40 hex digits.
