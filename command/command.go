// Package command picks what a program runs by its first argument.
//
// It is for the modes of one executable, such as "serve" or a helper the program
// starts itself, which need the streams of the process. The methods of a
// connect.Server become commands with transports/cli, whose Run fits in a Command.
//
// Main runs a program under a context that ends on a termination signal, with or
// without a Table.
package command

import (
	"errors"
	"fmt"
	"io"
	"slices"
)

// Command is one mode of a program.
type Command struct {
	// Name is the first argument that selects the command.
	Name string
	// Run gets the arguments after the name and returns the exit code. Build what
	// the command needs here, so that no other command pays for it.
	Run func(args []string, in io.ReadCloser, out io.WriteCloser, diagnostics io.Writer) int
}

// Table holds the commands of a program. It does not change, and the zero Table
// finds nothing.
type Table struct{ commands []Command }

// New makes a table of its own copy of commands. It fails for a command without a
// name or without Run and for a name that comes twice, and then returns the zero
// Table. It runs no command.
func New(commands ...Command) (Table, error) {
	seen := make(map[string]bool, len(commands))
	for _, c := range commands {
		switch {
		case c.Name == "":
			return Table{}, errors.New("command: a command has no name")
		case c.Run == nil:
			return Table{}, fmt.Errorf("command: %q has no Run", c.Name)
		case seen[c.Name]:
			return Table{}, fmt.Errorf("command: %q comes twice", c.Name)
		}
		seen[c.Name] = true
	}
	return Table{commands: slices.Clone(commands)}, nil
}

// Dispatch runs the command whose name is exactly args[0], the first argument after
// the name of the program, and returns its exit code. The command gets args[1:]
// itself and the very streams given here, nil ones too: nothing copies, wraps or
// closes them.
//
// When no command has the name, or there are no arguments, Dispatch returns 0 and
// false and writes nothing, so the usage and its exit code are the program's own. It
// adds no deadline, no log and no recovery from a panic.
func (t Table) Dispatch(
	args []string, in io.ReadCloser, out io.WriteCloser, diagnostics io.Writer,
) (code int, found bool) {
	if len(args) == 0 {
		return 0, false
	}
	for _, c := range t.commands {
		if c.Name == args[0] {
			return c.Run(args[1:], in, out, diagnostics), true
		}
	}
	return 0, false
}
