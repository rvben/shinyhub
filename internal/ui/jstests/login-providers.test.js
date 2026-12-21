import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { JSDOM } from 'jsdom';
import { providerVisibility, applyLoginProviders, groupAccessWarningText, loginErrorMessage, oidcAutoRedirectURL } from '../static/views/login-providers.js';

// The GitHub and Google login buttons are static markup in index.html, hidden by
// default; this module reveals a button ONLY when /api/auth/providers reports
// that provider configured, and appends the OIDC button when enabled. A server
// with no SSO configured must show a clean native form and never a dead button
// (clicking an unconfigured provider 501s).

function loginDoc() {
  return new JSDOM(`<!DOCTYPE html><div class="login-box">
    <form id="login-form"><input id="login-username"><input id="login-password"><button type="submit">Login</button></form>
    <div class="login-separator" hidden>or</div>
    <a class="github-login" href="/api/auth/github/login" hidden>Sign in with GitHub</a>
    <a class="google-login" href="/api/auth/google/login" hidden>Sign in with Google</a>
    <p id="login-recovery-help" hidden></p>
    <button class="login-recovery" type="button" hidden>Reconnect to dashboard</button>
  </div>`, { url: 'https://dashboard.example/apps/demo/overview?tab=health#status' }).window.document;
}

test('all native SSO links carry app return intent and remove stale intent', () => {
  const doc = loginDoc();
  const next = '/app/demo/?_inputs_&q=a%20b&x=%2f#plot';
  doc.defaultView.history.replaceState(null, '', '/login?next=' + encodeURIComponent(next));
  const providers = { github: true, google: true, oidc: { enabled: true } };
  applyLoginProviders(doc, providers);
  for (const provider of ['github', 'google', 'oidc']) {
    const href = new URL(doc.querySelector(`.${provider}-login`).href);
    assert.equal(href.pathname, `/api/auth/${provider}/login`);
    assert.equal(href.searchParams.get('next'), next);
  }
  doc.defaultView.history.replaceState(null, '', '/login');
  applyLoginProviders(doc, providers);
  for (const provider of ['github', 'google', 'oidc']) {
    assert.equal(new URL(doc.querySelector(`.${provider}-login`).href).search, '');
  }
  doc.defaultView.close();
});

// --- providerVisibility (pure) ---

test('no providers configured: nothing shown', () => {
  const v = providerVisibility({ github: false, google: false, oidc: { enabled: false } });
  assert.equal(v.github, false);
  assert.equal(v.google, false);
  assert.equal(v.oidc, false);
  assert.equal(v.anySSO, false);
});

test('a missing or partial response fails closed (no dead buttons)', () => {
  assert.equal(providerVisibility(undefined).anySSO, false);
  assert.equal(providerVisibility({}).anySSO, false);
  assert.equal(providerVisibility(null).anySSO, false);
  // only a strict boolean true counts as configured
  assert.equal(providerVisibility({ github: 'true' }).github, false);
  assert.equal(providerVisibility({ oidc: { enabled: 1 } }).oidc, false);
});

test('github configured shows github only', () => {
  const v = providerVisibility({ github: true, google: false, oidc: { enabled: false } });
  assert.equal(v.github, true);
  assert.equal(v.google, false);
  assert.equal(v.anySSO, true);
});

test('oidc enabled carries its display name, defaulting to Sign in with SSO', () => {
  assert.equal(providerVisibility({ oidc: { enabled: true, display_name: 'Company SSO' } }).oidcLabel, 'Company SSO');
  assert.equal(providerVisibility({ oidc: { enabled: true } }).oidcLabel, 'Sign in with SSO');
  assert.equal(providerVisibility({ oidc: { enabled: false, display_name: 'x' } }).oidcLabel, '');
});

// --- applyLoginProviders (jsdom) ---

test('only configured buttons and the separator are revealed', () => {
  const doc = loginDoc();
  applyLoginProviders(doc, { github: true, google: false, oidc: { enabled: false } });
  assert.equal(doc.querySelector('.github-login').hidden, false);
  assert.equal(doc.querySelector('.google-login').hidden, true);
  assert.equal(doc.querySelector('.login-separator').hidden, false);
  assert.equal(doc.querySelector('.oidc-login'), null);
});

test('no providers: buttons and separator stay hidden, no oidc button', () => {
  const doc = loginDoc();
  applyLoginProviders(doc, { github: false, google: false, oidc: { enabled: false } });
  assert.equal(doc.querySelector('.github-login').hidden, true);
  assert.equal(doc.querySelector('.google-login').hidden, true);
  assert.equal(doc.querySelector('.login-separator').hidden, true);
  assert.equal(doc.querySelector('.oidc-login'), null);
});

test('oidc enabled creates the button once with its label and reveals the separator', () => {
  const doc = loginDoc();
  applyLoginProviders(doc, { oidc: { enabled: true, display_name: 'Okta' } });
  const btns = doc.querySelectorAll('.oidc-login');
  assert.equal(btns.length, 1);
  assert.equal(btns[0].textContent, 'Okta');
  assert.equal(btns[0].hidden, false);
  assert.equal(new URL(btns[0].href).pathname, '/api/auth/oidc/login');
  assert.equal(new URL(btns[0].href).searchParams.get('next'), '/apps/demo/overview?tab=health#status');
  assert.equal(doc.querySelector('.login-separator').hidden, false);
});

