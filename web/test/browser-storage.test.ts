// @vitest-environment node
// SPDX-License-Identifier: Apache-2.0
// No source file may name browser storage. browser-storage.setup.ts catches what
// is only seen when it runs.
import { parseSync } from 'vite';
import { describe, expect, it } from 'vitest';
import page from '../index.html?raw';

const sources = import.meta.glob<string>('../src/**/*', { query: '?raw', import: 'default', eager: true });

const banned = new Set(['localStorage', 'sessionStorage', 'indexedDB', 'caches']);

type Node = Record<string, unknown> & { type: string };
const isNode = (v: unknown): v is Node => typeof (v as Node | null)?.type === 'string';

/** The name that an identifier, a string or a plain template stands for. */
function nameOf(node: unknown): string | undefined {
  if (!isNode(node)) return undefined;
  if (node.type === 'Identifier' || node.type === 'JSXIdentifier') return node.name as string;
  if (node.type === 'Literal' && typeof node.value === 'string') return node.value;
  if (node.type === 'TemplateLiteral') {
    const quasis = node.quasis as { value: { cooked: string } }[];
    if (quasis.length === 1) return quasis[0]!.value.cooked;
  }
  return undefined;
}

/** The browser storage that code names. Comments and the text of the UI don't count. */
function inCode(file: string, code: string): string[] {
  const { program, errors } = parseSync(file, code);
  // What can't be read can't be checked.
  if (errors.length) throw new Error(`${file}: ${errors[0]!.message}`);
  const found: string[] = [];
  const visit = (value: unknown): void => {
    if (Array.isArray(value)) return value.forEach(visit);
    if (!isNode(value)) return;
    const name = nameOf(value);
    if (name !== undefined && banned.has(name)) found.push(name);
    // `cookie` is an ordinary word elsewhere: only reading it off something counts.
    if (value.type === 'MemberExpression' && nameOf(value.property) === 'cookie') found.push('document.cookie');
    if (value.type === 'ObjectPattern') {
      for (const p of value.properties as Node[]) if (nameOf(p.key) === 'cookie') found.push('document.cookie');
    }
    Object.values(value).forEach(visit);
  };
  visit(program);
  return found;
}

/** The same for HTML and anything else that isn't a module, by words alone. */
const inText = (text: string): string[] =>
  text.replace(/<!--[\s\S]*?-->/g, '').match(/\b(?:localStorage|sessionStorage|indexedDB|caches|document\s*\.\s*cookie)\b/g) ?? [];

const scan = (file: string, text: string) => (/\.[cm]?[jt]sx?$/.test(file) ? inCode(file, text) : inText(text));

describe('browser storage', () => {
  it('is named nowhere in the web UI', () => {
    expect(Object.keys(sources)).toEqual(expect.arrayContaining(['../src/index.tsx', '../src/client.ts']));
    const files = { ...sources, '../index.html': page };
    const found = Object.entries(files).flatMap(([file, text]) => scan(file, text).map((name) => `${file}: ${name}`));
    expect(found, "keep state in Factory's database, not in the browser").toEqual([]);
  });

  it.each([
    ['localStorage.setItem("a", "b")', 'localStorage'],
    ['window.sessionStorage.clear()', 'sessionStorage'],
    ['globalThis?.indexedDB', 'indexedDB'],
    ['await caches.open("a")', 'caches'],
    ['self.caches', 'caches'],
    ["window['localStorage']", 'localStorage'],
    ['globalThis[`sessionStorage`]', 'sessionStorage'],
    ['const { localStorage: kept } = window', 'localStorage'],
    ["Reflect.get(window, 'indexedDB')", 'indexedDB'],
    ['const a = <b title={localStorage.a}>{1}</b>', 'localStorage'],
    ['const a = `${localStorage.a}`', 'localStorage'],
    ['document.cookie = "a=b"', 'document.cookie'],
    ["document['cookie']", 'document.cookie'],
    ['const { cookie } = document', 'document.cookie'],
  ])('is found in %s', (code, name) => {
    expect(scan('a.tsx', `${code};\nexport {};`)).toContain(name);
  });

  it('is not found in comments, text or longer names', () => {
    const code = `// localStorage
      /* document.cookie, caches */
      const cachesCleared = 'the caches are cleared', url = 'https://x/localStorage'; /* sessionStorage */
      const a = <p>It caches images in indexedDB, not in a cookie.</p>;`;
    expect(scan('a.tsx', code)).toEqual([]);
  });

  it('is found in a page, outside its comments', () => {
    expect(scan('a.html', '<!-- localStorage --><script>sessionStorage.a = document.cookie</script>')).toEqual(['sessionStorage', 'document.cookie']);
  });

  it('is not passed over in a file that does not parse', () => {
    expect(() => scan('a.ts', 'const = localStorage')).toThrow('a.ts');
  });
});
