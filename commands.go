package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/urfave/cli/v3"
	"golang.org/x/term"
)

const appDescription = `Sends JSON-RPC requests to your own endpoints of EVM chains, moving to another
endpoint of the chain when one is rate limited or down. Results go to stdout;
errors go to stderr as one line of JSON: {"error":{"kind":"...","message":"..."}}.

A chain is a name (eth, bsc, polygon, arbitrum, base, ...: see chains) or an id.

Examples:
  evm-proxy rpc eth eth_blockNumber
  evm-proxy rpc bsc eth_getBalance 0x... latest
  evm-proxy rpc eth eth_getTransactionReceipt 0x...
  evm-proxy logs eth --from 21000000 --to 21010000 -a 0xdac17f958d2ee523a2206206994597c13d831ec7 \
    --event 'Transfer(address,address,uint256)' > transfers.jsonl
  seq -f %.0f 21000000 21000099 | xargs printf '0x%x\n' |
    jq -R -c '{id: ., method: "eth_getBlockReceipts", params: [.]}' | evm-proxy batch --chain eth
  evm-proxy serve

Exit codes:
  0 ok             3 no_endpoints: the chain has none, or all were rejected
  1 usage          4 rate_limited: all endpoints are limited until the timeout
  2 refused        5 network: no endpoint answers, or they answer 5xx
                   6 partial: some requests failed`

type app struct {
	stdin          io.Reader
	stdout, stderr io.Writer
}

