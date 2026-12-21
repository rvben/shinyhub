// Login affordances: show each sign-in option ONLY when the server reports it
// available (via /api/auth/providers { local, forward_auth, github, google, oidc:{enabled} }).
//
// - The GitHub/Google buttons are static markup in index.html, hidden by default;
//   this reveals them per the response and appends the OIDC button when enabled.
//   Fail-closed for SSO: a missing/partial response leaves the buttons hidden, so
//   a native-only install never shows a dead button that 501s on click.
// - The password form is hidden when local login is disabled (SSO-only). This
//   fails OPEN: an absent/failed response keeps the form, and the server rejects
//   password logins independently (403) when it is actually disabled, so a bad
//   fetch can never hide the only real login path.
//
// Pure decision (providerVisibility) + a thin DOM applier (applyLoginProviders)
// taking an explicit document, so both are unit-testable with jsdom.

// providerVisibility maps a /api/auth/providers response to which affordances to
// show. Only a strict boolean true counts as a configured SSO provider, so a
// malformed field never surfaces a dead button.
export function providerVisibility(providers) {
  const p = providers || {};
  const oidc = p.oidc || {};
  const github = p.github === true;
  const google = p.google === true;
  const oidcEnabled = oidc.enabled === true;
  // Local (password) login defaults to shown: only an explicit local:false hides
  // the form (fail open).
  const local = p.local !== false;
  const anySSO = github || google || oidcEnabled;
  const forwardAuth = p.forward_auth === true;
  return {
    local,
    github,
    google,
    oidc: oidcEnabled,
    oidcLabel: oidcEnabled ? (oidc.display_name || 'Sign in with SSO') : '',
    anySSO,
    forwardAuth,
    // Older servers do not report forward-auth. Never leave a deployment with
    // every native sign-in option disabled at a brand-only dead end.
    recovery: forwardAuth || (!local && !anySSO),
    // The "or" separator divides the password form from the SSO buttons, so it
    // shows only when BOTH are present.
    separator: local && (anySSO || forwardAuth),
  };
}

// applyLoginProviders reveals/hides the SSO affordances in `doc` per the
// providers response. Idempotent: the OIDC button is created at most once and
// toggled on subsequent calls, so it is safe to call more than once.
export function applyLoginProviders(doc, providers) {
  const v = providerVisibility(providers);

  const setShown = (selector, shown) => {
    const el = doc.querySelector(selector);
    if (el) el.hidden = !shown;
  };
  setShown('.github-login', v.github);
  setShown('.google-login', v.google);
  setShown('.login-separator', v.separator);
  // Hide the username/password form for an SSO-only deployment.
  setShown('#login-form', v.local);
  setShown('.login-recovery', v.recovery);
  setShown('#login-recovery-help', v.recovery);
  const help = doc.querySelector('#login-recovery-help');
  if (help) help.textContent = v.forwardAuth
    ? 'Reconnect to continue through your organisation’s sign-in service.'
    : 'No sign-in options are available here. Reconnect to try again, or contact your administrator.';

  let oidcBtn = doc.querySelector('.oidc-login');
  if (v.oidc) {
    if (!oidcBtn) {
      oidcBtn = doc.createElement('a');
      oidcBtn.className = 'oidc-login';
      oidcBtn.href = '/api/auth/oidc/login';
      const anchor = doc.querySelector('.google-login') || doc.querySelector('.github-login');
      if (anchor) {
        anchor.insertAdjacentElement('afterend', oidcBtn);
      } else {
        const box = doc.querySelector('.login-box');
        if (box) box.appendChild(oidcBtn);
      }
    }
    oidcBtn.textContent = v.oidcLabel;
    oidcBtn.hidden = false;
  } else if (oidcBtn) {
    oidcBtn.hidden = true;
  }
  // Carry the app return destination through the provider's server-side state.
  const next = doc.defaultView?.location ? loginReturnPath(new URL(doc.defaultView.location.href)) : '';
  for (const provider of ['github', 'google', 'oidc']) {
    const link = doc.querySelector(`.${provider}-login`);
    if (link) link.href = `/api/auth/${provider}/login` + (next ? '?next=' + encodeURIComponent(next) : '');
  }
  return v;
}

// Group grants can be prepared ahead of sign-in setup. Explain prerequisites
// without claiming that the browser knows whether a proxy supplies group names.
// user_groups is populated only by an OIDC login's group claims or a
// forward-auth proxy's trusted group header (see ReconcileUserFromGroups in
// internal/db/reconcile.go) - a GitHub or Google login carries no group
// claim, so github/google here do not help even though providerVisibility()
// counts them toward anySSO. Forward-auth's enabled state alone does not show
// whether a trusted group header is configured; the
// wording below names that possibility rather than claiming no provider can
// ever supply groups.
export function groupAccessWarningText(providers) {
  if (providers == null) return 'Group sign-in could not be checked. Ask an administrator to verify it before relying on group grants.';
  if (providerVisibility(providers).oidc) return '';
  if (providerVisibility(providers).forwardAuth) return 'Your sign-in proxy must supply group names for these grants to take effect. See group sign-in help below.';
  return 'Groups can be added now. Ask an administrator to connect group sign-in; see setup below.';
}

// Redirect only after the caller has established that no session exists.
// Signed-out and error landings retain the explicit sign-in button.
export function oidcAutoRedirectURL(providers, href, storage = null, now = Date.now()) {
  const v = providerVisibility(providers);
  if (!v.oidc || providers.oidc.auto_redirect !== true || v.local || v.github || v.google || v.forwardAuth) return null;
  const u = new URL(href);
  if (u.searchParams.has('signed_out') || u.searchParams.has('error') || u.searchParams.has('no_auto_login')) return null;
  if (storage) {
    try {
      const previous = Number(storage.getItem('shinyhub-oidc-auto-login-at'));
      if (previous > 0 && now - previous < 60000) return null;
      storage.setItem('shinyhub-oidc-auto-login-at', String(now));
    } catch { return null; }
  }
  const next = loginReturnPath(u);
  return '/api/auth/oidc/login' + (next ? '?next=' + encodeURIComponent(next) : '');
}

function loginReturnPath(url) {
 const next = url.searchParams.get('next');
 if (next) return next;
 if (url.pathname === '/' || url.pathname === '/login') return '';
 for (const flag of ['signed_out', 'error', 'no_auto_login']) url.searchParams.delete(flag);
 return url.pathname + url.search + url.hash;
}

// Text for the reasons the server puts in /login?error= when a provider sends
// the browser back without a session (internal/api/oauth_callback.go).
const LOGIN_ERRORS = {
  access_denied: 'Sign-in was cancelled or denied by the provider.',
  invalid_state: 'This sign-in attempt expired or was already used. Sign in again.',
  provider_error: 'The sign-in provider could not complete the request. Try again, or ask an administrator if it keeps failing.',
  not_allowed: 'Your account is not allowed to sign in here. Ask an administrator for access.',
  account_conflict: 'Your account could not be matched to an existing user. Ask an administrator to resolve the conflict.',
  server_error: 'Sign-in failed because of a server error. Try again, or ask an administrator if it keeps failing.',
};

// loginErrorMessage explains why the login page was opened, or returns '' when
// no sign-in failed. The reason comes from the URL, so it only ever selects a
// fixed text and is never displayed.
export function loginErrorMessage(href) {
  const url = new URL(href);
  const reason = url.searchParams.get('error');
  if (url.pathname !== '/login' || !reason) return '';
  return Object.hasOwn(LOGIN_ERRORS, reason) ? LOGIN_ERRORS[reason] : 'Sign-in failed. Try again.';
}
