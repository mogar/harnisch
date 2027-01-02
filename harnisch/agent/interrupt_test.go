package main

import (
	"os"
	"strings"
	"testing"
	"testing/synctest"
)

func TestInterruptible(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sigCh := make(chan os.Signal, 1)
		var out strings.Builder

		sigCh <- os.Interrupt // from before the work started
		ctx, cancel := interruptible(sigCh, &out)
		defer cancel()
		synctest.Wait()
		if ctx.Err() != nil || out.Len() > 0 {
			t.Fatalf("an earlier Ctrl-C cancelled it: %v, %q", ctx.Err(), out.String())
		}
		sigCh <- os.Interrupt
		synctest.Wait()
		if ctx.Err() == nil || out.String() != "\n[interrupted]\n" {
			t.Errorf("after Ctrl-C: %v, %q", ctx.Err(), out.String())
		}

		// Once the work is done, a Ctrl-C is left for whatever comes next.
		out.Reset()
		_, cancel = interruptible(sigCh, &out)
		cancel()
		synctest.Wait()
		sigCh <- os.Interrupt
		synctest.Wait()
		if len(sigCh) != 1 || out.Len() > 0 {
			t.Errorf("a Ctrl-C after the end was taken: %q", out.String())
		}
	})
}
