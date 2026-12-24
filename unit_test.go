package main

import (
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func kindOf(err error) string {
	if e, ok := errors.AsType[*Error](err); ok {
		return e.Kind
	}
	return ""
}

func TestJudge(t *testing.T) {
	get := Call{}
	logs := Call{logs: true}
	send := Call{sends: true}
	tests := []struct {
		status int
		body   string
		call   Call
		want   verdict
	}{
		{200, `{"jsonrpc":"2.0","id":1,"result":"0x1"}`, get, done},
		{200, `{"jsonrpc":"2.0","id":1,"error":{"code":3,"message":"execution reverted"}}`, get, done},
		{429, ``, get, rateLimited},
		{200, `{"jsonrpc":"2.0","id":1,"error":{"code":429,"message":"slow down"}}`, get, rateLimited},
		{200, `{"jsonrpc":"2.0","id":1,"error":{"code":-32005,"message":"daily request count exceeded, request rate limited"}}`, get, rateLimited},
		{200, `{"jsonrpc":"2.0","id":1,"error":{"code":-32005,"message":"project ID request rate exceeded"}}`, get, rateLimited},
		{200, `{"jsonrpc":"2.0","id":1,"error":{"code":-32005,"message":"query returned more than 10000 results"}}`, get, done},
		{400, `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"Log response size exceeded. You can make eth_getLogs requests with up to a 2K block range and no limit on the response size"}}`, get, done},
		{200, `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"Your app has exceeded its compute units per second capacity"}}`, get, rateLimited},
		{401, `{"message":"invalid api key"}`, get, rejected},
		{402, ``, get, rejected},
		{403, `{"error":"Unspecified origin not on whitelist"}`, get, rejected},
		{403, `{"error":"monthly capacity limit exceeded"}`, get, rateLimited},
		{500, `oops`, get, transient},
		{503, `rate limit`, get, rateLimited},
		{504, ``, get, transient},
		{504, ``, logs, done},
		{200, `<html>login</html>`, get, transient},
		{404, `not found`, get, done},
		{200, `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"header not found"}}`, get, transient},
		{200, `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"missing trie node abc"}}`, get, transient},
		{200, `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"query timeout exceeded"}}`, get, transient},
		{200, `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"query timeout exceeded"}}`, logs, done},
		{200, `[{"id":1,"result":"0x1"},{"id":2,"error":{"code":429,"message":"too many requests"}}]`, get, rateLimited},
		{200, `[{"id":1,"result":"0x1"},{"id":2,"error":{"code":429,"message":"too many requests"}}]`, send, done},
		{200, `{"message":"Unauthorized"}`, get, transient},
		{200, `{"jsonrpc":"2.0","id":1,"error":"plain text"}`, get, done},
		{200, `{"jsonrpc":"2.0","id":1,"error":{"code":3,"message":"execution reverted: quota exceeded"}}`, get, done},
		{200, `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"execution reverted: pool busy, try again"}}`, get, done},
		{200, `[]`, get, transient},
	}
	for _, tt := range tests {
		r := newResponse(tt.status, "", []byte(tt.body), "")
		if got := judge(r, tt.call); got != tt.want {
			t.Errorf("%d %s: got %d, want %d", tt.status, tt.body, got, tt.want)
		}
	}
}

func TestResponseErr(t *testing.T) {
	tests := []struct {
		status int
		body   string
		kind   string
		msg    string
	}{
		{200, `{"id":1,"result":null}`, "", ""},
		{200, `{"id":1,"error":{"code":-32000,"message":"nonce too low"}}`, kindRefused, "nonce too low"},
		{200, `{"id":1,"error":"plain"}`, kindRefused, "plain"},
		{200, `[{"id":1,"result":1},{"id":2,"error":{"code":1,"message":"x"}}]`, kindRefused, "1 of 2 calls failed, the first: x"},
		{200, `nope`, kindRefused, "not JSON-RPC"},
		{400, `{"id":1,"error":{"code":-32602,"message":"bad"}}`, kindRefused, "the node answered 400: bad"},
		{502, ``, kindNetwork, "Bad Gateway"},
	}
	for _, tt := range tests {
		err := newResponse(tt.status, "", []byte(tt.body), "").Err()
		if kindOf(err) != tt.kind || err != nil && !strings.Contains(err.Error(), tt.msg) {
			t.Errorf("%d %s: got %v", tt.status, tt.body, err)
		}
	}
}

// fakeTransport answers every request with answer, and records the URLs.
type fakeTransport struct {
	urls   []string
	answer func(url string, n int) (int, string, error)
}

func (f *fakeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.urls = append(f.urls, r.URL.String())
	status, body, err := f.answer(r.URL.String(), len(f.urls))
	if err != nil {
		return nil, err
	}
	rec := httptest.NewRecorder()
	rec.WriteHeader(status)
	_, _ = rec.WriteString(body)
	return rec.Result(), nil
}

func TestDoWaitsOutRateLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeTransport{answer: func(_ string, n int) (int, string, error) {
			if n <= 2 {
				return 429, ``, nil
			}
			return 200, `{"id":1,"result":"0x1"}`, nil
		}}
		c := newClient("eth", []string{"https://a.test/k"}, 0, time.Minute)
		c.http.Transport = f
		call, _ := methodCall(nil, "eth_chainId", nil)
		start := time.Now()
		resp, err := c.Do(t.Context(), call)
		if err != nil || resp.Err() != nil {
			t.Fatal(err)
		}
		if got := time.Since(start); got != 2*suspension {
			t.Errorf("took %s, want %s", got, 2*suspension)
		}
	})
}