func newApp(stdin io.Reader, stdout, stderr io.Writer) *cli.Command {
	a := &app{stdin, stdout, stderr}
	root := &cli.Command{
		Name:        "evm-proxy",
		Usage:       "JSON-RPC to EVM chains through your own endpoints, with failover",
		Description: appDescription,
		Version:     appVersion(),
		Reader:      stdin,
		Writer:      stdout,
		ErrWriter:   stderr,
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "config", Usage: "config `FILE` (default: ~/.config/evm-proxy/config.yaml)", Sources: cli.EnvVars("EVM_PROXY_CONFIG")},
			&cli.DurationFlag{Name: "timeout", Value: time.Minute, Usage: "limit for one request, including waiting out rate limits and retries"},
		},
		Commands: []*cli.Command{
			{
				Name: "rpc", Usage: "call a method and print its result", ArgsUsage: "CHAIN METHOD [PARAM...]",
				Description: `Each PARAM that is valid JSON goes as it is (true, {"to":"0x..."}, 5), any other
text as a string (0x..., latest). Quantities are hex strings: 0x1406f40, not 21000000.
The result is printed as one line of JSON; a JSON-RPC error goes to stderr.`,
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "params", Aliases: []string{"p"}, Usage: "params as a JSON array, @FILE, or - for stdin, instead of PARAM arguments"},
					&cli.BoolFlag{Name: "dec", Usage: "write hex numbers (balances, block numbers, gas, ...) as decimal; hashes, addresses and data stay hex"},
					&cli.StringFlag{Name: "unit", Usage: "with a result that is one number: divide it by 10^decimals of `UNIT`: ether, gwei, wei, or a number such as 6 (USDT); implies --dec"},
				},
				Action: a.rpc,
			},
			{
				Name: "raw", Usage: "send a JSON-RPC request or an array of them and print the answer unchanged", ArgsUsage: "CHAIN",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "data", Aliases: []string{"d"}, Value: "-", Usage: "the request: `JSON`, @FILE, or - for stdin"},
				},
				Action: a.raw,
			},
			{
				Name: "logs", Usage: "all logs of a block range, as JSONL in block order", ArgsUsage: "CHAIN",
				Description: `Splits the range into chunks of --step blocks, fetches them in parallel and halves
a chunk the node finds too large. When it stops early, stderr names the --from to
continue with; the logs before that block are already written.`,
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "from", Usage: "first `BLOCK`: a number, 0x hex, or latest, safe, finalized", Required: true},
					&cli.StringFlag{Name: "to", Value: "latest", Usage: "last `BLOCK`, included"},
					&cli.StringSliceFlag{Name: "address", Aliases: []string{"a"}, Usage: "contract `ADDRESS` (repeatable: any of them)"},
					&cli.StringSliceFlag{Name: "event", Aliases: []string{"e"}, Usage: "event `SIGNATURE` for topic0, like 'Transfer(address,address,uint256)' (repeatable)"},
					&cli.StringSliceFlag{Name: "topic0", Usage: "`TOPIC` at position 0 (repeatable: any of them)"},
					&cli.StringSliceFlag{Name: "topic1", Usage: "`TOPIC` at position 1; an address is padded to 32 bytes"},
					&cli.StringSliceFlag{Name: "topic2", Usage: "`TOPIC` at position 2"},
					&cli.StringSliceFlag{Name: "topic3", Usage: "`TOPIC` at position 3"},
					&cli.Uint64Flag{Name: "step", Value: 2000, Usage: "`BLOCKS` per request"},
					&cli.IntFlag{Name: "concurrency", Aliases: []string{"c"}, Value: 4, Usage: "requests in flight"},
					&cli.BoolFlag{Name: "dec", Usage: "write hex numbers (balances, block numbers, gas, ...) as decimal; hashes, addresses and data stay hex"},
				},
				Action: a.logs,
			},
			{
				Name: "batch", Usage: "run many calls in parallel: JSONL in, JSONL out",
				Description: `Input, one call per line; chain falls back to --chain:
  {"id":1,"chain":"eth","method":"eth_getBlockByNumber","params":["0x1406f40",false]}
  {"id":"b","chain":56,"method":"eth_blockNumber"}

Output, one line per call in the order of completion; id is the line number
when the call has none:
  {"id":1,"chain":"eth","result":{...}}
  {"id":"b","chain":"bsc","error":{"kind":"refused","message":"...","code":-32000}}`,
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "chain", Usage: "`CHAIN` of the lines that name none"},
					&cli.StringFlag{Name: "file", Aliases: []string{"f"}, Value: "-", Usage: "read calls from `FILE` (-: stdin)"},
					&cli.IntFlag{Name: "concurrency", Aliases: []string{"c"}, Value: 10, Usage: "calls in flight"},
					&cli.BoolFlag{Name: "dec", Usage: "write hex numbers (balances, block numbers, gas, ...) as decimal; hashes, addresses and data stay hex"},
					&cli.StringFlag{Name: "unit", Usage: "with a result that is one number: divide it by 10^decimals of `UNIT`: ether, gwei, wei, or a number such as 6 (USDT); implies --dec"},
				},
				Action: a.batch,
			},
			{
				Name: "serve", Usage: "run a local JSON-RPC proxy: POST /<chain>",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "listen", Aliases: []string{"l"}, Value: "127.0.0.1:8545", Usage: "`ADDRESS` to listen on; anyone who can reach it uses your endpoints"},
				},
				Action: a.serve,
			},
			{
				Name: "chains", Usage: "list the chain names and ids, and how many endpoints each has",
				Action: a.chains,
			},
			{
				Name: "endpoints", Usage: "manage the endpoints",
				Commands: []*cli.Command{
					{
						Name: "add", ArgsUsage: "[URL...]",
						Usage: "add endpoints, filed under the chain each one serves; without arguments asks for them, keeping them out of the shell history",
						Flags: []cli.Flag{
							&cli.StringFlag{Name: "chain", Usage: "only accept endpoints of `CHAIN`"},
							&cli.BoolFlag{Name: "no-check", Usage: "do not ask the endpoints for their chain id; needs --chain"},
						},
						Action: a.endpointsAdd,
					},
					{Name: "list", Usage: "print the config path and the masked endpoints", ArgsUsage: "[CHAIN]", Action: a.endpointsList},
					{Name: "remove", Usage: "remove endpoints, given as CHAIN/N of the list or as URLs", ArgsUsage: "REF...", Action: a.endpointsRemove},
					{
						Name: "validate", ArgsUsage: "[CHAIN]",
						Usage:  "check every endpoint: remove those that reject us, move those that serve another chain",
						Flags:  []cli.Flag{&cli.BoolFlag{Name: "dry-run", Usage: "only report"}},
						Action: a.endpointsValidate,
					},
				},
			},
		},
	}
	setup(root)
	return root
}

