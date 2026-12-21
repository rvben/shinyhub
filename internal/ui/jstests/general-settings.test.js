import { test } from 'node:test';
import assert from 'node:assert/strict';
import { generalPatch } from '../static/views/general-settings.js';

const saved = { name: 'Sales', description: 'Weekly figures', project: 'finance' };

test('only the edited field is sent, so other changes saved meanwhile survive', () => {
  assert.deepEqual(generalPatch(saved, { ...saved, description: 'Daily figures' }), { description: 'Daily figures' });
  assert.deepEqual(generalPatch(saved, { ...saved, name: 'Revenue ' }), { name: 'Revenue' });
  assert.deepEqual(generalPatch(saved, { ...saved, project: 'ops' }), { project_slug: 'ops' });
});

test('clearing a field sends an empty value', () => {
  assert.deepEqual(generalPatch(saved, { name: ' ', description: '', project: '' }),
    { name: '', description: '', project_slug: '' });
});

test('nothing is sent for an untouched form or for added whitespace', () => {
  assert.deepEqual(generalPatch(saved, { ...saved }), {});
  assert.deepEqual(generalPatch(saved, { ...saved, name: ' Sales ' }), {});
  const padded = { ...saved, description: ' kept as stored ' };
  assert.deepEqual(generalPatch(padded, { ...padded }), {});
});
