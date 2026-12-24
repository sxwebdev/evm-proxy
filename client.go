package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// attempts bounds the tries of a call that fails for another reason than a
	// rate limit. Rate limits are waited out until the timeout.
	attempts       = 3
	attemptTimeout = 30 * time.Second // more when the timeout allows it
	retryDelay     = 500 * time.Millisecond

	// suspension is the pause of a rate limited endpoint whose answer does not
	// name one.
	suspension = 5 * time.Second

	// rejection is the pause of an endpoint that did not let us in: the rest
	// of a CLI run, or a while for the proxy, in case it was the provider's glitch.
	rejection = 10 * time.Minute

	maxAnswer = 512 << 20
)

var (
	errNoUsableEndpoints = errorf(kindNoEndpoints, "no usable endpoints")

	// tooMuchRe: the request asks for too much (eth_getLogs). It is checked
	// first, as these messages also say "limit" and "exceeded".
	tooMuchRe = regexp.MustCompile(`(?i)block range|range (is )?too|too (large|big|wide)|too many (results|logs|blocks)|more than \d+ (results|logs|blocks)|response size|size exceeded|range limit|max(imum)? (block )?range|query returned more`)
	// rateLimitRe: the endpoint is over its rate or quota.
	rateLimitRe = regexp.MustCompile(`(?i)rate.?limit|rate exceeded|too many requests|request limit|compute units|capacity limit|exceeded (its|your|the) .*(capacity|quota)|quota|daily request|throughput|credits`)
	// transientRe: another endpoint, or the same one later, may answer.
	transientRe = regexp.MustCompile(`(?i)header not found|missing trie node|timeout|timed out|temporar|unavailable|overload|try again|busy|upstream|internal (server )?error|bad gateway|connection`)
	timeoutRe   = regexp.MustCompile(`(?i)timeout|timed out`)
	revertRe    = regexp.MustCompile(`(?i)^\s*(execution )?reverted|vm execution error`)
	// authRe: a 403 that is about the key, not about where the request comes from.
	authRe = regexp.MustCompile(`(?i)api.?key|unauthori[sz]ed|authenticat|invalid.*(key|token|project)|project.?id`)
)

// Response is the node's answer, whatever its status, with the endpoint's key
// cut out.
type Response struct {
	Status      int
	ContentType string
	Body        []byte

	answers    []rpcAnswer // nil when the body is not JSON-RPC
	retryAfter string
}

func newResponse(status int, contentType string, body []byte, retryAfter string) *Response {
	return &Response{
		Status:      status,
		ContentType: contentType,
		Body:        body,
		answers:     parseAnswers(body),
		retryAfter:  retryAfter,
	}
}

// Err reports an answer that is not a success: an HTTP error, a body that is
// not JSON-RPC, or a JSON-RPC error in any of its calls.
func (r *Response) Err() error {
	switch {
	case r.Status >= 500:
		return &Error{Kind: kindNetwork, Status: r.Status, Message: r.message()}
	case r.Status < 200 || r.Status >= 300:
		return r.refusal()
	case r.answers == nil:
		return &Error{Kind: kindRefused, Status: r.Status, Message: "the answer is not JSON-RPC: " + r.message()}
	}
	var first *rpcError
	failed := 0
	for _, a := range r.answers {
		if a.Error != nil {
			failed++
			first = cmpOr(first, a.Error)
		}
	}
	if failed == 0 {
		return nil
	}
	e := &Error{Kind: kindRefused, Code: first.Code, Data: first.Data, Message: first.Message}
	if len(r.answers) > 1 {
		e.Message = fmt.Sprintf("%d of %d calls failed, the first: %s", failed, len(r.answers), first.Message)
	}
	return e
}

// result is the result of a single call, or why there is none.
func (r *Response) result() (jsontext.Value, error) {
	if err := r.Err(); err != nil {
		return nil, err
	}
	if len(r.answers) != 1 {
		return nil, &Error{Kind: kindRefused, Status: r.Status, Message: "expected one answer, got " + strconv.Itoa(len(r.answers))}
	}
	return r.answers[0].Result, nil
}

func cmpOr(a, b *rpcError) *rpcError {
	if a != nil {
		return a
	}
	return b
}

func (r *Response) refusal() *Error {
	e := &Error{Kind: kindRefused, Status: r.Status, Message: r.message()}
	if len(r.answers) == 1 && r.answers[0].Error != nil {
		e.Code, e.Data = r.answers[0].Error.Code, r.answers[0].Error.Data
	}
	return e
}

func (r *Response) message() string {
	const limit = 300
	msg := string(bytes.TrimSpace(r.Body))
	if len(r.answers) == 1 && r.answers[0].Error != nil {
		msg = r.answers[0].Error.Message
	}
	if len(msg) > limit {
		msg = strings.ToValidUTF8(msg[:limit], "") + "…"
	}
	if msg == "" {
		msg = http.StatusText(r.Status)
	}
	return "the node answered " + strconv.Itoa(r.Status) + ": " + msg
}

func (r *Response) suspension() time.Duration {
	if n, err := strconv.Atoi(r.retryAfter); err == nil && n > 0 {
		return min(time.Duration(n)*time.Second, time.Minute)
	}
	return suspension
}

type verdict int

const (
	done        verdict = iota // the answer, good or not
	rateLimited                // over the rate: wait, or take another endpoint
	rejected                   // the endpoint does not let us in: drop it
	transient                  // another endpoint, or the same one later, may answer
)

