// SPDX-License-Identifier: Apache-2.0
import { describe, expect, it } from 'vitest';
import { bytes, editBytes, parseBytes, shortDigest, shortName } from '../src/format';
import { parsePlace, placeHref, type Place } from '../src/route';

describe('sizes', () => {
  it('are read as people write them', () => {
    expect(['0', '10 GiB', '1.5m', '512 kb', '7 B'].map(parseBytes)).toEqual([0, 10 * 1024 ** 3, 1.5 * 1024 ** 2, 512 * 1024, 7]);
    expect(['', '-1', 'ten', '1 XB', '99999999 PiB'].map(parseBytes)).toEqual(Array(5).fill(undefined));
  });

  it('survive being edited', () => {
    for (const n of [0, 1, 1023, 1025, 1536, 10 * 1024 ** 3, 123456789]) expect(parseBytes(editBytes(n))).toBe(n);
  });

  it('are shown short', () => {
    expect([0, 1023, 1536, 20 * 1024 ** 3].map(bytes)).toEqual(['0 B', '1023 B', '1.5 KiB', '20 GiB']);
    expect(shortDigest(`sha256:${'ab'.repeat(32)}`)).toBe('sha256:abababababab…');
  });
});

describe('addresses', () => {
  it('lead back to where they came from', () => {
    const places: Place[] = [
      { view: 'registry' },
      { view: 'namespace', id: 'ns_1' },
      { view: 'repository', id: 'img/1', tab: 'images' },
      { view: 'repository', id: 'img_1', tab: 'pins' },
      { view: 'grants' },
      { view: 'keys' },
      { view: 'cleanup' },
      { view: 'storage' },
    ];
    for (const fort of ['home', undefined]) for (const p of places) expect(parsePlace(placeHref(fort, p))).toEqual(p);
  });

  it('show the start when they are nothing', () => {
    for (const a of [undefined, '', '/factory', '/factory/x', '/forts/home/factory/namespaces/', '/forts/home/factory/namespaces/%', '/elsewhere/storage']) {
      expect(parsePlace(a)).toEqual({ view: 'registry' });
    }
  });
});

describe('a long name', () => {
  it('keeps its start and its end', () => {
    expect(shortName('v1.2.3')).toBe('v1.2.3');
    expect(shortName('a'.repeat(32))).toBe('a'.repeat(32));
    expect(shortName('sha-0123456789abcdef0123456789abcdef01234567')).toBe('sha-0123456789abcdef…def01234567');
  });
});