// setup applies what urfave/cli does not inherit, and keeps usage errors and
// unknown commands out of stdout.
func setup(cmd *cli.Command) {
	cmd.DisableSliceFlagSeparator = true
	cmd.ExitErrHandler = func(context.Context, *cli.Command, error) {}
	cmd.OnUsageError = func(_ context.Context, cmd *cli.Command, err error, _ bool) error {
		return errorf(kindUsage, "%s: %s", cmd.FullName(), err)
	}
	if cmd.Action == nil {
		cmd.Action = func(_ context.Context, cmd *cli.Command) error {
			if cmd.Args().Present() {
				return errorf(kindUsage, "%s: unknown command %q", cmd.FullName(), cmd.Args().First())
			}
			return cli.ShowSubcommandHelp(cmd)
		}
	}
	for _, sub := range cmd.Commands {
		setup(sub)
	}
}

// version is set by release builds: -ldflags "-X main.version=v1.2.3".
var version string

func appVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "devel"
}

func (a *app) rpc(ctx context.Context, cmd *cli.Command) error {
	args := cmd.Args().Slice()
	if len(args) < 2 {
		return errorf(kindUsage, "expected CHAIN METHOD [PARAM...]")
	}
	unit, decimals := cmd.String("unit"), 0
	if unit != "" {
		var err error
		if decimals, err = parseUnit(unit); err != nil {
			return err
		}
	}
	params := paramsOf(args[2:])
	if p := cmd.String("params"); p != "" {
		if len(args) > 2 {
			return errorf(kindUsage, "give the params either as arguments or with --params")
		}
		data, err := a.readJSON("--params", p)
		if err != nil {
			return err
		}
		if params = data; params.Kind() != '[' && params.Kind() != '{' {
			return errorf(kindUsage, "--params must be a JSON array or object")
		}
	}
	call, err := methodCall(nil, args[1], params)
	if err != nil {
		return err
	}
	c, err := a.client(cmd, args[0])
	if err != nil {
		return err
	}
	resp, err := c.Do(ctx, call)
	if err != nil {
		return err
	}
	result, err := resp.result()
	if err != nil {
		return err
	}
	out := jsonBody(result)
	if cmd.Bool("dec") || unit != "" {
		out = scale(decimalize(args[1], out), decimals)
	}
	return a.line(out)
}

// paramsOf turns PARAM arguments into a JSON array.
func paramsOf(args []string) jsontext.Value {
	buf := []byte{'['}
	for i, arg := range args {
		if i > 0 {
			buf = append(buf, ',')
		}
		if v := jsontext.Value(arg); strings.TrimSpace(arg) != "" && v.IsValid(lenient) {
			buf = append(buf, jsonBody(v)...)
		} else {
			buf, _ = jsontext.AppendQuote(buf, strings.ToValidUTF8(arg, "�"))
		}
	}
	return append(buf, ']')
}

func (a *app) raw(ctx context.Context, cmd *cli.Command) error {
	if cmd.Args().Len() != 1 {
		return errorf(kindUsage, "expected exactly one CHAIN, got %d arguments", cmd.Args().Len())
	}
	body, err := a.readJSON("--data", cmd.String("data"))
	if err != nil {
		return err
	}
	call, err := newCall(body)
	if err != nil {
		return err
	}
	c, err := a.client(cmd, cmd.Args().First())
	if err != nil {
		return err
	}
	resp, err := c.Do(ctx, call)
	if err != nil {
		return err
	}
	body = resp.Body
	if len(body) > 0 && body[len(body)-1] != '\n' {
		body = append(body, '\n')
	}
	if _, err := a.stdout.Write(body); err != nil {
		return err
	}
	return resp.Err()
}

