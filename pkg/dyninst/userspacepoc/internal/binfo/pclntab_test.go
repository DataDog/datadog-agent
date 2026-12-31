package binfo

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
)

// A function's offset in the table that points past its end is the
// target's to choose: it must give an error, not a panic.
func TestFuncTabMalformed(t *testing.T) {
	tab := make([]byte, 100)
	const pcln = 72
	// One function at the text start, whose _func is far past the end.
	binary.LittleEndian.PutUint32(tab[pcln+4:], 0xffff)
	p := &pclntab{tab: tab, nfunc: 1, textStart: 0x1000, pcln: pcln}
	_, err := p.funcTab(0x1000 /* vaddr */, 16 /* size */)
	require.ErrorContains(t, err, "malformed pclntab")
	_, err = p.funcTab(0x1000+(1<<32) /* vaddr */, 16 /* size */)
	require.ErrorContains(t, err, "4 GiB")
}
