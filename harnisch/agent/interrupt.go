package main

import (
	"context"
	"fmt"
	"io"
	"os"
)

// interruptible returns a context that a Ctrl-C (a signal on sigCh) cancels, which it also reports on out.
// The caller must call cancel as soon as the work is done, so that a later Ctrl-C isn't taken for it.
func interruptible(sigCh <-chan os.Signal, out io.Writer) (ctx context.Context, cancel context.CancelFunc) {
	// Drop a Ctrl-C that arrived while nothing was running (only possible when stdin isn't a terminal).
	select {
	case <-sigCh:
	default:
	}
	ctx, cancel = context.WithCancel(context.Background())
	go func() {
		select {
		case <-sigCh:
			fmt.Fprint(out, "\n[interrupted]\n")
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}
