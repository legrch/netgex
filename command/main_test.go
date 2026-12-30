package command_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/legrch/netgex/command"
)

const inChild = "NETGEX_TEST_MAIN_CHILD"

// programs are what Main runs in a child process. Each says on its standard output
// how far it is, so that the test knows when to send a signal.
var programs = map[string]func(context.Context) error{
	"succeeds": func(context.Context) error { return nil },
	"fails":    func(context.Context) error { return errors.New("no database") },
	"fails twice over": func(context.Context) error {
		return errors.Join(errors.New("a"), fmt.Errorf("b: %w", errors.Join(errors.New("c"), errors.New("d"))))
	},
	"fails in lines": func(context.Context) error { return errors.New("a\r\nb\rc\nd") },
	"panics":         func(context.Context) error { panic("lost") },
	"stops": func(ctx context.Context) error {
		fmt.Println("ready")
		<-ctx.Done()
		return nil
	},
	"reports the signal": func(ctx context.Context) error {
		fmt.Println("ready")
		<-ctx.Done()
		return context.Cause(ctx)
	},
	"does not stop": func(ctx context.Context) error {
		fmt.Println("ready")
		<-ctx.Done()
		fmt.Println("canceled")
		// The test never closes the pipe before the process has ended
		_, err := io.Copy(io.Discard, os.Stdin)
		return err
	},
}

// child is the main of the other process.
func child(name string) {
	switch name {
	case "fails in lines":
		command.Main("a\r\nprog", programs[name])
	case "panics":
		func() {
			defer func() { _ = recover() }()
			command.Main("prog", programs[name])
		}()
		fmt.Println("recovered")
		// The test never closes the pipe before the process has ended
		_, _ = io.Copy(io.Discard, os.Stdin)
	default:
		command.Main("prog", programs[name])
	}
}

// Main ends the process, so the test runs itself in another.
func TestMainOfAProgram(t *testing.T) {
	if name := os.Getenv(inChild); name != "" {
		child(name)
		return
	}
	for name, tt := range map[string]struct {
		code        int
		diagnostics string
	}{
		"succeeds":         {0, ""},
		"fails":            {1, "prog: no database\n"},
		"fails twice over": {1, "prog: a; b: c; d\n"},
		"fails in lines":   {1, "a; prog: a; b; c; d\n"},
	} {
		t.Run(name, func(t *testing.T) {
			start(t, name).ends(t, tt.code, tt.diagnostics)
		})
	}
}

func TestMainCancelsOnASignal(t *testing.T) {
	skipWithoutSignals(t)
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			child := start(t, "stops")
			child.says(t, "ready")
			child.signal(t, sig)
			child.ends(t, 0, "")

			child = start(t, "reports the signal")
			child.says(t, "ready")
			child.signal(t, sig)
			child.ends(t, 1, "prog: "+sig.String()+" signal received\n")
		})
	}
}

func TestMainEndsAtOnceOnASecondSignal(t *testing.T) {
	skipWithoutSignals(t)
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			// A signal that was ignored when the process started is ignored again
			if signal.Ignored(sig) {
				t.Skip("this process ignores the signal")
			}
			child := start(t, "does not stop")
			child.says(t, "ready")
			child.signal(t, sig)
			child.says(t, "canceled")
			child.signal(t, sig)
			child.endsBy(t, sig)
		})
	}
}

// A caller that recovers a panic of run gets the signals of its process back.
func TestMainLetsTheSignalsGoAfterAPanic(t *testing.T) {
	skipWithoutSignals(t)
	if signal.Ignored(syscall.SIGTERM) {
		t.Skip("this process ignores the signal")
	}
	child := start(t, "panics")
	child.says(t, "recovered")
	child.signal(t, syscall.SIGTERM)
	child.endsBy(t, syscall.SIGTERM)
}

func skipWithoutSignals(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("a process cannot send these signals to another on Windows")
	}
}

type process struct {
	cmd         *exec.Cmd
	output      *bufio.Reader
	diagnostics *strings.Builder
}

func start(t *testing.T, program string) process {
	t.Helper()
	// The limit is only for a child that hangs
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMainOfAProgram$")
	cmd.Env = append(os.Environ(), inChild+"="+program)
	// The pipe stays open, for a program that reads it
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close() })
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	diagnostics := &strings.Builder{}
	cmd.Stderr = diagnostics
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Runs first: a child whose test failed early is ended and waited for
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			cancel()
			_ = cmd.Wait()
		}
	})
	return process{cmd, bufio.NewReader(out), diagnostics}
}

func (p process) says(t *testing.T, want string) {
	t.Helper()
	if got, err := p.output.ReadString('\n'); got != want+"\n" {
		t.Fatalf("the program says %q (%v), want %q", got, err, want)
	}
}

func (p process) signal(t *testing.T, sig os.Signal) {
	t.Helper()
	if err := p.cmd.Process.Signal(sig); err != nil {
		t.Fatal(err)
	}
}

// endsBy waits for a process that a signal ended.
func (p process) endsBy(t *testing.T, sig syscall.Signal) {
	t.Helper()
	// Wait closes the pipes only after the process has ended
	_ = p.cmd.Wait()
	state := p.cmd.ProcessState
	if got, ok := state.Sys().(syscall.WaitStatus); !ok || !got.Signaled() || got.Signal() != sig {
		t.Errorf("the process ended with %v, want the signal %v; stderr %q", state, sig, p.diagnostics)
	}
}

func (p process) ends(t *testing.T, code int, diagnostics string) {
	t.Helper()
	// Wait closes the pipe, so everything is read before it
	if _, err := io.Copy(io.Discard, p.output); err != nil {
		t.Fatal(err)
	}
	_ = p.cmd.Wait()
	if got := p.cmd.ProcessState.ExitCode(); got != code || p.diagnostics.String() != diagnostics {
		t.Errorf("exit %d, stderr %q; want %d, %q", got, p.diagnostics, code, diagnostics)
	}
}
