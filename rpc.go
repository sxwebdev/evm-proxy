package main

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
)

// Nodes' JSON is passed through as it is, even where it is not strict.
var lenient = json.JoinOptions(jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))

// Call is the body of one HTTP request: a JSON-RPC call or an array of them.
type Call struct {
	Body []byte
	// sends: a call may submit a transaction, and must not be repeated once
	// it may have reached a node.
	sends bool
	// logs: a single eth_getLogs, which the caller splits when it is too heavy.
	logs bool
}

type rpcRequest struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      jsontext.Value `json:"id"`
	Method  string         `json:"method"`
	Params  jsontext.Value `json:"params,omitzero"`
}

// newCall checks the body and learns which methods it calls.
func newCall(body []byte) (Call, error) {
	body = bytes.TrimSpace(body)
	var calls []struct {
		Method string `json:"method"`
	}
	var err error
	switch jsontext.Value(body).Kind() {
	case '[':
		err = json.Unmarshal(body, &calls, lenient)
		if err == nil && len(calls) == 0 {
			return Call{}, errorf(kindUsage, "the request is an empty array")
		}
	case '{':
		calls = make([]struct {
			Method string `json:"method"`
		}, 1)
		err = json.Unmarshal(body, &calls[0], lenient)
	default:
		return Call{}, errorf(kindUsage, "the request must be a JSON-RPC object or an array of them")
	}
	if err != nil {
		return Call{}, errorf(kindUsage, "the request is not JSON-RPC: %s", err)
	}

	c := Call{Body: body}
	for _, call := range calls {
		if call.Method == "" {
			return Call{}, errorf(kindUsage, "every call needs a method")
		}
		c.sends = c.sends || isSend(call.Method)
	}
	c.logs = len(calls) == 1 && body[0] == '{' && calls[0].Method == "eth_getLogs"
	return c, nil
}

// methodCall builds the body of one call.
func methodCall(id jsontext.Value, method string, params jsontext.Value) (Call, error) {
	if id == nil {
		id = jsontext.Value("1")
	}
	if params == nil {
		params = jsontext.Value("[]")
	}
	body, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params}, lenient)
	if err != nil {
		return Call{}, errorf(kindUsage, "%s", err)
	}
	return newCall(body)
}

// isSend: eth_sendRawTransaction, eth_sendTransaction, eth_sendBundle and the
// like.
func isSend(method string) bool {
	return strings.Contains(strings.ToLower(method), "send")
}

type rpcError struct {
	Code    int64          `json:"code"`
	Message string         `json:"message"`
	Data    jsontext.Value `json:"data,omitzero"`
}

// rpcAnswer is one JSON-RPC response.
type rpcAnswer struct {
	ID     jsontext.Value
	Result jsontext.Value // nil when absent
	Error  *rpcError      // nil on success
}

// parseAnswers reads a JSON-RPC response or an array of them; nil if the body
// is something else.
func parseAnswers(body []byte) []rpcAnswer {
	type wire struct {
		ID     jsontext.Value `json:"id"`
		Result jsontext.Value `json:"result"`
		Error  jsontext.Value `json:"error"`
	}
	var list []wire
	body = bytes.TrimSpace(body)
	switch jsontext.Value(body).Kind() {
	case '[':
		if json.Unmarshal(body, &list, lenient) != nil {
			return nil
		}
	case '{':
		var w wire
		if json.Unmarshal(body, &w, lenient) != nil {
			return nil
		}
		list = []wire{w}
	default:
		return nil
	}

	if len(list) == 0 {
		return nil
	}
	answers := make([]rpcAnswer, 0, len(list))
	for _, w := range list {
		a := rpcAnswer{ID: w.ID, Result: w.Result}
		switch w.Error.Kind() {
		case 0, 'n':
		case '{':
			a.Error = new(rpcError)
			if json.Unmarshal(w.Error, a.Error, lenient) != nil {
				a.Error = &rpcError{Message: string(w.Error)}
			}
		case '"':
			var msg string
			_ = json.Unmarshal(w.Error, &msg, lenient)
			a.Error = &rpcError{Message: msg}
		default:
			a.Error = &rpcError{Message: string(w.Error)}
		}
		if a.Result == nil && a.Error == nil {
			return nil // not JSON-RPC: {"message":"Unauthorized"} and the like
		}
		answers = append(answers, a)
	}
	return answers
}

// jsonBody returns the value as JSON on one line; text becomes a JSON string.
func jsonBody(body []byte) jsontext.Value {
	v := jsontext.Value(bytes.Clone(body))
	if err := v.Compact(lenient); err == nil && len(v) > 0 {
		return v
	}
	s, err := jsontext.AppendQuote(nil, strings.ToValidUTF8(string(body), "�"))
	if err != nil {
		panic(err) // unreachable: the text is valid UTF-8
	}
	return s
}
