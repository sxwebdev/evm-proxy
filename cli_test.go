package main

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Keys of the fake node: the last segment of an endpoint's path picks how it
// behaves.
const (
	goodKey    = "good0123456789abcdef"
	otherKey   = "othr0123456789abcdef"
	bscKey     = "bsc00123456789abcdef"
	deadKey    = "dead0123456789abcdef"
	limitedKey = "lmtd0123456789abcdef"
	downKey    = "down0123456789abcdef"
)

// fakeNode is a set of EVM endpoints on one server.
type fakeNode struct {
	url string

	mu   sync.Mutex
	seen []string // "key method"
}

type nodeCall struct {
	key    string
	Method string         `json:"method"`
	Params jsontext.Value `json:"params"`
}

// handle answers one call with a status and a body; nil falls back to std.
type handle func(c nodeCall) (int, string)

func newNode(t *testing.T, h handle) *fakeNode {
	t.Helper()
	n := &fakeNode{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
		body, _ := io.ReadAll(r.Body)
		answer := func(c nodeCall) (int, string) {
			c.key = key
			n.mu.Lock()
			n.seen = append(n.seen, key+" "+c.Method)
			n.mu.Unlock()
			if h != nil {
				if status, body := h(c); status != 0 {
					return status, body
				}
			}
			return std(c)
		}
		if jsontext.Value(body).Kind() == '[' {
			var calls []nodeCall
			_ = json.Unmarshal(body, &calls)
			var out []string
			for _, c := range calls {
				_, b := answer(c)
				out = append(out, b)
			}
			_, _ = io.WriteString(w, "["+strings.Join(out, ",")+"]")
			return
		}
		var c nodeCall
		if err := json.Unmarshal(body, &c); err != nil {
			w.WriteHeader(400)
			return
		}
		status, b := answer(c)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, b)
	}))
	t.Cleanup(srv.Close)
	n.url = srv.URL
	return n
}

func (n *fakeNode) endpoint(key string) string { return n.url + "/v2/" + key }

func (n *fakeNode) calls() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.seen...)
}

func result(v string) (int, string) {
	return 200, `{"jsonrpc":"2.0","id":1,"result":` + v + `}`
}