// judge decides what to do with an answer.
func judge(r *Response, call Call) verdict {
	switch {
	case r.Status == http.StatusTooManyRequests:
		return rateLimited
	case r.Status == http.StatusUnauthorized || r.Status == http.StatusPaymentRequired:
		return rejected
	case r.Status == http.StatusForbidden:
		if isRateLimit(string(r.Body), 0) {
			return rateLimited
		}
		return rejected
	case call.logs && (r.Status == http.StatusGatewayTimeout || r.Status == http.StatusRequestTimeout):
		return done // the caller splits the range
	case r.Status >= 500:
		if isRateLimit(string(r.Body), 0) {
			return rateLimited
		}
		return transient
	case r.answers == nil:
		if r.Status >= 300 {
			return done
		}
		return transient // a 200 that is not JSON-RPC: a broken endpoint
	}

	for _, a := range r.answers {
		// In an array the other calls have run; one that sends must not run again.
		if a.Error != nil && !isRevert(a.Error) && isRateLimit(a.Error.Message, a.Error.Code) && (len(r.answers) == 1 || !call.sends) {
			return rateLimited
		}
	}
	if len(r.answers) == 1 && r.answers[0].Error != nil && !isRevert(r.answers[0].Error) {
		msg := r.answers[0].Error.Message
		switch {
		case tooMuchRe.MatchString(msg), call.logs && timeoutRe.MatchString(msg):
			return done
		case transientRe.MatchString(msg):
			return transient
		}
	}
	return done
}

// isRevert: the contract said no. Its reason is free text, which may say
// "quota" or "try again" and still is the answer.
func isRevert(e *rpcError) bool {
	return e.Code == 3 || revertRe.MatchString(e.Message)
}

func isRateLimit(msg string, code int64) bool {
	if tooMuchRe.MatchString(msg) {
		return false
	}
	return code == http.StatusTooManyRequests || rateLimitRe.MatchString(msg)
}

// Client sends calls to the endpoints of one chain.
type Client struct {
	chain   string
	pool    *pool
	timeout time.Duration
	http    *http.Client
}

func newClient(chain string, endpoints []string, rps int, timeout time.Duration) *Client {
	return &Client{
		chain:   chain,
		pool:    newPool(endpoints, rps),
		timeout: timeout,
		http: &http.Client{
			Timeout: max(attemptTimeout, timeout/2),
			// The key would follow a redirect to any host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Do sends the call, moving to another endpoint when one is rate limited,
// rejects us or fails. An error means there is no answer; a refusal is a
// Response.
func (c *Client) Do(ctx context.Context, call Call) (*Response, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	var (
		lastRejection *Response
		// The last failure that was not a rate limit, to report if no endpoint
		// comes back in time.
		lastFailure     error
		lastFailedReply *Response
	)
	for attempt := 1; ; {
		e, err := c.pool.acquire(ctx)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) && lastFailedReply != nil {
				return lastFailedReply, nil
			}
			if errors.Is(err, context.DeadlineExceeded) && lastFailure != nil {
				return nil, c.failure(lastFailure)
			}
			return nil, c.noEndpoint(err, lastRejection)
		}

		resp, err := c.send(ctx, call, e)
		v := transient
		if err == nil {
			v = judge(resp, call)
		} else if ctx.Err() != nil {
			return nil, c.failure(err)
		}

		switch v {
		case done:
			return resp, nil
		case rejected:
			c.pool.reject(e, rejection)
			lastRejection = resp
			continue
		case rateLimited:
			c.pool.suspend(e, resp.suspension())
			lastFailure, lastFailedReply = nil, nil
			continue
		}
		if attempt == attempts || call.sends {
			if err != nil {
				return nil, c.failure(err)
			}
			return resp, nil
		}
		lastFailure, lastFailedReply = err, resp
		// The others go first; a single endpoint is tried again after a pause.
		c.pool.suspend(e, retryDelay*time.Duration(attempt))
		attempt++
	}
}

// noEndpoint explains why no endpoint is left.
func (c *Client) noEndpoint(err error, rejection *Response) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return errorf(kindRateLimited, "%s: all endpoints are rate limited, none is free within %s", c.chain, c.timeout)
	case errors.Is(err, errNoUsableEndpoints) && rejection != nil:
		return &Error{
			Kind: kindNoEndpoints, Status: rejection.Status,
			Message: c.chain + ": every endpoint was rejected, the last: " + rejection.message(),
		}
	case errors.Is(err, errNoUsableEndpoints):
		return errorf(kindNoEndpoints, "%s has no endpoints", c.chain)
	}
	return c.failure(err)
}

// failure names the reason there is no answer, without the endpoint's key.
func (c *Client) failure(err error) error {
	if e, ok := errors.AsType[*Error](err); ok {
		return e
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errorf(kindNetwork, "%s: no answer within %s", c.chain, c.timeout)
	}
	if ue, ok := errors.AsType[*url.Error](err); ok {
		msg := ue.Op + " " + maskURL(ue.URL) + ": " + ue.Err.Error()
		for _, e := range c.pool.endpoints {
			msg = string(redact([]byte(msg), e.secrets))
		}
		return errorf(kindNetwork, "%s: %s", c.chain, msg)
	}
	return errorf(kindNetwork, "%s: %s", c.chain, err)
}

func (c *Client) send(ctx context.Context, call Call, e *endpoint) (*Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.url, bytes.NewReader(call.Body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxAnswer {
		return nil, errorf(kindRefused, "%s: the answer is larger than %d MiB", c.chain, maxAnswer>>20)
	}
	return newResponse(resp.StatusCode, resp.Header.Get("Content-Type"), redact(body, e.secrets), resp.Header.Get("Retry-After")), nil
}