func TestDoRespectsRPS(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeTransport{answer: func(string, int) (int, string, error) { return 200, `{"id":1,"result":1}`, nil }}
		c := newClient("eth", []string{"https://a.test/1", "https://b.test/2"}, 10, time.Minute)
		c.http.Transport = f
		call, _ := methodCall(nil, "eth_chainId", nil)
		start := time.Now()
		for range 6 {
			if _, err := c.Do(t.Context(), call); err != nil {
				t.Fatal(err)
			}
		}
		// 3 rounds at 10 rps per endpoint: the first is free.
		if got := time.Since(start); got != 200*time.Millisecond {
			t.Errorf("took %s, want 200ms", got)
		}
	})
}

func TestNetworkErrorsHideTheKey(t *testing.T) {
	const key = "s3cr3tk3y0123456789"
	f := &fakeTransport{answer: func(u string, _ int) (int, string, error) {
		return 0, "", errors.New("dial " + u + " failed")
	}}
	c := newClient("eth", []string{"https://user:" + key + "@a.test/v2/" + key + "?k=" + key}, 0, time.Second)
	c.http.Transport = f
	call, _ := methodCall(nil, "eth_chainId", nil)
	_, err := c.Do(t.Context(), call)
	if kindOf(err) != kindNetwork || strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "a.test") {
		t.Errorf("got %v", err)
	}
}

func TestAnswersHideTheKey(t *testing.T) {
	const key = "s3cr3tk3y0123456789"
	f := &fakeTransport{answer: func(string, int) (int, string, error) {
		return 400, `{"error":"unknown path /v2/` + key + `"}`, nil
	}}
	c := newClient("eth", []string{"https://a.test/v2/" + key}, 0, time.Second)
	c.http.Transport = f
	call, _ := methodCall(nil, "eth_chainId", nil)
	resp, err := c.Do(t.Context(), call)
	if err != nil || strings.Contains(string(resp.Body), key) {
		t.Errorf("got %v %s", err, resp.Body)
	}
}

func TestMaskURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://eth-mainnet.g.alchemy.com/v2/abcdefghijklmnop1234": "https://eth-mainnet.g.alchemy.com/…1234",
		"https://rpc.ankr.com/eth":                                  "https://rpc.ankr.com/…",
		"http://10.0.0.5:8545":                                      "http://10.0.0.5:8545",
		"http://10.0.0.5:8545/":                                     "http://10.0.0.5:8545",
		"https://u:p@node.test/":                                    "https://****@node.test",
		"https://lb.drpc.org/ogrpc?network=ethereum&dkey=KEY123456": "https://lb.drpc.org/…3456",
		"nope": "****",
	} {
		if got := maskURL(in); got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
}

