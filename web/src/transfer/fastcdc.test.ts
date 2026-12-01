import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { describe, expect, it } from 'vitest'
import { chunkBlob, gear0, type Params } from './fastcdc'
import { contentHash, sha256, toHex } from './hash'

// Written by the Go chunker (TestWebGolden); both sides must agree.
const goldenPath = fileURLToPath(new URL('../../../internal/chunker/testdata/web_golden.json', import.meta.url))

interface GoldenCase {
  name: string
  input: 'splitmix' | 'zeros'
  seed: number
  length: number
  params: { Min: number; Avg: number; Max: number }
  blocks: { offset: number; size: number; hash: string }[]
  contentHash: string
}
const golden = JSON.parse(readFileSync(goldenPath, 'utf8')) as { gear0: string; cases: GoldenCase[] }

/** Same input as splitmixBytes in the Go test. */
function splitmixBytes(seed: number, n: number): Uint8Array<ArrayBuffer> {
  const M = (1n << 64n) - 1n
  const out = new Uint8Array(n + 8)
  let x = BigInt(seed)
  for (let i = 0; i < n; i += 8) {
    x = (x + 0x9e3779b97f4a7c15n) & M
    let z = x
    z = ((z ^ (z >> 30n)) * 0xbf58476d1ce4e5b9n) & M
    z = ((z ^ (z >> 27n)) * 0x94d049bb133111ebn) & M
    z = z ^ (z >> 31n)
    const lo = Number(z & 0xffffffffn)
    const hi = Number(z >> 32n)
    out[i] = lo & 0xff
    out[i + 1] = (lo >>> 8) & 0xff
    out[i + 2] = (lo >>> 16) & 0xff
    out[i + 3] = lo >>> 24
    out[i + 4] = hi & 0xff
    out[i + 5] = (hi >>> 8) & 0xff
    out[i + 6] = (hi >>> 16) & 0xff
    out[i + 7] = hi >>> 24
  }
  return out.subarray(0, n)
}

describe('fastcdc matches internal/chunker', () => {
  it('has the same gear table', () => {
    expect(gear0()).toBe(golden.gear0)
  })

  for (const c of golden.cases) {
    it(c.name, async () => {
      const data = c.input === 'splitmix' ? splitmixBytes(c.seed, c.length) : new Uint8Array(c.length)
      const p: Params = { min: c.params.Min, avg: c.params.Avg, max: c.params.Max }
      const got: { offset: number; size: number; hash: string }[] = []
      const hashes: Uint8Array[] = []
      for await (const ch of chunkBlob(new Blob([data]), p)) {
        const h = await sha256(ch.data)
        hashes.push(h)
        got.push({ offset: ch.offset, size: ch.data.length, hash: toHex(h) })
      }
      expect(got).toEqual(c.blocks)
      expect(toHex(await contentHash(hashes))).toBe(c.contentHash)
    })
  }
})
