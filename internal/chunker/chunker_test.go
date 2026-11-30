package chunker

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"math/rand/v2"
	"testing"
	"testing/iotest"
)

// small keeps tests fast while exercising the same code paths.
var small = Params{Min: 2 << 10, Avg: 8 << 10, Max: 32 << 10}

func randomBytes(seed uint64, n int) []byte {
	r := rand.New(rand.NewPCG(seed, seed^0x5eed))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

func split(t *testing.T, data []byte, p Params) []Block {
	t.Helper()
	blocks, err := Split(bytes.NewReader(data), p)
	if err != nil {
		t.Fatal(err)
	}
	return blocks
}

func TestBlocksCoverInputWithinBounds(t *testing.T) {
	data := randomBytes(1, 3<<20)
	blocks := split(t, data, small)
	var off int64
	for i, b := range blocks {
		if b.Offset != off {
			t.Fatalf("block %d offset %d, want %d", i, b.Offset, off)
		}
		if b.Size > int64(small.Max) || (i < len(blocks)-1 && b.Size < int64(small.Min)) {
			t.Fatalf("block %d size %d out of bounds", i, b.Size)
		}
		if b.Hash != sha256.Sum256(data[off:off+b.Size]) {
			t.Fatalf("block %d hash mismatch", i)
		}
		off += b.Size
	}
	if off != int64(len(data)) {
		t.Fatalf("covered %d of %d bytes", off, len(data))
	}
	avg := len(data) / len(blocks)
	if avg < small.Avg/2 || avg > small.Avg*2 {
		t.Errorf("average block size %d, want about %d", avg, small.Avg)
	}
}

func TestSmallAndEmptyInput(t *testing.T) {
	if got := split(t, nil, small); len(got) != 0 {
		t.Errorf("empty input gave %d blocks", len(got))
	}
	data := randomBytes(2, small.Min)
	if got := split(t, data, small); len(got) != 1 || got[0].Size != int64(len(data)) {
		t.Errorf("input of min size gave %+v, want one block", got)
	}
}

// Reads may return fewer bytes than asked; cut points must not depend on it.
func TestIndependentOfReadSizes(t *testing.T) {
	data := randomBytes(3, 1<<20)
	want := split(t, data, small)
	got, err := Split(iotest.OneByteReader(bytes.NewReader(data)), small)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("%d blocks, want %d", len(got), len(want))
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("block %d differs", i)
		}
	}
}

// The point of CDC: an insertion only disturbs nearby blocks.
func TestInsertionOnlyChangesNearbyBlocks(t *testing.T) {
	data := randomBytes(4, 2<<20)
	mid := len(data) / 2
	edited := append(append(append([]byte{}, data[:mid]...), []byte("inserted")...), data[mid:]...)

	before := map[[32]byte]bool{}
	for _, b := range split(t, data, small) {
		before[b.Hash] = true
	}
	after := split(t, edited, small)
	changed := 0
	for _, b := range after {
		if !before[b.Hash] {
			changed++
		}
	}
	if changed > 2 {
		t.Errorf("%d of %d blocks changed after a mid-file insertion, want <= 2", changed, len(after))
	}
}

func TestMaxSizeOnUniformData(t *testing.T) {
	// All-zero input never satisfies the mask, so every block is Max.
	blocks := split(t, make([]byte, 3*small.Max+5), small)
	if len(blocks) != 4 || blocks[0].Size != int64(small.Max) || blocks[3].Size != 5 {
		t.Errorf("got %d blocks, first %d, last %d", len(blocks), blocks[0].Size, blocks[len(blocks)-1].Size)
	}
}

// Golden values pin the storage format: if this fails, existing block
// hashes would no longer dedup. Do not update it casually.
func TestGoldenFormat(t *testing.T) {
	if got := gear[0]; got != 0xe220a8397b1dcdaf {
		t.Errorf("gear[0] = %#x", got)
	}
	data := randomBytes(42, 24<<20)
	h := sha256.New()
	for _, b := range split(t, data, Default) {
		h.Write(b.Hash[:])
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != goldenDefault {
		t.Errorf("default-params block hashes digest = %s", got)
	}
}

const goldenDefault = "b8a557c5cd9b91462f6d1912b3e303b13a61a592072bf3dc73538f03830d34d8"

func TestInvalidParams(t *testing.T) {
	for _, p := range []Params{{0, 8, 16}, {8, 8, 16}, {2, 6, 16}, {2, 8, 8}} {
		if _, err := New(bytes.NewReader(nil), p); err == nil {
			t.Errorf("New accepted %+v", p)
		}
	}
}

func TestContentHashEmpty(t *testing.T) {
	want := sha256.Sum256(nil)
	if got := ContentHash(nil); !bytes.Equal(got, want[:]) {
		t.Errorf("ContentHash(nil) = %x", got)
	}
}

func BenchmarkDefault(b *testing.B) {
	data := randomBytes(5, 64<<20)
	b.SetBytes(int64(len(data)))
	for b.Loop() {
		c, _ := New(bytes.NewReader(data), Default)
		for {
			if _, err := c.Next(); err == io.EOF {
				break
			}
		}
	}
}