test('applyLoginProviders is idempotent: repeated calls never duplicate the oidc button', () => {
  const doc = loginDoc();
  applyLoginProviders(doc, { oidc: { enabled: true, display_name: 'Okta' } });
  applyLoginProviders(doc, { oidc: { enabled: true, display_name: 'Okta' } });
  assert.equal(doc.querySelectorAll('.oidc-login').length, 1);
});

test('re-applying with oidc disabled hides the previously-created button and the separator', () => {
  const doc = loginDoc();
  applyLoginProviders(doc, { oidc: { enabled: true } });
  assert.equal(doc.querySelector('.oidc-login').hidden, false);
  applyLoginProviders(doc, { github: false, google: false, oidc: { enabled: false } });
  assert.equal(doc.querySelector('.oidc-login').hidden, true);
  assert.equal(doc.querySelector('.login-separator').hidden, true);
});

// --- local (password) login gating ---

test('local login defaults to shown (fail open) when the field is absent', () => {
  assert.equal(providerVisibility({}).local, true);
  assert.equal(providerVisibility(undefined).local, true);
  assert.equal(providerVisibility({ local: true }).local, true);
});

test('local:false hides the password form', () => {
  const doc = loginDoc();
  applyLoginProviders(doc, { local: false, oidc: { enabled: true, display_name: 'Company SSO' } });
  assert.equal(doc.querySelector('#login-form').hidden, true);
  // SSO-only: the OIDC button shows, but the "or" separator does not (no form to divide from).
  assert.equal(doc.querySelector('.oidc-login').hidden, false);
  assert.equal(doc.querySelector('.login-separator').hidden, true);
});

test('local login shown keeps the form visible', () => {
  const doc = loginDoc();
  applyLoginProviders(doc, { local: true, github: true });
  assert.equal(doc.querySelector('#login-form').hidden, false);
  // form + SSO button => the separator divides them
  assert.equal(doc.querySelector('.login-separator').hidden, false);
});

test('separator shows only when BOTH the form and an SSO button are present', () => {
  // form only (no SSO): no separator
  assert.equal(providerVisibility({ local: true }).separator, false);
  // SSO only (form hidden): no separator
  assert.equal(providerVisibility({ local: false, github: true }).separator, false);
  // both: separator
  assert.equal(providerVisibility({ local: true, github: true }).separator, true);
});

test('re-applying with local re-enabled restores the form', () => {
  const doc = loginDoc();
  applyLoginProviders(doc, { local: false, oidc: { enabled: true } });
  assert.equal(doc.querySelector('#login-form').hidden, true);
  applyLoginProviders(doc, { local: true, oidc: { enabled: true } });
  assert.equal(doc.querySelector('#login-form').hidden, false);
});

test('forward-auth-only login offers a full navigation back to the current dashboard', () => {
  const doc = loginDoc();
  applyLoginProviders(doc, { local: false, forward_auth: true });
  assert.equal(doc.querySelector('#login-form').hidden, true);
  const recovery = doc.querySelector('.login-recovery');
  assert.equal(recovery.hidden, false);
  assert.equal(recovery.type, 'button');
  assert.equal(recovery.hasAttribute('data-nav'), false, 'authentication gateway needs a document request');
  assert.equal(doc.querySelector('#login-recovery-help').hidden, false);
  assert.match(doc.querySelector('#login-recovery-help').textContent, /sign-in service/);
  assert.equal(doc.querySelector('.login-separator').hidden, true);
});

test('forward auth remains available alongside local sign-in', () => {
  const doc = loginDoc();
  applyLoginProviders(doc, { local: true, forward_auth: true });
  assert.equal(doc.querySelector('#login-form').hidden, false);
  assert.equal(doc.querySelector('.login-recovery').hidden, false);
  assert.equal(doc.querySelector('.login-separator').hidden, false);
});

test('older servers with no sign-in options never show a brand-only card', () => {
  const doc = loginDoc();
  applyLoginProviders(doc, { local: false, github: false, google: false, oidc: { enabled: false } });
  assert.equal(doc.querySelector('.login-recovery').hidden, false);
  assert.match(doc.querySelector('#login-recovery-help').textContent, /contact your administrator/);
  applyLoginProviders(doc, { local: false, oidc: { enabled: true } });
  assert.equal(doc.querySelector('.login-recovery').hidden, true);
  assert.equal(doc.querySelector('#login-recovery-help').hidden, true);
});

test('malformed forward-auth flags do not advertise gateway sign-in', () => {
  assert.equal(providerVisibility({ forward_auth: 'true' }).recovery, false);
  assert.equal(providerVisibility({ forward_auth: 1 }).recovery, false);
});

