package safe

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

type holder struct{}

//go:noinline
func (*holder) fail(private uint64) { panic(private) }

func TestSites_LeavesTheArgumentsOut(t *testing.T) {
	const private = 0x5ec4e7c0de
	got := Catch(func() { new(holder).fail(private) })
	word := fmt.Sprintf("%#x", uint64(private))
	assert.Contains(t, string(got.Stack), word, "the test proves nothing: the stack has no arguments")

	sites := Sites(got.Stack)
	assert.NotContains(t, sites, word)
	assert.Contains(t, sites, "safe.(*holder).fail()\n\t")
	assert.Contains(t, sites, "stack_test.go:")
}
