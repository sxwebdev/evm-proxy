package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"golang.org/x/term"
)

const (
	bracketedPasteOn  = "\x1b[?2004h"
	bracketedPasteOff = "\x1b[?2004l"
	pasteStart        = "[200~"
	pasteEnd          = "[201~"
)

// promptHidden asks for input on the terminal without showing it. Raw mode is
// needed for long pastes: a terminal in line mode cuts a line at 1024 bytes on
// macOS, which is 27 keys.
func promptHidden(ctx context.Context, tty *os.File, out io.Writer, prompt string) (string, error) {
	state, err := term.MakeRaw(int(tty.Fd()))
	if err != nil {
		return "", err
	}
	_, _ = fmt.Fprint(out, bracketedPasteOn, prompt)
	text, err := readHiddenContext(ctx, tty)
	_, _ = fmt.Fprint(out, bracketedPasteOff)
	if rerr := term.Restore(int(tty.Fd()), state); err == nil {
		err = rerr
	}
	_, _ = fmt.Fprintln(out)
	return text, err
}

// readHiddenContext leaves the blocked read behind when ctx is done; the process
// is about to exit then.
func readHiddenContext(ctx context.Context, in io.Reader) (string, error) {
	type result struct {
		text string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		text, err := readHidden(in)
		done <- result{text, err}
	}()
	select {
	case <-ctx.Done():
		return "", errorf(kindUsage, "canceled")
	case r := <-done:
		return r.text, r.err
	}
}

// readHidden reads raw terminal input until Enter. The line breaks inside a
// paste do not end it, otherwise the rest would go to the shell, as commands.
func readHidden(in io.Reader) (string, error) {
	const ctrlC, ctrlD, ctrlU, backspace, del, esc = 0x03, 0x04, 0x15, 0x08, 0x7f, 0x1b

	r := bufio.NewReader(in)
	var text []byte
	pasting := false
	for {
		b, err := r.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return string(text), nil
			}
			return "", err
		}
		switch {
		case b == esc:
			seq, err := readEscape(r)
			if err != nil {
				return "", err
			}
			switch seq {
			case pasteStart:
				pasting = true
			case pasteEnd:
				pasting = false
			}
		case pasting:
			text = append(text, b)
		case b == '\r' || b == '\n' || b == ctrlD:
			return string(text), nil
		case b == ctrlC:
			return "", errorf(kindUsage, "canceled")
		case b == ctrlU:
			text = text[:0]
		case b == backspace || b == del:
			text = text[:max(len(text)-1, 0)]
		default:
			text = append(text, b)
		}
	}
}

// readEscape reads what follows ESC: "[...X", or nothing.
func readEscape(r *bufio.Reader) (string, error) {
	b, err := r.ReadByte()
	if err != nil {
		return "", err
	}
	if b != '[' {
		return "", r.UnreadByte()
	}
	seq := []byte{b}
	for {
		if b, err = r.ReadByte(); err != nil {
			return "", err
		}
		seq = append(seq, b)
		if b >= 0x40 && b <= 0x7e {
			return string(seq), nil
		}
	}
}
