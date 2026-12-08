package main

import (
	"context"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"

	"golang.org/x/crypto/sha3"
)

var (
	addressRe = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)
	topicRe   = regexp.MustCompile(`^0x[0-9a-fA-F]{64}$`)
	eventRe   = regexp.MustCompile(`^\s*([A-Za-z_$][A-Za-z0-9_$]*)\s*\((.*)\)\s*;?\s*$`)
)

// logFilter is the filter of eth_getLogs without its block range.
type logFilter struct {
	Addresses []string
	Topics    [4][]string // per position, any of them; empty: anything
}

func (f logFilter) params(from, to uint64) jsontext.Value {
	q := map[string]any{"fromBlock": hexUint(from), "toBlock": hexUint(to)}
	switch len(f.Addresses) {
	case 0:
	case 1:
		q["address"] = f.Addresses[0]
	default:
		q["address"] = f.Addresses
	}
	last := -1
	for i, t := range f.Topics {
		if len(t) > 0 {
			last = i
		}
	}
	if last >= 0 {
		topics := make([]any, last+1)
		for i := range topics {
			switch t := f.Topics[i]; len(t) {
			case 0:
			case 1:
				topics[i] = t[0]
			default:
				topics[i] = t
			}
		}
		q["topics"] = topics
	}
	data, err := json.Marshal([]any{q}, json.Deterministic(true))
	if err != nil {
		panic(err) // unreachable: strings and numbers only
	}
	return data
}

func hexUint(n uint64) string { return "0x" + strconv.FormatUint(n, 16) }

// normalizeAddress accepts 0x and 40 hex digits.
func normalizeAddress(s string) (string, error) {
	if !addressRe.MatchString(s) {
		return "", errorf(kindUsage, "%q is not an address: 0x and 40 hex digits", s)
	}
	return strings.ToLower(s), nil
}

// normalizeTopic accepts 32 bytes, or an address, which it pads to 32 bytes as
// indexed address arguments are.
func normalizeTopic(s string) (string, error) {
	switch {
	case topicRe.MatchString(s):
		return strings.ToLower(s), nil
	case addressRe.MatchString(s):
		return "0x" + strings.Repeat("0", 24) + strings.ToLower(s[2:]), nil
	}
	return "", errorf(kindUsage, "%q is not a topic: 0x and 64 hex digits, or an address", s)
}

// eventTopic hashes an event signature. It takes the form of an ABI too, with
// "indexed" and argument names: Transfer(address indexed from, address to, uint256 value).
func eventTopic(sig string) (string, error) {
	m := eventRe.FindStringSubmatch(sig)
	if m == nil {
		return "", errorf(kindUsage, "%q is not an event signature like Transfer(address,address,uint256)", sig)
	}
	var types []string
	if strings.TrimSpace(m[2]) != "" {
		for _, arg := range splitTop(m[2]) {
			t := firstTop(strings.TrimSpace(arg))
			if t == "" {
				return "", errorf(kindUsage, "event %q has an empty argument", sig)
			}
			types = append(types, canonicalType(t))
		}
	}
	canonical := m[1] + "(" + strings.Join(types, ",") + ")"
	h := sha3.NewLegacyKeccak256()
	h.Write([]byte(canonical))
	return "0x" + hex.EncodeToString(h.Sum(nil)), nil
}

// splitTop splits at the commas outside parentheses.
func splitTop(s string) []string {
	var parts []string
	depth, start := 0, 0
	for i, r := range s {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	return append(parts, s[start:])
}

// firstTop is the text up to the first space outside parentheses: the type.
func firstTop(s string) string {
	depth := 0
	for i, r := range s {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
		case ' ', '\t':
			if depth == 0 {
				return s[:i]
			}
		}
	}
	return s
}

// canonicalType writes uint and int in full, also inside tuples and arrays.
func canonicalType(t string) string {
	if strings.HasPrefix(t, "(") {
		end := strings.LastIndexByte(t, ')')
		if end < 0 {
			return t
		}
		var inner []string
		for _, part := range splitTop(t[1:end]) {
			inner = append(inner, canonicalType(firstTop(strings.TrimSpace(part))))
		}
		return "(" + strings.Join(inner, ",") + ")" + t[end+1:]
	}
	base, suffix := t, ""
	if i := strings.IndexByte(t, '['); i >= 0 {
		base, suffix = t[:i], t[i:]
	}
	switch base {
	case "uint", "int":
		base += "256"
	}
	return base + suffix
}