func TestSecretsOf(t *testing.T) {
	got := secretsOf("https://u:pw@x.test/ethereum-mainnet/v2/abc123456789?dkey=K00000001&network=ethereum")
	for _, want := range []string{"abc123456789", "K00000001"} {
		if !strings.Contains(strings.Join(got, " "), want) {
			t.Errorf("%v has no %s", got, want)
		}
	}
	for _, not := range []string{"ethereum-mainnet", "v2", "ethereum", "pw"} {
		for _, s := range got {
			if s == not {
				t.Errorf("%v has %s", got, not)
			}
		}
	}
}

func TestLoadConfig(t *testing.T) {
	dir := t.TempDir()
	for text, wantErr := range map[string]string{
		"": "",
		"chains:\n  eth:\n    endpoints: [https://a.test/1]\n":                                                        "",
		"chains:\n  my-l2:\n    id: 777\n    endpoints: [https://a.test/1]\n":                                         "",
		"chains:\n  my-l2:\n    endpoints: [https://a.test/1]\n":                                                      "needs an id",
		"chains:\n  eth:\n    id: 56\n    endpoints: [https://a.test/1]\n":                                            "is chain 1",
		"chains:\n  eth:\n    endpoints: []\n":                                                                        "no endpoints",
		"chains:\n  eth:\n    endpoints: [ftp://a.test/1]\n":                                                          "not an http",
		"chains:\n  Eth:\n    id: 1\n    endpoints: [https://a.test/1]\n":                                             "chain name",
		"chains:\n  eth:\n    endpoints: [https://a.test/1]\n  main:\n    id: 1\n    endpoints: [https://b.test/1]\n": "same id",
		"chains:\n  eth:\n    endpoints: [https://a.test/1]\n  bsc:\n    endpoints: [https://a.test/1]\n":             "both",
		"chains:\n  \"56\":\n    id: 1\n    endpoints: [https://a.test/1]\n":                                          "must be the id",
		"chains:\n  \"777\":\n    id: 777\n    endpoints: [https://a.test/1]\n":                                       "",
		"rps: -1\n":    "negative",
		"unknown: 1\n": "unknown",
	} {
		path := filepath.Join(dir, "c.yaml")
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := loadConfig(path)
		if wantErr == "" && err != nil || wantErr != "" && (err == nil || !strings.Contains(err.Error(), wantErr)) {
			t.Errorf("%q: got %v, want %q", text, err, wantErr)
		}
	}
}

func TestEventTopic(t *testing.T) {
	const transfer = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"
	for _, sig := range []string{
		"Transfer(address,address,uint256)",
		" Transfer(address indexed from, address indexed to, uint value) ",
		"Transfer(address,address,uint)",
	} {
		if got, err := eventTopic(sig); err != nil || got != transfer {
			t.Errorf("%s: got %s, %v", sig, got, err)
		}
	}
	// Approval(address,address,uint256)
	if got, _ := eventTopic("Approval(address,address,uint256)"); got != "0x8c5be1e5ebec7d5bd14f71427d1e84f3dd0314c0f7b2291e5b200ac8c7c3b925" {
		t.Errorf("Approval: %s", got)
	}
	if got, _ := eventTopic("E((uint a, address)[] list, int[2])"); got != mustTopic(t, "E((uint256,address)[],int256[2])") {
		t.Errorf("tuple: %s", got)
	}
}

func mustTopic(t *testing.T, sig string) string {
	t.Helper()
	topic, err := eventTopic(sig)
	if err != nil {
		t.Fatal(err)
	}
	return topic
}

