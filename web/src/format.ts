// SPDX-License-Identifier: Apache-2.0

/** Shown for what isn't known: nothing, which is never the same as 0. */
export const UNKNOWN = '';

const whole = new Intl.NumberFormat();
const UNITS = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'];

export function count(n: number | bigint): string {
  return whole.format(n);
}

/** "1 blob", "2 blobs". */
export function plural(n: number | bigint, one: string, many = `${one}s`): string {
  return `${count(n)} ${Number(n) === 1 ? one : many}`;
}

export function bytes(n: number | bigint): string {
  let v = Number(n);
  let unit = 0;
  while (v >= 1024 && unit < UNITS.length - 1) {
    v /= 1024;
    unit++;
  }
  return `${unit === 0 ? v : Number(v.toFixed(v < 10 ? 2 : 1))} ${UNITS[unit]}`;
}

/** The bytes that a text such as "10 GiB" means; undefined if it means none. */
export function parseBytes(text: string): number | undefined {
  const [, digits, unit] = /^\s*(\d+(?:\.\d+)?)\s*([kmgtp]?i?b?)\s*$/i.exec(text) ?? [];
  if (digits === undefined) return undefined;
  const power = Math.max('bkmgtp'.indexOf((unit![0] ?? 'b').toLowerCase()), 0);
  const n = Math.round(Number(digits) * 1024 ** power);
  return Number.isSafeInteger(n) ? n : undefined;
}

/** Bytes for a field: exact, so that saving what is there changes nothing. */
export function editBytes(n: number): string {
  let unit = 0;
  while (n > 0 && n % 1024 === 0 && unit < UNITS.length - 1) {
    n /= 1024;
    unit++;
  }
  return `${n} ${UNITS[unit]}`;
}

/** How long, in its largest unit: "5 min". */
export function span(seconds: number): string {
  if (seconds < 60) return `${Math.floor(seconds)} s`;
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return `${minutes} min`;
  const hours = Math.floor(minutes / 60);
  return hours < 48 ? `${hours} h` : `${Math.floor(hours / 24)} days`;
}

export function moment(at: string | { seconds: bigint } | undefined): string {
  if (!at) return UNKNOWN;
  const ms = typeof at === 'string' ? Date.parse(at) : Number(at.seconds) * 1000;
  return new Date(ms).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' });
}

/** Enough of a digest to tell it from others. */
export function shortDigest(digest: string): string {
  return digest.replace(/^(sha\d+:.{12}).+$/, '$1…');
}

/** A principal with enough of a key's ID to tell it from others. */
export function shortPrincipal(principal: string): string {
  return principal.replace(/^(key:key_[^-]{8}).+$/, '$1…');
}

/** A tag or pin name that fits on a phone: a long one keeps its start and its end. */
export const shortName = (name: string): string => (name.length > 32 ? `${name.slice(0, 20)}…${name.slice(-11)}` : name);