func (a *app) logs(ctx context.Context, cmd *cli.Command) error {
	if cmd.Args().Len() != 1 {
		return errorf(kindUsage, "expected exactly one CHAIN, got %d arguments", cmd.Args().Len())
	}
	opts := logsOptions{step: cmd.Uint64("step"), concurrency: cmd.Int("concurrency"), dec: cmd.Bool("dec")}
	if opts.step == 0 {
		return errorf(kindUsage, "--step must be positive")
	}
	if opts.concurrency < 1 {
		return errorf(kindUsage, "--concurrency must be positive")
	}
	for _, s := range cmd.StringSlice("address") {
		addr, err := normalizeAddress(s)
		if err != nil {
			return err
		}
		opts.filter.Addresses = append(opts.filter.Addresses, addr)
	}
	for _, sig := range cmd.StringSlice("event") {
		topic, err := eventTopic(sig)
		if err != nil {
			return err
		}
		opts.filter.Topics[0] = append(opts.filter.Topics[0], topic)
	}
	for i := range opts.filter.Topics {
		for _, s := range cmd.StringSlice("topic" + strconv.Itoa(i)) {
			topic, err := normalizeTopic(s)
			if err != nil {
				return err
			}
			opts.filter.Topics[i] = append(opts.filter.Topics[i], topic)
		}
	}

	c, err := a.client(cmd, cmd.Args().First())
	if err != nil {
		return err
	}
	if opts.from, err = blockNumber(ctx, c, "--from", cmd.String("from")); err != nil {
		return err
	}
	if opts.to, err = blockNumber(ctx, c, "--to", cmd.String("to")); err != nil {
		return err
	}
	if opts.from > opts.to {
		return errorf(kindUsage, "--from %d is after --to %d", opts.from, opts.to)
	}

	count, next, err := fetchLogs(ctx, c, a.stdout, opts)
	if err != nil {
		_, _ = fmt.Fprintf(a.stderr, "stopped before block %d: continue with --from %d --to %d\n", next, next, opts.to)
		return err
	}
	_, _ = fmt.Fprintf(a.stderr, "blocks %d-%d: %s\n", opts.from, opts.to, plural(count, "log"))
	return nil
}

// blockNumber reads a block number, asking the node for a tag.
func blockNumber(ctx context.Context, c *Client, flag, value string) (uint64, error) {
	switch value {
	case "latest", "safe", "finalized":
	default:
		n, ok := parseUint(value)
		if !ok {
			return 0, errorf(kindUsage, "%s must be a block number or latest, safe, finalized; got %q", flag, value)
		}
		return n, nil
	}
	call, err := methodCall(nil, "eth_getBlockByNumber", jsontext.Value(`["`+value+`",false]`))
	if err != nil {
		return 0, err
	}
	resp, err := c.Do(ctx, call)
	if err != nil {
		return 0, err
	}
	result, err := resp.result()
	if err != nil {
		return 0, err
	}
	var block struct {
		Number string `json:"number"`
	}
	_ = json.Unmarshal(result, &block, lenient)
	n, ok := parseUint(block.Number)
	if !ok {
		return 0, errorf(kindRefused, "the %s block has no number: %.200s", value, jsonBody(result))
	}
	return n, nil
}

func (a *app) batch(ctx context.Context, cmd *cli.Command) error {
	if cmd.Int("concurrency") < 1 {
		return errorf(kindUsage, "--concurrency must be positive")
	}
	opts := batchOptions{chain: cmd.String("chain"), concurrency: cmd.Int("concurrency"), dec: cmd.Bool("dec")}
	if unit := cmd.String("unit"); unit != "" {
		var err error
		if opts.decimals, err = parseUnit(unit); err != nil {
			return err
		}
		opts.dec = true
	}
	clients, err := a.clients(cmd)
	if err != nil {
		return err
	}
	if chain := cmd.String("chain"); chain != "" {
		if _, err := clients.get(chain); err != nil {
			return err
		}
	}
	in := a.stdin
	if name := cmd.String("file"); name != "-" {
		f, err := os.Open(name)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		in = f
	}
	return runBatch(ctx, clients, in, a.stdout, opts)
}

