package main

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
)

// Error kinds. They are part of the CLI contract: scripts and agents match on
// them (stderr JSON, batch output) and on the exit code each one maps to.
const (
	kindUsage       = "usage"        // the command line, the config or the input is wrong
	kindRefused     = "refused"      // the node answered with an error (JSON-RPC error or HTTP 4xx)
	kindNoEndpoints = "no_endpoints" // the chain has no endpoints, or every one was rejected
	kindRateLimited = "rate_limited" // every endpoint stayed rate limited until the timeout
	kindNetwork     = "network"      // no endpoint answered, or they answer 5xx
	kindPartial     = "partial"      // some requests failed, or the run was interrupted
)

var exitCodes = map[string]int{
	kindUsage:       1,
	kindRefused:     2,
	kindNoEndpoints: 3,
	kindRateLimited: 4,
	kindNetwork:     5,
	kindPartial:     6,
}

// Error is the only error shape the tool reports. Code and Data are those of a
// JSON-RPC error.
type Error struct {
	Kind    string         `json:"kind"`
	Message string         `json:"message"`
	Status  int            `json:"status,omitzero"`
	Code    int64          `json:"code,omitzero"`
	Data    jsontext.Value `json:"data,omitzero"`
}

func (e *Error) Error() string { return e.Message }

func errorf(kind, format string, args ...any) *Error {
	return &Error{Kind: kind, Message: fmt.Sprintf(format, args...)}
}

// asError classifies any error; one that did not come from this tool is a
// usage error (flag parsing, unreadable files).
func asError(err error) *Error {
	if e, ok := errors.AsType[*Error](err); ok {
		return e
	}
	return errorf(kindUsage, "%s", err)
}
