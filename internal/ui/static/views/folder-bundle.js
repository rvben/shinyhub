// Decides which files of a dropped folder are uploaded. It mirrors the CLI's
// bundle walk (internal/cli/deploy.go and internal/bundle), so a folder ships
// the same files whether it is dropped on the dashboard or deployed from a
// terminal.
import { inspectBundleEntry } from './bundle-filter.js';

const IGNORE_FILES = ['.shinyhubignore', '.gitignore'];

// parseIgnore compiles an ignore file with the semantics of the matcher the
// CLI uses (github.com/sabhiram/go-gitignore), which differ from Git's own in
// places. internal/bundle/testdata/ignore-cases.json holds cases both
// implementations are tested against.
export function parseIgnore(text) {
  const patterns = [];
  let hasNegation = false;
  for (const line of String(text).split('\n')) {
    if (line.trim().startsWith('!')) hasNegation = true;
    const pattern = compileLine(line);
    if (pattern) patterns.push(pattern);
  }
  return {
    hasNegation,
    // A directory is matched with a trailing slash.
    matches(path) {
      let ignored = false;
      for (const { re, negate } of patterns) {
        if (re.test(path)) ignored = !negate;
      }
      return ignored;
    },
  };
}

// The steps and their order are go-gitignore's getPatternFromLine. STAR marks a
// regex "*" that the glob conversion must leave alone.
const STAR = '#$~';
function compileLine(raw) {
  let line = raw.replace(/\r+$/, '');
  if (line.startsWith('#')) return null;
  line = line.replace(/^ +| +$/g, '');
  if (line === '') return null;
  const negate = line[0] === '!';
  if (negate) line = line.slice(1);
  if (/^[#!]/.test(line)) line = line.slice(1);
  if (/([^/+])\/.*\*\./.test(line) && line[0] !== '/') line = '/' + line;
  line = line.replace(/\./g, () => '\\.');
  if (line.startsWith('/**/')) line = line.slice(1);
  line = line
    .replace(/\/\*\*\//g, () => '(/|/.+/)')
    .replace(/\*\*\//g, () => `(|.${STAR}/)`)
    .replace(/\/\*\*/g, () => `(|/.${STAR})`)
    .replace(/\\\*/g, () => '\\' + STAR)
    .replace(/\*/g, () => '([^/]*)')
    .replace(/\?/g, () => '\\?')
    .replaceAll(STAR, () => '*');
  let expr = line + (line.endsWith('/') ? '(|.*)$' : '(|/.*)$');
  expr = expr.startsWith('/') ? '^(|/)' + expr.slice(1) : '^(|.*/)' + expr;
  // A "]" directly after the opening bracket is a literal member of the class
  // in Go; JavaScript would close an empty class there.
  expr = expr.replace(/(^|[^\\])\[(\^?)\]/g, (_, before, caret) => `${before}[${caret}\\]`);
  try {
    return { re: new RegExp(expr), negate };
  } catch {
    // The CLI also drops a line that does not compile.
    return null;
  }
}

function readEntriesAll(dirReader) {
  // readEntries returns results in chunks; loop until empty.
  return new Promise((resolve, reject) => {
    const all = [];
    function readBatch() {
      dirReader.readEntries((entries) => {
        if (entries.length === 0) { resolve(all); return; }
        all.push(...entries);
        readBatch();
      }, reject);
    }
    readBatch();
  });
}

function fileFromEntry(entry) {
  return new Promise((resolve, reject) => entry.file(resolve, reject));
}

// Only the root's ignore file counts, and only the first one found.
async function loadIgnore(rootChildren) {
  for (const name of IGNORE_FILES) {
    const entry = rootChildren.find(child => child.isFile && child.name === name);
    if (entry) return parseIgnore(await (await fileFromEntry(entry)).text());
  }
  return null;
}

// walkFolder yields { relativePath, file } for every accepted file of a
// DirectoryEntry tree. rootEntry contributes no prefix, so the archive holds
// the folder's contents and not the folder itself.
//
// Ignored paths and cache directories are left out silently. Data directories,
// data files and oversized files are recorded in the rejections Map under
// their decision key. Ignore rules come first, so a deliberate exclusion is
// never reported as a rejection.
export async function* walkFolder(rootEntry, rules, rejections) {
  const reject = (decision, path) => {
    if (decision === 'skipCacheDir') return;
    rejections.set(decision, [...(rejections.get(decision) || []), path]);
  };
  const rootChildren = await readEntriesAll(rootEntry.createReader());
  const ignore = await loadIgnore(rootChildren);
  const queue = rootChildren.map(entry => ({ entry, path: entry.name }));
  while (queue.length > 0) {
    const { entry, path } = queue.shift();
    if (entry.isDirectory) {
      const ignored = ignore?.matches(path + '/');
      // A negated pattern may re-include something below an ignored directory.
      if (ignored && !ignore.hasNegation) continue;
      if (!ignored) {
        const decision = inspectBundleEntry(rules, path, 0);
        if (decision !== 'accept') { reject(decision, path); continue; }
      }
      for (const child of await readEntriesAll(entry.createReader())) {
        queue.push({ entry: child, path: `${path}/${child.name}` });
      }
    } else if (entry.isFile) {
      if (ignore?.matches(path)) continue;
      const file = await fileFromEntry(entry);
      const decision = inspectBundleEntry(rules, path, file.size);
      if (decision !== 'accept') { reject(decision, path); continue; }
      yield { relativePath: path, file };
    }
  }
}

// mayHoldApp reports whether the server could find an app in these files. It
// looks at the top level only, as the server does. shinyhub.toml counts because
// it can name a framework or a start command; the server reads it and decides.
export function mayHoldApp(relativePaths) {
  return ['app.py', 'app.R', 'server.R', 'shinyhub.toml'].some(name => relativePaths.includes(name));
}