func (a *app) serve(ctx context.Context, cmd *cli.Command) error {
	clients, err := a.clients(cmd)
	if err != nil {
		return err
	}
	if len(clients.cfg.Chains) == 0 {
		return errorf(kindNoEndpoints, "no endpoints: add them with `evm-proxy endpoints add`")
	}
	return serve(ctx, clients, cmd.String("listen"), a.stderr)
}

func (a *app) chains(_ context.Context, cmd *cli.Command) error {
	_, cfg, err := config(cmd)
	if err != nil {
		return err
	}
	type chain struct {
		knownChain
		Endpoints int `json:"endpoints"`
	}
	var list []chain
	listed := map[uint64]bool{}
	for _, k := range knownChains {
		ch := chain{knownChain: k}
		if name, cc := cfg.byID(k.ID); cc != nil {
			ch.Endpoints = len(cc.Endpoints)
			if name != k.Name {
				ch.Aliases = append([]string{name}, ch.Aliases...)
			}
		}
		list = append(list, ch)
		listed[k.ID] = true
	}
	for _, name := range cfg.names() {
		if cc := cfg.Chains[name]; !listed[cc.ID] {
			list = append(list, chain{knownChain{Name: name, ID: cc.ID}, len(cc.Endpoints)})
		}
	}
	return a.print(list)
}

func (a *app) endpointsAdd(ctx context.Context, cmd *cli.Command) error {
	urls := cmd.Args().Slice()
	if len(urls) == 0 {
		text, err := a.readSecret(ctx)
		if err != nil {
			return err
		}
		urls = []string{text}
	}
	urls = strings.FieldsFunc(strings.Join(urls, "\n"), func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	urls = slices.Compact(urls)
	if len(urls) == 0 {
		return errorf(kindUsage, "no endpoints given")
	}
	for _, u := range urls {
		if err := checkEndpoint(u); err != nil {
			return err
		}
	}

	path, cfg, err := config(cmd)
	if err != nil {
		return err
	}
	var want uint64
	if ref := cmd.String("chain"); ref != "" {
		if _, cc, err := cfg.resolve(ref); err == nil {
			want = cc.ID
		} else if id, ok := chainIDOf(strings.ToLower(ref)); ok {
			want = id
		} else {
			return err
		}
	}

	var checks []endpointCheck
	if cmd.Bool("no-check") {
		if want == 0 {
			return errorf(kindUsage, "--no-check needs --chain")
		}
		for _, u := range urls {
			checks = append(checks, endpointCheck{Endpoint: maskURL(u), url: u, ID: want, State: stateValid})
		}
	} else {
		timeout, err := timeoutOf(cmd)
		if err != nil {
			return err
		}
		checks = checkEndpoints(ctx, urls, min(timeout, checkTimeout))
		if ctx.Err() != nil {
			return errorf(kindPartial, "interrupted, no endpoints were added")
		}
	}

	added, failed := 0, 0
	for i := range checks {
		check := &checks[i]
		if check.State != stateValid {
			failed++
			continue
		}
		if want != 0 && check.ID != want {
			check.State = stateMismatch
			check.Detail = fmt.Sprintf("serves chain %d, not %d", check.ID, want)
			failed++
			continue
		}
		if name, _ := cfg.chainOf(check.url); name != "" {
			check.Chain, check.State = name, stateExists
			continue
		}
		cfg.addEndpoint(check.ID, check.url)
		check.Chain, check.State = cfg.nameFor(check.ID), stateAdded
		added++
	}
	if added > 0 {
		if err := saveConfig(path, cfg); err != nil {
			return err
		}
	}
	if err := a.print(struct {
		Added     int             `json:"added"`
		Endpoints []endpointCheck `json:"endpoints"`
	}{added, checks}); err != nil {
		return err
	}
	if failed > 0 {
		return errorf(kindPartial, "%d of %d endpoints were not added", failed, len(checks))
	}
	return nil
}

// readSecret asks for the endpoints on a terminal, and reads all of stdin
// otherwise.
func (a *app) readSecret(ctx context.Context) (string, error) {
	if f, ok := a.stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		return promptHidden(ctx, f, a.stderr, "Paste endpoint URLs (spaces or new lines, input is hidden) and press Enter: ")
	}
	data, err := io.ReadAll(a.stdin)
	return string(data), err
}

