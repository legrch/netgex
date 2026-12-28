package safe

import "strings"

// Sites returns the text of a stack, as debug.Stack gives it, without the arguments of the
// calls. They are words of memory, among them numbers that the application may hold private.
// What stays are the names of the functions, their files and lines.
func Sites(stack []byte) string {
	lines := strings.Split(string(stack), "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "\t") || !strings.HasSuffix(line, ")") {
			continue // a file, the goroutine or what created it
		}
		// The arguments themselves have braces and no parentheses.
		lines[i] = line[:strings.LastIndexByte(line, '(')] + "()"
	}
	return strings.Join(lines, "\n")
}
