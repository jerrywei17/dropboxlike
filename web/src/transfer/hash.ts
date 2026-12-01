// SHA-256 helpers. Block hashes travel as standard base64 (protojson bytes).

export async function sha256(data: BufferSource): Promise<Uint8Array<ArrayBuffer>> {
  return new Uint8Array(await crypto.subtle.digest('SHA-256', data))
}

export function toBase64(bytes: Uint8Array): string {
  let s = ''
  for (let i = 0; i < bytes.length; i += 0x8000) {
    s += String.fromCharCode(...bytes.subarray(i, i + 0x8000))
  }
  return btoa(s)
}

export function toHex(bytes: Uint8Array): string {
  return Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('')
}

/** Whole-file hash: SHA-256 of the concatenated block hashes (design.md §6.2). */
export async function contentHash(blockHashes: Uint8Array[]): Promise<Uint8Array> {
  const all = new Uint8Array(blockHashes.length * 32)
  blockHashes.forEach((h, i) => all.set(h, i * 32))
  return sha256(all)
}