func TestServe(t *testing.T) {
	n := newNode(t, nil)
	cfg := Config{Chains: map[string]*ChainConfig{"eth": {ID: 1, Endpoints: []string{n.endpoint(goodKey)}}}}
	h := proxyHandler(newClientSet(cfg, time.Minute))

	do := func(method, target, body string, header map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, target, strings.NewReader(body))
		r.Host = "127.0.0.1:8545"
		for k, v := range header {
			if k == "Host" {
				r.Host = v
			} else {
				r.Header.Set(k, v)
			}
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	const chainID = `{"jsonrpc":"2.0","id":7,"method":"eth_chainId"}`
	tests := []struct {
		method, target, body string
		header               map[string]string
		status               int
		want                 string
	}{
		{"POST", "/eth", chainID, nil, 200, `"result":"0x1"`},
		{"POST", "/1", chainID, nil, 200, `"result":"0x1"`},
		{"POST", "/ethereum/", chainID, map[string]string{"Host": "localhost:8545"}, 200, `"result":"0x1"`},
		{"POST", "/eth", chainID, map[string]string{"Host": "[::1]:8545"}, 200, `"result":"0x1"`},
		{"GET", "/", "", nil, 200, `"url": "http://127.0.0.1:8545/eth"`},
		{"POST", "/bsc", chainID, nil, 503, `"id":7`},
		{"POST", "/nowhere", chainID, nil, 404, `"kind":"usage"`},
		{"POST", "/eth", `{oops`, nil, 400, `-32700`},
		{"GET", "/eth", ``, nil, 405, `POST`},
		{"POST", "/eth", chainID, map[string]string{"Origin": "https://evil.test"}, 403, `web pages`},
		{"POST", "/eth", chainID, map[string]string{"Host": "evil.test:8545"}, 403, `web pages`},
	}
	for _, tt := range tests {
		w := do(tt.method, tt.target, tt.body, tt.header)
		if w.Code != tt.status || !strings.Contains(w.Body.String(), tt.want) {
			t.Errorf("%s %s %v: %d %s", tt.method, tt.target, tt.header, w.Code, w.Body)
		}
	}
}

func TestRejectedEndpointComesBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rejecting := true
		f := &fakeTransport{answer: func(string, int) (int, string, error) {
			if rejecting {
				return 401, `{"message":"invalid api key"}`, nil
			}
			return 200, `{"id":1,"result":"0x1"}`, nil
		}}
		c := newClient("eth", []string{"https://a.test/k"}, 0, time.Minute)
		c.http.Transport = f
		call, _ := methodCall(nil, "eth_chainId", nil)
		if _, err := c.Do(t.Context(), call); kindOf(err) != kindNoEndpoints {
			t.Fatalf("got %v", err)
		}
		rejecting = false
		if _, err := c.Do(t.Context(), call); kindOf(err) != kindNoEndpoints {
			t.Errorf("right after: got %v", err)
		}
		time.Sleep(rejection)
		if resp, err := c.Do(t.Context(), call); err != nil || resp.Err() != nil {
			t.Errorf("after the pause: got %v", err)
		}
	})
}

func TestSingleResultNeedsOneAnswer(t *testing.T) {
	for _, body := range []string{`[]`, `[{"id":1,"result":1},{"id":2,"result":2}]`} {
		if _, err := newResponse(200, "", []byte(body), "").result(); kindOf(err) != kindRefused {
			t.Errorf("%s: got %v", body, err)
		}
	}
	if r, err := newResponse(200, "", []byte(`[{"id":1,"result":1}]`), "").result(); err != nil || string(r) != "1" {
		t.Errorf("got %s %v", r, err)
	}
}

func TestIsInvalid(t *testing.T) {
	for e, want := range map[*Error]bool{
		{Kind: kindNoEndpoints, Status: 401, Message: "x"}:                                              true,
		{Kind: kindNoEndpoints, Status: 402, Message: "x"}:                                              true,
		{Kind: kindNoEndpoints, Status: 403, Message: "the node answered 403: invalid API key"}:         true,
		{Kind: kindNoEndpoints, Status: 403, Message: "the node answered 403: origin not on whitelist"}: false,
		{Kind: kindNoEndpoints, Status: 403, Message: "<html>Just a moment...</html>"}:                  false,
		{Kind: kindNetwork, Status: 503, Message: "x"}:                                                  false,
	} {
		if got := isInvalid(e); got != want {
			t.Errorf("%+v: got %v", e, got)
		}
	}
}