// --- groupAccessWarningText ---
// user_groups (which Group access rules key on) is populated only by an OIDC
// login's group claims or a forward-auth proxy's group header, never by a
// plain GitHub/Google login. Proxy sign-in still needs an explicit group
// header; an enabled OIDC provider supplies the configured group claims.

test('oidc configured: no warning', () => {
  assert.equal(groupAccessWarningText({ oidc: { enabled: true, display_name: 'Okta' } }), '');
});

test('no oidc configured: warns, even with github/google SSO present', () => {
  const warning = groupAccessWarningText({ github: true, google: true, oidc: { enabled: false } });
  assert.notEqual(warning, '');
  assert.match(warning, /administrator to connect group sign-in/);
});

test('a missing or partial response fails toward warning, not silence', () => {
  assert.notEqual(groupAccessWarningText(undefined), '');
  assert.notEqual(groupAccessWarningText({}), '');
  // only a strict boolean true on oidc.enabled silences the warning
  assert.notEqual(groupAccessWarningText({ oidc: { enabled: 'true' } }), '');
});

test('group setup guidance distinguishes an unchecked service from a sign-in proxy',()=>{
  assert.match(groupAccessWarningText(null),/could not be checked/);
  assert.match(groupAccessWarningText({forward_auth:true}),/proxy must supply group names/);
  assert.equal(groupAccessWarningText({forward_auth:true,oidc:{enabled:true}}),'');
});


test('OIDC auto-login preserves intent and leaves signed-out/error pages usable', async () => {
 const { oidcAutoRedirectURL }=await import('../static/views/login-providers.js');
 const providers={local:false,oidc:{enabled:true,auto_redirect:true}};
 assert.equal(oidcAutoRedirectURL(providers,'https://hub.example/?next=%2Fapp%2Fdemo%2F'),'/api/auth/oidc/login?next=%2Fapp%2Fdemo%2F');
 for (const query of ['signed_out=1','error=access_denied','no_auto_login=1']) assert.equal(oidcAutoRedirectURL(providers,'https://hub.example/?'+query),null);
 for (const extra of [{local:true},{github:true},{google:true},{forward_auth:true}]) assert.equal(oidcAutoRedirectURL({...providers,...extra},'https://hub.example/'),null);
 assert.equal(oidcAutoRedirectURL(null,'https://hub.example/'),null);
});

test('OIDC auto-login throttles failed cookie loops and tolerates blocked browser storage',async()=>{
 const {oidcAutoRedirectURL}=await import('../static/views/login-providers.js');
 const p={local:false,oidc:{enabled:true,auto_redirect:true}};
 const values=new Map(); const storage={getItem:k=>values.get(k),setItem:(k,v)=>values.set(k,v)};
 assert.equal(oidcAutoRedirectURL(p,'https://hub.example/',storage,100000),'/api/auth/oidc/login');
 assert.equal(oidcAutoRedirectURL(p,'https://hub.example/',storage,110000),null);
 assert.equal(oidcAutoRedirectURL(p,'https://hub.example/',storage,160001),'/api/auth/oidc/login');
 assert.equal(oidcAutoRedirectURL(p,'https://hub.example/',{getItem(){throw new Error('blocked')}},200000),null);
});

test('automatic OIDC login preserves direct dashboard routes', () => {
 const providers = {local:false,oidc:{enabled:true,auto_redirect:true}};
 assert.equal(new URL(oidcAutoRedirectURL(providers, 'https://hub.example/identity?tab=keys#active'), 'https://hub.example').searchParams.get('next'), '/identity?tab=keys#active');
});

test('manual SSO after support re-auth retains the identity route', () => {
 const doc = loginDoc();
 doc.defaultView.history.replaceState(null, '', '/identity?signed_out=1');
 applyLoginProviders(doc, {oidc:{enabled:true}});
 assert.equal(new URL(doc.querySelector('.oidc-login').href).searchParams.get('next'), '/identity');
 doc.defaultView.close();
});

test('every reason the server gives for a failed sign-in has its own text', () => {
  const source = readFileSync(new URL('../../api/oauth_callback.go', import.meta.url), 'utf8');
  const reasons = [...source.matchAll(/^\tsignIn\w+\s+= "(\w+)"$/gm)].map(m => m[1]);
  assert.equal(reasons.length, 6);
  const unknown = loginErrorMessage('https://hub.example/login?error=something_else');
  const texts = reasons.map(reason => loginErrorMessage(`https://hub.example/login?error=${reason}&next=%2Fapp%2Fdemo%2F`));
  assert.equal(new Set([...texts, unknown, '']).size, 8);
});

test('the login page never repeats what the URL says', () => {
  for (const reason of ['<img src=x>', 'Call 555-0100', 'constructor', '__proto__']) {
    assert.equal(loginErrorMessage('https://hub.example/login?error=' + encodeURIComponent(reason)), 'Sign-in failed. Try again.');
  }
});

test('no sign-in failure is shown without a reason or outside the login page', () => {
  for (const path of ['/login', '/login?error=', '/login?next=%2F', '/apps/demo?error=access_denied']) {
    assert.equal(loginErrorMessage('https://hub.example' + path), '');
  }
});
