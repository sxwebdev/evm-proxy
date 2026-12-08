package main

import (
	"context"
	"io"
	"strings"
	"testing"
)

func TestReadHidden(t *testing.T) {
	long := strings.Repeat(goodKey+",", 500)
	for in, want := range map[string]string{
		"k1,k2\rrest":                        "k1,k2",
		"k1\nrest":                           "k1",
		"k1\x04rest":                         "k1",
		"k1":                                 "k1",
		"\r":                                 "",
		"ab\x7f\x7f\x7f\x7fk1\x08\r":         "k",
		"oops\x15k1\r":                       "k1",
		"\x1b[200~k1\rk2\nk3\x1b[201~\rrest": "k1\rk2\nk3",
		"\x1b[200~k1\r\x1b[201~\x1b[200~k2\x1b[201~\r": "k1\rk2",
		"k\x1b[A\x1b[1;5D1\r":                          "k1",
		"k1\x1b\r":                                     "k1",
		"\x1b[200~" + long + "\x1b[201~\r":             long,
	} {
		if got, err := readHidden(strings.NewReader(in)); err != nil || got != want {
			t.Errorf("%.60q: got %.60q, %v, want %.60q", in, got, err, want)
		}
	}
	for _, in := range []string{"k1\x03\r", "k1\x1b", "k1\x1b[20"} {
		if got, err := readHidden(strings.NewReader(in)); err == nil || got != "" {
			t.Errorf("%q: got %q, want an error", in, got)
		}
	}
}

func TestReadHiddenContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	in, w := io.Pipe() // a terminal nobody types on
	defer func() { _ = w.Close() }()
	cancel()
	if _, err := readHiddenContext(ctx, in); kindOf(err) != kindUsage {
		t.Errorf("got %v", err)
	}
	if got, err := readHiddenContext(t.Context(), strings.NewReader("k\r")); err != nil || got != "k" {
		t.Errorf("got %q, %v", got, err)
	}
}
