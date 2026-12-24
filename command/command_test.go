package command_test

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/legrch/netgex/command"
)

// call is what a command got.
type call struct {
	name        string
	args        []string
	in          io.ReadCloser
	out         io.WriteCloser
	diagnostics io.Writer
}

// recorder makes commands that record their calls.
type recorder struct{ calls []call }

func (r *recorder) command(name string, code int) command.Command {
	return command.Command{Name: name, Run: func(args []string, in io.ReadCloser, out io.WriteCloser, diagnostics io.Writer) int {
		r.calls = append(r.calls, call{name, args, in, out, diagnostics})
		return code
	}}
}

func table(t *testing.T, commands ...command.Command) command.Table {
	t.Helper()
	made, err := command.New(commands...)
	if err != nil {
		t.Fatal(err)
	}
	return made
}

func TestNewRefuses(t *testing.T) {
	var r recorder
	for name, tt := range map[string]struct {
		commands []command.Command
		want     string
	}{
		"no name": {[]command.Command{r.command("serve", 0), r.command("", 0)}, "command: a command has no name"},
		"no run":  {[]command.Command{{Name: "serve"}}, `command: "serve" has no Run`},
		"a name that comes twice": {
			[]command.Command{r.command("serve", 0), r.command("check", 0), r.command("serve", 1)}, `command: "serve" comes twice`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			made, err := command.New(tt.commands...)
			if err == nil || err.Error() != tt.want {
				t.Errorf("New() = %v, want %s", err, tt.want)
			}
			if _, found := made.Dispatch([]string{"serve"}, nil, nil, nil); found {
				t.Error("the refused table finds a command")
			}
		})
	}
	if len(r.calls) != 0 {
		t.Errorf("New ran %v", r.calls)
	}
}

func TestDispatchRunsTheNamedCommandOnce(t *testing.T) {
	for _, code := range []int{0, 1, 2, 64, 127, -1} {
		var r recorder
		made := table(t, r.command("a", 100), r.command("b", code), r.command("c", 100))
		if got, found := made.Dispatch([]string{"b"}, nil, nil, nil); got != code || !found {
			t.Errorf("Dispatch() = %d, %t, want %d", got, found, code)
		}
		if len(r.calls) != 1 || r.calls[0].name != "b" {
			t.Errorf("ran %v", r.calls)
		}
	}
}

func TestDispatchFindsOnlyTheExactName(t *testing.T) {
	var r recorder
	made := table(t, r.command("serve", 7))
	var out stream
	var diagnostics bytes.Buffer
	for _, args := range [][]string{nil, {}, {""}, {"serv"}, {"serve2"}, {"Serve"}, {" serve"}, {"serve "}, {"--serve"}, {"x", "serve"}} {
		if code, found := made.Dispatch(args, nil, &out, &diagnostics); code != 0 || found {
			t.Errorf("Dispatch(%q) = %d, %t", args, code, found)
		}
	}
	if _, found := (command.Table{}).Dispatch([]string{"serve"}, nil, &out, &diagnostics); found {
		t.Error("the zero table finds a command")
	}
	if len(r.calls) != 0 || out.Len() != 0 || out.closed || diagnostics.Len() != 0 {
		t.Errorf("ran %v, stdout %q, diagnostics %q", r.calls, &out.Buffer, &diagnostics)
	}
}

type stream struct {
	bytes.Buffer
	closed bool
}

func (s *stream) Close() error { s.closed = true; return nil }

func TestTheArgumentsAreNotCopied(t *testing.T) {
	var r recorder
	made := table(t, r.command("serve", 0))
	args := []string{"serve", "--id", "", "tail"}
	made.Dispatch(args, nil, nil, nil)
	made.Dispatch(args[:1], nil, nil, nil)
	if len(r.calls) != 2 {
		t.Fatalf("ran %d times", len(r.calls))
	}
	if got := r.calls[0].args; len(got) != 3 || &got[0] != &args[1] || !slices.Equal(args, []string{"serve", "--id", "", "tail"}) {
		t.Errorf("arguments %q are not args[1:] itself", got)
	}
	if got := r.calls[1].args; len(got) != 0 {
		t.Errorf("no arguments became %q", got)
	}
}

func TestTheStreamsAreNotWrapped(t *testing.T) {
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = read.Close(), write.Close() }()
	var in, out stream
	for name, want := range map[string]call{
		"files": {in: read, out: write, diagnostics: os.Stderr},
		"other": {in: &in, out: &out, diagnostics: &bytes.Buffer{}},
		"none":  {},
	} {
		t.Run(name, func(t *testing.T) {
			var r recorder
			table(t, r.command("serve", 0)).Dispatch([]string{"serve"}, want.in, want.out, want.diagnostics)
			got := r.calls[0]
			if got.in != want.in || got.out != want.out || got.diagnostics != want.diagnostics {
				t.Errorf("got %T, %T, %T", got.in, got.out, got.diagnostics)
			}
		})
	}
	if in.closed || out.closed {
		t.Error("a stream was closed")
	}
}

func TestAPanicIsNotRecovered(t *testing.T) {
	made := table(t, command.Command{Name: "serve", Run: func([]string, io.ReadCloser, io.WriteCloser, io.Writer) int { panic("mine") }})
	defer func() {
		if got := recover(); got != "mine" {
			t.Errorf("recovered %v", got)
		}
	}()
	made.Dispatch([]string{"serve"}, nil, nil, nil)
}

func TestTheTableKeepsItsCommands(t *testing.T) {
	var r recorder
	commands := []command.Command{r.command("serve", 1)}
	made := table(t, commands...)
	commands[0] = r.command("other", 2)
	if code, found := made.Dispatch([]string{"serve"}, nil, nil, nil); code != 1 || !found {
		t.Errorf("Dispatch() = %d, %t", code, found)
	}
}

// A small helper of a program must not get the servers of this module.
func TestDependencies(t *testing.T) {
	out, err := exec.CommandContext(t.Context(), "go", "list", "-deps", ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	for name := range strings.FieldsSeq(string(out)) {
		if strings.Contains(name, ".") && name != "github.com/legrch/netgex/command" {
			t.Errorf("command depends on %s", name)
		}
	}
}
