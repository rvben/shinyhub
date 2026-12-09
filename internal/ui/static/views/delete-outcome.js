// Notice for a successful DELETE /api/apps/:slug, from its response body.
//
// The app is gone either way; what the body adds is whether its files and
// provider resources went with it. `text` is the body as read, or null when
// reading it failed. The server states the outcome as cleanup "complete",
// which needs no notice, or "deferred", reported with the server's message.
// A body that does not state it (unreadable, not JSON, or without the field)
// says nothing either way, so the notice says the cleanup outcome is unknown
// rather than letting it pass as complete.
export function deletionCleanupNotice(slug, text) {
  const unknown = `Deleted ${slug}, but the server did not say whether its files and resources were cleaned up.`;
  if (text === null || text === undefined) return unknown;
  let body;
  try {
    body = JSON.parse(text);
  } catch {
    return unknown;
  }
  if (body && body.cleanup === 'complete') return null;
  if (body && body.cleanup === 'deferred') {
    return `Deleted ${slug}. ${body.message || 'Its deletion could not be finished yet; deleting it again or the server\'s next start retries it.'}`;
  }
  return unknown;
}
