import { describe, expect, it } from 'vitest'
import type { NamespaceInfo } from '@/api/types'
import { basename, clean, isWithin, join, nameError, parent, resolve, toDisplay } from './paths'

const shared = (nsId: string, mountPath: string): NamespaceInfo => ({
  nsId,
  kind: 'shared',
  name: mountPath.slice(1),
  role: 'editor',
  ownerUserId: '1',
  ownerEmail: 'o@example.com',
  mountPath,
  mountFileId: 'f' + nsId,
})

describe('paths', () => {
  it('cleans like internal/dbxpath', () => {
    expect(clean('')).toBe('/')
    expect(clean('a//b/')).toBe('/a/b')
    expect(clean('/Café')).toBe('/Café')
    expect(() => clean('/a/../b')).toThrow()
    expect(join('/a', 'b/c')).toBe('/a/b/c')
    expect(parent('/a/b')).toBe('/a')
    expect(parent('/a')).toBe('/')
    expect(basename('/a/b.txt')).toBe('b.txt')
    expect(nameError('ok.txt')).toBeNull()
    expect(nameError('a/b')).not.toBeNull()
  })

  it('compares case-insensitively', () => {
    expect(isWithin('/Proj/x', '/proj')).toBe(true)
    expect(isWithin('/project', '/proj')).toBe(false)
    expect(isWithin('/anything', '/')).toBe(true)
  })

  it('resolves mount points by longest prefix', () => {
    const nss = [shared('20', '/Team'), shared('30', '/Team Docs')]
    expect(resolve('/notes/a.txt', '10', nss)).toMatchObject({ nsId: '10', path: '/notes/a.txt', mount: null })
    const inTeam = resolve('/team/spec.md', '10', nss)
    expect(inTeam).toMatchObject({ nsId: '20', path: '/spec.md' })
    expect(resolve('/Team Docs', '10', nss)).toMatchObject({ nsId: '30', path: '/' })
    expect(toDisplay(inTeam, '/x/y')).toBe('/Team/x/y')
    expect(toDisplay(inTeam, '/')).toBe('/Team')
  })
})