func rpcErr(code int, msg string) (int, string) {
	return 200, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"error":{"code":%d,"message":%q}}`, code, msg)
}

// std is a node of chain 1 (56 for bscKey) at block 100, whose blocks have one
// log each, and which answers at most 10 blocks of logs.
func std(c nodeCall) (int, string) {
	switch c.key {
	case deadKey:
		return 401, `{"message":"invalid api key"}`
	case limitedKey:
		return 429, `{"jsonrpc":"2.0","id":1,"error":{"code":429,"message":"Too Many Requests"}}`
	case downKey:
		return 503, `upstream unavailable`
	}
	switch c.Method {
	case "eth_chainId":
		if c.key == bscKey {
			return result(`"0x38"`)
		}
		return result(`"0x1"`)
	case "eth_blockNumber":
		return result(`"0x64"`)
	case "eth_getBlockByNumber":
		return result(`{"number":"0x64","hash":"0xabc"}`)
	case "eth_echo":
		return result(string(c.Params))
	case "eth_getLogs":
		from, to := logRange(c.Params)
		if to-from+1 > 10 {
			return rpcErr(-32005, "query returned more than 10000 results")
		}
		var logs []string
		for b := from; b <= to; b++ {
			logs = append(logs, fmt.Sprintf(`{"blockNumber":"0x%x","logIndex":"0x0"}`, b))
		}
		return result("[" + strings.Join(logs, ",") + "]")
	}
	return rpcErr(-32601, "the method "+c.Method+" does not exist")
}

func logRange(params jsontext.Value) (from, to uint64) {
	var p []struct {
		FromBlock string `json:"fromBlock"`
		ToBlock   string `json:"toBlock"`
	}
	_ = json.Unmarshal(params, &p)
	from, _ = parseUint(p[0].FromBlock)
	to, _ = parseUint(p[0].ToBlock)
	return from, to
}

// env is a config file of chains on fake nodes.
type env struct {
	t      *testing.T
	config string
}

func newEnv(t *testing.T, chains map[string][]string) *env {
	t.Helper()
	e := &env{t, filepath.Join(t.TempDir(), "config.yaml")}
	cfg := Config{Chains: map[string]*ChainConfig{}}
	for name, endpoints := range chains {
		k, _ := knownByName(name)
		cfg.Chains[name] = &ChainConfig{ID: k.ID, Endpoints: endpoints}
	}
	if len(chains) == 0 {
		cfg.Chains = nil
	}
	if err := saveConfig(e.config, cfg); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) run(stdin string, args ...string) (code int, stdout, stderr string) {
	e.t.Helper()
	var out, errOut bytes.Buffer
	args = append([]string{"evm-proxy", "--config", e.config}, args...)
	code = run(e.t.Context(), args, strings.NewReader(stdin), &out, &errOut)
	return code, out.String(), errOut.String()
}

func (e *env) load() Config {
	e.t.Helper()
	cfg, err := loadConfig(e.config)
	if err != nil {
		e.t.Fatal(err)
	}
	return cfg
}

func TestRPC(t *testing.T) {
	n := newNode(t, nil)
	e := newEnv(t, map[string][]string{"eth": {n.endpoint(goodKey)}})
	file := filepath.Join(t.TempDir(), "params.json")
	if err := os.WriteFile(file, []byte(`["f", 1]`), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		args []string
		want string
	}{
		{[]string{"rpc", "eth", "eth_blockNumber"}, `"0x64"`},
		{[]string{"rpc", "1", "eth_blockNumber"}, `"0x64"`},
		{[]string{"rpc", "ETHEREUM", "eth_blockNumber"}, `"0x64"`},
		{[]string{"rpc", "eth", "eth_echo", "0xAbC", "latest", "true", `{"to": "0x1"}`, "5", "", " "}, `["0xAbC","latest",true,{"to":"0x1"},5,""," "]`},
		{[]string{"rpc", "eth", "eth_echo", "-p", `[1, "a"]`}, `[1,"a"]`},
		{[]string{"rpc", "eth", "eth_echo", "-p", "@" + file}, `["f",1]`},
		{[]string{"rpc", "eth", "eth_echo", "-p", "-"}, `{"in":1}`},
		{[]string{"rpc", "eth", "eth_getBlockByNumber", "latest", "false"}, `{"number":"0x64","hash":"0xabc"}`},
	}
	for _, tt := range tests {
		code, out, errOut := e.run(`{"in": 1}`, tt.args...)
		if code != 0 || out != tt.want+"\n" || errOut != "" {
			t.Errorf("%v: code %d\n got %s want %s\nstderr %s", tt.args, code, out, tt.want, errOut)
		}
	}
}

func TestRaw(t *testing.T) {
	n := newNode(t, nil)
	e := newEnv(t, map[string][]string{"eth": {n.endpoint(goodKey)}})

	code, out, errOut := e.run(`[{"jsonrpc":"2.0","id":1,"method":"eth_chainId"},{"jsonrpc":"2.0","id":2,"method":"eth_blockNumber"}]`, "raw", "eth")
	if code != 0 || out != `[{"jsonrpc":"2.0","id":1,"result":"0x1"},{"jsonrpc":"2.0","id":1,"result":"0x64"}]`+"\n" || errOut != "" {
		t.Errorf("array: code %d\n%s%s", code, out, errOut)
	}
	// A JSON-RPC error is printed as it came, and is a refusal.
	code, out, errOut = e.run("", "raw", "eth", "-d", `{"jsonrpc":"2.0","id":1,"method":"nope"}`)
	if code != 2 || !strings.Contains(out, "does not exist") || !strings.Contains(errOut, `"code":-32601`) {
		t.Errorf("error: code %d\n%s%s", code, out, errOut)
	}
	code, _, errOut = e.run("", "raw", "eth", "-d", `[{"jsonrpc":"2.0","id":1,"method":"eth_chainId"},{"jsonrpc":"2.0","id":2,"method":"nope"}]`)
	if code != 2 || !strings.Contains(errOut, "1 of 2 calls failed") {
		t.Errorf("array with an error: code %d %s", code, errOut)
	}
}

func TestErrorsAndExitCodes(t *testing.T) {
	n := newNode(t, func(c nodeCall) (int, string) {
		switch c.Method {
		case "reverts":
			return 200, `{"jsonrpc":"2.0","id":1,"error":{"code":3,"message":"execution reverted","data":"0x08c379a0"}}`
		case "html":
			return 400, `<html>bad</html>`
		case "empty":
			return 200, `[]`
		}
		return 0, ""
	})
	e := newEnv(t, map[string][]string{"eth": {n.endpoint(goodKey)}})
	limited := newEnv(t, map[string][]string{"eth": {n.endpoint(limitedKey)}})
	dead := newEnv(t, map[string][]string{"eth": {n.endpoint(deadKey)}})
	down := newEnv(t, map[string][]string{"eth": {n.endpoint(downKey)}})
	unreachable := newEnv(t, map[string][]string{"eth": {"http://127.0.0.1:1/v2/" + goodKey}})
	empty := newEnv(t, nil)

	tests := []struct {
		env  *env
		args []string
		code int
		kind string
	}{
		{e, []string{"rpc", "eth", "reverts"}, 2, kindRefused},
		{e, []string{"rpc", "eth", "html"}, 2, kindRefused},
		{e, []string{"rpc", "eth", "nope"}, 2, kindRefused},
		{e, []string{"--timeout", "3s", "rpc", "eth", "empty"}, 2, kindRefused},
		{limited, []string{"--timeout", "1s", "rpc", "eth", "eth_blockNumber"}, 4, kindRateLimited},
		{dead, []string{"rpc", "eth", "eth_blockNumber"}, 3, kindNoEndpoints},
		{down, []string{"rpc", "eth", "eth_blockNumber"}, 5, kindNetwork},
		{unreachable, []string{"rpc", "eth", "eth_blockNumber"}, 5, kindNetwork},
		{empty, []string{"rpc", "eth", "eth_blockNumber"}, 3, kindNoEndpoints},
		{e, []string{"rpc", "bsc", "eth_blockNumber"}, 3, kindNoEndpoints},
		{empty, []string{"serve"}, 3, kindNoEndpoints},
		{empty, []string{"endpoints", "validate"}, 3, kindNoEndpoints},
		{e, []string{"rpc", "nowhere", "eth_blockNumber"}, 1, kindUsage},
		{e, []string{"rpc", "eth"}, 1, kindUsage},
		{e, []string{"rpc", "eth", "m", "x", "-p", "[]"}, 1, kindUsage},
		{e, []string{"rpc", "eth", "m", "-p", "5"}, 1, kindUsage},
		{e, []string{"rpc", "eth", "m", "-p", "{oops"}, 1, kindUsage},
		{e, []string{"raw", "eth", "-d", "[]"}, 1, kindUsage},
		{e, []string{"raw", "eth", "-d", `{"id":1}`}, 1, kindUsage},
		{e, []string{"raw", "eth", "-d", `"x"`}, 1, kindUsage},
		{e, []string{"raw"}, 1, kindUsage},
		{e, []string{"--timeout", "0s", "rpc", "eth", "m"}, 1, kindUsage},
		{e, []string{"logs", "eth"}, 1, kindUsage},
		{e, []string{"logs", "eth", "--from", "x"}, 1, kindUsage},
		{e, []string{"logs", "eth", "--from", "10", "--to", "5"}, 1, kindUsage},
		{e, []string{"logs", "eth", "--from", "1", "--step", "0"}, 1, kindUsage},
		{e, []string{"logs", "eth", "--from", "1", "-c", "0"}, 1, kindUsage},
		{e, []string{"logs", "eth", "--from", "1", "-a", "0x12"}, 1, kindUsage},
		{e, []string{"logs", "eth", "--from", "1", "--topic1", "0x12"}, 1, kindUsage},
		{e, []string{"logs", "eth", "--from", "1", "--event", "Transfer"}, 1, kindUsage},
		{e, []string{"batch", "-c", "0"}, 1, kindUsage},
		{e, []string{"batch", "--chain", "nowhere"}, 1, kindUsage},
		{e, []string{"batch", "-f", "/does/not/exist"}, 1, kindUsage},
		{e, []string{"serve", "-l", "nope"}, 1, kindUsage},
		{e, []string{"bogus"}, 1, kindUsage},
		{e, []string{"endpoints", "bogus"}, 1, kindUsage},
		{e, []string{"endpoints", "add"}, 1, kindUsage},
		{e, []string{"endpoints", "add", "ftp://x/y"}, 1, kindUsage},
		{e, []string{"endpoints", "add", "--no-check", "https://x/y"}, 1, kindUsage},
		{e, []string{"endpoints", "remove"}, 1, kindUsage},
		{e, []string{"endpoints", "remove", "eth/2"}, 1, kindUsage},
		{e, []string{"endpoints", "list", "a", "b"}, 1, kindUsage},
	}
	for _, tt := range tests {
		code, _, errOut := tt.env.run("", tt.args...)
		var got struct{ Error Error }
		if err := json.Unmarshal([]byte(errOut), &got, json.MatchCaseInsensitiveNames(true)); err != nil {
			t.Errorf("%v: stderr is not JSON: %s", tt.args, errOut)
		}
		if code != tt.code || got.Error.Kind != tt.kind {
			t.Errorf("%v: code %d, stderr %s; want %d %s", tt.args, code, errOut, tt.code, tt.kind)
		}
		// No key ever reaches the output.
		for _, key := range []string{goodKey, limitedKey, deadKey, downKey} {
			if strings.Contains(errOut, key) {
				t.Errorf("%v: stderr shows the key: %s", tt.args, errOut)
			}
		}
	}

	_, _, errOut := e.run("", "rpc", "eth", "reverts")
	if !strings.Contains(errOut, `"code":3`) || !strings.Contains(errOut, `"data":"0x08c379a0"`) {
		t.Errorf("revert: %s", errOut)
	}
}

func TestFailover(t *testing.T) {
	n := newNode(t, nil)
	e := newEnv(t, map[string][]string{"eth": {n.endpoint(deadKey), n.endpoint(downKey), n.endpoint(limitedKey), n.endpoint(goodKey)}})
	for range 5 {
		if code, out, errOut := e.run("", "rpc", "eth", "eth_blockNumber"); code != 0 || out != "\"0x64\"\n" {
			t.Fatalf("code %d %s %s", code, out, errOut)
		}
	}
}

func TestSendIsNotRepeated(t *testing.T) {
	n := newNode(t, nil)
	e := newEnv(t, map[string][]string{"eth": {n.endpoint(downKey)}})
	code, _, _ := e.run("", "rpc", "eth", "eth_sendRawTransaction", "0x02")
	if got := n.calls(); code != 5 || len(got) != 1 {
		t.Errorf("code %d, calls %v", code, got)
	}
	n2 := newNode(t, nil)
	e = newEnv(t, map[string][]string{"eth": {n2.endpoint(downKey)}})
	code, _, _ = e.run("", "rpc", "eth", "eth_blockNumber")
	if got := n2.calls(); code != 5 || len(got) != attempts {
		t.Errorf("code %d, calls %v", code, got)
	}
}

func TestBatch(t *testing.T) {
	n := newNode(t, nil)
	e := newEnv(t, map[string][]string{"eth": {n.endpoint(goodKey)}, "bsc": {n.endpoint(bscKey)}})
	in := `{"method":"eth_chainId"}

