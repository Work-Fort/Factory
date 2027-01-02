// SPDX-License-Identifier: Apache-2.0
// Nothing may be kept in the browser: state belongs in Factory's database.
// Every test runs with these traps. Using browser storage throws, and fails the
// test even when the error is caught on the way.
import { afterEach, expect } from 'vitest';

const used: string[] = [];

/** What was used since the last call. */
export const takeUsed = () => used.splice(0);

function trap(on: object, name: string, label = name) {
  const refuse = () => {
    used.push(label);
    throw new Error(`${label} is banned: keep state in Factory's database`);
  };
  // Not enumerable: under Node, Lit's server shim copies all globals that are.
  Object.defineProperty(on, name, { enumerable: false, configurable: true, get: refuse, set: refuse });
}

// Vitest's global object isn't jsdom's own window, which document.defaultView is.
const windows = new Set<object>([globalThis]);
if (typeof document !== 'undefined') {
  windows.add(window);
  if (document.defaultView) windows.add(document.defaultView);
  trap(document, 'cookie', 'document.cookie');
}
for (const w of windows) for (const name of ['localStorage', 'sessionStorage', 'indexedDB', 'caches']) trap(w, name);

afterEach(() => {
  expect(takeUsed(), 'browser storage was used').toEqual([]);
});
