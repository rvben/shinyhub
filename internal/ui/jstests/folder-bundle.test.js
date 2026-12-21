import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { mayHoldApp, parseIgnore, walkFolder } from '../static/views/folder-bundle.js';

const read = path => readFileSync(new URL(path, import.meta.url), 'utf8');
const rules = JSON.parse(read('../static/bundle-rules.json'));

// The same cases run against the CLI's matcher in
// internal/bundle/ignore_cases_test.go.
for (const { name, ignore, paths } of JSON.parse(read('../../bundle/testdata/ignore-cases.json'))) {
  test(`ignore rules match the CLI: ${name}`, () => {
    const matcher = parseIgnore(ignore);
    for (const [path, want] of Object.entries(paths)) assert.equal(matcher.matches(path), want, path);
  });
}

// entryFor models a dropped DirectoryEntry. Objects are directories, strings
// are files. readEntries hands out one entry per call, as browsers may chunk.
function entryFor(name, node, visited = []) {
  if (typeof node === 'string') {
    return { name, isFile: true, isDirectory: false, file: resolve => resolve(new Blob([node])) };
  }
  return {
    name, isFile: false, isDirectory: true,
    createReader() {
      visited.push(name);
      const rest = Object.entries(node).map(([child, value]) => entryFor(child, value, visited));
      return { readEntries: resolve => resolve(rest.splice(0, 1)) };
    },
  };
}

async function walk(tree, visited) {
  const rejections = new Map();
  const files = [];
  for await (const { relativePath } of walkFolder(entryFor('myapp', tree, visited), rules, rejections)) files.push(relativePath);
  return { files: files.sort(), rejections: Object.fromEntries(rejections) };
}

test('ignored files are left out and not reported', async () => {
  const { files, rejections } = await walk({
    '.gitignore': '.env\nsecrets/\n*.parquet\ndata/\n',
    '.env': 'TOKEN=x', 'app.py': '', 'big.parquet': '',
    data: { 'a.csv': '' }, secrets: { 'key.pem': '' }, lib: { '.env': 'TOKEN=y', 'util.py': '' },
  });
  assert.deepEqual(files, ['.gitignore', 'app.py', 'lib/util.py']);
  assert.deepEqual(rejections, {});
});

test('.shinyhubignore replaces .gitignore, and nested ignore files do not count', async () => {
  const { files } = await walk({
    '.gitignore': 'www/\n', '.shinyhubignore': 'notes.md\n',
    'app.py': '', 'notes.md': '', www: { 'style.css': '', '.gitignore': '*\n' },
  });
  assert.deepEqual(files, ['.gitignore', '.shinyhubignore', 'app.py', 'www/.gitignore', 'www/style.css']);
});

test('an ignored directory is read only when a negated pattern could re-include a file', async () => {
  const tree = { 'app.py': '', fixtures: { 'big.csv': '', 'seed.csv': '' } };
  const pruned = [];
  assert.deepEqual((await walk({ ...tree, '.gitignore': 'fixtures/\n' }, pruned)).files, ['.gitignore', 'app.py']);
  assert.deepEqual(pruned, ['myapp']);
  assert.deepEqual((await walk({ ...tree, '.gitignore': 'fixtures/*\n!fixtures/seed.csv\n' })).files,
    ['.gitignore', 'app.py', 'fixtures/seed.csv']);
});

test('platform rules still apply without an ignore file', async () => {
  const { files, rejections } = await walk({
    'app.R': '', 'model.rds': '', data: { 'a.csv': '' }, '.venv': { x: '' }, renv: { library: { y: '' }, 'activate.R': '' },
  });
  assert.deepEqual(files, ['app.R', 'renv/activate.R']);
  assert.deepEqual(rejections, { rejectDataDir: ['data'], rejectExtension: ['model.rds'] });
});

test('an ignore file that cannot be read stops the upload', async () => {
  const root = entryFor('myapp', { 'app.py': '' });
  const broken = { name: '.gitignore', isFile: true, isDirectory: false, file: (_, reject) => reject(new Error('denied')) };
  const entries = [[broken, entryFor('app.py', '')], []];
  root.createReader = () => ({ readEntries: resolve => resolve(entries.shift()) });
  await assert.rejects(async () => { for await (const _ of walkFolder(root, rules, new Map())); }, /denied/);
});

test('every kind of app the server accepts passes the entrypoint check', () => {
  for (const files of [['app.py'], ['app.R'], ['ui.R', 'server.R'], ['shinyhub.toml', 'main.py']]) assert.equal(mayHoldApp(files), true, files);
  for (const files of [[], ['main.py'], ['project/app.py'], ['ui.R']]) assert.equal(mayHoldApp(files), false, files);
});
