import { test } from 'node:test';
import assert from 'node:assert/strict';
import { deletionCleanupNotice } from '../static/views/delete-outcome.js';

test('a cleanup stated complete needs no notice', () => {
  assert.equal(deletionCleanupNotice('demo', '{"status":"deleted","cleanup":"complete"}'), null);
});

test('a response that does not state the cleanup leaves its outcome unknown', () => {
  for (const text of ['{"status":"deleted"}', '', '  \n', 'null']) {
    const notice = deletionCleanupNotice('demo', text);
    assert.match(notice, /^Deleted demo, but the server did not say/, `body ${JSON.stringify(text)}`);
  }
});

test('a deferred cleanup is reported with the server message', () => {
  assert.equal(
    deletionCleanupNotice('demo', '{"status":"deleted","cleanup":"deferred","message":"retried at next start"}'),
    'Deleted demo. retried at next start',
  );
});

test('a deferred cleanup without a message gets a default one', () => {
  assert.equal(
    deletionCleanupNotice('demo', '{"cleanup":"deferred"}'),
    "Deleted demo. Its deletion could not be finished yet; deleting it again or the server's next start retries it.",
  );
});

test('a body that is not JSON leaves the cleanup outcome unknown', () => {
  assert.match(deletionCleanupNotice('demo', '<html>proxy error</html>'), /^Deleted demo, but the server did not say/);
});

test('a truncated body leaves the cleanup outcome unknown', () => {
  assert.match(deletionCleanupNotice('demo', '{"status":"deleted","cle'), /did not say/);
});

test('a body that could not be read leaves the cleanup outcome unknown', () => {
  assert.match(deletionCleanupNotice('demo', null), /did not say/);
});
