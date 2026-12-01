// FastCDC (normalized chunking, level 2), a port of internal/chunker.
// The gear table, masks and cut rules are the storage format: a different
// cut point means different block hashes and no dedup with the desktop
// client. fastcdc.test.ts checks this against the Go golden file
// internal/chunker/testdata/web_golden.json (design.md §7.9).
//
// The 64-bit gear hash h = h<<1 + gear[b] is kept as two uint32 halves.
// The masks test only the top bits, which for every supported average
// size (up to 2^30) lie in the high half.

export interface Params {
  min: number
  avg: number
  max: number
}

/** Production block sizes (design.md §4.1). */
export const DEFAULT_PARAMS: Params = { min: 1 << 20, avg: 4 << 20, max: 16 << 20 }

const GEAR_HI = new Uint32Array(256)
const GEAR_LO = new Uint32Array(256)
{
  // splitmix64, seed 0: the same table as internal/chunker.
  const M = (1n << 64n) - 1n
  let x = 0n
  for (let i = 0; i < 256; i++) {
    x = (x + 0x9e3779b97f4a7c15n) & M
    let z = x
    z = ((z ^ (z >> 30n)) * 0xbf58476d1ce4e5b9n) & M
    z = ((z ^ (z >> 27n)) * 0x94d049bb133111ebn) & M
    z = z ^ (z >> 31n)
    GEAR_HI[i] = Number(z >> 32n)
    GEAR_LO[i] = Number(z & 0xffffffffn)
  }
}

/** gear[0] as hex, for the golden test. */
export function gear0(): string {
  return GEAR_HI[0]!.toString(16).padStart(8, '0') + GEAR_LO[0]!.toString(16).padStart(8, '0')
}

/** Mask of the n most significant bits of the high half (n <= 32). */
function topBitsHi(n: number): number {
  return n >= 32 ? 0xffffffff : (0xffffffff << (32 - n)) >>> 0
}

interface Masks {
  small: number
  large: number
}

export function validate(p: Params): Masks {
  if (!(p.min > 0 && p.min < p.avg && p.avg < p.max)) throw new Error(`fastcdc: want 0 < min < avg < max`)
  if ((p.avg & (p.avg - 1)) !== 0) throw new Error(`fastcdc: avg ${p.avg} is not a power of two`)
  const b = Math.log2(p.avg)
  if (b + 2 > 32) throw new Error('fastcdc: avg too large')
  return { small: topBitsHi(b + 2), large: topBitsHi(b - 2) }
}

/** Length of the next block at the start of data (Go: Chunker.cutPoint). */
export function cutPoint(data: Uint8Array<ArrayBuffer>, p: Params, m: Masks): number {
  let n = data.length
  if (n <= p.min) return n
  if (n > p.max) n = p.max
  const normal = Math.min(p.avg, n)
  let hi = 0
  let lo = 0
  let i = p.min // FastCDC skips hashing the first min bytes
  for (; i < normal; i++) {
    const g = data[i]!
    hi = ((hi << 1) | (lo >>> 31)) >>> 0
    const sum = ((lo << 1) >>> 0) + GEAR_LO[g]!
    lo = sum >>> 0
    hi = (hi + GEAR_HI[g]! + (sum > 0xffffffff ? 1 : 0)) >>> 0
    if ((hi & m.small) === 0) return i + 1
  }
  for (; i < n; i++) {
    const g = data[i]!
    hi = ((hi << 1) | (lo >>> 31)) >>> 0
    const sum = ((lo << 1) >>> 0) + GEAR_LO[g]!
    lo = sum >>> 0
    hi = (hi + GEAR_HI[g]! + (sum > 0xffffffff ? 1 : 0)) >>> 0
    if ((hi & m.large) === 0) return i + 1
  }
  return n
}

export interface Chunk {
  offset: number
  data: Uint8Array<ArrayBuffer>
}

/**
 * Splits a Blob (a File) into blocks, reading it in windows so at most
 * 2 × max bytes are in memory. Like the Go chunker, a cut is only decided
 * with at least max bytes buffered or at the end of the input.
 */
export async function* chunkBlob(blob: Blob, p: Params = DEFAULT_PARAMS): AsyncGenerator<Chunk> {
  const masks = validate(p)
  let buf: Uint8Array<ArrayBuffer> = new Uint8Array(0)
  let offset = 0
  let readPos = 0
  for (;;) {
    if (buf.length < p.max && readPos < blob.size) {
      const more = new Uint8Array(await blob.slice(readPos, readPos + 2 * p.max - buf.length).arrayBuffer())
      readPos += more.length
      const next = new Uint8Array(buf.length + more.length)
      next.set(buf)
      next.set(more, buf.length)
      buf = next
    }
    if (buf.length === 0) return
    const cut = cutPoint(buf, p, masks)
    yield { offset, data: buf.subarray(0, cut) }
    offset += cut
    buf = buf.subarray(cut)
  }
}
