package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const maxServeBody = 10 << 20

// JSON-RPC error codes of the proxy's own errors.
const (
	codeParse    = -32700
	codeInvalid  = -32600
	codeInternal = -32603
)

// proxyHandler forwards POST /<chain> to the endpoints of the chain, and lists
// the chains at GET /.
func proxyHandler(clients *clientSet) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A web page can make the browser send requests to a local address: one
		// with an Origin, or one by a name it controls (DNS rebinding).
		if r.Header.Get("Origin") != "" || !localHost(r.Host) {
			writeError(w, http.StatusForbidden, nil, codeInvalid, errorf(kindUsage, "requests from web pages are not served"))
			return
		}
		chain := strings.Trim(r.URL.Path, "/")
		if chain == "" && r.Method == http.MethodGet {
			listChains(w, r, clients.cfg)
			return
		}
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, nil, codeInvalid, errorf(kindUsage, "POST a JSON-RPC request to /<chain>; GET / lists the chains"))
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxServeBody))
		if err != nil {
			writeError(w, http.StatusBadRequest, nil, codeInvalid, errorf(kindUsage, "read request: %s", err))
			return
		}
		call, err := newCall(body)
		if err != nil {
			writeError(w, http.StatusBadRequest, nil, codeParse, asError(err))
			return
		}
		id := requestID(body)

		c, err := clients.get(chain)
		if err != nil {
			e := asError(err)
			writeError(w, proxyStatus(e.Kind), id, codeInvalid, e)
			return
		}
		resp, err := c.Do(r.Context(), call)
		if err != nil {
			e := asError(err)
			writeError(w, proxyStatus(e.Kind), id, codeInternal, e)
			return
		}
		if resp.ContentType != "" {
			w.Header().Set("Content-Type", resp.ContentType)
		}
		w.WriteHeader(resp.Status)
		_, _ = w.Write(resp.Body)
	})
}

// localHost accepts an IP address or localhost, with or without a port.
func localHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	return strings.EqualFold(host, "localhost") || net.ParseIP(host) != nil
}

func listChains(w http.ResponseWriter, r *http.Request, cfg Config) {
	type chain struct {
		Chain     string `json:"chain"`
		ID        uint64 `json:"id"`
		URL       string `json:"url"`
		Endpoints int    `json:"endpoints"`
	}
	list := []chain{}
	for _, name := range cfg.names() {
		cc := cfg.Chains[name]
		list = append(list, chain{name, cc.ID, "http://" + r.Host + "/" + name, len(cc.Endpoints)})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, struct {
		Chains []chain `json:"chains"`
	}{list}, jsontext.WithIndent("  "))
}

// requestID is the id of a single call, to answer an error with it.
func requestID(body []byte) jsontext.Value {
	var req struct {
		ID jsontext.Value `json:"id"`
	}
	if json.Unmarshal(body, &req, lenient) != nil {
		return nil
	}
	return req.ID
}

func proxyStatus(kind string) int {
	switch kind {
	case kindUsage:
		return http.StatusNotFound // an unknown chain
	case kindNoEndpoints:
		return http.StatusServiceUnavailable
	case kindRateLimited:
		return http.StatusTooManyRequests
	default:
		return http.StatusBadGateway
	}
}

// writeError answers with a JSON-RPC error; its data names the kind.
func writeError(w http.ResponseWriter, status int, id jsontext.Value, code int64, e *Error) {
	if id == nil {
		id = jsontext.Value("null")
	}
	type data struct {
		Kind string `json:"kind"`
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, struct {
		JSONRPC string         `json:"jsonrpc"`
		ID      jsontext.Value `json:"id"`
		Error   any            `json:"error"`
	}{"2.0", id, struct {
		Code    int64  `json:"code"`
		Message string `json:"message"`
		Data    data   `json:"data"`
	}{code, e.Message, data{e.Kind}}}, lenient)
}

// serve runs the proxy until ctx is done.
func serve(ctx context.Context, clients *clientSet, addr string, log io.Writer) error {
	l, err := new(net.ListenConfig).Listen(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(log, "listening on http://%s\n", l.Addr())
	for _, name := range clients.cfg.names() {
		cc := clients.cfg.Chains[name]
		_, _ = fmt.Fprintf(log, "  http://%s/%s  chain %s, %s\n", l.Addr(), name, strconv.FormatUint(cc.ID, 10), plural(len(cc.Endpoints), "endpoint"))
	}

	srv := &http.Server{Handler: proxyHandler(clients), ReadHeaderTimeout: 10 * time.Second}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()

	if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return strconv.Itoa(n) + " " + word + "s"
}
