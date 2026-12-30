package command

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
)

// Main runs a program under a context that SIGINT and SIGTERM cancel. When run
// returns nil, Main returns, and the program ends with 0 when its main does.
// Otherwise Main writes one line, "name: error", to standard error, with "; "
// between joined errors, and ends the process with 1. A run that stopped as it
// was asked to therefore returns nil and not the error of its context.
//
// A second signal ends the process at once, without waiting for run: the first
// one that cancels the context also stops the notification, so that the next one
// does what it does to a program that does not listen. A program that asks for
// these signals itself, with signal.Notify, keeps them.
func Main(name string, run func(context.Context) error) {
	signals, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	ctx, cancel := context.WithCancelCause(context.Background())
	// run sees its context done only after the notification has stopped
	context.AfterFunc(signals, func() {
		stop()
		cancel(context.Cause(signals))
	})
	if err := listening(ctx, stop, run); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, oneLine.Replace(name+": "+err.Error()))
		os.Exit(1)
	}
}

// listening stops the notification also when run panics, for a caller that recovers.
func listening(ctx context.Context, stop func(), run func(context.Context) error) error {
	defer stop()
	return run(ctx)
}

var oneLine = strings.NewReplacer("\r\n", "; ", "\n", "; ", "\r", "; ")