{"id":"b","chain":"bsc","method":"eth_chainId"}
{"id":3,"chain":56,"method":"eth_echo","params":[1]}
{"id":4,"chain":"polygon","method":"eth_chainId"}
{"id":5,"method":"nope"}
{"id":6,"method":"eth_echo","params":5}
{"id":7,"mthd":"x"}
not json
{"id":9,"chain":"nowhere","method":"eth_chainId"}
{"id":10,"chain":true,"method":"eth_chainId"}
{"id":null,"method":"eth_echo","params":null}`
	code, out, errOut := e.run(in, "batch", "--chain", "eth")
	if code != 6 || !strings.Contains(errOut, "7 of 11 requests failed") {
		t.Errorf("code %d, stderr %s", code, errOut)
	}
	got := map[string]string{}
	for line := range strings.Lines(out) {
		var r struct {
			ID jsontext.Value `json:"id"`
		}
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("%s: %s", line, err)
		}
		got[string(r.ID)] = strings.TrimSpace(line)
	}
	for id, want := range map[string]string{
		"1":   `{"id":1,"chain":"eth","result":"0x1"}`,
		`"b"`: `{"id":"b","chain":"bsc","result":"0x38"}`,
		"3":   `{"id":3,"chain":"bsc","result":[1]}`,
		"12":  `{"id":12,"chain":"eth","result":[]}`,
	} {
		if got[id] != want {
			t.Errorf("id %s: got %s, want %s", id, got[id], want)
		}
	}
	for id, kind := range map[string]string{"4": kindNoEndpoints, "5": kindRefused, "6": kindUsage, "8": kindUsage, "9": kindUsage, "10": kindUsage} {
		if !strings.Contains(got[id], `"kind":"`+kind+`"`) {
			t.Errorf("id %s: %s, want %s", id, got[id], kind)
		}
	}
	if !strings.Contains(got["5"], `"code":-32601`) {
		t.Errorf("id 5: %s", got["5"])
	}

	code, _, errOut = e.run(`{"method":"eth_chainId"}`, "batch")
	if code != 6 || !strings.Contains(errOut, "1 of 1") {
		t.Errorf("no chain: code %d %s", code, errOut)
	}
}

func TestBatchFromFile(t *testing.T) {
	n := newNode(t, nil)
	e := newEnv(t, map[string][]string{"eth": {n.endpoint(goodKey), n.endpoint(otherKey)}})
	file := filepath.Join(t.TempDir(), "in.jsonl")
	var in strings.Builder
	for i := range 200 {
		_, _ = fmt.Fprintf(&in, "{\"id\":%d,\"chain\":\"eth\",\"method\":\"eth_blockNumber\"}\n", i)
	}
	if err := os.WriteFile(file, []byte(in.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := e.run("", "batch", "-f", file, "-c", "20")
	if n := strings.Count(out, "\n"); code != 0 || n != 200 {
		t.Errorf("code %d, %d results, %s", code, n, errOut)
	}
}

func blocksOf(t *testing.T, out string) []uint64 {
	t.Helper()
	var blocks []uint64
	for line := range strings.Lines(out) {
		var l struct {
			BlockNumber string `json:"blockNumber"`
		}
		if err := json.Unmarshal([]byte(line), &l); err != nil {
			t.Fatalf("%s: %s", line, err)
		}
		b, _ := parseUint(l.BlockNumber)
		blocks = append(blocks, b)
	}
	return blocks
}

func TestLogs(t *testing.T) {
	var mu sync.Mutex
	var filters []string
	n := newNode(t, func(c nodeCall) (int, string) {
		if c.Method == "eth_getLogs" {
			mu.Lock()
			filters = append(filters, string(c.Params))
			mu.Unlock()
		}
		return 0, ""
	})
	e := newEnv(t, map[string][]string{"eth": {n.endpoint(goodKey), n.endpoint(otherKey)}})

	code, out, errOut := e.run("", "logs", "eth", "--from", "0x1", "--step", "64", "-c", "3",
		"-a", "0xdAC17F958D2ee523a2206206994597C13D831ec7", "-e", "Transfer(address indexed from, address indexed to, uint value)",
		"--topic2", "0x00000000000000000000000000000000000000AA")
	blocks := blocksOf(t, out)
	if code != 0 || len(blocks) != 100 || errOut != "blocks 1-100: 100 logs\n" {
		t.Fatalf("code %d, %d logs, %s", code, len(blocks), errOut)
	}
	for i, b := range blocks {
		if b != uint64(i+1) {
			t.Fatalf("log %d is of block %d: out of order", i, b)
		}
	}
	const filter = `"address":"0xdac17f958d2ee523a2206206994597c13d831ec7","fromBlock":"0x1","toBlock":"0x40","topics":["0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef",null,"0x00000000000000000000000000000000000000000000000000000000000000aa"]`
	if !slices.ContainsFunc(filters, func(f string) bool { return strings.Contains(f, filter) }) {
		t.Errorf("no filter of the first chunk: %v", filters)
	}
	// Once a range was too large the later chunks start smaller.
	if len(filters) > 40 {
		t.Errorf("%d requests for 100 blocks", len(filters))
	}
}

func TestLogsStopsAndNamesTheWayOn(t *testing.T) {
	n := newNode(t, func(c nodeCall) (int, string) {
		if c.Method == "eth_getLogs" {
			if from, to := logRange(c.Params); from <= 57 && 57 <= to {
				return rpcErr(-32000, "boom")
			}
		}
		return 0, ""
	})
	e := newEnv(t, map[string][]string{"eth": {n.endpoint(goodKey)}})
	code, out, errOut := e.run("", "logs", "eth", "--from", "1", "--to", "100", "--step", "8", "-c", "4")
	m := regexp.MustCompile(`continue with --from (\d+) --to 100`).FindStringSubmatch(errOut)
	if code != 2 || m == nil {
		t.Fatalf("code %d, stderr %s", code, errOut)
	}
	next, _ := strconv.Atoi(m[1])
	blocks := blocksOf(t, out)
	if next > 57 || len(blocks) != next-1 {
		t.Errorf("continue from %d after %d logs", next, len(blocks))
	}
	for i, b := range blocks {
		if b != uint64(i+1) {
			t.Fatalf("log %d is of block %d", i, b)
		}
	}
}

func TestEndpoints(t *testing.T) {
	n := newNode(t, nil)
	e := newEnv(t, nil)

	// Each endpoint is filed under the chain it serves.
	stdin := n.endpoint(goodKey) + "\n" + n.endpoint(bscKey) + ", " + n.endpoint(deadKey) + "\n"
	code, out, errOut := e.run(stdin, "endpoints", "add")
	if code != 6 || !strings.Contains(out, `"added": 2`) || !strings.Contains(out, `"state": "invalid"`) {
		t.Errorf("add: code %d\n%s%s", code, out, errOut)
	}
	cfg := e.load()
	if got := cfg.Chains["eth"]; got == nil || got.ID != 1 || len(got.Endpoints) != 1 {
		t.Errorf("eth: %+v", got)
	}
	if got := cfg.Chains["bsc"]; got == nil || got.ID != 56 {
		t.Errorf("bsc: %+v", got)
	}

	code, out, _ = e.run("", "endpoints", "add", "--chain", "eth", n.endpoint(bscKey), n.endpoint(goodKey))
	if code != 6 || !strings.Contains(out, `"state": "mismatch"`) || !strings.Contains(out, `"state": "exists"`) {
		t.Errorf("add --chain: code %d\n%s", code, out)
	}
	code, out, _ = e.run("", "endpoints", "add", "--chain", "eth", "--no-check", n.endpoint(otherKey))
	if code != 0 || !strings.Contains(out, `"added": 1`) {
		t.Errorf("add --no-check: code %d\n%s", code, out)
	}

	code, out, _ = e.run("", "endpoints", "list")
	for _, key := range []string{goodKey, bscKey, otherKey} {
		if strings.Contains(out, key) {
			t.Errorf("list shows a key:\n%s", out)
		}
	}
	if code != 0 || !strings.Contains(out, `"ref": "eth/2"`) || !strings.Contains(out, `"total": 3`) || !strings.Contains(out, "/…cdef") {
		t.Errorf("list: code %d\n%s", code, out)
	}

	code, out, _ = e.run("", "endpoints", "remove", "eth/1", n.endpoint(bscKey))
	if cfg := e.load(); code != 0 || !strings.Contains(out, `"removed": 2`) || cfg.Chains["bsc"] != nil || len(cfg.Chains["eth"].Endpoints) != 1 {
		t.Errorf("remove: code %d\n%s%+v", code, out, cfg.Chains)
	}
}

func TestEndpointsValidate(t *testing.T) {
	n := newNode(t, nil)
	e := newEnv(t, map[string][]string{"eth": {n.endpoint(goodKey), n.endpoint(bscKey), n.endpoint(deadKey), n.endpoint(limitedKey)}})

	code, out, _ := e.run("", "--timeout", "2s", "endpoints", "validate", "--dry-run")
	if code != 0 || !strings.Contains(out, `"mismatch": 1`) || len(e.load().Chains["eth"].Endpoints) != 4 {
		t.Errorf("dry run: code %d\n%s", code, out)
	}

	code, out, _ = e.run("", "--timeout", "2s", "endpoints", "validate")
	cfg := e.load()
	if code != 0 || !strings.Contains(out, `"moved": 1`) || !strings.Contains(out, `"invalid": 1`) || !strings.Contains(out, `"unknown": 1`) {
		t.Errorf("validate: code %d\n%s", code, out)
	}
	if got := cfg.Chains["eth"].Endpoints; len(got) != 2 || got[0] != n.endpoint(goodKey) || got[1] != n.endpoint(limitedKey) {
		t.Errorf("eth: %v", got)
	}
	if got := cfg.Chains["bsc"]; got == nil || len(got.Endpoints) != 1 {
		t.Errorf("bsc: %+v", got)
	}
	if _, err := os.Stat(e.config + ".bak"); err != nil {
		t.Error(err)
	}
}

func TestChains(t *testing.T) {
	n := newNode(t, nil)
	e := newEnv(t, map[string][]string{"eth": {n.endpoint(goodKey)}})
	code, out, _ := e.run("", "chains")
	var list []struct {
		Chain     string
		ID        uint64
		Endpoints int
	}
	if err := json.Unmarshal([]byte(out), &list, json.MatchCaseInsensitiveNames(true)); err != nil || code != 0 {
		t.Fatalf("code %d, %v\n%s", code, err, out)
	}
	if list[0].Chain != "eth" || list[0].ID != 1 || list[0].Endpoints != 1 || list[1].Endpoints != 0 {
		t.Errorf("%+v", list[:2])
	}
}

func TestLogsNullIsEmpty(t *testing.T) {
	n := newNode(t, func(c nodeCall) (int, string) {
		if c.Method == "eth_getLogs" {
			if from, _ := logRange(c.Params); from > 5 {
				return result("null")
			}
		}
		return 0, ""
	})
	e := newEnv(t, map[string][]string{"eth": {n.endpoint(goodKey)}})
	code, out, errOut := e.run("", "logs", "eth", "--from", "1", "--to", "10", "--step", "5")
	if code != 0 || len(blocksOf(t, out)) != 5 {
		t.Errorf("code %d\n%s%s", code, out, errOut)
	}
}

func TestBatchSurvivesEmptyAnswers(t *testing.T) {
	n := newNode(t, func(c nodeCall) (int, string) {
		if c.Method == "empty" {
			return 200, `[]`
		}
		return 0, ""
	})
	e := newEnv(t, map[string][]string{"eth": {n.endpoint(goodKey)}})
	code, out, _ := e.run(`{"method":"empty"}`+"\n"+`{"method":"eth_chainId"}`, "--timeout", "3s", "batch", "--chain", "eth")
	if code != 6 || strings.Count(out, "\n") != 2 || !strings.Contains(out, `"result":"0x1"`) {
		t.Errorf("code %d\n%s", code, out)
	}
}

func TestDec(t *testing.T) {
	n := newNode(t, nil)
	e := newEnv(t, map[string][]string{"eth": {n.endpoint(goodKey)}})
	if code, out, errOut := e.run("", "rpc", "--dec", "eth", "eth_blockNumber"); code != 0 || out != "100\n" {
		t.Errorf("rpc: code %d %s %s", code, out, errOut)
	}
	if code, out, _ := e.run(`{"id":1,"method":"eth_getBlockByNumber","params":["latest",false]}`, "batch", "--chain", "eth", "--dec"); code != 0 || out != `{"id":1,"chain":"eth","result":{"number":100,"hash":"0xabc"}}`+"\n" {
		t.Errorf("batch: code %d %s", code, out)
	}
	if code, out, _ := e.run("", "logs", "eth", "--from", "1", "--to", "2", "--dec"); code != 0 || out != `{"blockNumber":1,"logIndex":0}`+"\n"+`{"blockNumber":2,"logIndex":0}`+"\n" {
		t.Errorf("logs: code %d %s", code, out)
	}
}

func TestUnit(t *testing.T) {
	n := newNode(t, func(c nodeCall) (int, string) {
		if c.Method == "eth_getBalance" {
			return result(`"0xc872b0ebaa870"`)
		}
		return 0, ""
	})
	e := newEnv(t, map[string][]string{"eth": {n.endpoint(goodKey)}})
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"rpc", "--unit", "ether", "eth", "eth_getBalance", "0x1", "latest"}, "0.0035263187209852\n"},
		{[]string{"rpc", "--unit", "gwei", "eth", "eth_getBalance", "0x1", "latest"}, "3526318.7209852\n"},
		{[]string{"rpc", "--unit", "ether", "eth", "eth_getBlockByNumber", "latest", "false"}, `{"number":100,"hash":"0xabc"}` + "\n"},
	} {
		if code, out, errOut := e.run("", tt.args...); code != 0 || out != tt.want {
			t.Errorf("%v: code %d %s %s", tt.args, code, out, errOut)
		}
	}
	if code, out, _ := e.run(`{"id":1,"method":"eth_getBalance","params":["0x1","latest"]}`, "batch", "--chain", "eth", "--unit", "18"); code != 0 || out != `{"id":1,"chain":"eth","result":0.0035263187209852}`+"\n" {
		t.Errorf("batch: code %d %s", code, out)
	}
	for _, args := range [][]string{{"rpc", "--unit", "x", "eth", "eth_getBalance"}, {"batch", "--unit", "x"}} {
		if code, _, _ := e.run("", args...); code != 1 {
			t.Errorf("%v: code %d", args, code)
		}
	}
}