func TestDecimalize(t *testing.T) {
	tests := []struct{ method, in, want string }{
		{"eth_getBalance", `"0xc872b0ebaa870"`, `3526318720985200`},
		{"eth_blockNumber", `"0x0"`, `0`},
		{"eth_getBalance", `"0x1fffffffffffffffffffffffffffffffffffffffffffffffffff"`, `51422017416287688817342786954917203280710495801049370729644031`},
		{"eth_call", `"0x0000000000000000000000000000000000000000000000000035deb64c8c4fd9"`, `15163048315342809`},
		{"eth_call", `"0x"`, `"0x"`},
		{"eth_call", `"0x0000000000000000000000000000000000000000000000000000000000000020000000000000000000000000000000000000000000000000000000000000000"`, `"0x0000000000000000000000000000000000000000000000000000000000000020000000000000000000000000000000000000000000000000000000000000000"`},
		{"eth_getCode", `"0x6080604052"`, `"0x6080604052"`},
		{"eth_sendRawTransaction", `"0xab12"`, `"0xab12"`},
		{"eth_getTransactionReceipt", `null`, `null`},
		{
			"eth_getBlockByNumber",
			`{"number":"0x10","hash":"0xabc","nonce":"0x0000000000000042","miner":"0x195a4b5583b2ab22c2a72ef4e8f618adb0e29845","transactions":[{"nonce":"0x9","value":"0xde0b6b3a7640000","input":"0x12","to":"0xf9575cc54fcf8ae3fb81705cfa500ae7d5bda55a","type":"0x2"}],"withdrawals":[{"index":"0x1","amount":"0x10","address":"0x195a4b5583b2ab22c2a72ef4e8f618adb0e29845"}]}`,
			`{"number":16,"hash":"0xabc","nonce":"0x0000000000000042","miner":"0x195a4b5583b2ab22c2a72ef4e8f618adb0e29845","transactions":[{"nonce":9,"value":1000000000000000000,"input":"0x12","to":"0xf9575cc54fcf8ae3fb81705cfa500ae7d5bda55a","type":2}],"withdrawals":[{"index":1,"amount":16,"address":"0x195a4b5583b2ab22c2a72ef4e8f618adb0e29845"}]}`,
		},
		{
			"eth_getLogs",
			`[{"address":"0xdac1","topics":["0xddf2"],"data":"0x0000000000000000000000000000000000000000000000000000000005f5e100","blockNumber":"0x195a54f","logIndex":"0x0","removed":false}]`,
			`[{"address":"0xdac1","topics":["0xddf2"],"data":"0x0000000000000000000000000000000000000000000000000000000005f5e100","blockNumber":26584399,"logIndex":0,"removed":false}]`,
		},
		{
			"eth_feeHistory",
			`{"oldestBlock":"0x10","baseFeePerGas":["0x1","0x2"],"gasUsedRatio":[0.5],"reward":[["0x3"],["0x4"]]}`,
			`{"oldestBlock":16,"baseFeePerGas":[1,2],"gasUsedRatio":[0.5],"reward":[[3],[4]]}`,
		},
		{"eth_getBlockByNumber", `{"status":"pending"}`, `{"status":"pending"}`},
	}
	for _, tt := range tests {
		if got := string(decimalize(tt.method, jsontext.Value(tt.in))); got != tt.want {
			t.Errorf("%s %s:\n got %s\nwant %s", tt.method, tt.in, got, tt.want)
		}
	}
}

func TestScale(t *testing.T) {
	tests := []struct {
		in       string
		decimals int
		want     string
	}{
		{"3526318720985200", 18, "0.0035263187209852"},
		{"1500000", 6, "1.5"},
		{"21481277", 6, "21.481277"},
		{"40000000", 6, "40"},
		{"0", 18, "0"},
		{"177915165", 9, "0.177915165"},
		{"1", 18, "0.000000000000000001"},
		{"51422017416287688817342786954917203280710495801049370729644031", 18, "51422017416287688817342786954917203280710495.801049370729644031"},
		{"123", 0, "123"},
		{`"0x"`, 18, `"0x"`},
		{`{"a":1}`, 18, `{"a":1}`},
		{"0.5", 18, "0.5"},
	}
	for _, tt := range tests {
		if got := string(scale(jsontext.Value(tt.in), tt.decimals)); got != tt.want {
			t.Errorf("%s / 10^%d: got %s, want %s", tt.in, tt.decimals, got, tt.want)
		}
	}
	for in, want := range map[string]int{"ether": 18, "ETH": 18, "gwei": 9, "wei": 0, "6": 6} {
		if got, err := parseUnit(in); err != nil || got != want {
			t.Errorf("%s: got %d, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "x", "-1", "78", "1.5"} {
		if _, err := parseUnit(in); kindOf(err) != kindUsage {
			t.Errorf("%q: got %v", in, err)
		}
	}
}