type logsOptions struct {
	from, to    uint64
	step        uint64
	concurrency int
	filter      logFilter
	dec         bool // hex numbers as decimal
}

type chunk struct {
	from, to uint64
	logs     []jsontext.Value
	err      error
}

// fetchLogs writes the logs of the range as JSONL, in block order, splitting
// the range into chunks that it fetches in parallel; a chunk the node finds
// too heavy is halved. It returns the number of logs, and with an error the
// first block that is not written.
func fetchLogs(parent context.Context, c *Client, out io.Writer, opts logsOptions) (count int, next uint64, err error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	var step atomic.Uint64 // shrinks when the node refuses a range
	step.Store(opts.step)

	queue := make(chan chan chunk, opts.concurrency-1)
	go func() {
		defer close(queue)
		for from := opts.from; from <= opts.to; {
			to := from + step.Load() - 1
			if to > opts.to || to < from {
				to = opts.to
			}
			result := make(chan chunk, 1)
			select {
			case <-ctx.Done():
				return
			case queue <- result:
			}
			go func(from, to uint64) {
				logs, err := getLogs(ctx, c, opts.filter, from, to, &step)
				result <- chunk{from, to, logs, err}
			}(from, to)
			if to == opts.to {
				return
			}
			from = to + 1
		}
	}()

	next = opts.from
	for result := range queue {
		ch := <-result
		if ch.err != nil && parent.Err() != nil {
			return count, next, errorf(kindPartial, "interrupted")
		}
		if ch.err != nil {
			return count, next, ch.err
		}
		var buf []byte
		for _, l := range ch.logs {
			v := jsonBody(l)
			if opts.dec {
				v = decimalize("eth_getLogs", v)
			}
			buf = append(append(buf, v...), '\n')
		}
		if _, err := out.Write(buf); err != nil {
			return count, next, err
		}
		count += len(ch.logs)
		next = ch.to + 1
	}
	if ctx.Err() != nil && next <= opts.to {
		return count, next, errorf(kindPartial, "interrupted")
	}
	return count, next, nil
}

// getLogs fetches the logs of one range, halving it while the node finds it
// too heavy.
func getLogs(ctx context.Context, c *Client, f logFilter, from, to uint64, step *atomic.Uint64) ([]jsontext.Value, error) {
	call, err := methodCall(nil, "eth_getLogs", f.params(from, to))
	if err != nil {
		return nil, err
	}
	var result jsontext.Value
	resp, err := c.Do(ctx, call)
	if err == nil {
		result, err = resp.result()
	}
	if err != nil {
		if to > from && tooHeavy(err) {
			half := (to - from + 1) / 2
			for {
				cur := step.Load()
				if cur <= half || step.CompareAndSwap(cur, half) {
					break
				}
			}
			mid := from + half - 1
			first, err := getLogs(ctx, c, f, from, mid, step)
			if err != nil {
				return nil, err
			}
			second, err := getLogs(ctx, c, f, mid+1, to, step)
			return append(first, second...), err
		}
		return nil, withRange(err, from, to)
	}

	var logs []jsontext.Value
	if k := result.Kind(); k == 'n' { // some nodes answer an empty range so
		return nil, nil
	} else if err := json.Unmarshal(result, &logs, lenient); err != nil || k != '[' {
		return nil, errorf(kindRefused, "eth_getLogs of blocks %d-%d answered something else than a list: %.200s", from, to, jsonBody(result))
	}
	return logs, nil
}

// tooHeavy: a smaller range may pass.
func tooHeavy(err error) bool {
	e := asError(err)
	switch {
	case e.Kind == kindRefused:
		return tooMuchRe.MatchString(e.Message) || timeoutRe.MatchString(e.Message) || e.Status == 408 || e.Status == 413
	case e.Kind == kindNetwork:
		return e.Status == 504
	}
	return false
}

func withRange(err error, from, to uint64) error {
	if e, ok := errors.AsType[*Error](err); ok {
		copied := *e
		copied.Message = "eth_getLogs of blocks " + strconv.FormatUint(from, 10) + "-" + strconv.FormatUint(to, 10) + ": " + e.Message
		return &copied
	}
	return err
}
