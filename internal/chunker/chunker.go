// Package chunker splits a stream into content-defined blocks with FastCDC
// (normalized chunking, level 2). See docs/design.md §4.1.
//
// Cut points depend only on content, so inserting bytes into a file only
// changes the blocks around the insertion. The gear table and masks are part
// of the storage format: changing them changes every block hash and defeats
// dedup against existing data, so they must never change.
package chunker

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/bits"
)

// Production block sizes (design.md §4.1).
const (
	MinSize = 1 << 20  // 1 MiB
	AvgSize = 4 << 20  // 4 MiB
	MaxSize = 16 << 20 // 16 MiB
)

// Params are the chunk size bounds. AvgSize must be a power of two.
type Params struct {
	Min, Avg, Max int
}

// Default is the parameter set used for all stored data.
var Default = Params{Min: MinSize, Avg: AvgSize, Max: MaxSize}

func (p Params) validate() error {
	if p.Min <= 0 || p.Min >= p.Avg || p.Avg >= p.Max {
		return fmt.Errorf("chunker: want 0 < min < avg < max, got %d/%d/%d", p.Min, p.Avg, p.Max)
	}
	if p.Avg&(p.Avg-1) != 0 {
		return fmt.Errorf("chunker: avg %d is not a power of two", p.Avg)
	}
	return nil
}

// gear is a fixed table of 256 pseudo-random values (splitmix64, seed 0).
var gear = func() (t [256]uint64) {
	var x uint64
	for i := range t {
		x += 0x9e3779b97f4a7c15
		z := x
		z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
		z = (z ^ (z >> 27)) * 0x94d049bb133111eb
		t[i] = z ^ (z >> 31)
	}
	return t
}()

// topBits returns a mask of the n most significant bits. With the gear
// hash (h<<1 + gear[b]) the high bits depend on the last 64 bytes.
func topBits(n int) uint64 { return ^uint64(0) << (64 - n) }

// Chunker reads blocks from a stream.
type Chunker struct {
	r            io.Reader
	p            Params
	maskS, maskL uint64
	buf          []byte
	start, end   int   // unread data is buf[start:end]
	offset       int64 // stream offset of buf[start]
	eof          bool
}

// New returns a Chunker over r with the given parameters.
func New(r io.Reader, p Params) (*Chunker, error) {
	if err := p.validate(); err != nil {
		return nil, err
	}
	b := bits.TrailingZeros(uint(p.Avg))
	return &Chunker{
		r:     r,
		p:     p,
		maskS: topBits(b + 2), // harder to cut before avg
		maskL: topBits(b - 2), // easier to cut after avg
		buf:   make([]byte, 2*p.Max),
	}, nil
}

// Chunk is one block. Data is only valid until the next call to Next.
type Chunk struct {
	Offset int64
	Data   []byte
}

// Next returns the next block, or io.EOF after the last one. An empty
// stream yields no blocks.
func (c *Chunker) Next() (Chunk, error) {
	if err := c.fill(); err != nil {
		return Chunk{}, err
	}
	n := c.end - c.start
	if n == 0 {
		return Chunk{}, io.EOF
	}
	cut := c.cutPoint(c.buf[c.start:c.end])
	ch := Chunk{Offset: c.offset, Data: c.buf[c.start : c.start+cut]}
	c.start += cut
	c.offset += int64(cut)
	return ch, nil
}

// fill ensures at least Max bytes are buffered unless the stream ended.
func (c *Chunker) fill() error {
	if c.eof || c.end-c.start >= c.p.Max {
		return nil
	}
	if c.start > 0 {
		c.end = copy(c.buf, c.buf[c.start:c.end])
		c.start = 0
	}
	for c.end < len(c.buf) {
		n, err := c.r.Read(c.buf[c.end:])
		c.end += n
		if errors.Is(err, io.EOF) {
			c.eof = true
			return nil
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// cutPoint returns the length of the next block in data.
func (c *Chunker) cutPoint(data []byte) int {
	n := len(data)
	if n <= c.p.Min {
		return n
	}
	if n > c.p.Max {
		n = c.p.Max
	}
	normal := c.p.Avg
	if n < normal {
		normal = n
	}
	var h uint64
	i := c.p.Min // FastCDC skips hashing the first Min bytes
	for ; i < normal; i++ {
		h = h<<1 + gear[data[i]]
		if h&c.maskS == 0 {
			return i + 1
		}
	}
	for ; i < n; i++ {
		h = h<<1 + gear[data[i]]
		if h&c.maskL == 0 {
			return i + 1
		}
	}
	return n
}

// Block describes a block without its data.
type Block struct {
	Offset int64
	Size   int64
	Hash   [32]byte // SHA-256 of the block content
}

// Split reads r to the end and returns its blocks with their SHA-256.
func Split(r io.Reader, p Params) ([]Block, error) {
	c, err := New(r, p)
	if err != nil {
		return nil, err
	}
	var out []Block
	for {
		ch, err := c.Next()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		out = append(out, Block{Offset: ch.Offset, Size: int64(len(ch.Data)), Hash: sha256.Sum256(ch.Data)})
	}
}

// ContentHash is the whole-file hash: SHA-256 of the concatenated block
// hashes (design.md §6.2). An empty file hashes the empty string.
func ContentHash(hashes [][]byte) []byte {
	h := sha256.New()
	for _, b := range hashes {
		h.Write(b)
	}
	return h.Sum(nil)
}
