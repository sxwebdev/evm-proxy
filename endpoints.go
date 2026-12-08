package main

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	checkTimeout     = 20 * time.Second
	checkConcurrency = 5
)

// States of an endpoint check.
const (
	stateAdded    = "added"
	stateExists   = "exists"
	stateValid    = "valid"
	stateInvalid  = "invalid"  // the endpoint does not let us in (401, 402, 403)
	stateMismatch = "mismatch" // it serves another chain than the one asked for
	stateMoved    = "moved"    // validate filed it under the chain it serves
	stateUnknown  = "unknown"  // no verdict: rate limit, network, another refusal
)

type endpointCheck struct {
	Endpoint string `json:"endpoint"` // masked
	Chain    string `json:"chain,omitzero"`
	ID       uint64 `json:"id,omitzero"`
	State    string `json:"state"`
	Detail   string `json:"detail,omitzero"`

	url string
}

// chainIDAt asks one endpoint which chain it serves.
func chainIDAt(ctx context.Context, endpoint string, timeout time.Duration) (uint64, error) {
	c := newClient(maskURL(endpoint), []string{endpoint}, 0, timeout)
	call, err := methodCall(nil, "eth_chainId", nil)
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
	var hex string
	if json.Unmarshal(result, &hex) != nil {
		return 0, errorf(kindRefused, "eth_chainId answered %.200s", jsonBody(result))
	}
	id, ok := parseUint(hex)
	if !ok || !strings.HasPrefix(hex, "0x") || id == 0 {
		return 0, errorf(kindRefused, "eth_chainId answered %q", hex)
	}
	return id, nil
}

// checkEndpoints asks every endpoint for its chain id, keeping their order.
func checkEndpoints(ctx context.Context, endpoints []string, timeout time.Duration) []endpointCheck {
	checks := make([]endpointCheck, len(endpoints))
	var wg sync.WaitGroup
	slots := make(chan struct{}, checkConcurrency)
	for i, e := range endpoints {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			check := endpointCheck{Endpoint: maskURL(e), url: e}
			id, err := chainIDAt(ctx, e, timeout)
			switch {
			case err == nil:
				check.ID, check.State = id, stateValid
			case isInvalid(asError(err)):
				check.State, check.Detail = stateInvalid, asError(err).Message
			default:
				check.State, check.Detail = stateUnknown, asError(err).Message
			}
			checks[i] = check
		})
	}
	wg.Wait()
	return checks
}

// isInvalid: the endpoint did not let us in, and will not. A 403 counts only
// when it is about the key: one about the origin or the network may pass from
// elsewhere.
func isInvalid(e *Error) bool {
	if e.Kind != kindNoEndpoints {
		return false
	}
	return e.Status != http.StatusForbidden || authRe.MatchString(e.Message)
}
