// SPDX-License-Identifier: Apache-2.0
// The fields with the real Void components, which move what is inside them.
import '@voidable/ui/components/field';
import '@voidable/ui/components/combobox';
import '@voidable/ui/components/input';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { mount, unmount } from '../src/index';

// jsdom has no form side of ElementInternals.
Object.assign(ElementInternals.prototype, { setFormValue() {}, setValidity() {} });

let el: HTMLElement;
let refuse = false;

const settle = () => new Promise((done) => setTimeout(done, 50));
const press = async (name: string) => {
  const found = [...el.querySelectorAll('void-button')].find((b) => b.textContent!.trim() === name);
  found!.dispatchEvent(new CustomEvent('void-click', { bubbles: true }));
  await settle();
};
const field = (label: string) => el.querySelector(`void-field[label="${label}"]`)!;
/** What a screen reader says about the control of a field, beside its name. */
const described = (label: string) =>
  (field(label).querySelector('input')!.getAttribute('aria-describedby') ?? '')
    .split(' ')
    .filter(Boolean)
    .map((id) => document.getElementById(id)!.textContent);

beforeEach(() => {
  Element.prototype.scrollIntoView = () => {};
  refuse = false;
  el = document.body.appendChild(document.createElement('div'));
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (refuse && init.method === 'POST') {
      return new Response(JSON.stringify({ code: 'FACTORY_ERROR_CODE_ALREADY_EXISTS', message: 'taken' }), { status: 409 });
    }
    const found = url.includes('/namespaces?') && url.includes('q=te');
    return new Response(JSON.stringify(found ? { namespaces: [{ namespace_id: 'ns_1', slug: 'team' }], next_page_token: 'more' } : {}));
  });
});

afterEach(() => {
  unmount(el);
  el.remove();
  vi.unstubAllGlobals();
});

const open = async (route: string) => {
  mount(el, { fort: 'home', apiBase: '/forts/home/api/factory/', connected: true, route: `/forts/home/factory${route}` });
  await settle();
};

it('describes a control with its helper, and with its error alone while there is one', async () => {
  const helper = 'Lowercase letters, digits, and hyphens. Forms the first part of every image address.';
  await open('');
  await press('New namespace');
  expect(described('Name')).toEqual([helper]);
  field('Name').querySelector('void-input')!.dispatchEvent(new CustomEvent('void-input', { detail: { value: 'team' } }));
  await settle();
  refuse = true;
  el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
  await settle();
  expect(described('Name')).toEqual(['This name is taken.']);
  expect(field('Name').querySelector('void-field-helper')!.hasAttribute('hidden')).toBe(true);
  // Said once: by the field, and not by the control as well.
  expect(field('Name').textContent!.split('This name is taken.')).toHaveLength(2);
});

it('keeps up with a helper that comes and goes', async () => {
  await open('/grants');
  await press('New grant');
  expect(described('Namespace')).toEqual([]);
  expect(described('Repository')).toEqual(['Choose its namespace first.']);

  const namespace = field('Namespace').querySelector('void-combobox')!;
  namespace.dispatchEvent(new CustomEvent('void-input', { detail: { value: 'te' } }));
  await new Promise((done) => setTimeout(done, 400));
  expect(described('Namespace')).toEqual([expect.stringMatching(/^The first \d+ matches are listed\. Type more to find others\.$/)]);

  namespace.dispatchEvent(new CustomEvent('void-change', { detail: { value: 'ns_1' } }));
  await settle();
  expect(field('Repository').querySelector('void-field-helper')).toBeNull();
  expect(described('Repository')).toEqual([]);
});