type listedEndpoint struct {
	Ref string `json:"ref"`
	URL string `json:"url"` // masked
}

type listedChain struct {
	Chain     string           `json:"chain"`
	ID        uint64           `json:"id"`
	RPS       int              `json:"rps,omitzero"`
	Endpoints []listedEndpoint `json:"endpoints"`
}

func (a *app) endpointsList(_ context.Context, cmd *cli.Command) error {
	path, cfg, err := config(cmd)
	if err != nil {
		return err
	}
	names := cfg.names()
	if cmd.Args().Len() > 1 {
		return errorf(kindUsage, "expected at most one CHAIN")
	}
	if ref := cmd.Args().First(); ref != "" {
		name, _, err := cfg.resolve(ref)
		if err != nil {
			return err
		}
		names = []string{name}
	}
	chains := []listedChain{}
	total := 0
	for _, name := range names {
		cc := cfg.Chains[name]
		lc := listedChain{Chain: name, ID: cc.ID, RPS: cfg.rps(cc)}
		for i, e := range cc.Endpoints {
			lc.Endpoints = append(lc.Endpoints, listedEndpoint{name + "/" + strconv.Itoa(i+1), maskURL(e)})
		}
		total += len(cc.Endpoints)
		chains = append(chains, lc)
	}
	return a.print(struct {
		Config string        `json:"config"`
		Total  int           `json:"total"`
		Chains []listedChain `json:"chains"`
	}{path, total, chains})
}

func (a *app) endpointsRemove(_ context.Context, cmd *cli.Command) error {
	if !cmd.Args().Present() {
		return errorf(kindUsage, "expected at least one CHAIN/N or URL")
	}
	path, cfg, err := config(cmd)
	if err != nil {
		return err
	}
	// Resolve every ref before removing any: removing shifts the numbers.
	var urls []string
	for _, ref := range cmd.Args().Slice() {
		u, err := cfg.endpointOf(ref)
		if err != nil {
			return err
		}
		urls = append(urls, u)
	}
	removed := 0
	for _, u := range urls {
		if cfg.removeEndpoint(u) {
			removed++
		}
	}
	if err := saveConfig(path, cfg); err != nil {
		return err
	}
	total := 0
	for _, cc := range cfg.Chains {
		total += len(cc.Endpoints)
	}
	return a.print(struct {
		Removed int `json:"removed"`
		Total   int `json:"total"`
	}{removed, total})
}

// endpointOf finds the endpoint that ref names: CHAIN/N of the list, or the URL.
func (cfg *Config) endpointOf(ref string) (string, error) {
	if name, cc := cfg.chainOf(ref); cc != nil && name != "" {
		return ref, nil
	}
	chain, n, ok := strings.Cut(ref, "/")
	if i, err := strconv.Atoi(n); ok && err == nil && !strings.Contains(chain, ":") {
		if _, cc, err := cfg.resolve(chain); err == nil && i >= 1 && i <= len(cc.Endpoints) {
			return cc.Endpoints[i-1], nil
		}
	}
	return "", errorf(kindUsage, "no endpoint %s: give CHAIN/N as `evm-proxy endpoints list` shows it, or the whole URL", maskURL(ref))
}

