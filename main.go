// Command evm-proxy sends JSON-RPC requests to your own endpoints of EVM
// chains, moving to another endpoint when one is rate limited or down.
package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop) // a second signal kills the process
	os.Exit(run(ctx, os.Args, os.Stdin, os.Stdout, os.Stderr))
}

// run executes the command line and returns the exit code. Failures go to
// stderr as one line of JSON.
func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	err := newApp(stdin, stdout, stderr).Run(ctx, args)
	if err == nil {
		return 0
	}
	e := asError(err)
	_ = json.MarshalWrite(stderr, struct {
		Error *Error `json:"error"`
	}{e}, lenient)
	_, _ = fmt.Fprintln(stderr)
	return exitCodes[e.Kind]
}
