package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"time"
)

// clientSet makes one client per chain and shares it, so that all requests to
// a chain know which of its endpoints are limited.
type clientSet struct {
	cfg     Config
	timeout time.Duration

	mu      sync.Mutex
	clients map[string]*Client
}

func newClientSet(cfg Config, timeout time.Duration) *clientSet {
	return &clientSet{cfg: cfg, timeout: timeout, clients: map[string]*Client{}}
}

// get returns the client of the chain that ref names.
func (s *clientSet) get(ref string) (*Client, error) {
	name, cc, err := s.cfg.resolve(ref)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.clients[name]
	if c == nil {
		c = newClient(name, cc.Endpoints, s.cfg.rps(cc), s.timeout)
		s.clients[name] = c
	}
	return c, nil
}

// batchRequest is one line of the batch input.
type batchRequest struct {
	ID     jsontext.Value `json:"id"`
	Chain  jsontext.Value `json:"chain"` // a name or an id
	Method string         `json:"method"`
	Params jsontext.Value `json:"params"`
}

// batchResult is one line of the batch output.
type batchResult struct {
	ID     jsontext.Value `json:"id"`
	Chain  string         `json:"chain,omitzero"`
	Result jsontext.Value `json:"result,omitzero"`
	Error  *Error         `json:"error,omitzero"`
}

type batchOptions struct {
	chain       string // of the lines that name none
	concurrency int
	dec         bool // hex numbers as decimal
	decimals    int  // of a result that is one number
}

type batchLine struct {
	number int
	data   []byte
}

// runBatch executes the JSONL requests of in and writes the results as JSONL in
// the order they complete.
func runBatch(ctx context.Context, clients *clientSet, in io.Reader, out io.Writer, opts batchOptions) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	lines := make(chan batchLine)
	var readErr error
	// Not in the group: a read of a terminal cannot be interrupted.
	go func() {
		defer close(lines)
		readErr = readLines(ctx, in, lines)
	}()

	var (
		wg            sync.WaitGroup
		mu            sync.Mutex
		total, failed int
		writeErr      error
	)
	write := func(res batchResult) error {
		data, err := json.Marshal(res, lenient)
		mu.Lock()
		defer mu.Unlock()
		if err == nil && writeErr == nil {
			_, err = out.Write(append(data, '\n'))
		}
		if err != nil && writeErr == nil {
			writeErr = err
			cancel()
		}
		return writeErr
	}
	worker := func() {
		for {
			var line batchLine
			var ok bool
			select {
			case <-ctx.Done():
				return
			case line, ok = <-lines:
				if !ok {
					return
				}
			}

			ok = runLine(ctx, clients, opts, line, write)
			mu.Lock()
			total++
			if !ok {
				failed++
			}
			mu.Unlock()
		}
	}
	for range opts.concurrency {
		wg.Go(worker)
	}
	wg.Wait()

	if writeErr != nil {
		return writeErr
	}
	if ctx.Err() != nil {
		return errorf(kindPartial, "interrupted after %d requests, %d failed", total, failed)
	}
	if readErr != nil { // lines is closed, the reader is done
		return fmt.Errorf("read requests: %w", readErr)
	}
	if failed > 0 {
		return errorf(kindPartial, "%d of %d requests failed", failed, total)
	}
	return nil
}

func readLines(ctx context.Context, in io.Reader, lines chan<- batchLine) error {
	r := bufio.NewReader(in)
	for number := 1; ; number++ {
		data, err := r.ReadBytes('\n')
		if data = bytes.TrimSpace(data); len(data) > 0 {
			select {
			case <-ctx.Done():
				return nil
			case lines <- batchLine{number, data}:
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// runLine executes one request and reports whether it succeeded.
func runLine(ctx context.Context, clients *clientSet, opts batchOptions, line batchLine, write func(batchResult) error) bool {
	res := batchResult{ID: jsontext.Value(strconv.Itoa(line.number))}
	fail := func(err error) bool {
		res.Error = asError(err)
		_ = write(res) // runBatch reports it
		return false
	}

	var b batchRequest
	if err := json.Unmarshal(line.data, &b, json.RejectUnknownMembers(true)); err != nil {
		return fail(errorf(kindUsage, "line %d: %s", line.number, err))
	}
	if b.ID != nil && b.ID.Kind() != 'n' {
		res.ID = b.ID
	}

	chain := opts.chain
	switch b.Chain.Kind() {
	case 0, 'n':
	case '"':
		_ = json.Unmarshal(b.Chain, &chain)
	case '0':
		chain = string(b.Chain)
	default:
		return fail(errorf(kindUsage, "line %d: chain must be a name or an id", line.number))
	}
	if chain == "" {
		return fail(errorf(kindUsage, "line %d: no chain: give \"chain\" or --chain", line.number))
	}
	if b.Method == "" {
		return fail(errorf(kindUsage, "line %d: no method", line.number))
	}
	switch b.Params.Kind() {
	case 0, 'n':
		b.Params = nil
	case '[', '{':
	default:
		return fail(errorf(kindUsage, "line %d: params must be an array or an object", line.number))
	}

	c, err := clients.get(chain)
	if err != nil {
		return fail(err)
	}
	res.Chain = c.chain
	call, err := methodCall(nil, b.Method, b.Params)
	if err != nil {
		return fail(err)
	}
	resp, err := c.Do(ctx, call)
	if err != nil {
		return fail(err)
	}
	result, err := resp.result()
	if err != nil {
		return fail(err)
	}
	res.Result = jsonBody(result)
	if opts.dec {
		res.Result = scale(decimalize(b.Method, res.Result), opts.decimals)
	}
	return write(res) == nil
}