func (a *app) endpointsValidate(ctx context.Context, cmd *cli.Command) error {
	path, cfg, err := config(cmd)
	if err != nil {
		return err
	}
	names := cfg.names()
	if cmd.Args().Len() > 1 {
		return errorf(kindUsage, "expected at most one CHAIN")
	}
	if ref := cmd.Args().First(); ref != "" {
		name, _, err := cfg.resolve(ref)
		if err != nil {
			return err
		}
		names = []string{name}
	}
	var urls []string
	for _, name := range names {
		urls = append(urls, cfg.Chains[name].Endpoints...)
	}
	if len(urls) == 0 {
		return errorf(kindNoEndpoints, "no endpoints: add them with `evm-proxy endpoints add`")
	}
	timeout, err := timeoutOf(cmd)
	if err != nil {
		return err
	}

	checks := checkEndpoints(ctx, urls, min(timeout, checkTimeout))
	if ctx.Err() != nil {
		return errorf(kindPartial, "interrupted, nothing was changed")
	}
	// Reads the config again: it may have changed during the check.
	if path, cfg, err = config(cmd); err != nil {
		return err
	}
	count := map[string]int{}
	changed := false
	for i := range checks {
		check := &checks[i]
		name, cc := cfg.chainOf(check.url)
		if cc == nil {
			check.State, check.Detail = stateUnknown, "removed from the config during the check"
			count[check.State]++
			continue
		}
		check.Chain = name
		if check.State == stateValid && check.ID != cc.ID {
			check.State = stateMismatch
			check.Detail = fmt.Sprintf("serves chain %d, not %d", check.ID, cc.ID)
		}
		if cmd.Bool("dry-run") {
			count[check.State]++
			continue
		}
		switch check.State {
		case stateInvalid:
			cfg.removeEndpoint(check.url)
			changed = true
		case stateMismatch:
			cfg.removeEndpoint(check.url)
			cfg.addEndpoint(check.ID, check.url)
			check.State, check.Detail = stateMoved, "to "+cfg.nameFor(check.ID)+": "+check.Detail
			changed = true
		}
		count[check.State]++
	}

	backup := ""
	if changed {
		// The node may be wrong, and the URLs may exist nowhere else.
		if backup, err = backupConfig(path); err != nil {
			return err
		}
		if err := saveConfig(path, cfg); err != nil {
			return err
		}
	}
	return a.print(struct {
		Valid     int             `json:"valid"`
		Invalid   int             `json:"invalid"`
		Mismatch  int             `json:"mismatch,omitzero"`
		Moved     int             `json:"moved,omitzero"`
		Unknown   int             `json:"unknown"`
		Backup    string          `json:"backup,omitzero"`
		Endpoints []endpointCheck `json:"endpoints"`
	}{count[stateValid], count[stateInvalid], count[stateMismatch], count[stateMoved], count[stateUnknown], backup, checks})
}

func (a *app) print(v any) error {
	if err := json.MarshalWrite(a.stdout, v, jsontext.WithIndent("  ")); err != nil {
		return err
	}
	_, err := fmt.Fprintln(a.stdout)
	return err
}

func (a *app) line(v jsontext.Value) error {
	_, err := a.stdout.Write(append(v, '\n'))
	return err
}

// readJSON resolves a flag that takes JSON, @FILE or - for stdin.
func (a *app) readJSON(flag, value string) (jsontext.Value, error) {
	data := []byte(value)
	var err error
	if name, isFile := strings.CutPrefix(value, "@"); value == "-" || value == "@-" {
		data, err = io.ReadAll(a.stdin)
	} else if isFile {
		data, err = os.ReadFile(name)
	}
	if err != nil {
		return nil, err
	}
	if !jsontext.Value(data).IsValid(lenient) {
		return nil, errorf(kindUsage, "%s is not valid JSON", flag)
	}
	return jsonBody(data), nil
}

func config(cmd *cli.Command) (string, Config, error) {
	path := cmd.String("config")
	if path == "" {
		var err error
		if path, err = defaultConfigPath(); err != nil {
			return "", Config{}, err
		}
	}
	cfg, err := loadConfig(path)
	return path, cfg, err
}

func (a *app) clients(cmd *cli.Command) (*clientSet, error) {
	_, cfg, err := config(cmd)
	if err != nil {
		return nil, err
	}
	timeout, err := timeoutOf(cmd)
	if err != nil {
		return nil, err
	}
	return newClientSet(cfg, timeout), nil
}

func (a *app) client(cmd *cli.Command, chain string) (*Client, error) {
	clients, err := a.clients(cmd)
	if err != nil {
		return nil, err
	}
	return clients.get(chain)
}

func timeoutOf(cmd *cli.Command) (time.Duration, error) {
	timeout := cmd.Duration("timeout")
	if timeout <= 0 {
		return 0, errorf(kindUsage, "--timeout must be positive")
	}
	return timeout, nil
}
