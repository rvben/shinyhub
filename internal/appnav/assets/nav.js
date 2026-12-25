/*
 * App switcher: gives a visitor who is inside an app a way back to the others.
 *
 * Opening an app is a one-way door today. The dashboard has a sidebar listing
 * every app the visitor can reach, but the moment they open one, that sidebar
 * is gone: the app owns the whole viewport and the only route to a second app
 * is the browser's back button or a URL they were never shown. This puts the
 * dashboard's own app list back on screen as a compact bar the app cannot see.
 *
 * The same properties that keep the status overlay from becoming a fleet-wide
 * outage apply here, and one more that is specific to chrome:
 *
 *   1. It observes, it does not patch. No global is replaced, no framework
 *      internal is called, nothing runs before the app's own bootstrap.
 *   2. Every entry point is wrapped. A throw here must never escape into the
 *      app's page.
 *   3. Its chrome lives inside a shadow root, so the app's CSS cannot restyle
 *      the switcher and the switcher's CSS cannot reach the app. Opted-in chat
 *      content is slotted into that chrome and retains the app's own styles. An
 *      injected stylesheet without that boundary would be a fleet-wide
 *      restyling of applications this server did not write.
 *   4. It starts at the top right, then lets the visitor snap it to another
 *      viewport edge or reduce it to a restore tab. Apps own their layouts;
 *      collision recovery therefore belongs in the control, not in a host
 *      page heuristic that guesses where an app put its important controls.
 *
 * Styles are installed through the CSSOM (a constructed stylesheet, or
 * insertRule into an empty one) rather than as a <style> block with text in
 * it. CSP's style-src governs markup; CSSOM writes are not markup. That keeps
 * the whole feature inside a single script-src hash and means an app with a
 * strict style-src still gets correctly styled navigation chrome.
 *
 * Every value that varies per page rides on the script tag's data-* attributes
 * and never in this body. A CSP hash covers script text only, so keeping the
 * text byte-identical everywhere means one hash admits the switcher on every
 * app and every surface.
 */
(function () {
  "use strict";

  var TAG_ID = "shinyhub-app-nav";
  var DISMISS_KEY = "shinyhub-app-nav:dismissed";
  var POSITION_KEY = "shinyhub-app-nav:position";
  var LEGACY_POSITION_KEY = POSITION_KEY + ":";
  var FILTER_THRESHOLD = 8;
  var POSITIONS = ["top-center", "top-right", "left-center", "right-center"];
  var SESSION_EVENT = "shinyhub:session-status";
  var SESSION_OWNER_EVENT = "shinyhub:session-status-owner";
  var BOOKMARK_DISCOVER_EVENT = "shinyhub:bookmark:discover";
  var BOOKMARK_CAPABILITIES_EVENT = "shinyhub:bookmark:capabilities";
  var BOOKMARK_CREATE_EVENT = "shinyhub:bookmark:create";
  var BOOKMARK_RESULT_EVENT = "shinyhub:bookmark:result";
  var BOOKMARK_ERROR_EVENT = "shinyhub:bookmark:error";
  var BOOKMARK_SYNC_STATUS_EVENT = "shinyhub:bookmark:sync-status";
  var BOOKMARK_PROTOCOL_VERSION = 1;
  var CHAT_PROTOCOL_VERSION = 1;
  var CHAT_DISCOVER_EVENT = "shinyhub:chat:discover";
  var CHAT_CAPABILITIES_EVENT = "shinyhub:chat:capabilities";
  var CHAT_HOST_EVENT = "shinyhub:chat:host";
  var CHAT_TOGGLE_EVENT = "shinyhub:chat:toggle";
  var CHAT_STATE_EVENT = "shinyhub:chat:state";
  var CHAT_NEW_EVENT = "shinyhub:chat:new";
  var CHAT_BUSY_EVENT = "shinyhub:chat:busy";
  var BOOKMARK_TIMEOUT_MS = 10000;
  var VERSION_POLL_TIMEOUT_MS = 10000;
  var VERSION_SWITCH_TIMEOUT_MS = 12000;
  var AUTO_SWITCH_GRACE_MS = 30000;
  var AUTO_UPDATE_KEY = "shinyhub-app-nav:auto-update:";

  var tag = document.currentScript || document.getElementById(TAG_ID);
  if (!tag) {
    return;
  }

  // A framed app is furniture inside someone else's page, not a destination.
  // Floating our switcher over an embed would put ShinyHub's chrome in a layout it
  // knows nothing about. A cross-origin parent throws on access, which is
  // itself proof we are framed.
  try {
    if (window.top !== window.self) {
      return;
    }
  } catch (_) {
    return;
  }

  if (
    typeof window.fetch !== "function" ||
    !document.body ||
    typeof document.body.attachShadow !== "function"
  ) {
    return;
  }

  var appOrigin = tag.getAttribute("data-app-origin") || "";
  function appURL(path) {
    return path && appOrigin ? appOrigin + path : path;
  }

  var navURL = appURL(tag.getAttribute("data-nav-url"));
  if (!navURL) {
    return;
  }
  var currentSlug = tag.getAttribute("data-current-slug") || "";
  var currentName = (tag.getAttribute("data-current-name") || "").trim();
  var homeURL = tag.getAttribute("data-home-url") || "/";
  var servedGeneration = tag.getAttribute("data-served-generation") || "";
  var autoSwitchEnabled = tag.getAttribute("data-version-switch") === "when_hidden";
  var versionURL = appURL(tag.getAttribute("data-version-url") || "");
  var switchURL = appURL(tag.getAttribute("data-switch-url") || "");

  function guard(fn) {
    return function () {
      try {
        return fn.apply(null, arguments);
      } catch (_) {
        // Deliberately swallowed. Navigation chrome failing is a missing
        // convenience; the same failure escaping into the page would be the
        // app breaking.
        return undefined;
      }
    };
  }

  // sessionStorage is unavailable in some privacy modes and throws on access
  // rather than returning null, so both sides are guarded. A tab that cannot
  // remember a dismissal simply shows the full switcher again, which is the safe way to
  // be wrong.
  function dismissed() {
    try {
      return window.sessionStorage.getItem(DISMISS_KEY) === "1";
    } catch (_) {
      return false;
    }
  }

  function rememberDismissal(next) {
    try {
      if (next) {
        window.sessionStorage.setItem(DISMISS_KEY, "1");
      } else {
        window.sessionStorage.removeItem(DISMISS_KEY);
      }
    } catch (_) {
      /* not remembering is acceptable; showing it again is not a fault */
    }
  }

  function rememberedPosition() {
    try {
      var saved = window.localStorage.getItem(POSITION_KEY);
      // Placements used to be scoped to each app. Adopt the current app's old
      // choice once, then keep it hub-wide so following a switcher link does
      // not move the control to a different edge on the destination app.
      if (POSITIONS.indexOf(saved) === -1 && currentSlug) {
        saved = window.localStorage.getItem(LEGACY_POSITION_KEY + currentSlug);
        if (POSITIONS.indexOf(saved) !== -1) {
          window.localStorage.setItem(POSITION_KEY, saved);
        }
      }
      return POSITIONS.indexOf(saved) === -1 ? "top-right" : saved;
    } catch (_) {
      return "top-right";
    }
  }

  function rememberPosition(next) {
    try {
      window.localStorage.setItem(POSITION_KEY, next);
    } catch (_) {
      /* placement persistence is convenience, never a page requirement */
    }
  }

  var initiallyDismissed = dismissed();

  /* ---------------------------------------------------------------------
   * Grouping. This is a deliberate copy of the rule in
   * internal/ui/static/views/project-groups.js: ungrouped apps first, then
   * named projects by display name with the project slug as a tiebreak so the
   * order is total; apps sorted by display name within each group. The
   * switcher layers one contextual rule on that stable base: the current
   * project comes first, with the current app first inside it.
   *
   * It is copied rather than imported because an injected inline script cannot
   * import an ES module, and it is copied into JAVASCRIPT rather than
   * reimplemented in Go on the server precisely so both orderings run the same
   * localeCompare. A Go port would order "apple" against "Banana" by byte and
   * silently disagree with the sidebar the visitor just came from.
   * internal/ui/jstests/app-nav.test.js pins the two against one fixture.
   * ------------------------------------------------------------------- */

  var UNGROUPED = "";

  function projectKeyOf(app) {
    var raw = app && app.project_slug ? String(app.project_slug) : "";
    return raw.trim();
  }

  function projectDisplayName(key, name) {
    if (key === UNGROUPED) {
      return "";
    }
    var n = (name || "").trim();
    return n || key;
  }

  function compareGroups(a, b) {
    var au = a.project === UNGROUPED;
    var bu = b.project === UNGROUPED;
    if (au !== bu) {
      return au ? -1 : 1;
    }
    var byName = String(a.name || "").localeCompare(String(b.name || ""));
    return byName !== 0
      ? byName
      : String(a.project).localeCompare(String(b.project));
  }

  function byDisplayName(a, b) {
    return String((a && (a.name || a.slug)) || "").localeCompare(
      String((b && (b.name || b.slug)) || "")
    );
  }

  function groupApps(apps) {
    var buckets = {};
    var order = [];
    var list = apps || [];
    for (var i = 0; i < list.length; i++) {
      var app = list[i];
      if (!app || !app.slug) {
        continue;
      }
      var key = projectKeyOf(app);
      // Prefixed so a project slug of "constructor" or "__proto__" cannot
      // collide with an Object.prototype member.
      var bucketKey = "p:" + key;
      if (!Object.prototype.hasOwnProperty.call(buckets, bucketKey)) {
        buckets[bucketKey] = [];
        order.push(key);
      }
      buckets[bucketKey].push(app);
    }
    var groups = [];
    for (var g = 0; g < order.length; g++) {
      var k = order[g];
      var members = buckets["p:" + k];
      var first = members[0] || {};
      groups.push({
        project: k,
        name: projectDisplayName(k, first.project_name),
        iconEmoji: k === UNGROUPED ? "" : first.project_icon_emoji || "",
        apps: members.slice().sort(byDisplayName)
      });
    }
    return groups.sort(compareGroups);
  }

  function prioritizeCurrentContext(groups, allApps) {
    var currentProject = null;
    var foundCurrent = false;
    var source = allApps || [];
    for (var i = 0; i < source.length; i++) {
      if (source[i] && source[i].slug === currentSlug) {
        currentProject = projectKeyOf(source[i]);
        foundCurrent = true;
        break;
      }
    }
    if (!foundCurrent) {
      return groups;
    }

    var prioritized = groups.slice();
    var groupIndex = -1;
    for (var g = 0; g < prioritized.length; g++) {
      if (prioritized[g].project === currentProject) {
        groupIndex = g;
        break;
      }
    }
    // A filter can remove every app in the current project. In that case
    // there is no contextual group left to promote.
    if (groupIndex === -1) {
      return prioritized;
    }

    var currentGroup = prioritized[groupIndex];
    var members = currentGroup.apps.slice();
    var appIndex = -1;
    for (var a = 0; a < members.length; a++) {
      if (members[a].slug === currentSlug) {
        appIndex = a;
        break;
      }
    }
    if (appIndex > 0) {
      members.unshift(members.splice(appIndex, 1)[0]);
      currentGroup = {
        project: currentGroup.project,
        name: currentGroup.name,
        iconEmoji: currentGroup.iconEmoji,
        apps: members
      };
    }
    if (groupIndex > 0) {
      prioritized.splice(groupIndex, 1);
      prioritized.unshift(currentGroup);
    } else {
      prioritized[0] = currentGroup;
    }
    return prioritized;
  }

  /* ---------------------------------------------------------------------
   * Chrome.
   * ------------------------------------------------------------------- */

  // The palette, radii and type below are ShinyHub's dark control-surface
  // tokens, the same values as the dashboard's, declared once here as custom
  // properties and referenced by name from every rule.
  //
  // They are literals rather than references to the dashboard's stylesheet
  // because there is no stylesheet to reference: this runs inside an
  // application's document, in a closed shadow root, where neither the
  // dashboard's variables nor the app's own are in scope. Declaring them on
  // .root rather than :host also means an app that happens to define
  // --sh-anything cannot reach in and repaint our chrome.
  //
  // Sizes are px, never rem: rem resolves against the host document's root
  // font size, which the app owns, so an app setting html { font-size: 10px }
  // would silently shrink ShinyHub's chrome to two thirds.
  var CSS = [
    ":host { all: initial; }",
    ".root {" +
      "  --sh-deep: #030510; --sh-surface: #0E1426; --sh-raised: #141B32;" +
      "  --sh-hover: #1B2444; --sh-line: #1E2A4A; --sh-line-strong: #2B3A63;" +
      "  --sh-text: #E8EEFF; --sh-soft: #A8B4D4; --sh-muted: #6B7AA3;" +
      "  --sh-signal: #38BDF8; --sh-coral: #F87171; --sh-warning: #FBBF24;" +
      "  --sh-warning-soft: #FDE68A; --sh-warning-copy: #F7DCA3; --sh-warning-deep: #2A2110;" +
      "  --sh-r-sm: 4px; --sh-r-md: 8px; --sh-r-lg: 14px; --sh-r-pill: 99px;" +
      "  position: fixed; inset: 0; z-index: 2147483646;" +
      "  font-family: Manrope, -apple-system, BlinkMacSystemFont, system-ui, 'Segoe UI', sans-serif;" +
      "  font-size: 14px; line-height: 1.55; letter-spacing: -0.005em; color: var(--sh-text);" +
      "  pointer-events: none; user-select: none; -webkit-user-select: none;" +
      "}",
    ".bar {" +
      "  position: absolute; width: min(264px, calc(100vw - 24px)); height: 40px; box-sizing: border-box;" +
      "  display: flex; align-items: center; pointer-events: auto; overflow: hidden;" +
      "  color: var(--sh-text); background: var(--sh-surface); border: 1px solid var(--sh-line-strong);" +
      "  border-radius: var(--sh-r-md); box-shadow: 0 10px 30px -16px rgba(0,0,0,0.8);" +
      "  transition: border-color 120ms ease, box-shadow 120ms ease;" +
      "}",
    ".bar:hover, .bar:focus-within { border-color: #415175; }",
    ".root.open .bar, .root.placing .bar {" +
      "  border-color: var(--sh-signal); box-shadow: 0 10px 30px -16px rgba(0,0,0,0.8);" +
      "}",
    ".root.dismissed .bar { display: none; }",
    ".root[data-position='top-center'] .bar { top: calc(12px + var(--shinyhub-announcement-height, 0px) + var(--shinyhub-environment-height, 0px)); left: 50%; transform: translateX(-50%); }",
    ".root[data-position='top-right'] .bar { top: calc(12px + var(--shinyhub-announcement-height, 0px) + var(--shinyhub-environment-height, 0px)); right: 12px; }",
    ".root[data-position='left-center'] .bar { top: 50%; left: 12px; transform: translateY(-50%); }",
    ".root[data-position='right-center'] .bar { top: 50%; right: 12px; transform: translateY(-50%); }",
    ".root:not([data-position^='top-']) .bar {" +
      "  width: 40px; height: 104px; flex-direction: column;" +
      "}",
    ".root.session-snapshot[data-position^='top-'] .bar { width: min(304px, calc(100vw - 24px)); }",
    ".root.bookmark-ready:not(.session-snapshot)[data-position^='top-'] .bar { width: min(302px, calc(100vw - 24px)); }",
    ".root.chat-ready:not(.session-snapshot)[data-position^='top-'] .bar { width: min(350px, calc(100vw - 24px)); }",
    ".root.chat-ready.bookmark-ready:not(.session-snapshot)[data-position^='top-'] .bar { width: min(388px, calc(100vw - 24px)); }",
    ".root.session-snapshot:not([data-position^='top-']) .bar { height: 142px; }",
    ".root.bookmark-ready:not(.session-snapshot):not([data-position^='top-']) .bar { height: 142px; }",
    ".root.chat-ready:not(.session-snapshot):not([data-position^='top-']) .bar { height: 142px; }",
    ".root.chat-ready.bookmark-ready:not(.session-snapshot):not([data-position^='top-']) .bar { height: 180px; }",
    ".control {" +
      "  appearance: none; -webkit-appearance: none; border: 0; margin: 0; padding: 0;" +
      "  height: 38px; display: flex; align-items: center; justify-content: center;" +
      "  color: var(--sh-soft); background: transparent; font: inherit; cursor: pointer;" +
      "}",
    ".control:hover { color: var(--sh-text); background: var(--sh-hover); }",
    ".control:focus-visible { outline: 2px solid var(--sh-signal); outline-offset: -3px; }",
    ".control svg { width: 16px; height: 16px; display: block; }",
    ".move { width: 30px; flex: none; cursor: grab; color: var(--sh-muted); touch-action: none; }",
    ".root:not([data-position^='top-']) .move { width: 38px; height: 30px; }",
    ".root.dragging .move { cursor: grabbing; color: var(--sh-signal); }",
    ".move svg { width: 20px; height: 20px; stroke-width: 2.6; }",
    ".move:hover, .root.placing .move { background: var(--sh-hover); color: var(--sh-signal); }",
    ".root[data-position='left-center'] .move svg, .root[data-position='right-center'] .move svg { transform: rotate(90deg); }",
    ".root.dragging .bar { border-color: var(--sh-signal); box-shadow: 0 0 0 4px rgba(56,189,248,.2); }",
    ".switch {" +
      "  min-width: 0; flex: 1; justify-content: flex-start; gap: 8px; padding: 0 7px 0 8px;" +
      "  border-inline: 1px solid var(--sh-line);" +
      "}",
    ".root:not([data-position^='top-']) .switch {" +
      "  width: 38px; height: 40px; flex: none; justify-content: center; padding: 0;" +
      "  border: 0; border-top: 1px solid var(--sh-line); border-bottom: 1px solid var(--sh-line);" +
      "}",
    ".switchmark {" +
      "  position: relative; width: 24px; height: 24px; flex: none; display: flex; align-items: center; justify-content: center;" +
      "  color: var(--sh-signal); background: var(--sh-raised); border-radius: var(--sh-r-sm);" +
      "}",
    ".switchmark svg { width: 14px; height: 14px; }",
    ".root.version-ready:not(.session-snapshot) .switchmark::after {" +
      "  content: ''; position: absolute; right: -2px; bottom: -2px; width: 6px; height: 6px;" +
      "  box-sizing: border-box; border-radius: 50%; background: var(--sh-warning);" +
      "  box-shadow: 0 0 0 2px var(--sh-surface);" +
      "}",
    ".root:not([data-position^='top-']) .switchmark { background: transparent; }",
    ".current-meta { min-width: 0; flex: 1; text-align: left; }",
    ".compact-label { display: none; color: var(--sh-text); font-size: 12px; font-weight: 600; }",
    ".current-label {" +
      "  display: block; overflow: hidden; text-overflow: ellipsis; white-space: nowrap;" +
      "  color: var(--sh-text); font-size: 13px; font-weight: 700; line-height: 1.35;" +
      "}",
    ".current-action { display: block; color: var(--sh-soft); font-size: 12px; line-height: 1.2; }",
    ".root.version-ready:not(.session-snapshot) .current-action { color: var(--sh-warning-soft); font-weight: 600; }",
    ".root:not([data-position^='top-']) .current-meta," +
      " .root:not([data-position^='top-']) .chevron { display: none; }",
    ".root.session-snapshot .current-action { color: var(--sh-warning-soft); }",
    ".chevron { flex: none; transition: transform 140ms ease; }",
    ".root.open .chevron { transform: rotate(180deg); }",
    ".close { position: relative; isolation: isolate; width: 32px; flex: none; }",
    ".root:not([data-position^='top-']) .close { width: 38px; height: 32px; }",
    ".close::before {" +
      "  content: ''; position: absolute; inset: 7px 4px; border-radius: 6px; z-index: -1;" +
      "  transition: background 110ms;" +
      "}",
    ".root:not([data-position^='top-']) .close::before { inset: 4px 7px; }",
    ".close:hover, .close:focus-visible { color: var(--sh-text); background: none; outline: none; }",
    ".close:hover::before, .close:focus-visible::before { background: #253354; }",
    ".close:focus-visible::before { outline: 2px solid var(--sh-signal); outline-offset: 1px; }",
    ".close:active::before { background: #344768; }",
    ".close svg { stroke-width: 2.5; }",
    ".mini-hint {" +
      "  position: absolute; z-index: 5; pointer-events: none; color: #F2F6FF; background: #121B31;" +
      "  border: 1px solid #354462; padding: 6px 10px; font: 600 12px/1.45 Manrope, system-ui, sans-serif;" +
      "  letter-spacing: 0; border-radius: 7px; box-shadow: 0 3px 6px #09112816, 0 8px 18px #09112822;" +
      "  white-space: nowrap; animation: miniHint 95ms ease-out;" +
      "}",
    "@keyframes miniHint { from { opacity: 0; transform: translateY(-2px); } to { opacity: 1; transform: translateY(0); } }",
    ".mini-motion {" +
      "  position: absolute; overflow: hidden; pointer-events: none; z-index: 6; background: var(--sh-surface);" +
      "  box-shadow: inset 0 0 0 1px var(--sh-line-strong), 0 10px 30px -16px #000b;" +
      "}",
    ".root .mini-motion .bar {" +
      "  display: flex; inset: 0 auto auto 0; transform: none; pointer-events: none; border-color: transparent;" +
      "  box-shadow: none; background: none; transition: none;" +
      "}",
    ".mini-motion .switchmark svg { visibility: hidden; }",
    ".mini-motion > svg { position: absolute; top: 0; left: 0; color: var(--sh-signal); width: 14px; height: 14px; }",
    ".session-trigger {" +
      "  display: none; width: 38px; flex: none; color: var(--sh-warning);" +
      "  border-right: 1px solid var(--sh-line);" +
      "}",
    ".root.session-snapshot .session-trigger { display: flex; }",
    ".session-trigger:hover { color: var(--sh-warning-soft); background: var(--sh-warning-deep); }",
    ".session-trigger:focus-visible { outline-color: var(--sh-warning); }",
    ".session-glyph { position: relative; width: 18px; height: 18px; display: block; }",
    ".session-glyph svg { width: 18px; height: 18px; }",
    ".session-led {" +
      "  position: absolute; right: -1px; bottom: -1px; width: 6px; height: 6px;" +
      "  box-sizing: border-box; border-radius: 50%; background: var(--sh-warning);" +
      "  box-shadow: 0 0 0 2px var(--sh-surface);" +
      "}",
    ".root:not([data-position^='top-']) .session-trigger {" +
      "  width: 38px; height: 38px; border-right: 0; border-bottom: 1px solid var(--sh-line);" +
      "}",
    ".bookmark-trigger {" +
      "  position: relative; display: none; width: 38px; flex: none; color: var(--sh-soft);" +
      "  border-right: 1px solid var(--sh-line);" +
      "}",
    ".root.bookmark-ready:not(.session-snapshot) .bookmark-trigger { display: flex; }",
    ".bookmark-trigger:hover { color: var(--sh-signal); background: var(--sh-raised); }",
    ".root.bookmark-adjusted .bookmark-trigger { color: var(--sh-warning); }",
    ".root.bookmark-adjusted .bookmark-trigger::after {" +
      "  content: ''; position: absolute; top: 7px; right: 7px; width: 6px; height: 6px;" +
      "  box-sizing: border-box; border-radius: 50%; background: var(--sh-warning);" +
      "  box-shadow: 0 0 0 2px var(--sh-surface);" +
      "}",
    ".root.bookmark-sync-error .bookmark-trigger { color: var(--sh-coral); }",
    ".root.bookmark-sync-error .bookmark-trigger::after {" +
      "  content: ''; position: absolute; top: 7px; right: 7px; width: 6px; height: 6px;" +
      "  box-sizing: border-box; border-radius: 50%; background: var(--sh-coral);" +
      "  box-shadow: 0 0 0 2px var(--sh-surface);" +
      "}",
    ".root:not([data-position^='top-']) .bookmark-trigger {" +
      "  width: 38px; height: 38px; border-right: 0; border-bottom: 1px solid var(--sh-line);" +
      "}",
    ".chat-trigger { display: none; width: 86px; flex: none; gap: 8px; border-right: 1px solid var(--sh-line); color: var(--sh-text); font-size: 12px; font-weight: 600; }",
    ".root.chat-ready:not(.session-snapshot) .chat-trigger { display: flex; }",
    ".chat-mark { width: 24px; height: 24px; flex: none; display: flex; align-items: center; justify-content: center; border-radius: var(--sh-r-sm); background: var(--sh-raised); color: var(--sh-signal); }",
    ".chat-mark svg { width: 14px; height: 14px; }",
    ".chat-trigger[aria-expanded='true'], .chat-trigger:hover { background: var(--sh-hover); }",
    ".root:not([data-position^='top-']) .chat-trigger { width: 38px; height: 38px; border-right: 0; border-bottom: 1px solid var(--sh-line); }",
    ".root:not([data-position^='top-']) .chat-label { display: none; }",
    ".chat-panel { position: absolute; top: calc(60px + var(--shinyhub-announcement-height, 0px) + var(--shinyhub-environment-height, 0px)); right: 12px; bottom: 12px; width: min(var(--sh-chat-width, 440px), calc(100vw - 24px)); box-sizing: border-box; display: none; flex-direction: column; overflow: hidden; pointer-events: auto; color: var(--sh-text); background: var(--sh-surface); border: 1px solid var(--sh-line-strong); border-radius: var(--sh-r-lg); box-shadow: 0 32px 80px rgba(0,0,0,0.7); }",
    ".root.chat-native.chat-open .chat-panel { display: flex; }",
    ".chat-panel [hidden] { display: none !important; }",
    ".chat-panel-head { display: flex; flex: none; align-items: center; gap: 10px; min-height: 48px; padding: 0 8px 0 16px; border-bottom: 1px solid var(--sh-line-strong); }",
    ".chat-panel-head .chat-mark { width: 26px; height: 26px; }",
    ".chat-panel-title { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 13px; font-weight: 750; }",
    ".chat-panel-action { flex: none; min-height: 34px; padding: 0 9px; border: 0; border-radius: var(--sh-r-md); background: transparent; color: var(--sh-soft); font: inherit; font-size: 12px; font-weight: 700; cursor: pointer; }",
    ".chat-panel-action:hover { color: var(--sh-text); background: var(--sh-hover); }",
    ".chat-panel-action:disabled { opacity: .45; cursor: default; }",
    ".chat-panel-action:focus-visible { outline: 2px solid var(--sh-signal); outline-offset: -2px; }",
    ".chat-panel-close { display: grid; place-items: center; width: 34px; padding: 0; }",
    ".chat-panel-close svg { display: block; width: 16px; height: 16px; }",
    ".chat-panel-expand { display: grid; place-items: center; width: 34px; padding: 0; }",
    ".chat-panel-expand svg { display: block; width: 16px; height: 16px; }",
    ".chat-resize { position: absolute; z-index: 2; top: 48px; bottom: 0; left: 0; width: 12px; cursor: ew-resize; touch-action: none; }",
    ".chat-resize::after { content: ''; position: absolute; left: 3px; top: calc(50% - 20px); width: 3px; height: 40px; border-radius: 3px; background: var(--sh-muted); }",
    ".chat-resize:hover::after, .chat-resize:focus-visible::after, .chat-resizing .chat-resize::after { background: var(--sh-signal); }",
    ".chat-resize:focus-visible { outline: 2px solid var(--sh-signal); outline-offset: -3px; }",
    ".chat-resizing { user-select: none; cursor: ew-resize; }",
    ".chat-content { position: relative; z-index: 0; display: block; flex: 1; min-height: 0; overflow: hidden; user-select: text; -webkit-user-select: text; }",
    ".chat-resizing .chat-content { user-select: none; -webkit-user-select: none; }",
    ".scrim {" +
      "  position: absolute; inset: 0; background: var(--sh-deep); opacity: 0;" +
      "  pointer-events: none; transition: opacity 160ms ease;" +
      "}",
    ".root.open .scrim, .root.bookmark-open .scrim, .root.session-open .scrim, .root.chat-native.chat-open .scrim { opacity: 0.14; pointer-events: auto; }",
    ".root.placing .scrim { opacity: 0; pointer-events: auto; }",

    ".panel {" +
      "  position: absolute; width: 376px; max-width: calc(100vw - 72px);" +
      "  max-height: min(608px, calc(100vh - 72px - var(--shinyhub-announcement-height, 0px) - var(--shinyhub-environment-height, 0px))); box-sizing: border-box;" +
      "  display: flex; flex-direction: column; pointer-events: auto; overflow-y: auto; overscroll-behavior: contain;" +
      "  color: var(--sh-text); background: var(--sh-surface);" +
      "  border: 1px solid var(--sh-line-strong); border-radius: var(--sh-r-lg);" +
      "  box-shadow: 0 32px 80px rgba(0,0,0,0.7);" +
      "  opacity: 0; visibility: hidden; transform: translateY(-8px) scale(0.98);" +
      "  transform-origin: top center; transition: opacity 150ms ease, transform 180ms cubic-bezier(0.22,1,0.36,1), visibility 0s linear 180ms;" +
      "}",
    ".root[data-position='top-center'] .panel { top: calc(60px + var(--shinyhub-announcement-height, 0px) + var(--shinyhub-environment-height, 0px)); left: 50%; transform-origin: top center; }",
    ".root[data-position='top-right'] .panel { top: calc(60px + var(--shinyhub-announcement-height, 0px) + var(--shinyhub-environment-height, 0px)); right: 12px; transform-origin: top right; }",
    ".root[data-position='left-center'] .panel { top: 50%; left: 60px; transform-origin: left center; }",
    ".root[data-position='right-center'] .panel { top: 50%; right: 60px; transform-origin: right center; }",
    ".root.open[data-position='top-center'] .panel { transform: translateX(-50%) translateY(0) scale(1); }",
    ".root.open[data-position='top-right'] .panel { transform: translateY(0) scale(1); }",
    ".root.open[data-position='left-center'] .panel { transform: translateY(-50%) scale(1); }",
    ".root.open[data-position='right-center'] .panel { transform: translateY(-50%) scale(1); }",
    // Visibility flips at once on open and only after the fade on close. An
    // element still interpolating out of `hidden` refuses focus, so a panel
    // that eased visibility in would swallow the focus() call that opens it.
    ".root.open .panel { opacity: 1; visibility: visible; transition-delay: 0s; }",
    // The panel takes focus itself while the list loads, so it needs a ring for
    // the seconds it holds it - otherwise a keyboard visitor is somewhere with
    // nothing on screen saying where. :focus-visible keeps it to the visitors
    // who arrived by keyboard; a mouse click never draws it.
    ".panel:focus { outline: none; }",
    ".panel:focus-visible { outline: none; box-shadow: inset 0 0 0 2px var(--sh-signal); }",

    ".automatic-update-notice { display: flex; align-items: center; justify-content: space-between; gap: 12px; padding: 12px 16px; color: var(--sh-soft); font-size: 12px; }",
    // Let the entire panel scroll when the warning and list compete for
    // space. The warning and its actions must stay together as apps load.
    "@media (max-height: 650px) { .root.version-ready:not(.session-snapshot) .panel { display: block; } }",
    "@media (max-height: 440px) { .panel { display: block; } }",
    ".version-notice {" +
      "  display: none; flex: none; margin: 12px 12px 4px; padding: 14px;" +
      "  border: 1px solid rgba(251,191,36,0.42);" +
      "  border-radius: var(--sh-r-md); background: var(--sh-warning-deep);" +
      "}",
    ".version-notice:focus-visible { outline: 2px solid var(--sh-signal); outline-offset: 2px; }",
    ".root.version-ready:not(.session-snapshot) .version-notice:not([hidden]) { display: block; }",
    ".version-head { display: flex; align-items: flex-start; gap: 10px; }",
    ".version-mark { width: 26px; height: 26px; display: grid; place-items: center; flex: none; color: var(--sh-warning); background: var(--sh-raised); border-radius: var(--sh-r-md); }",
    ".version-mark svg { width: 15px; height: 15px; }",
    ".version-heading { min-width: 0; flex: 1; }",
    ".version-title { margin-bottom: 4px; color: var(--sh-text); font-size: 14px; font-weight: 750; line-height: 1.3; letter-spacing: -0.01em; }",
    ".version-copy { margin: 0; color: var(--sh-warning-copy); font-size: 12px; line-height: 1.5; }",
    ".version-consequence { margin-top: 10px; color: var(--sh-soft); font-size: 12px; line-height: 1.5; }",
    ".version-error { display: none; margin-top: 12px; padding: 10px 11px; border-radius: var(--sh-r-md); color: var(--sh-coral); background: var(--sh-raised); font-size: 12px; line-height: 1.45; }",
    ".root.version-error .version-error { display: block; }",
    ".version-actions { display: flex; gap: 8px; margin-top: 16px; }",
    ".version-switch, .version-later { min-height: 44px; border-radius: var(--sh-r-md); font: inherit; font-size: 12px; font-weight: 750; cursor: pointer; }",
    ".version-switch { flex: 1; border: 0; color: var(--sh-deep); background: var(--sh-signal); }",
    ".version-switch:hover { filter: brightness(1.12); }",
    ".version-switch:disabled { opacity: 0.72; cursor: wait; }",
    ".version-later { padding: 0 14px; border: 1px solid var(--sh-line-strong); color: var(--sh-text); background: var(--sh-raised); }",
    ".version-later:hover { border-color: var(--sh-soft); background: var(--sh-hover); }",
    ".version-later:disabled { opacity: 0.5; cursor: wait; }",
    ".version-switch:focus-visible, .version-later:focus-visible { outline: 2px solid var(--sh-signal); outline-offset: 2px; }",
    ".root.version-switching .bar, .root.version-switching .item, .root.version-switching .home," +
      " .root.version-switching .filter, .root.version-switching .headclose { pointer-events: none; }",

    ".session-panel {" +
      "  position: absolute; width: 340px; max-width: calc(100vw - 24px); box-sizing: border-box;" +
      "  pointer-events: auto; overflow: hidden; color: var(--sh-text); background: var(--sh-surface);" +
      "  border: 1px solid var(--sh-warning); border-radius: var(--sh-r-lg);" +
      "  box-shadow: 0 28px 72px rgba(0,0,0,0.7);" +
      "  opacity: 0; visibility: hidden; transform: translateY(-8px) scale(0.98);" +
      "  transition: opacity 150ms ease, transform 180ms cubic-bezier(0.22,1,0.36,1), visibility 0s linear 180ms;" +
      "}",
    ".root[data-position='top-center'] .session-panel { top: 60px; left: 50%; transform: translateX(-50%) translateY(-8px) scale(0.98); }",
    ".root[data-position='top-right'] .session-panel { top: 60px; right: 12px; transform-origin: top right; }",
    ".root[data-position='left-center'] .session-panel { top: 50%; left: 60px; transform: translateY(-50%) translateX(-8px) scale(0.98); transform-origin: left center; }",
    ".root[data-position='right-center'] .session-panel { top: 50%; right: 60px; transform: translateY(-50%) translateX(8px) scale(0.98); transform-origin: right center; }",
    ".root.session-open .session-panel { opacity: 1; visibility: visible; transition-delay: 0s; }",
    ".root.session-open[data-position='top-center'] .session-panel { transform: translateX(-50%) translateY(0) scale(1); }",
    ".root.session-open[data-position='top-right'] .session-panel { transform: translateY(0) scale(1); }",
    ".root.session-open:not([data-position^='top-']) .session-panel { transform: translateY(-50%) translateX(0) scale(1); }",
    ".session-head {" +
      "  min-height: 44px; box-sizing: border-box; display: flex; align-items: center; gap: 10px;" +
      "  padding: 10px 10px 8px 14px; border-bottom: 1px solid var(--sh-line);" +
      "}",
    ".session-led-large { width: 8px; height: 8px; flex: none; border-radius: 50%; background: var(--sh-warning); }",
    ".session-title { flex: 1; font-size: 13px; font-weight: 700; color: var(--sh-warning-soft); }",
    ".session-close {" +
      "  width: 32px; height: 32px; padding: 0; display: flex; align-items: center; justify-content: center;" +
      "  appearance: none; -webkit-appearance: none; border: 0; border-radius: var(--sh-r-sm);" +
      "  color: var(--sh-muted); background: transparent; cursor: pointer;" +
      "}",
    ".session-close:hover { color: var(--sh-text); background: var(--sh-raised); }",
    ".session-close:focus-visible { outline: 2px solid var(--sh-warning); outline-offset: -1px; }",
    ".session-close svg { width: 14px; height: 14px; }",
    ".session-body { padding: 14px; }",
    ".session-copy { margin: 0; color: var(--sh-soft); font-size: 13px; line-height: 1.5; user-select: text; -webkit-user-select: text; }",
    ".session-actions { display: flex; gap: 8px; margin-top: 14px; }",
    ".session-primary, .session-restart {" +
      "  min-height: 44px; box-sizing: border-box; display: inline-flex; align-items: center; justify-content: center;" +
      "  margin: 0; padding: 9px 14px; border-radius: var(--sh-r-md); font: inherit;" +
      "  font-size: 13px; font-weight: 700; line-height: 1.2; cursor: pointer; text-decoration: none;" +
      "}",
    ".session-primary { flex: 1; border: 0; color: var(--sh-deep); background: var(--sh-signal); }",
    ".session-primary:hover { background: #7DD3FC; }",
    ".session-restart { border: 1px solid var(--sh-line-strong); color: var(--sh-text); background: var(--sh-raised); }",
    ".session-restart:hover { border-color: var(--sh-soft); background: var(--sh-hover); }",
    ".session-primary:focus-visible, .session-restart:focus-visible { outline: 2px solid var(--sh-warning); outline-offset: 2px; }",
    ".session-panel ::selection { color: var(--sh-deep); background: var(--sh-warning); }",

    ".bookmark-panel {" +
      "  --bookmark-viewport-gap: 72px; --bookmark-head-height: 60px;" +
      "  position: absolute; width: 368px; max-width: calc(100vw - 24px);" +
      "  max-height: min(760px, calc(100vh - var(--bookmark-viewport-gap)));" +
      "  max-height: min(760px, calc(100dvh - var(--bookmark-viewport-gap))); box-sizing: border-box;" +
      "  display: flex; flex-direction: column; pointer-events: auto; overflow: hidden;" +
      "  color: var(--sh-text); background: var(--sh-surface);" +
      "  border: 1px solid var(--sh-line-strong); border-radius: var(--sh-r-lg);" +
      "  box-shadow: 0 32px 80px rgba(0,0,0,0.7);" +
      "  opacity: 0; visibility: hidden; transform: translateY(-8px) scale(0.98);" +
      "  transition: opacity 150ms ease, transform 180ms cubic-bezier(0.22,1,0.36,1), visibility 0s linear 180ms;" +
      "}",
    ".root[data-position='top-center'] .bookmark-panel { top: 60px; left: 50%; transform: translateX(-50%) translateY(-8px) scale(0.98); }",
    ".root[data-position='top-right'] .bookmark-panel { top: 60px; right: 12px; transform-origin: top right; }",
    ".root[data-position='left-center'] .bookmark-panel { top: 50%; left: 60px; transform: translateY(-50%) translateX(-8px) scale(0.98); transform-origin: left center; }",
    ".root[data-position='right-center'] .bookmark-panel { top: 50%; right: 60px; transform: translateY(-50%) translateX(8px) scale(0.98); transform-origin: right center; }",
    ".root.bookmark-open .bookmark-panel { opacity: 1; visibility: visible; transition-delay: 0s; }",
    ".root.bookmark-open[data-position='top-center'] .bookmark-panel { transform: translateX(-50%) translateY(0) scale(1); }",
    ".root.bookmark-open[data-position='top-right'] .bookmark-panel { transform: translateY(0) scale(1); }",
    ".root.bookmark-open:not([data-position^='top-']) .bookmark-panel { transform: translateY(-50%) translateX(0) scale(1); }",
    ".bookmark-head { min-height: var(--bookmark-head-height); box-sizing: border-box; display: flex; align-items: center; gap: 10px; padding: 10px 10px 8px 16px; border-bottom: 1px solid var(--sh-line); }",
    ".bookmark-mark { width: 28px; height: 28px; flex: none; display: flex; align-items: center; justify-content: center; color: var(--sh-signal); background: var(--sh-raised); border-radius: var(--sh-r-md); }",
    ".bookmark-mark svg { width: 15px; height: 15px; }",
    ".bookmark-heading { flex: 1; min-width: 0; }",
    ".bookmark-title { color: var(--sh-text); font-size: 14px; font-weight: 700; line-height: 1.25; }",
    ".bookmark-subtitle { margin-top: 1px; color: var(--sh-soft); font-size: 12px; line-height: 1.3; }",
    ".bookmark-close { width: 32px; height: 32px; padding: 0; display: flex; align-items: center; justify-content: center; appearance: none; -webkit-appearance: none; border: 0; border-radius: var(--sh-r-sm); color: var(--sh-muted); background: transparent; cursor: pointer; }",
    ".bookmark-close:hover { color: var(--sh-text); background: var(--sh-raised); }",
    ".bookmark-close:focus-visible { outline: 2px solid var(--sh-signal); outline-offset: -1px; }",
    ".bookmark-close svg { width: 14px; height: 14px; }",
    ".bookmark-body { min-height: 0; overflow-y: auto; overscroll-behavior: contain; padding: 16px; user-select: text; -webkit-user-select: text; scrollbar-color: var(--sh-line-strong) transparent; scrollbar-width: thin; }",
    ".bookmark-notice { margin: 0 0 14px; overflow: hidden; border: 1px solid rgba(251,191,36,0.35); border-radius: var(--sh-r-md); background: var(--sh-surface); }",
    ".bookmark-notice-head { display: flex; align-items: flex-start; gap: 9px; padding: 11px 12px; background: rgba(251,191,36,0.09); border-bottom: 1px solid rgba(251,191,36,0.18); }",
    ".bookmark-notice-head > svg { width: 15px; height: 15px; flex: none; margin-top: 1px; color: var(--sh-warning); }",
    ".bookmark-notice-heading { min-width: 0; flex: 1; }",
    ".bookmark-notice-title { color: var(--sh-text); font-size: 13px; font-weight: 700; line-height: 1.3; }",
    ".bookmark-notice-copy { margin-top: 2px; color: var(--sh-soft); font-size: 12px; line-height: 1.45; }",
    ".bookmark-adjustments { display: flex; flex-direction: column; padding: 2px 12px 10px; }",
    ".bookmark-adjustment { min-width: 0; display: flex; align-items: flex-start; gap: 12px; padding: 10px 0; border-bottom: 1px solid var(--sh-line); }",
    ".bookmark-adjustment:last-child { border-bottom: 0; }",
    ".bookmark-adjustment-copy { min-width: 0; flex: 1; }",
    ".bookmark-adjustment-label { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--sh-text); font-size: 12px; font-weight: 650; line-height: 1.3; }",
    ".bookmark-adjustment.is-unknown .bookmark-adjustment-label { font-family: Space Mono, ui-monospace, monospace; font-size: 11px; }",
    ".bookmark-adjustment-value { margin-top: 2px; overflow-wrap: anywhere; white-space: pre-line; color: var(--sh-soft); font-size: 12px; line-height: 1.45; }",
    ".bookmark-adjustment-kind { max-width: 112px; flex: none; padding-top: 1px; text-align: right; color: var(--sh-warning-soft); font-size: 12px; font-weight: 700; line-height: 1.3; }",
    ".bookmark-scope { display: flex; align-items: center; gap: 12px; margin-bottom: 9px; }",
    ".bookmark-scope-copy { min-width: 0; flex: 1; }",
    ".bookmark-scope-title { color: var(--sh-text); font-size: 13px; font-weight: 700; line-height: 1.3; }",
    ".bookmark-scope-detail { margin-top: 2px; color: var(--sh-soft); font-size: 12px; line-height: 1.4; }",
    ".bookmark-change { min-height: 32px; box-sizing: border-box; margin: 0; padding: 6px 10px; flex: none; border: 1px solid var(--sh-line-strong); border-radius: var(--sh-r-md); color: var(--sh-text); background: var(--sh-raised); font: inherit; font-size: 12px; font-weight: 700; line-height: 1.2; cursor: pointer; }",
    ".bookmark-change:hover { border-color: var(--sh-signal); background: var(--sh-hover); }",
    ".bookmark-change:focus-visible { outline: 2px solid var(--sh-signal); outline-offset: 2px; }",
    ".bookmark-change:disabled { opacity: 0.5; cursor: not-allowed; }",
    ".bookmark-fields { display: flex; flex-direction: column; overflow: hidden; border: 1px solid var(--sh-line); border-radius: var(--sh-r-md); background: var(--sh-deep); }",
    ".bookmark-field { min-height: 49px; box-sizing: border-box; display: flex; align-items: center; gap: 11px; padding: 8px 11px; border-bottom: 1px solid var(--sh-line); }",
    ".bookmark-field:last-child { border-bottom: 0; }",
    ".bookmark-field-copy { min-width: 0; flex: 1; }",
    ".bookmark-field-label { color: var(--sh-soft); font-size: 12px; line-height: 1.25; }",
    ".bookmark-field-value { margin-top: 2px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--sh-text); font-size: 13px; font-weight: 600; line-height: 1.3; }",
    ".bookmark-field-dependency { margin-top: 3px; }",
    ".bookmark-check { width: 18px; height: 18px; flex: none; margin: 0; accent-color: var(--sh-signal); cursor: pointer; }",
    ".bookmark-check:focus-visible { outline: 2px solid var(--sh-signal); outline-offset: 3px; }",
    ".bookmark-access-note { display: flex; align-items: center; gap: 7px; margin-top: 12px; color: var(--sh-soft); font-size: 12px; line-height: 1.4; }",
    ".bookmark-access-note svg { width: 14px; height: 14px; flex: none; color: var(--sh-muted); }",
    ".bookmark-actions { display: flex; flex: none; flex-direction: column; align-items: stretch; gap: 10px; box-sizing: border-box; max-height: calc(100vh - var(--bookmark-viewport-gap) - var(--bookmark-head-height)); max-height: calc(100dvh - var(--bookmark-viewport-gap) - var(--bookmark-head-height)); padding: 12px 16px 16px; border-top: 1px solid var(--sh-line); background: var(--sh-surface); }",
    ".bookmark-feedback { max-height: 128px; min-height: 0; overflow-y: auto; overscroll-behavior: contain; display: flex; flex-direction: column; gap: 10px; scrollbar-color: var(--sh-line-strong) transparent; scrollbar-width: thin; }",
    ".bookmark-primary { width: 100%; min-height: 44px; box-sizing: border-box; margin: 0; padding: 8px 14px; flex: none; display: inline-flex; align-items: center; justify-content: center; gap: 8px; border: 0; border-radius: var(--sh-r-md); color: var(--sh-deep); background: var(--sh-signal); font: inherit; font-size: 13px; font-weight: 700; line-height: 1.2; cursor: pointer; }",
    ".bookmark-primary-icon { width: 16px; height: 16px; flex: none; stroke-width: 1.8; }",
    ".bookmark-primary:hover { background: #7DD3FC; }",
    ".bookmark-primary:focus-visible { outline: 2px solid var(--sh-signal); outline-offset: 2px; }",
    ".bookmark-primary:disabled { opacity: 0.5; cursor: not-allowed; }",
    ".bookmark-error { display: none; margin: 0; padding: 9px 10px; border-radius: var(--sh-r-md); color: var(--sh-coral); background: rgba(248,113,113,0.12); font-size: 12px; line-height: 1.4; }",
    ".bookmark-error.visible { display: block; }",
    ".bookmark-sync-warning { margin: 0 0 14px; padding: 10px 11px; border: 1px solid rgba(248,113,113,0.35); border-radius: var(--sh-r-md); color: var(--sh-coral); background: rgba(248,113,113,0.10); font-size: 12px; line-height: 1.45; }",
    ".bookmark-url { display: none; width: 100%; min-height: 64px; box-sizing: border-box; margin: 0; padding: 9px 10px; resize: vertical; border: 1px solid var(--sh-line-strong); border-radius: var(--sh-r-md); color: var(--sh-text); background: var(--sh-deep); font-family: Space Mono, ui-monospace, monospace; font-size: 12px; line-height: 1.45; user-select: text; -webkit-user-select: text; }",
    ".bookmark-url.visible { display: block; }",
    ".bookmark-url:focus { outline: none; border-color: var(--sh-signal); box-shadow: 0 0 0 3px rgba(56,189,248,0.18); }",
    ".bookmark-panel ::selection { color: var(--sh-deep); background: var(--sh-signal); }",
    ".bookmark-panel [hidden] { display: none !important; }",

    ".head { display: flex; align-items: center; gap: 8px; padding: 12px 12px 4px 18px; }",
    ".title { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 17px; font-weight: 700; letter-spacing: -.025em; }",
    ".previous:not([hidden]) { display: flex; align-items: center; gap: 5px; padding: 6px; color: var(--sh-soft); text-decoration: none; font-size: 13px; font-weight: 600; }",
    ".previous svg { width: 16px; height: 16px; }",
    ".previous:hover { color: var(--sh-signal); }",
    ".count {" +
      "  font-size: 12px; font-weight: 600; color: var(--sh-soft); background: var(--sh-raised);" +
      "  border-radius: var(--sh-r-pill); padding: 4px 10px; font-variant-numeric: tabular-nums;" +
      "}",
    ".spacer { flex: 1; }",
    ".headclose {" +
      "  appearance: none; -webkit-appearance: none; background: transparent;" +
      "  border: 0; margin: 0; padding: 4px; cursor: pointer; color: var(--sh-muted);" +
      "  border-radius: var(--sh-r-sm); width: 32px; height: 32px; display: grid; place-items: center;" +
      "}",
    ".headclose:hover { color: var(--sh-text); background: var(--sh-raised); }",
    ".headclose:focus-visible { outline: 2px solid var(--sh-signal); outline-offset: 1px; }",
    ".headclose svg { display: block; width: 14px; height: 14px; }",
    ".filterwrap { padding: 8px 16px 4px; }",
    ".filter {" +
      "  width: 100%; box-sizing: border-box; appearance: none; -webkit-appearance: none;" +
      "  background: var(--sh-deep); border: 1px solid var(--sh-line);" +
      "  border-radius: var(--sh-r-md); padding: 9px 12px; color: var(--sh-text);" +
      "  font-family: inherit; font-size: 14px;" +
      "}",
    ".filter::placeholder { color: var(--sh-soft); }",
    ".filter:focus { outline: none; border-color: var(--sh-signal); }",

    ".views:not([hidden]) { display: flex; gap: 4px; padding: 0 16px; border-bottom: 1px solid var(--sh-line); }",
    ".views button, .favorite { appearance: none; border: 0; background: none; color: var(--sh-soft); font: inherit; cursor: pointer; }",
    ".views button { font-size: 13px; font-weight: 600; padding: 9px 10px 8px; border-bottom: 2px solid transparent; }",
    ".views button[aria-pressed=true] { border-color: var(--sh-signal); color: var(--sh-signal); }",
    ".favorite:focus-visible, .previous:focus-visible, .views button:focus-visible { outline: 2px solid var(--sh-signal); outline-offset: -2px; }",
    ".app-row { position: relative; }",
    ".app-row .item { padding-right: 44px; }",
    ".favorite { display: grid; place-items: center; width: 36px; height: 36px; position: absolute; right: 4px; top: 50%; transform: translateY(-50%); color: var(--sh-muted); border-radius: var(--sh-r-md); }",
    ".favorite svg { width: 16px; height: 16px; stroke-width: 1.6; }",
    ".favorite:hover, .views button:hover { color: var(--sh-text); background: var(--sh-hover); }",
    ".favorite[aria-pressed=true] svg { color: var(--sh-warning); fill: currentColor; }",
    ".project-name { font-size: 12px; color: var(--sh-soft); font-weight: 400; }",
    ".list { flex: 1; min-height: 0; overflow-y: auto; overscroll-behavior: contain; padding: 8px; }",
    ".panel, .list { scrollbar-color: var(--sh-line-strong) transparent; scrollbar-width: thin; }",
    ".grouphead:first-child { padding-top: 6px; }",
    ".grouphead {" +
      "  display: flex; align-items: center; gap: 8px; padding: 16px 8px 4px;" +
      "  font-size: 12px; font-weight: 600; line-height: 1.35; letter-spacing: 0.02em;" +
      "  text-transform: uppercase; color: var(--sh-soft);" +
      "}",
    ".item {" +
      "  display: flex; align-items: center; gap: 10px; padding: 10px; line-height: 1.4; font-weight: 500;" +
      "  border-radius: var(--sh-r-md); color: var(--sh-text); text-decoration: none;" +
      "  border: 1px solid transparent;" +
      "}",
    ".item:hover { background: var(--sh-hover); color: var(--sh-text); }",
    ".item:focus-visible { outline: 2px solid var(--sh-signal); outline-offset: -1px; }",
    ".item.current { background: rgba(56,189,248,.1); color: var(--sh-text); font-weight: 700; }",
    // Unavailable apps stay legible and have no hover affordance.
    ".item.down { color: var(--sh-soft); cursor: default; }",
    ".item.down:hover { background: transparent; color: var(--sh-soft); }",
    ".icon {" +
      "  flex: none; width: 24px; height: 24px; border-radius: var(--sh-r-sm); display: flex;" +
      "  align-items: center; justify-content: center; font-size: 12px; font-weight: 600;" +
      "  background: var(--sh-raised); color: var(--sh-soft);" +
      "}",
    ".item.current .icon { background: var(--sh-hover); color: var(--sh-signal); }",
    ".label { flex: 1; min-width: 0; overflow-wrap: anywhere; }",
    ".flag, .here {" +
      "  flex: none; font-size: 12px; font-weight: 600; letter-spacing: 0.02em;" +
      "  text-transform: uppercase;" +
      "}",
    ".flag { color: var(--sh-soft); }",
    ".here { color: var(--sh-signal); }",
    ".opening-state {" +
      "  flex: none; display: flex; align-items: center; gap: 6px; color: var(--sh-signal);" +
      "  font-size: 12px; font-weight: 600; letter-spacing: 0.02em; text-transform: uppercase;" +
      "}",
    ".opening-spinner {" +
      "  width: 12px; height: 12px; box-sizing: border-box; border-radius: 50%;" +
      "  border: 2px solid var(--sh-line-strong); border-top-color: var(--sh-signal);" +
      "  animation: sh-nav-spin 700ms linear infinite;" +
      "}",
    ".root.navigating .panel { cursor: progress; }",
    ".root.navigating .item, .root.navigating .home, .root.navigating .headclose," +
      " .root.navigating .filter { pointer-events: none; }",
    ".root.navigating .item:not(.opening-item), .root.navigating .home," +
      " .root.navigating .filterwrap, .root.navigating .headclose { opacity: 0.45; }",
    ".root.navigating .item.opening-item {" +
      "  background: var(--sh-hover); border-color: var(--sh-signal); color: var(--sh-text);" +
      "}",
    ".root.navigating .scrim, .root.navigating .bar { pointer-events: none; }",
    ".announcer {" +
      "  position: absolute; width: 1px; height: 1px; padding: 0; margin: -1px;" +
      "  overflow: hidden; clip: rect(0, 0, 0, 0); white-space: nowrap; border: 0;" +
      "}",
    "@keyframes sh-nav-spin { to { transform: rotate(360deg); } }",

    ".note { padding: 16px 8px; color: var(--sh-soft); }",
    ".more { padding: 8px 8px 16px; color: var(--sh-soft); font-size: 12px; line-height: 1.35; }",
    ".retry {" +
      "  margin-top: 16px; appearance: none; -webkit-appearance: none; font-family: inherit;" +
      "  font-size: 12px; font-weight: 600; letter-spacing: 0.02em;" +
      "  background: var(--sh-signal); color: var(--sh-deep); border: 0;" +
      "  border-radius: var(--sh-r-md); padding: 8px 18px; cursor: pointer; display: block;" +
      "}",
    ".retry:focus-visible { outline: 2px solid var(--sh-signal); outline-offset: 2px; }",

    ".foot {" +
      "  border-top: 1px solid var(--sh-line); padding: 12px 16px;" +
      "  display: flex; align-items: center; gap: 8px;" +
      "}",
    ".home { color: var(--sh-signal); text-decoration: none; }",
    ".home:hover { text-decoration: underline; }",
    ".home:focus-visible { outline: 2px solid var(--sh-signal); outline-offset: 2px; }",
    ".who {" +
      "  margin-left: auto; font-size: 12px; color: var(--sh-soft); max-width: 45%;" +
      "  overflow: hidden; text-overflow: ellipsis; white-space: nowrap;" +
      "}",

    ".position-menu {" +
      "  position: absolute; width: 212px; box-sizing: border-box; padding: 8px;" +
      "  pointer-events: auto; color: var(--sh-text); background: var(--sh-surface);" +
      "  border: 1px solid var(--sh-line-strong); border-radius: var(--sh-r-lg);" +
      "  box-shadow: 0 32px 80px rgba(0,0,0,0.7);" +
      "  opacity: 0; visibility: hidden; transform: translateY(-6px);" +
      "  transition: opacity 140ms ease, transform 160ms cubic-bezier(0.22,1,0.36,1), visibility 0s linear 160ms;" +
      "}",
    ".root.placing .position-menu { opacity: 1; visibility: visible; transform: none; transition-delay: 0s; }",
    ".position-menu[data-anchor='top-center'] { top: 60px; left: 50%; margin-left: -132px; }",
    ".position-menu[data-anchor='top-right'] { top: 60px; right: 12px; }",
    ".position-menu[data-anchor='left-center'] { top: 50%; left: 60px; margin-top: -106px; }",
    ".position-menu[data-anchor='right-center'] { top: 50%; right: 60px; margin-top: -106px; }",
    ".menu-title { padding: 4px 8px 8px; color: var(--sh-soft); font-size: 12px; font-weight: 600; }",
    ".place-option {" +
      "  appearance: none; -webkit-appearance: none; width: 100%; min-height: 36px;" +
      "  display: flex; align-items: center; gap: 10px; margin: 0; padding: 7px 8px;" +
      "  border: 0; border-radius: var(--sh-r-md); background: transparent; color: var(--sh-soft);" +
      "  font: inherit; font-size: 13px; text-align: left; cursor: pointer;" +
      "}",
    ".place-option:hover { color: var(--sh-text); background: var(--sh-hover); }",
    ".place-option:focus-visible { outline: 2px solid var(--sh-signal); outline-offset: -2px; }",
    ".place-option[aria-checked='true'] { color: var(--sh-text); background: var(--sh-raised); }",
    ".place-option[aria-checked='true']::after { content: ''; margin-left: auto; margin-right: 4px; width: 5px; height: 10px; border: solid var(--sh-signal); border-width: 0 2px 2px 0; transform: rotate(45deg); }",
    ".place-map {" +
      "  position: relative; width: 24px; height: 16px; flex: none; box-sizing: border-box;" +
      "  border: 1px solid var(--sh-line-strong); border-radius: 3px;" +
      "}",
    ".place-map::after {" +
      "  content: ''; position: absolute; width: 8px; height: 3px; border-radius: var(--sh-r-sm); background: var(--sh-signal);" +
      "}",
    ".place-option[data-position='top-center'] .place-map::after { top: 2px; left: 7px; }",
    ".place-option[data-position='top-right'] .place-map::after { top: 2px; right: 2px; }",
    ".place-option[data-position='left-center'] .place-map::after { top: 6px; left: 2px; }",
    ".place-option[data-position='right-center'] .place-map::after { top: 6px; right: 2px; }",

    ".snap-guides { position: absolute; inset: 0; opacity: 0; visibility: hidden; transition: opacity 100ms ease; }",
    ".root.dragging .snap-guides { opacity: 1; visibility: visible; }",
    ".guide {" +
      "  position: absolute; width: 74px; height: 18px; box-sizing: border-box;" +
      "  border: 1px dashed var(--sh-line-strong); border-radius: var(--sh-r-md);" +
      "  background: rgba(14,20,38,0.58); transition: border-color 100ms ease, background 100ms ease;" +
      "}",
    ".guide.nearest { opacity: 0; }",
    ".guide[data-position^='top-'] { top: calc(22px + var(--shinyhub-announcement-height, 0px) + var(--shinyhub-environment-height, 0px)); }",
    ".guide[data-position='top-center'] { left: 50%; transform: translateX(-50%); }",
    ".guide[data-position='top-right'] { right: 12px; }",
    ".guide[data-position='left-center'] { top: 50%; left: 12px; transform: translateY(-50%) rotate(90deg); }",
    ".guide[data-position='right-center'] { top: 50%; right: 12px; transform: translateY(-50%) rotate(90deg); }",

    ".restore {" +
      "  position: absolute; width: 30px; height: 30px; box-sizing: border-box;" +
      "  display: none; align-items: center; justify-content: center; pointer-events: auto;" +
      "  appearance: none; -webkit-appearance: none; margin: 0; padding: 0; cursor: pointer;" +
      "  color: var(--sh-signal); background: var(--sh-surface); border: 1px solid var(--sh-line-strong);" +
      "  box-shadow: 0 10px 30px -16px rgba(0,0,0,0.8);" +
      "}",
    ".root.dismissed .restore { display: flex; }",
    ".root.dismissed.version-ready:not(.session-snapshot) .restore::after {" +
      "  content: ''; position: absolute; top: 4px; right: 4px; width: 6px; height: 6px;" +
      "  border-radius: 50%; background: var(--sh-warning); box-shadow: 0 0 0 2px var(--sh-surface);" +
      "}",
    ".restore:hover { color: var(--sh-text); background: var(--sh-hover); }",
    ".restore:focus-visible { outline: 2px solid var(--sh-signal); outline-offset: 2px; }",
    ".restore svg { width: 14px; height: 14px; }",
    ".root[data-position='top-center'] .restore { top: 0; left: 50%; transform: translateX(-50%); border-top: 0; border-radius: 0 0 var(--sh-r-md) var(--sh-r-md); }",
    ".root[data-position='top-right'] .restore { top: 0; right: 12px; border-top: 0; border-radius: 0 0 var(--sh-r-md) var(--sh-r-md); }",
    ".root[data-position='left-center'] .restore { top: 50%; left: 0; transform: translateY(-50%); border-left: 0; border-radius: 0 var(--sh-r-md) var(--sh-r-md) 0; }",
    ".root[data-position='right-center'] .restore { top: 50%; right: 0; transform: translateY(-50%); border-right: 0; border-radius: var(--sh-r-md) 0 0 var(--sh-r-md); }",

    "@media (max-width: 520px) {" +
      " .bar { width: min(240px, calc(100vw - 24px)); }" +
      " .root.session-snapshot[data-position^='top-'] .bar { width: min(280px, calc(100vw - 24px)); }" +
      " .root.bookmark-ready:not(.session-snapshot)[data-position^='top-'] .bar { width: min(278px, calc(100vw - 24px)); }" +
      " .root.chat-ready:not(.session-snapshot)[data-position^='top-'] .bar { width: min(326px, calc(100vw - 24px)); }" +
      " .root.chat-ready.bookmark-ready:not(.session-snapshot)[data-position^='top-'] .bar { width: min(364px, calc(100vw - 24px)); }" +
      " .root.compact:not(.bookmark-ready)[data-position^='top-'] .bar { width: 140px; }" +
      " .root.compact.bookmark-ready:not(.session-snapshot)[data-position^='top-'] .bar { width: 178px; }" +
      " .root.compact.chat-ready:not(.bookmark-ready)[data-position^='top-'] .bar { width: 226px; }" +
      " .root.compact.chat-ready.bookmark-ready:not(.session-snapshot)[data-position^='top-'] .bar { width: 264px; }" +
      " .root.chat-open .bar { display: none; }" +
      " .root.compact[data-position^='top-'] .current-meta," +
      " .root.compact[data-position^='top-'] .chevron { display: none; }" +
      " .root.compact[data-position^='top-'] .compact-label { display: block; }" +
      " .root.compact[data-position^='top-'] .switch { justify-content: center; }" +
      " .root[data-position] .panel {" +
      "   top: auto; right: 0; bottom: 0; left: 0; width: 100%; max-width: none; margin: 0;" +
      "   max-height: 85vh; max-height: 85dvh; padding-bottom: env(safe-area-inset-bottom, 0px);" +
      "   border-radius: 20px 20px 0 0; transform: translateY(24px); transform-origin: bottom center;" +
      " }" +
      " .root.open .bar { visibility: hidden; } .root.open .scrim { opacity: .44; }" +
      " .filter { font-size: 16px; } .views button, .app-row .favorite, .headclose, .place-option { min-height: 44px; }" +
      " .headclose { width: 44px; } .previous:not([hidden]) { min-height: 32px; }" +
      " .favorite { width: 44px; right: 0; } .app-row .item { padding-right: 48px; }" +
      " .root.open[data-position] .panel { transform: none; }" +
      " .root[data-position] .session-panel {" +
      "   top: 60px; right: auto; left: 12px; width: calc(100vw - 24px); max-width: none; transform: translateY(-8px) scale(0.98); transform-origin: top center;" +
      " }" +
      " .root.session-open[data-position] .session-panel { transform: none; }" +
      " .session-actions { flex-direction: column; }" +
      " .root[data-position] .bookmark-panel {" +
      "   top: 60px; right: auto; left: 12px; width: calc(100vw - 24px); max-width: none; max-height: calc(100vh - var(--bookmark-viewport-gap)); max-height: calc(100dvh - var(--bookmark-viewport-gap)); transform: translateY(-8px) scale(0.98); transform-origin: top center;" +
      " }" +
      " .root.bookmark-open[data-position] .bookmark-panel { transform: none; }" +
      " .bookmark-feedback { max-height: min(96px, 26vh); max-height: min(96px, 26dvh); }" +
      " .position-menu[data-anchor] {" +
      "   top: 60px; right: 12px; left: auto; margin: 0;" +
      " }" +
      "}",

    "@media (max-width: 949px) {" +
      " .root.chat-ready[data-position='top-right'] > .bar { top: auto; bottom: 12px; }" +
      " .root.chat-ready[data-position='top-right'] .restore { top: auto; bottom: 0; border-top: 1px solid var(--sh-line-strong); border-bottom: 0; border-radius: var(--sh-r-md) var(--sh-r-md) 0 0; }" +
      " .root.chat-ready .guide[data-position='top-right'] { top: auto; bottom: 22px; }" +
      " .root.chat-ready .position-menu[data-anchor='top-right'] { top: auto; bottom: 60px; }" +
      " .root.chat-open .bar { display: none; }" +
      " .chat-panel { inset: 0; width: 100%; border: 0; border-radius: 0; }" +
      "}",

    "@media (prefers-reduced-motion: reduce) {" +
      "  .panel, .session-panel, .bookmark-panel, .scrim, .bar, .position-menu, .snap-guides, .guide, .chevron { transition: none; }" +
      "  .mini-hint { animation: none; } .close::before { transition: none; }" +
      "  .opening-spinner { animation: none; border-color: var(--sh-signal); }" +
      "}"
  ];

  // Two paths, both CSSOM. Constructed stylesheets are the modern one; an
  // empty <style> filled by insertRule covers browsers without them. Neither
  // puts style text into markup, so neither needs a style-src allowance.
  function installStyles(shadow) {
    try {
      var sheet = new CSSStyleSheet();
      sheet.replaceSync(CSS.join("\n"));
      shadow.adoptedStyleSheets = [sheet];
      return;
    } catch (_) {
      /* fall through */
    }
    try {
      var el = document.createElement("style");
      shadow.appendChild(el);
      for (var i = 0; i < CSS.length; i++) {
        try {
          el.sheet.insertRule(CSS[i], el.sheet.cssRules.length);
        } catch (_) {
          /* one unsupported rule must not cost the rest of the stylesheet */
        }
      }
    } catch (_) {
      /* unstyled chrome is still usable chrome */
    }
  }

  function svg(paths, size) {
    var NS = "http://www.w3.org/2000/svg";
    var s = document.createElementNS(NS, "svg");
    s.setAttribute("viewBox", "0 0 " + size + " " + size);
    s.setAttribute("fill", "none");
    s.setAttribute("stroke", "currentColor");
    s.setAttribute("stroke-width", "2");
    s.setAttribute("stroke-linecap", "round");
    s.setAttribute("stroke-linejoin", "round");
    s.setAttribute("aria-hidden", "true");
    for (var i = 0; i < paths.length; i++) {
      var p = document.createElementNS(NS, "path");
      p.setAttribute("d", paths[i]);
      s.appendChild(p);
    }
    return s;
  }

  function div(cls, text) {
    var n = document.createElement("div");
    if (cls) {
      n.className = cls;
    }
    if (text !== undefined) {
      n.textContent = text;
    }
    return n;
  }

  function readableSlug(slug) {
    var text = String(slug || "").replace(/[-_]+/g, " ").trim();
    return text ? text.charAt(0).toUpperCase() + text.slice(1) : "Current app";
  }

  // Monogram fallback matches the dashboard's own: the emoji when the app has
  // one, otherwise the first character of the display name.
  function iconFor(app) {
    var node = div("icon");
    var emoji = (app.icon_emoji || "").trim();
    if (emoji) {
      node.textContent = emoji;
    } else {
      var name = String(app.name || app.slug || "?");
      node.textContent = name.charAt(0).toUpperCase();
    }
    node.setAttribute("aria-hidden", "true");
    return node;
  }

  var host = document.createElement("div");
  host.id = TAG_ID + "-host";
  var shadow = host.attachShadow({ mode: "closed" });
  installStyles(shadow);

  var root = div("root");
  var position = rememberedPosition();
  root.setAttribute("data-position", position);
  root.classList.toggle("dismissed", initiallyDismissed);
  var scrim = div("scrim");
  var panel = document.createElement("nav");
  panel.className = "panel";
  panel.setAttribute("aria-label", "ShinyHub apps");
  panel.setAttribute("aria-hidden", "true");
  // Focus has to land somewhere the moment the panel opens, and on a first open
  // the list is still loading, so there is no control yet to land on. The panel
  // holds focus itself until one arrives. -1 keeps it out of the Tab order, so
  // it is a landing place and never a stop.
  panel.setAttribute("tabindex", "-1");

  var bar = div("bar");
  bar.setAttribute("role", "toolbar");
  bar.setAttribute("aria-label", "ShinyHub app navigation");

  var moveBtn = document.createElement("button");
  moveBtn.type = "button";
  moveBtn.className = "control move";
  moveBtn.setAttribute("aria-label", "Move the app switcher");
  moveBtn.setAttribute("aria-haspopup", "menu");
  moveBtn.setAttribute("aria-expanded", "false");
  moveBtn.title = "Drag to move or click to choose a position";
  moveBtn.appendChild(
    svg(
      [
        "M7 5h.01", "M13 5h.01",
        "M7 10h.01", "M13 10h.01",
        "M7 15h.01", "M13 15h.01"
      ],
      20
    )
  );

  var openBtn = document.createElement("button");
  openBtn.type = "button";
  openBtn.className = "control switch";
  openBtn.setAttribute("aria-label", "Switch apps");
  openBtn.setAttribute("aria-expanded", "false");
  openBtn.title = "Switch app";
  var switchMark = div("switchmark");
  switchMark.appendChild(
    svg(
      [
        "M3 3h6v6H3z",
        "M11 3h6v6h-6z",
        "M3 11h6v6H3z",
        "M11 11h6v6h-6z"
      ],
      20
    )
  );
  var current = div("current-meta");
  var compactLabel = div("compact-label", "Apps");
  var currentLabel = div("current-label", currentName || readableSlug(currentSlug));
  var currentAction = div("current-action", "Switch app");
  current.appendChild(currentLabel);
  current.appendChild(currentAction);
  var chevron = div("chevron");
  chevron.appendChild(svg(["M6 8l4 4 4-4"], 20));
  openBtn.appendChild(switchMark);
  openBtn.appendChild(compactLabel);
  openBtn.appendChild(current);
  openBtn.appendChild(chevron);
  openBtn.setAttribute(
    "aria-label",
    "Switch apps, current app " + (currentLabel.textContent || currentSlug || "unknown")
  );

  var sessionBtn = document.createElement("button");
  sessionBtn.type = "button";
  sessionBtn.className = "control session-trigger";
  sessionBtn.setAttribute("aria-label", "Offline snapshot options");
  sessionBtn.setAttribute("aria-haspopup", "dialog");
  sessionBtn.setAttribute("aria-expanded", "false");
  sessionBtn.setAttribute("aria-controls", TAG_ID + "-session-panel");
  sessionBtn.title = "Offline snapshot";
  var sessionGlyph = div("session-glyph");
  sessionGlyph.appendChild(svg(["M5 2h7l4 4v12H5z", "M12 2v5h4", "M8 11h5", "M8 14h3"], 20));
  sessionGlyph.appendChild(div("session-led"));
  sessionBtn.appendChild(sessionGlyph);

  var bookmarkBtn = document.createElement("button");
  bookmarkBtn.type = "button";
  bookmarkBtn.className = "control bookmark-trigger";
  bookmarkBtn.setAttribute("aria-label", "Link to this view");
  bookmarkBtn.setAttribute("aria-haspopup", "dialog");
  bookmarkBtn.setAttribute("aria-expanded", "false");
  bookmarkBtn.setAttribute("aria-controls", TAG_ID + "-bookmark-panel");
  bookmarkBtn.title = "Link to this view";
  bookmarkBtn.appendChild(svg([
    "M8 12l4-4",
    "M6.5 13.5l-1 1a3 3 0 01-4.25-4.25l3-3A3 3 0 018.5 7",
    "M13.5 6.5l1-1a3 3 0 014.25 4.25l-3 3A3 3 0 0111.5 13"
  ], 20));

  var chatBtn = document.createElement("button");
  chatBtn.type = "button";
  chatBtn.className = "control chat-trigger";
  chatBtn.setAttribute("aria-label", "Ask this app");
  chatBtn.setAttribute("aria-expanded", "false");
  chatBtn.title = "Ask this app";
  var chatMark = div("chat-mark");
  chatMark.appendChild(svg([
    "M16.75 9.3a6.4 6.4 0 01-6.4 6.4H4l1.55-2.6A6.4 6.4 0 1116.75 9.3z",
    "M10.3 5.8l.8 2.05 2.05.8-2.05.8-.8 2.05-.8-2.05-2.05-.8 2.05-.8z"
  ], 20));
  chatBtn.appendChild(chatMark);
  chatBtn.appendChild(div("chat-label", "Ask"));

  // The app supplies its conversation body; ShinyHub owns the surrounding
  // surface. A slot keeps the app's styles and event handlers on its element
  // while the chrome remains isolated in our shadow root.
  var chatPanel = div("chat-panel");
  chatPanel.id = TAG_ID + "-chat-panel";
  chatPanel.setAttribute("role", "dialog");
  chatPanel.setAttribute("aria-modal", "true");
  chatPanel.setAttribute("aria-label", "Ask this app");
  var chatPanelHead = div("chat-panel-head");
  var chatPanelMark = div("chat-mark");
  chatPanelMark.appendChild(svg([
    "M16.75 9.3a6.4 6.4 0 01-6.4 6.4H4l1.55-2.6A6.4 6.4 0 1116.75 9.3z",
    "M10.3 5.8l.8 2.05 2.05.8-2.05.8-.8 2.05-.8-2.05-2.05-.8 2.05-.8z"
  ], 20));
  var chatPanelTitle = div("chat-panel-title", "Ask this app");
  var chatNew = document.createElement("button");
  chatNew.type = "button";
  chatNew.className = "chat-panel-action";
  chatNew.textContent = "New";
  chatNew.setAttribute("aria-label", "Start a new conversation");
  var chatExpand = document.createElement("button");
  chatExpand.type = "button";
  chatExpand.className = "chat-panel-action chat-panel-expand";
  chatExpand.appendChild(svg(["M8 3H3v5", "m3 3 6 6", "M16 21h5v-5", "m21 21-6-6"], 24));
  var chatResize = div("chat-resize");
  var chatClose = document.createElement("button");
  chatClose.type = "button";
  chatClose.className = "chat-panel-action chat-panel-close";
  chatClose.appendChild(svg(["M5 5l14 14", "M19 5 5 19"], 24));
  chatClose.setAttribute("aria-label", "Close assistant");
  chatPanelHead.appendChild(chatPanelMark);
  chatPanelHead.appendChild(chatPanelTitle);
  chatPanelHead.appendChild(chatNew);
  chatPanelHead.appendChild(chatExpand);
  chatPanelHead.appendChild(chatClose);
  var chatContent = document.createElement("slot");
  chatContent.className = "chat-content";
  chatContent.name = "shinyhub-chat-content";
  chatPanel.appendChild(chatPanelHead);
  chatPanel.appendChild(chatResize);
  chatPanel.appendChild(chatContent);

  // Both standalone bundles implement this small sizing contract so either
  // panel works with older hosts/helpers. Browser tests exercise their parity.
  function installChatSizing(surface, expandButton, grip, mobileWidth, margin, changing, unavailable) {
    var key = "shinyhub:chat:size";
    var width = 440, expanded = false, drag = null;
    function load() {
      try {
        var saved = JSON.parse(window.sessionStorage.getItem(key));
        if (saved && typeof saved.width === "number" && isFinite(saved.width) &&
            saved.width >= 360 && saved.width <= 960) {
          width = saved.width; expanded = saved.expanded === true;
        }
      } catch (_) { /* Storage is optional in embedded apps and privacy modes. */ }
    }
    load();

    grip.tabIndex = 0;
    grip.setAttribute("role", "separator");
    grip.setAttribute("aria-orientation", "vertical");
    grip.setAttribute("aria-label", "Resize assistant");
    grip.setAttribute("aria-controls", surface.id);
    grip.title = "Drag to resize. Left/Right arrows adjust width; Home/End choose the smallest/largest width.";

    function maximum() { return Math.min(960, window.innerWidth - 2 * margin()); }
    function clamp(value) { return Math.round(Math.max(360, Math.min(maximum(), value))); }
    function save() {
      try { window.sessionStorage.setItem(key, JSON.stringify({ width: width, expanded: expanded })); }
      catch (_) { /* Resizing still works without storage. */ }
    }
    function update() {
      var mobile = window.innerWidth <= mobileWidth || unavailable && unavailable();
      changing(true);
      var actual = mobile ? window.innerWidth : clamp(expanded ? maximum() : width);
      surface.style.setProperty("--sh-chat-width", actual + "px");
      var focused = surface.getRootNode().activeElement;
      var moveFocus = mobile && (focused === grip || focused === expandButton);
      grip.hidden = expandButton.hidden = mobile;
      grip.setAttribute("aria-valuemin", "360");
      grip.setAttribute("aria-valuemax", String(Math.max(360, maximum())));
      grip.setAttribute("aria-valuenow", String(actual));
      grip.setAttribute("aria-valuetext", actual + " pixels wide");
      var label = expanded ? "Restore assistant width" : "Expand assistant";
      expandButton.setAttribute("aria-label", label);
      expandButton.setAttribute("aria-pressed", String(expanded));
      expandButton.title = label;
      var paths = expandButton.querySelectorAll("path");
      var drawing = expanded ? ["M3 8h5V3", "m3 3 5 5", "M21 16h-5v5", "m21 21-5-5"] :
        ["M8 3H3v5", "m3 3 6 6", "M16 21h5v-5", "m21 21-6-6"];
      for (var i = 0; i < paths.length; i++) paths[i].setAttribute("d", drawing[i]);
      changing(false, moveFocus);
    }
    function finish(cancel) {
      if (!drag) return;
      var previous = drag; drag = null;
      if (cancel) { width = previous.width; expanded = previous.expanded; }
      surface.classList.remove("chat-resizing");
      if (typeof grip.hasPointerCapture === "function" && grip.hasPointerCapture(previous.id)) {
        grip.releasePointerCapture(previous.id);
      }
      update();
      if (!cancel) save();
    }
    expandButton.addEventListener("click", function () {
      expanded = !expanded; update(); save();
    });
    grip.addEventListener("pointerdown", function (event) {
      if (event.button !== 0 || grip.hidden || drag) return;
      event.preventDefault();
      grip.focus({ preventScroll: true });
      drag = { id: event.pointerId, x: event.clientX,
        actual: clamp(expanded ? maximum() : width), width: width, expanded: expanded };
      surface.classList.add("chat-resizing");
      if (typeof grip.setPointerCapture === "function") grip.setPointerCapture(event.pointerId);
    });
    grip.addEventListener("pointermove", function (event) {
      if (!drag || drag.id !== event.pointerId) return;
      width = clamp(drag.actual + drag.x - event.clientX);
      expanded = false; update();
    });
    grip.addEventListener("pointerup", function (event) {
      if (drag && drag.id === event.pointerId) finish(false);
    });
    grip.addEventListener("pointercancel", function (event) {
      if (drag && drag.id === event.pointerId) finish(true);
    });
    grip.addEventListener("lostpointercapture", function () { finish(false); });
    grip.addEventListener("keydown", function (event) {
      if (event.key === "Escape" && drag) {
        event.preventDefault(); event.stopPropagation(); finish(true); return;
      }
      if (grip.hidden ||
          ["ArrowLeft", "ArrowRight", "Home", "End"].indexOf(event.key) < 0) return;
      event.preventDefault(); event.stopPropagation();
      var step = event.shiftKey ? 64 : 16;
      width = event.key === "Home" ? 360 : event.key === "End" ? maximum() :
        clamp(expanded ? maximum() : width) + (event.key === "ArrowLeft" ? step : -step);
      width = clamp(width); expanded = false; update(); save();
    });
    window.addEventListener("blur", function () { finish(true); });
    window.addEventListener("resize", function () { finish(true); update(); });
    update();
    return function () { load(); update(); };
  }

  var updateChatSizing = installChatSizing(chatPanel, chatExpand, chatResize, 949, function () { return 12; }, function (before, moveFocus) {
    window.dispatchEvent(new window.CustomEvent("shinyhub:chat:layout", {
      detail: { version: CHAT_PROTOCOL_VERSION, before: before, focusInput: !!moveFocus }
    }));
  });
  var closeBtn = document.createElement("button");
  closeBtn.type = "button";
  closeBtn.className = "control close";
  var miniHint = div("mini-hint", "Minimize switcher");
  miniHint.hidden = true;
  miniHint.setAttribute("aria-hidden", "true");
  closeBtn.setAttribute("aria-label", miniHint.textContent);
  closeBtn.setAttribute("aria-description", "Minimizes in this tab. Select the grid at the edge to restore.");
  closeBtn.appendChild(svg(["M4 13h12"], 20));

  bar.appendChild(moveBtn);
  bar.appendChild(openBtn);
  bar.appendChild(sessionBtn);
  bar.appendChild(bookmarkBtn);
  bar.appendChild(chatBtn);
  bar.appendChild(closeBtn);

  var positionMenu = div("position-menu");
  positionMenu.setAttribute("role", "menu");
  positionMenu.setAttribute("aria-label", "App switcher position");
  positionMenu.setAttribute("aria-hidden", "true");
  positionMenu.appendChild(div("menu-title", "Move switcher"));
  var positionNames = {
    "top-center": "Top centre",
    "top-right": "Top right",
    "left-center": "Left centre",
    "right-center": "Right centre"
  };
  var positionButtons = [];
  for (var pi = 0; pi < POSITIONS.length; pi++) {
    var optionPosition = POSITIONS[pi];
    var option = document.createElement("button");
    option.type = "button";
    option.className = "place-option";
    option.setAttribute("role", "menuitemradio");
    option.setAttribute("data-position", optionPosition);
    option.setAttribute("aria-checked", optionPosition === position ? "true" : "false");
    option.setAttribute("tabindex", optionPosition === position ? "0" : "-1");
    option.appendChild(div("place-map"));
    option.appendChild(document.createTextNode(positionNames[optionPosition]));
    positionMenu.appendChild(option);
    positionButtons.push(option);
  }

  var snapGuides = div("snap-guides");
  snapGuides.setAttribute("aria-hidden", "true");
  var guides = [];
  for (var gi = 0; gi < POSITIONS.length; gi++) {
    var guide = div("guide");
    guide.setAttribute("data-position", POSITIONS[gi]);
    snapGuides.appendChild(guide);
    guides.push(guide);
  }

  var restoreBtn = document.createElement("button");
  restoreBtn.type = "button";
  restoreBtn.className = "restore";
  restoreBtn.setAttribute("aria-label", "Show the app switcher");
  restoreBtn.title = "Show app switcher";
  restoreBtn.appendChild(
    svg(
      [
        "M3 3h6v6H3z",
        "M11 3h6v6h-6z",
        "M3 11h6v6H3z",
        "M11 11h6v6h-6z"
      ],
      20
    )
  );

  var head = div("head");
  var title = div("title", "Switch app");
  var countBadge = div("count", "");
  countBadge.setAttribute("aria-hidden", "true");
  var headClose = document.createElement("button");
  headClose.type = "button";
  headClose.className = "headclose";
  headClose.setAttribute("aria-label", "Close the app list");
  headClose.title = "Close";
  headClose.appendChild(svg(["M4 4l12 12", "M16 4L4 16"], 20));

  head.appendChild(title);
  head.appendChild(countBadge);
  head.appendChild(div("spacer"));
  head.appendChild(headClose);

  var filterWrap = div("filterwrap");
  filterWrap.hidden = true;
  var filter = document.createElement("input");
  filter.className = "filter";
  filter.type = "search";
  filter.placeholder = "Search apps or projects";
  filter.setAttribute("aria-label", "Filter apps");
  filterWrap.appendChild(filter);


  var views = div("views");
  views.hidden = true;
  views.setAttribute("role", "group");
  views.setAttribute("aria-label", "Show apps");
  ["All", "Favorites", "Recent"].forEach(function (name) {
    var button = document.createElement("button");
    button.type = "button";
    button.textContent = name;
    button.setAttribute("data-view", name.toLowerCase());
    button.setAttribute("aria-pressed", String(name === "All"));
    button.addEventListener("click", guard(function () {
      if (navigating) return;
      views.querySelector("[aria-pressed=true]").setAttribute("aria-pressed", "false");
      button.setAttribute("aria-pressed", "true");
      view = name.toLowerCase();
      renderList();
    }));
    views.appendChild(button);
  });

  var list = div("list");
  var foot = div("foot");
  var homeLink = document.createElement("a");
  homeLink.className = "home";
  homeLink.href = homeURL;
  homeLink.textContent = "All apps";
  var who = div("who", "");
  foot.appendChild(homeLink);
  foot.appendChild(who);

  panel.appendChild(head);
  panel.appendChild(filterWrap);
  panel.appendChild(views);
  panel.appendChild(list);
  panel.appendChild(foot);

  // Version readiness belongs to switching apps, so it is a pinned action in
  // the existing app panel instead of another toolbar button and another
  // modal. This keeps bookmark, snapshot, and version utilities from becoming
  // an undifferentiated row of status icons.
  var versionNotice = div("version-notice");
  versionNotice.tabIndex = -1;
  versionNotice.id = TAG_ID + "-version-notice";
  versionNotice.setAttribute("role", "region");
  versionNotice.setAttribute("aria-labelledby", TAG_ID + "-version-title");
  versionNotice.setAttribute(
    "aria-describedby",
    TAG_ID + "-version-copy " + TAG_ID + "-version-consequence"
  );
  versionNotice.hidden = true;
  var versionHead = div("version-head");
  var versionMark = div("version-mark");
  versionMark.appendChild(svg(["M15 7a6 6 0 10.3 6", "M15 3v4h-4"], 20));
  versionHead.appendChild(versionMark);
  var versionHeading = div("version-heading");
  var versionTitle = div("version-title", "A different app version is ready");
  versionTitle.id = TAG_ID + "-version-title";
  var versionCopy = document.createElement("p");
  versionCopy.className = "version-copy";
  versionCopy.id = TAG_ID + "-version-copy";
  versionCopy.textContent = "Keep working here or switch now.";
  versionHeading.appendChild(versionTitle);
  versionHeading.appendChild(versionCopy);
  versionHead.appendChild(versionHeading);
  var versionConsequence = div(
    "version-consequence",
    "You may lose unsaved changes in this tab. Other open tabs are not reloaded."
  );
  versionConsequence.id = TAG_ID + "-version-consequence";
  var versionError = div(
    "version-error",
    "Could not switch versions. Your current dashboard is still running."
  );
  versionError.setAttribute("role", "alert");
  var versionActions = div("version-actions");
  var versionSwitch = document.createElement("button");
  versionSwitch.type = "button";
  versionSwitch.className = "version-switch";
  versionSwitch.setAttribute("aria-describedby", versionConsequence.id);
  versionSwitch.textContent = "Switch and reload";
  var versionLater = document.createElement("button");
  versionLater.type = "button";
  versionLater.className = "version-later";
  versionLater.textContent = "Later";
  versionActions.appendChild(versionSwitch);
  versionActions.appendChild(versionLater);
  versionNotice.appendChild(versionHead);
  versionNotice.appendChild(versionConsequence);
  versionNotice.appendChild(versionError);
  versionNotice.appendChild(versionActions);
  panel.insertBefore(versionNotice, filterWrap);

  var sessionPanel = div("session-panel");
  sessionPanel.id = TAG_ID + "-session-panel";
  sessionPanel.setAttribute("role", "dialog");
  sessionPanel.setAttribute("aria-labelledby", TAG_ID + "-session-title");
  sessionPanel.setAttribute("aria-describedby", TAG_ID + "-session-copy");
  sessionPanel.setAttribute("aria-hidden", "true");
  var sessionHead = div("session-head");
  sessionHead.appendChild(div("session-led-large"));
  var sessionTitle = div("session-title", "Offline snapshot");
  sessionTitle.id = TAG_ID + "-session-title";
  sessionHead.appendChild(sessionTitle);
  var sessionClose = document.createElement("button");
  sessionClose.type = "button";
  sessionClose.className = "session-close";
  sessionClose.setAttribute("aria-label", "Close offline snapshot options");
  sessionClose.title = "Close";
  sessionClose.appendChild(svg(["M4 4l12 12", "M16 4L4 16"], 20));
  sessionHead.appendChild(sessionClose);
  var sessionBody = div("session-body");
  var sessionCopy = document.createElement("p");
  sessionCopy.className = "session-copy";
  sessionCopy.id = TAG_ID + "-session-copy";
  sessionCopy.textContent = "These results may be out of date. Controls no longer update.";
  var sessionActions = div("session-actions");
  var sessionPrimary = document.createElement("a");
  sessionPrimary.className = "session-primary";
  sessionPrimary.href = window.location.href;
  sessionPrimary.target = "_blank";
  sessionPrimary.rel = "noopener";
  sessionPrimary.textContent = "Start in a new tab";
  var sessionRestart = document.createElement("button");
  sessionRestart.type = "button";
  sessionRestart.className = "session-restart";
  sessionRestart.textContent = "Start in this tab";
  sessionActions.appendChild(sessionPrimary);
  sessionActions.appendChild(sessionRestart);
  sessionBody.appendChild(sessionCopy);
  sessionBody.appendChild(sessionActions);
  sessionPanel.appendChild(sessionHead);
  sessionPanel.appendChild(sessionBody);

  var bookmarkPanel = div("bookmark-panel");
  bookmarkPanel.id = TAG_ID + "-bookmark-panel";
  bookmarkPanel.setAttribute("role", "dialog");
  bookmarkPanel.setAttribute("aria-modal", "true");
  bookmarkPanel.setAttribute("aria-labelledby", TAG_ID + "-bookmark-title");
  bookmarkPanel.setAttribute("aria-describedby", TAG_ID + "-bookmark-scope-detail");
  bookmarkPanel.setAttribute("aria-hidden", "true");
  var bookmarkHead = div("bookmark-head");
  var bookmarkMark = div("bookmark-mark");
  bookmarkMark.appendChild(svg([
    "M8 12l4-4",
    "M6.5 13.5l-1 1a3 3 0 01-4.25-4.25l3-3A3 3 0 018.5 7",
    "M13.5 6.5l1-1a3 3 0 014.25 4.25l-3 3A3 3 0 0111.5 13"
  ], 20));
  var bookmarkHeading = div("bookmark-heading");
  var bookmarkTitle = div("bookmark-title", "Link to this view");
  bookmarkTitle.id = TAG_ID + "-bookmark-title";
  var bookmarkSubtitle = div("bookmark-subtitle", "Reopens the app with these values");
  bookmarkHeading.appendChild(bookmarkTitle);
  bookmarkHeading.appendChild(bookmarkSubtitle);
  var bookmarkClose = document.createElement("button");
  bookmarkClose.type = "button";
  bookmarkClose.className = "bookmark-close";
  bookmarkClose.setAttribute("aria-label", "Close link options");
  bookmarkClose.title = "Close";
  bookmarkClose.appendChild(svg(["M4 4l12 12", "M16 4L4 16"], 20));
  bookmarkHead.appendChild(bookmarkMark);
  bookmarkHead.appendChild(bookmarkHeading);
  bookmarkHead.appendChild(bookmarkClose);
  var bookmarkBody = div("bookmark-body");
  var bookmarkSyncWarning = div(
    "bookmark-sync-warning",
    "Latest filter changes are not saved in this page's URL. Use Copy link to preserve them."
  );
  bookmarkSyncWarning.id = TAG_ID + "-bookmark-sync-warning";
  bookmarkSyncWarning.setAttribute("role", "status");
  bookmarkSyncWarning.hidden = true;
  var bookmarkNotice = div("bookmark-notice");
  bookmarkNotice.id = TAG_ID + "-bookmark-notice";
  bookmarkNotice.hidden = true;
  var bookmarkNoticeHead = div("bookmark-notice-head");
  bookmarkNoticeHead.appendChild(svg([
    "M10 3L2.5 16h15L10 3z",
    "M10 8v3",
    "M10 14h.01"
  ], 20));
  var bookmarkNoticeHeading = div("bookmark-notice-heading");
  var bookmarkNoticeTitle = div("bookmark-notice-title", "Opened with changes");
  bookmarkNoticeHeading.appendChild(bookmarkNoticeTitle);
  bookmarkNoticeHeading.appendChild(
    div(
      "bookmark-notice-copy",
      "The app used the closest values it supports now."
    )
  );
  bookmarkNoticeHead.appendChild(bookmarkNoticeHeading);
  bookmarkNotice.appendChild(bookmarkNoticeHead);
  var bookmarkAdjustments = div("bookmark-adjustments");
  bookmarkNotice.appendChild(bookmarkAdjustments);
  var bookmarkScope = div("bookmark-scope");
  var bookmarkScopeCopy = div("bookmark-scope-copy");
  var bookmarkScopeTitle = div("bookmark-scope-title", "");
  var bookmarkScopeDetail = div(
    "bookmark-scope-detail",
    "Choose which values should follow the link."
  );
  bookmarkScopeDetail.id = TAG_ID + "-bookmark-scope-detail";
  bookmarkScopeCopy.appendChild(bookmarkScopeTitle);
  bookmarkScopeCopy.appendChild(bookmarkScopeDetail);
  var bookmarkChange = document.createElement("button");
  bookmarkChange.type = "button";
  bookmarkChange.className = "bookmark-change";
  bookmarkChange.setAttribute("aria-expanded", "false");
  bookmarkChange.setAttribute("aria-controls", TAG_ID + "-bookmark-fields");
  bookmarkChange.textContent = "Change";
  bookmarkScope.appendChild(bookmarkScopeCopy);
  bookmarkScope.appendChild(bookmarkChange);
  var bookmarkFields = div("bookmark-fields");
  bookmarkFields.id = TAG_ID + "-bookmark-fields";
  var bookmarkAccessNote = div("bookmark-access-note");
  bookmarkAccessNote.appendChild(svg([
    "M4 8h12v9H4z",
    "M7 8V6a3 3 0 016 0v2"
  ], 20));
  bookmarkAccessNote.appendChild(
    document.createTextNode("App access rules still apply to anyone opening the link.")
  );
  var bookmarkError = div("bookmark-error");
  bookmarkError.setAttribute("role", "alert");
  var bookmarkURL = document.createElement("textarea");
  bookmarkURL.className = "bookmark-url";
  bookmarkURL.readOnly = true;
  bookmarkURL.setAttribute("aria-label", "View link");
  var bookmarkFeedback = div("bookmark-feedback");
  bookmarkFeedback.hidden = true;
  bookmarkFeedback.appendChild(bookmarkError);
  bookmarkFeedback.appendChild(bookmarkURL);
  var bookmarkActions = div("bookmark-actions");
  var bookmarkPrimary = document.createElement("button");
  bookmarkPrimary.type = "button";
  bookmarkPrimary.className = "bookmark-primary";
  bookmarkPrimary.setAttribute("aria-describedby", TAG_ID + "-bookmark-scope-detail");
  setBookmarkPrimary("Copy link", "copy");
  bookmarkActions.appendChild(bookmarkFeedback);
  bookmarkActions.appendChild(bookmarkPrimary);
  bookmarkBody.appendChild(bookmarkSyncWarning);
  bookmarkBody.appendChild(bookmarkNotice);
  bookmarkBody.appendChild(bookmarkScope);
  bookmarkBody.appendChild(bookmarkFields);
  bookmarkBody.appendChild(bookmarkAccessNote);
  bookmarkPanel.appendChild(bookmarkHead);
  bookmarkPanel.appendChild(bookmarkBody);
  // Keep the decisive action outside the scrolling content. Apps may expose
  // dozens of bookmarkable inputs, but visitors should never have to hunt for
  // the control that completes the task.
  bookmarkPanel.appendChild(bookmarkActions);
  // This status sits outside the panel's aria-busy subtree, so assistive
  // technology announces a switch immediately rather than waiting for the
  // destination page to finish loading.
  var announcer = div("announcer");
  announcer.setAttribute("role", "status");
  announcer.setAttribute("aria-live", "polite");
  announcer.setAttribute("aria-atomic", "true");
  root.appendChild(scrim);
  root.appendChild(panel);
  root.appendChild(sessionPanel);
  root.appendChild(bookmarkPanel);
  root.appendChild(chatPanel);
  root.appendChild(announcer);
  root.appendChild(positionMenu);
  root.appendChild(snapGuides);
  root.appendChild(bar);
  root.appendChild(restoreBtn);
  root.appendChild(miniHint);
  shadow.appendChild(root);
  document.body.appendChild(host);

  /* ---------------------------------------------------------------------
   * State + rendering.
   * ------------------------------------------------------------------- */

  var open = false;
  var placing = false;
  var loaded = false;
  var loading = false;
  var payload = null;
  var lastFocus = null;
  var compactTimer = null;
  var navigating = false;
  var snapshotActive = false;
  var versionReady = false;
  var activeGeneration = "";
  var hiddenSince = document.hidden ? Date.now() : null;
  var automaticSwitch = false;
  var autoSwitchTimer = null;
  var autoAttemptGeneration = "";
  var bookmarkSyncStatus = null;
  var bookmarkSavedURL = "";
  var bookmarkRecoveryStatus = null;
  var pageActive = true;
  var automaticallyUpdated = false;
  var versionSwitching = false;
  var versionTimer = null;
  var versionPollFailures = 0;
  var versionRequestSerial = 0;
  var versionRequestInFlight = false;
  var versionAbort = null;
  var versionRequestDeadline = null;
  var versionSwitchSerial = 0;
  var versionSwitchAbort = null;
  var versionSwitchDeadline = null;
  var sessionOpen = false;
  var bookmarkOpen = false;
  var bookmarkCapabilities = null;
  var bookmarkEditing = false;
  var bookmarkSelection = Object.create(null);
  var bookmarkPending = null;
  var bookmarkPendingLabels = null;
  var bookmarkRejected = null;
  var bookmarkTimer = null;
  var bookmarkSyncError = false;
  var chatReady = false;
  var chatOpen = false;
  var chatBusy = false;
  var chatBody = null;
  var chatInertSiblings = [];

  function setChatModal(active) {
    if (active) {
      chatInertSiblings = [];
      for (var child = document.body.firstElementChild; child; child = child.nextElementSibling) {
        if (child === host || child.tagName === "SCRIPT") continue;
        chatInertSiblings.push({ element: child, inert: child.inert });
        child.inert = true;
      }
    } else {
      for (var i = 0; i < chatInertSiblings.length; i++) {
        chatInertSiblings[i].element.inert = chatInertSiblings[i].inert;
      }
      chatInertSiblings = [];
    }
  }

  function announceChatHost() {
    if (typeof window.CustomEvent !== "function") return;
    updateChatSizing();
    window.dispatchEvent(new window.CustomEvent(CHAT_HOST_EVENT, {
      detail: {
        version: CHAT_PROTOCOL_VERSION,
        available: chatReady && !snapshotActive && !root.classList.contains("dismissed"),
        suspended: snapshotActive,
        native: chatReady && !!chatBody
      }
    }));
  }

  function mobileViewport() {
    try {
      return typeof window.matchMedia === "function" && window.matchMedia("(max-width: 520px)").matches;
    } catch (_) {
      return false;
    }
  }

  function revealBar(schedule) {
    if (compactTimer !== null) {
      window.clearTimeout(compactTimer);
      compactTimer = null;
    }
    root.classList.remove("compact");
    if (
      !schedule ||
      !mobileViewport() ||
      snapshotActive ||
      root.classList.contains("dismissed")
    ) {
      return;
    }
    compactTimer = window.setTimeout(
      guard(function () {
        compactTimer = null;
        if (
          mobileViewport() &&
          !open &&
          !sessionOpen &&
          !snapshotActive &&
          !placing &&
          !drag &&
          !root.classList.contains("dismissed") &&
          !(shadow.activeElement && bar.contains(shadow.activeElement))
        ) {
          root.classList.add("compact");
        }
      }),
      8000
    );
  }

  function clear(node) {
    while (node.firstChild) {
      node.removeChild(node.firstChild);
    }
  }

  function validBookmarkCapabilities(detail) {
    if (
      !detail ||
      detail.version !== BOOKMARK_PROTOCOL_VERSION ||
      detail.store !== "url" ||
      !Array.isArray(detail.fields) ||
      detail.fields.length > 50
    ) {
      return null;
    }
    var fields = [];
    var seen = Object.create(null);
    for (var i = 0; i < detail.fields.length; i++) {
      var raw = detail.fields[i];
      if (!raw || typeof raw.id !== "string" || !raw.id || raw.id.length > 256 || seen[raw.id]) {
        return null;
      }
      var field = {
        id: raw.id,
        label: String(raw.label || raw.id).slice(0, 120),
        value: String(raw.value === undefined ? "Not set" : raw.value).slice(0, 240),
        requires: Array.isArray(raw.requires) ? raw.requires.slice(0, 50) : []
      };
      seen[field.id] = field;
      fields.push(field);
    }
    if (fields.some(function (field) {
      return field.requires.some(function (id) {
        return typeof id !== "string" || !seen[id] || seen[id].requires.length > 0;
      });
    })) {
      return null;
    }
    var adjustments = [];
    var rawAdjustments = Array.isArray(detail.adjustments) ? detail.adjustments : [];
    var kinds = {
      migrated: true,
      fallback: true,
      renamed: true,
      removed: true,
      unknown: true,
      unknown_summary: true
    };
    for (var ai = 0; ai < rawAdjustments.length && adjustments.length < 20; ai++) {
      var rawAdjustment = rawAdjustments[ai];
      if (
        !rawAdjustment ||
        !kinds[rawAdjustment.kind] ||
        typeof rawAdjustment.label !== "string" ||
        !rawAdjustment.label
      ) {
        continue;
      }
      adjustments.push({
        kind: rawAdjustment.kind,
        label: rawAdjustment.label.slice(0, 120),
        previous: String(rawAdjustment.previous || "").slice(0, 240),
        current: String(rawAdjustment.current || "").slice(0, 240),
        sourceLabel: String(rawAdjustment.sourceLabel || "").slice(0, 120)
      });
    }
    return {
      version: BOOKMARK_PROTOCOL_VERSION,
      fields: fields,
      adjustments: adjustments,
      pendingSync: detail.pendingSync === true && detail.syncReady === true,
      // Only a settled view leaves a field out because the field is gone; the
      // adapter also leaves out one whose place in the view is still settling.
      settled: detail.syncReady === true,
      session: typeof detail.session === "string" ? detail.session : "",
      syncRevision: detail.syncRevision
    };
  }

  function selectedBookmarkIDs() {
    var selected = [];
    if (!bookmarkCapabilities) {
      return selected;
    }
    for (var i = 0; i < bookmarkCapabilities.fields.length; i++) {
      var field = bookmarkCapabilities.fields[i];
      if (bookmarkFieldSelected(field)) {
        selected.push(field.id);
      }
    }
    return selected;
  }

  function bookmarkFieldSelected(field) {
    return bookmarkSelection[field.id] !== false && field.requires.every(function (id) {
      return bookmarkSelection[id] !== false;
    });
  }

  function setBookmarkPrimary(label, state) {
    clear(bookmarkPrimary);
    var icon = state === "copied"
      ? svg(["M3.5 8.5l3 3 6-7"], 16)
      : svg(["M6 5h7v8H6z", "M3 10V3h7"], 16);
    icon.setAttribute(
      "class",
      "bookmark-primary-icon " +
        (state === "copied" ? "bookmark-primary-check-icon" : "bookmark-primary-copy-icon")
    );
    bookmarkPrimary.appendChild(icon);
    var labelNode = document.createElement("span");
    labelNode.textContent = label;
    bookmarkPrimary.appendChild(labelNode);
  }

  function renderBookmarkChrome() {
    var adjustments = bookmarkCapabilities ? bookmarkCapabilities.adjustments.length : 0;
    var descriptionIDs = [];
    if (bookmarkSyncError) descriptionIDs.push(TAG_ID + "-bookmark-sync-warning");
    if (adjustments > 0) descriptionIDs.push(TAG_ID + "-bookmark-notice");
    descriptionIDs.push(TAG_ID + "-bookmark-scope-detail");
    bookmarkPanel.setAttribute("aria-describedby", descriptionIDs.join(" "));
    if (bookmarkSyncError) {
      bookmarkBtn.setAttribute(
        "aria-label",
        "Link to this view, latest filters are not saved in the URL"
      );
      bookmarkBtn.title = "Latest filters are not saved in the URL";
      return;
    }
    bookmarkBtn.setAttribute(
      "aria-label",
      adjustments > 0
        ? "Link to this view, opened with " + adjustments +
          (adjustments === 1 ? " change" : " changes")
        : "Link to this view"
    );
    bookmarkBtn.title = adjustments > 0
      ? "Opened with " + adjustments + (adjustments === 1 ? " change" : " changes")
      : "Link to this view";
  }

  function setBookmarkError(message, url) {
    bookmarkError.textContent = message || "";
    bookmarkError.classList.toggle("visible", !!message);
    bookmarkURL.value = url || "";
    bookmarkURL.classList.toggle("visible", !!url);
    bookmarkFeedback.hidden = !message && !url;
    if (url) {
      bookmarkURL.focus();
      bookmarkURL.select();
    }
  }

  // A rejection that names fields stays visible across the capabilities refresh
  // the adapter publishes right after it, and its wording follows that refresh:
  // a field a settled view no longer offers is said to be gone, whatever the
  // reason the adapter gave when it rejected the request.
  function bookmarkRejectionMessage() {
    var current = Object.create(null);
    var settled = !!bookmarkCapabilities && bookmarkCapabilities.settled;
    if (bookmarkCapabilities) {
      bookmarkCapabilities.fields.forEach(function (field) { current[field.id] = field.label; });
    }
    function sentence(fields, singular, plural) {
      if (!fields.length) return "";
      var names = fields.map(function (field) { return current[field.id] || field.label; });
      var list = names.length > 1
        ? names.slice(0, -1).join(", ") + " and " + names[names.length - 1]
        : names[0];
      return list + " " + (names.length > 1 ? plural : singular) + " ";
    }
    function isGone(field) { return settled && !(field.id in current); }
    var gone = bookmarkRejected.fields.filter(isGone);
    var remaining = bookmarkRejected.fields.filter(function (field) { return !isGone(field); });
    if (!bookmarkRejected.fields.length) {
      // Past tense: the notice outlives the loading it describes.
      return "This view was still loading. Copy the link again.";
    }
    var text = sentence(gone, "is no longer part of this view.", "are no longer part of this view.") + (
      bookmarkRejected.loading
        ? sentence(remaining, "was still loading.", "were still loading.")
        : sentence(remaining, "changed while the link was being created.", "changed while the link was being created.")
    );
    return text + (gone.length || !bookmarkRejected.loading
      ? "Check the values and copy again."
      : "Copy the link again in a moment.");
  }

  // Only the field IDs the visitor saw when copying can be named. A loading
  // rejection is still worth its own wording when none of them can.
  function rejectedBookmarkFields(detail, labels) {
    if (detail.code !== "invalid_selection" || !Array.isArray(detail.fields) || !labels) return null;
    var rejected = [];
    detail.fields.slice(0, 50).forEach(function (id) {
      if (typeof id === "string" && labels[id] && !rejected.some(function (f) { return f.id === id; })) {
        rejected.push({ id: id, label: labels[id].label, order: labels[id].order });
      }
    });
    rejected.sort(function (a, b) { return a.order - b.order; });
    var loading = detail.reason === "loading";
    return rejected.length || loading ? { fields: rejected, loading: loading } : null;
  }

  function renderBookmarkFields() {
    var focusedID = shadow.activeElement && shadow.activeElement.getAttribute("data-bookmark-id");
    var focusTarget = null;
    clear(bookmarkFields);
    if (!bookmarkCapabilities) {
      return;
    }
    var fields = bookmarkCapabilities.fields;
    var byID = Object.create(null);
    fields.forEach(function (field) { byID[field.id] = field; });
    for (var i = 0; i < fields.length; i++) {
      var field = fields[i];
      var row = document.createElement(bookmarkEditing ? "label" : "div");
      row.className = "bookmark-field";
      if (bookmarkEditing) {
        var checkbox = document.createElement("input");
        checkbox.type = "checkbox";
        checkbox.className = "bookmark-check";
        checkbox.checked = bookmarkFieldSelected(field);
        checkbox.setAttribute("data-bookmark-id", field.id);
        if (field.id === focusedID) focusTarget = checkbox;
        checkbox.addEventListener("change", guard(function (ev) {
          var id = ev.currentTarget.getAttribute("data-bookmark-id");
          var checked = ev.currentTarget.checked;
          bookmarkSelection[id] = checked;
          if (checked) {
            byID[id].requires.forEach(function (required) { bookmarkSelection[required] = true; });
          } else {
            fields.forEach(function (candidate) {
              if (candidate.requires.indexOf(id) !== -1) bookmarkSelection[candidate.id] = false;
            });
          }
          bookmarkFields.querySelectorAll("input").forEach(function (check) {
            check.checked = bookmarkFieldSelected(byID[check.getAttribute("data-bookmark-id")]);
          });
          renderBookmarkSummary();
        }));
        row.appendChild(checkbox);
      }
      var copy = div("bookmark-field-copy");
      copy.appendChild(div("bookmark-field-label", field.label));
      var value = div("bookmark-field-value", field.value);
      value.title = field.value;
      copy.appendChild(value);
      if (bookmarkEditing && field.requires.length) {
        var names = field.requires.map(function (id) { return byID[id].label; });
        copy.appendChild(div("bookmark-field-label bookmark-field-dependency", "Requires " + names.join(", ")));
      }
      row.appendChild(copy);
      bookmarkFields.appendChild(row);
    }
    if (focusedID) (focusTarget || (bookmarkChange.disabled ? bookmarkClose : bookmarkChange)).focus();
  }

  function renderBookmarkAdjustments() {
    clear(bookmarkAdjustments);
    var adjustments = bookmarkCapabilities ? bookmarkCapabilities.adjustments : [];
    bookmarkNotice.hidden = !adjustments.length;
    bookmarkNoticeTitle.textContent = adjustments.length === 1
      ? "Opened with 1 change"
      : "Opened with " + adjustments.length + " changes";
    for (var i = 0; i < adjustments.length; i++) {
      var adjustment = adjustments[i];
      var row = div("bookmark-adjustment");
      if (adjustment.kind === "unknown") {
        row.classList.add("is-unknown");
      }
      var copy = div("bookmark-adjustment-copy");
      var label = adjustment.label;
      if (adjustment.sourceLabel && adjustment.sourceLabel !== adjustment.label) {
        label = adjustment.sourceLabel + " is now " + adjustment.label;
      }
      var adjustmentLabel = div("bookmark-adjustment-label", label);
      adjustmentLabel.title = label;
      copy.appendChild(adjustmentLabel);
      var value = "";
      if (adjustment.kind === "unknown") {
        value = "Saved: " + (adjustment.previous || "Not set") +
          "\nOpened: " + (adjustment.current || "Ignored");
      } else if (adjustment.kind === "unknown_summary") {
        value = "Opened: " + (adjustment.current || "Ignored for safety");
      } else if (adjustment.kind === "removed") {
        value = "Saved: " + (adjustment.previous || "Not set") + "\nOpened: No longer used";
      } else if (adjustment.previous || adjustment.current) {
        value = "Saved: " + (adjustment.previous || "Not set") +
          "\nOpened: " + (adjustment.current || "Not set");
      } else {
        value = "No saved or current value";
      }
      var adjustmentValue = div("bookmark-adjustment-value", value);
      adjustmentValue.title = value;
      copy.appendChild(adjustmentValue);
      var kind = {
        migrated: "Updated",
        fallback: "No longer available",
        renamed: "Renamed",
        removed: "Removed",
        unknown: "Not recognized",
        unknown_summary: "Ignored"
      }[adjustment.kind];
      row.appendChild(copy);
      row.appendChild(div("bookmark-adjustment-kind", kind));
      bookmarkAdjustments.appendChild(row);
    }
  }

  function renderBookmarkSummary() {
    if (!bookmarkCapabilities) {
      return;
    }
    var selected = selectedBookmarkIDs().length;
    var total = bookmarkCapabilities.fields.length;
    var adjusted = bookmarkCapabilities.adjustments.length > 0;
    var complete = selected === total;
    bookmarkScopeTitle.textContent = total === 0
      ? "No values available"
      : complete
        ? total === 1 ? "1 value included" : "All " + total + " values included"
        : selected + " of " + total + " values included";
    bookmarkScopeDetail.textContent = total === 0
      ? "Choose a view in the app to create a link."
      : selected === 0
        ? "Select at least one value to copy a link."
        : bookmarkEditing
          ? "Unchecked values will use the app's defaults."
          : "Choose which values should follow the link.";
    bookmarkChange.textContent = bookmarkEditing ? "Done" : "Change";
    bookmarkChange.setAttribute("aria-expanded", bookmarkEditing ? "true" : "false");
    var primaryLabel = bookmarkPending
      ? "Creating link…"
      : adjusted && complete && !bookmarkEditing
        ? "Copy link to current view"
        : "Copy link";
    setBookmarkPrimary(primaryLabel, "copy");
    bookmarkPrimary.disabled = !!bookmarkPending || selected === 0;
    bookmarkPrimary.setAttribute("aria-busy", bookmarkPending ? "true" : "false");
    bookmarkChange.disabled = !!bookmarkPending;
    bookmarkScopeTitle.setAttribute("aria-live", bookmarkEditing ? "polite" : "off");
  }

  function renderBookmark() {
    setBookmarkError(bookmarkRejected ? bookmarkRejectionMessage() : "", "");
    renderBookmarkAdjustments();
    renderBookmarkFields();
    renderBookmarkSummary();
  }

  function finishBookmarkRequest() {
    bookmarkPending = null;
    bookmarkPendingLabels = null;
    if (bookmarkTimer !== null) {
      window.clearTimeout(bookmarkTimer);
      bookmarkTimer = null;
    }
    renderBookmarkSummary();
  }

  function copyBookmarkURL(url) {
    if (navigator.clipboard && typeof navigator.clipboard.writeText === "function") {
      return navigator.clipboard.writeText(url);
    }
    return new Promise(function (resolve, reject) {
      var temporary = document.createElement("textarea");
      temporary.value = url;
      temporary.setAttribute("readonly", "readonly");
      temporary.style.position = "fixed";
      temporary.style.opacity = "0";
      document.body.appendChild(temporary);
      temporary.select();
      var copied = false;
      try {
        copied = document.execCommand("copy");
      } catch (_) {
        copied = false;
      }
      document.body.removeChild(temporary);
      if (copied) resolve();
      else reject(new Error("copy blocked"));
    });
  }

  function requestBookmark() {
    var include = selectedBookmarkIDs();
    if (!include.length || bookmarkPending || typeof window.CustomEvent !== "function") {
      return;
    }
    bookmarkRejected = null;
    setBookmarkError("", "");
    // Labels as the visitor saw them, so a rejected field that the reply's
    // capabilities refresh removes can still be named.
    bookmarkPendingLabels = Object.create(null);
    bookmarkCapabilities.fields.forEach(function (field, index) {
      bookmarkPendingLabels[field.id] = { label: field.label, order: index };
    });
    var requestId = "bookmark-" + Date.now() + "-" + Math.random().toString(36).slice(2, 10);
    bookmarkPending = requestId;
    renderBookmarkSummary();
    announcer.textContent = "Creating view link";
    bookmarkTimer = window.setTimeout(guard(function () {
      if (bookmarkPending !== requestId) return;
      finishBookmarkRequest();
      setBookmarkError("The app took too long to create this link. Check the connection and try again.", "");
    }), BOOKMARK_TIMEOUT_MS);
    window.dispatchEvent(new window.CustomEvent(BOOKMARK_CREATE_EVENT, {
      detail: { version: BOOKMARK_PROTOCOL_VERSION, requestId: requestId, include: include }
    }));
  }

  function renderNote(text, withRetry) {
    clear(list);
    var note = div("note", text);
    if (withRetry) {
      var btn = document.createElement("button");
      btn.type = "button";
      btn.className = "retry";
      btn.textContent = "Try again";
      btn.addEventListener("click", guard(function () {
        loaded = false;
        load();
      }));
      note.appendChild(btn);
    }
    list.appendChild(note);
  }


  // Store only slugs. A shortcut must resolve to an openable app in the
  // current response, even when the previous response listed more apps.
  var favorites = [];
  var memoryOnly = false;
  var recent = [];
  var view = "all";
  var previousLink;

  function shortcutStore(kind, values) {
    if (kind === "favorites" && memoryOnly) return favorites;
    var key = TAG_ID + ":" + kind + ":" + (payload.username || "");
    try {
      var store = kind === "favorites" && payload.username ? window.localStorage : window.sessionStorage;
      if (values) {
        store.setItem(key, JSON.stringify(values));
        return values;
      }
      var saved = JSON.parse(store.getItem(key));
      return Array.isArray(saved) ? Array.from(new Set(saved.filter(function (slug) {
        return typeof slug === "string";
      }))) : [];
    } catch (_) {
      // Retain changes in this document when the browser denies storage.
      if (kind === "favorites" && values) memoryOnly = true;
      return kind === "favorites" ? favorites : recent;
    }
  }

  function loadShortcuts() {
    favorites = shortcutStore("favorites");
    var available = new Map();
    payload.apps.forEach(function (app) {
      if (app && app.slug && app.openable !== false) available.set(app.slug, app);
    });
    recent = shortcutStore("recent").filter(function (slug) {
      return slug !== currentSlug && available.has(slug);
    }).slice(0, 5);
    if (available.has(currentSlug)) shortcutStore("recent", [currentSlug].concat(recent));

    if (previousLink) previousLink.remove();
    previousLink = null;
    if (recent.length) {
      var app = available.get(recent[0]);
      previousLink = appLink(app);
      previousLink.className = "previous";
      previousLink.title = "Return to " + (app.name || app.slug);
      previousLink.setAttribute("aria-label", previousLink.title);
      previousLink.appendChild(svg(["M8 4L3 9l5 5", "M3 9h9a5 5 0 0 1 5 5v2"], 20));
      previousLink.appendChild(document.createTextNode("Previous"));
      head.insertBefore(previousLink, headClose);
    }
    views.hidden = !available.size;
  }

  function rowFor(app) {
    var link = itemFor(app);
    if (app.openable === false) return link;
    var row = div("app-row");
    var star = document.createElement("button");
    star.type = "button";
    star.className = "favorite";
    star.appendChild(svg(["M10 1.5l2.6 5.3 5.9.9-4.3 4.1 1 5.9-5.2-2.8-5.2 2.8 1-5.9L1.5 7.7l5.9-.9z"], 20));
    var name = app.name || app.slug;
    star.setAttribute("aria-label", "Favorite " + name);
    function refreshStar() {
      var saved = favorites.indexOf(app.slug) !== -1;
      star.setAttribute("aria-pressed", String(saved));
      star.title = saved ? "Remove " + name + " from favorites" : "Add " + name + " to favorites";
    }
    refreshStar();
    star.addEventListener("click", guard(function () {
      if (navigating) return;
      var add = star.getAttribute("aria-pressed") !== "true";
      favorites = shortcutStore("favorites").filter(function (slug) { return slug !== app.slug; });
      if (add) favorites.push(app.slug);
      shortcutStore("favorites", favorites);
      if (view === "favorites") {
        var next = row.nextElementSibling;
        row.remove();
        if (!list.querySelector(".favorite")) renderList();
        var target = next && next.querySelector(".favorite");
        (target || views.querySelector("[data-view=favorites]")).focus();
      } else {
        refreshStar();
      }
    }));
    row.appendChild(link);
    row.appendChild(star);
    return row;
  }

  // Direct matches retain project order. Abbreviations are a second tier,
  // with each word matched within a single field to avoid accidental joins.
  function matchRank(app, terms) {
    var fields = [app.name, app.slug, app.project_name, app.project_slug].filter(Boolean).map(function (field) {
      return String(field).toLowerCase();
    });
    var rank = 0;
    for (var i = 0; i < terms.length; i++) {
      var term = terms[i];
      if (fields.some(function (field) { return field.indexOf(term) !== -1; })) continue;
      if (term.length < 3 || !fields.some(function (field) {
        var at = -1;
        for (var j = 0; j < term.length; j++) {
          at = field.indexOf(term[j], at + 1);
          if (at === -1) return false;
        }
        return true;
      })) return -1;
      rank = 1;
    }
    return rank;
  }

  // A clipped list must say it is clipped. Rendering the first page of a large
  // fleet with nothing to mark the edge tells the visitor their app is gone,
  // and "no apps match that filter" is the same claim in a worse place: the
  // filter only ever sees the apps that arrived.
  function appendTruncationNote(needle) {
    if (!payload || !payload.truncated) {
      return;
    }
    var n = (payload.apps || []).length;
    list.appendChild(
      div(
        "more",
        needle
          ? "Only the first " + n + " apps are searchable here. The dashboard lists them all."
          : "Showing the first " + n + " apps. The dashboard lists them all."
      )
    );
  }


  function renderList() {
    clear(list);
    if (!payload) return;
    var needle = filter.value.trim().toLowerCase();
    var terms = needle.split(/\s+/);
    var visible = [];
    var fuzzy = [];
    list.scrollTop = 0;
    payload.apps.forEach(function (app) {
      if (!app || !app.slug) return;
      if (view !== "all" && (app.openable === false ||
          (view === "favorites" ? favorites : recent).indexOf(app.slug) < 0)) return;
      var rank = needle ? matchRank(app, terms) : 0;
      if (rank === 0) visible.push(app);
      if (rank === 1) fuzzy.push(app);
    });
    if (!visible.length && !fuzzy.length) {
      var message = "No apps are available to you yet.";
      if (view === "favorites") message = "Star an app in All to keep it here.";
      if (view === "recent") message = "Apps you switch from in this tab will appear here.";
      renderNote(needle ? "No apps match that filter." : message, false);
      appendTruncationNote(needle);
      return;
    }
    if (view !== "all") {
      var order = view === "recent" ? function (a, b) {
        return recent.indexOf(a.slug) - recent.indexOf(b.slug);
      } : byDisplayName;
      visible.sort(order).concat(fuzzy.sort(order)).forEach(function (app) {
        list.appendChild(rowFor(app));
      });
    } else {
      appendGroups(visible);
      appendGroups(fuzzy);
    }
    appendTruncationNote(needle);
  }

  function appendGroups(visible) {
    var groups = prioritizeCurrentContext(groupApps(visible), payload.apps);
    for (var g = 0; g < groups.length; g++) {
      var group = groups[g];
      // A single ungrouped bucket needs no heading; once projects exist, the
      // loose bucket is named so its place in the tree is unambiguous. Same
      // rule the dashboard sidebar applies.
      if (group.project || groups.length > 1) {
        var label = group.project ? group.name : "Other apps";
        var gh = div("grouphead");
        if (group.iconEmoji) {
          var ge = document.createElement("span");
          ge.textContent = group.iconEmoji;
          ge.setAttribute("aria-hidden", "true");
          gh.appendChild(ge);
        }
        gh.appendChild(document.createTextNode(label));
        list.appendChild(gh);
      }
      for (var a = 0; a < group.apps.length; a++) {
        list.appendChild(rowFor(group.apps[a]));
      }
    }
  }

  function appLink(app) {
    var link = document.createElement("a");
    link.href = appURL("/app/" + encodeURIComponent(app.slug) + "/");
    if (app.slug !== currentSlug) {
      link.addEventListener("click", guard(function (ev) {
        if (!sameTabNavigation(ev, link)) return;
        if (navigating) {
          ev.preventDefault();
          return;
        }
        beginNavigation(link, String(app.name || app.slug));
      }));
    }
    return link;
  }

  function itemFor(app) {
    var here = app.slug === currentSlug;
    var openable = app.openable !== false;

    // An app that cannot be opened is not a link. A row that reads Unavailable
    // and still navigates makes a promise the switcher cannot keep, and the
    // visitor pays for it twice: they land on an error page, and they lose the
    // working app they were in to get there. The dashboard's launchpad has
    // always dropped the anchor for these (views/launchpad.js), so a row that
    // is dead in one place is dead in both.
    var link = openable ? appLink(app) : document.createElement("div");
    link.className =
      "item" + (here ? " current" : "") + (openable ? "" : " down");
    link.setAttribute("data-slug", app.slug);
    if (here) {
      link.setAttribute("aria-current", "page");
    }

    var name = String(app.name || app.slug);
    link.appendChild(iconFor(app));
    var label = div("label", name);
    label.title = name;
    if (view !== "all" && app.project_name) label.appendChild(div("project-name", app.project_name));
    link.appendChild(label);

    if (here) {
      // One interactive stop, so the status belongs in the accessible name
      // rather than trailing after it as a loose fragment.
      link.appendChild(div("here", "Here"));
      link.setAttribute("aria-label", name + ", current app");
    } else if (!openable) {
      // No aria-label to match: this row is not interactive any more, so a
      // screen reader reads its text in order and Unavailable is already in
      // it. aria-label on an element with no role is honoured inconsistently,
      // and here it would be overriding a name that is already correct.
      link.appendChild(div("flag", "Unavailable"));
    }
    return link;
  }

  // New-tab and modified clicks deliberately do not put this tab into a busy
  // state: its page is staying put. For an ordinary activation, the native
  // anchor navigation remains in charge while the switcher immediately makes
  // the destination and the in-progress transition visible.
  function sameTabNavigation(ev, link) {
    if (
      (ev.button !== undefined && ev.button !== 0) ||
      ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey
    ) {
      return false;
    }
    var explicitTarget = link.getAttribute("target");
    var base = document.querySelector("base[target]");
    var target = explicitTarget || (base && base.getAttribute("target")) || "";
    return !target || target === "_self" || target === "_top" || target === "_parent";
  }

  function beginNavigation(link, name) {
    navigating = true;
    root.classList.add("navigating");
    panel.setAttribute("aria-busy", "true");
    title.textContent = "Opening " + name + "\u2026";
    title.title = "Opening " + name;
    announcer.textContent = "Opening " + name;
    countBadge.hidden = true;
    filter.disabled = true;
    headClose.disabled = true;
    homeLink.setAttribute("aria-disabled", "true");
    homeLink.setAttribute("tabindex", "-1");

    var links = list.querySelectorAll("a.item");
    for (var i = 0; i < links.length; i++) {
      links[i].setAttribute("aria-disabled", "true");
      links[i].setAttribute("tabindex", "-1");
    }

    disableShortcuts(true);
    if (link === previousLink) return;
    link.classList.add("opening-item");
    link.setAttribute("aria-label", name + ", opening");
    var state = div("opening-state");
    var spinner = div("opening-spinner");
    spinner.setAttribute("aria-hidden", "true");
    state.appendChild(spinner);
    state.appendChild(document.createTextNode("Opening"));
    link.appendChild(state);
  }

  // A page restored from the back-forward cache keeps this exact DOM. Clear
  // the departed-page state so returning to it never leaves a frozen switcher.
  function resetNavigation() {
    if (!navigating) {
      return;
    }
    navigating = false;
    root.classList.remove("navigating");
    panel.removeAttribute("aria-busy");
    title.textContent = "Switch app";
    title.removeAttribute("title");
    announcer.textContent = "";
    countBadge.hidden = false;
    filter.disabled = false;
    headClose.disabled = false;
    disableShortcuts(false);
    homeLink.removeAttribute("aria-disabled");
    homeLink.removeAttribute("tabindex");

    var links = list.querySelectorAll("a.item");
    for (var i = 0; i < links.length; i++) {
      links[i].removeAttribute("aria-disabled");
      links[i].removeAttribute("tabindex");
      if (links[i].classList.contains("opening-item")) {
        links[i].classList.remove("opening-item");
        links[i].removeAttribute("aria-label");
      }
    }
    var state = list.querySelector(".opening-state");
    if (state && state.parentNode) {
      state.parentNode.removeChild(state);
    }
  }

  function render() {
    if (!payload) {
      return;
    }
    var total = (payload.apps || []).length;
    countBadge.textContent = String(total) + (payload.truncated ? "+" : "");
    filterWrap.hidden = total <= FILTER_THRESHOLD;
    loadShortcuts();
    who.textContent = payload.username ? "Signed in as " + payload.username : "";
    renderList();
    // The list has arrived. If focus is still parked on the panel waiting for
    // something worth landing on, hand it over now. The open check is what
    // stops a slow load from yanking focus back into a panel the visitor gave
    // up on and closed.
    if (open && pendingFocus) {
      pendingFocus = !placeFocus();
    }
  }

  var load = guard(function () {
    if (loaded || loading) {
      return;
    }
    loading = true;
    renderNote("Loading apps…", false);
    window
      .fetch(navURL, { cache: "no-store", credentials: "same-origin" })
      .then(function (res) {
        if (!res.ok) {
          throw new Error("nav " + res.status);
        }
        return res.json();
      })
      .then(
        guard(function (body) {
          loading = false;
          loaded = true;
          payload = body && typeof body === "object" ? body : { apps: [] };
          if (!payload.apps || typeof payload.apps.length !== "number") {
            payload.apps = [];
          }
          render();
        })
      )
      .catch(
        guard(function () {
          loading = false;
          loaded = false;
          renderNote("Could not load the app list.", true);
        })
      );
  });

  function focusable() {
    var out = [];
    var candidates = panel.querySelectorAll("a[href], button, input");
    for (var i = 0; i < candidates.length; i++) {
      var node = candidates[i];
      if (!node.hasAttribute("disabled") && node.offsetParent !== null) {
        out.push(node);
      }
    }
    return out;
  }

  // Where focus goes when the panel opens. The list is not there yet on a first
  // open - the fetch is still in flight - so this runs twice: the panel itself
  // holds focus while the list loads, and the first real control takes over as
  // soon as one exists. Leaving focus on the bar button instead would strand a
  // keyboard visitor on a control the open panel has just hidden.
  //
  // The order below is deliberate and is not DOM order. A ready version is the
  // panel's time-sensitive action, the filter is what a visitor with a long
  // list opened it to use, and the first app is what a visitor with a short one
  // opened it to pick. The close button and dashboard link are focusable too,
  // but landing on either turns the visitor's first Enter into "leave" - the
  // opposite of what opening the panel asked for.
  var pendingFocus = false;

  function updatePositionControls() {
    for (var i = 0; i < positionButtons.length; i++) {
      positionButtons[i].setAttribute(
        "aria-checked",
        positionButtons[i].getAttribute("data-position") === position ? "true" : "false"
      );
      positionButtons[i].setAttribute(
        "tabindex",
        positionButtons[i].getAttribute("data-position") === position ? "0" : "-1"
      );
    }
  }

  function setPosition(next, persist) {
    if (POSITIONS.indexOf(next) === -1) {
      return;
    }
    position = next;
    root.setAttribute("data-position", position);
    updatePositionControls();
    if (persist !== false) {
      rememberPosition(position);
    }
  }

  function updateSwitcherStatus() {
    var label = currentLabel.textContent || currentSlug || "unknown";
    currentAction.textContent = snapshotActive
      ? "Offline snapshot"
      : versionReady
        ? "Update ready"
        : automaticallyUpdated ? "Updated" : "Switch app";
    openBtn.setAttribute(
      "aria-label",
      "Switch apps, current app " + label +
        (versionReady && !snapshotActive ? ", different version ready" : "")
    );
  }

  function keepPanelFocusVisible() {
    var active = shadow.activeElement;
    if (open && active && active !== panel && panel.contains(active)) {
      active.scrollIntoView({ block: "nearest" });
    }
  }

  function setVersionReady(next) {
    var wasReady = versionReady;
    var noticeHadFocus = versionNotice.contains(shadow.activeElement);
    versionReady = !!next;
    root.classList.toggle("version-ready", versionReady);
    versionNotice.hidden = !versionReady || snapshotActive;
    restoreBtn.setAttribute(
      "aria-label",
      versionReady && !snapshotActive
        ? "Show the app switcher; a different app version is ready"
        : "Show the app switcher"
    );
    updateSwitcherStatus();
    if (!versionReady) {
      root.classList.remove("version-error");
      if (noticeHadFocus && open) {
        placeFocus();
      }
    } else if (!wasReady && !snapshotActive) {
      announcer.textContent = "A different app version is ready";
    }
    if (wasReady !== versionReady) {
      revealBar(true);
      keepPanelFocusVisible();
    }
  }

  function savedBookmark(status) {
    return bookmarkCapabilities && bookmarkCapabilities.pendingSync &&
      bookmarkCapabilities.session && status && status.pendingSync === true &&
      status.state === "saved" && status.session === bookmarkCapabilities.session &&
      Number.isInteger(status.syncRevision) &&
      status.syncRevision >= bookmarkCapabilities.syncRevision;
  }

  function restorableView() {
    return autoSwitchEnabled && pageActive && !snapshotActive && !bookmarkOpen &&
      !chatOpen && !chatBusy && !sessionOpen && !bookmarkPending && !versionSwitching;
  }

  function autoSwitchEligible() {
    // An in-flight version switch rechecks this predicate before navigating.
    return autoSwitchEnabled && pageActive && document.hidden && hiddenSince !== null &&
      versionReady && !snapshotActive && !bookmarkOpen && !chatOpen && !chatBusy && !sessionOpen &&
      !bookmarkPending && savedBookmark(bookmarkSyncStatus);
  }

  function considerAutomaticSwitch() {
    if (autoSwitchTimer !== null) { window.clearTimeout(autoSwitchTimer); autoSwitchTimer = null; }
    if (!autoSwitchEligible()) {
      if (automaticSwitch) cancelVersionSwitch();
      return;
    }
    if (versionSwitching || activeGeneration === autoAttemptGeneration) return;
    var remaining = AUTO_SWITCH_GRACE_MS - (Date.now() - hiddenSince);
    if (remaining > 0) {
      autoSwitchTimer = window.setTimeout(guard(function () {
        autoSwitchTimer = null;
        considerAutomaticSwitch();
      }), remaining);
    } else { switchVersion(true); }
  }

  function scheduleVersionCheck(failed) {
    if (versionTimer !== null) {
      window.clearTimeout(versionTimer);
    }
    if (document.hidden && !autoSwitchEnabled) {
      versionTimer = null;
      return;
    }
    versionPollFailures = failed ? Math.min(versionPollFailures + 1, 3) : 0;
    var base = (document.hidden ? 60000 : 15000) * Math.pow(2, versionPollFailures);
    var jitter = Math.floor(Math.random() * 3000);
    versionTimer = window.setTimeout(guard(checkVersion), base + jitter);
  }

  function checkVersion() {
    if (
      !servedGeneration ||
      !versionURL ||
      (document.hidden && !autoSwitchEnabled) ||
      !pageActive ||
      snapshotActive ||
      versionRequestInFlight
    ) {
      return;
    }
    versionRequestInFlight = true;
    var requestSerial = ++versionRequestSerial;
    versionAbort = typeof window.AbortController === "function" ? new window.AbortController() : null;
    var requestOptions = {
      cache: "no-store",
      credentials: "same-origin"
    };
    if (versionAbort) {
      requestOptions.signal = versionAbort.signal;
    }
    versionRequestDeadline = window.setTimeout(guard(function () {
      if (requestSerial !== versionRequestSerial || !versionRequestInFlight) {
        return;
      }
      if (versionAbort) {
        versionAbort.abort();
      }
      versionRequestInFlight = false;
      versionAbort = null;
      versionRequestDeadline = null;
      // Preserve the last trustworthy answer and retry with backoff. A hung
      // endpoint must not permanently turn version discovery off for this tab.
      scheduleVersionCheck(true);
    }), VERSION_POLL_TIMEOUT_MS);
    window.fetch(versionURL, requestOptions).then(
      function (response) {
        if (!response.ok) {
          throw new Error("version endpoint returned " + response.status);
        }
        return response.json();
      }
    ).then(
      function (next) {
        if (requestSerial !== versionRequestSerial || !versionRequestInFlight) {
          return;
        }
        var active = next && typeof next.active_generation === "string"
          ? next.active_generation.trim()
          : "";
        if (!active) {
          throw new Error("version endpoint returned an invalid generation");
        }
        if (versionRequestDeadline !== null) {
          window.clearTimeout(versionRequestDeadline);
          versionRequestDeadline = null;
        }
        versionRequestInFlight = false;
        versionAbort = null;
        activeGeneration = active;
        setVersionReady(active !== servedGeneration);
        considerAutomaticSwitch();
        scheduleVersionCheck(false);
      }
    ).catch(function () {
      if (requestSerial !== versionRequestSerial || !versionRequestInFlight) {
        return;
      }
      if (versionRequestDeadline !== null) {
        window.clearTimeout(versionRequestDeadline);
        versionRequestDeadline = null;
      }
      versionRequestInFlight = false;
      versionAbort = null;
      // A missed poll changes nothing: this page stays attached to the healthy
      // generation it is already using and tries again on the next interval.
      scheduleVersionCheck(true);
    });
  }

  function cancelVersionCheck() {
    versionRequestSerial += 1;
    versionRequestInFlight = false;
    if (versionAbort) {
      versionAbort.abort();
      versionAbort = null;
    }
    if (versionRequestDeadline !== null) {
      window.clearTimeout(versionRequestDeadline);
      versionRequestDeadline = null;
    }
    if (versionTimer !== null) {
      window.clearTimeout(versionTimer);
      versionTimer = null;
    }
  }

  function disableShortcuts(disabled) {
    views.inert = disabled;
    list.inert = disabled;
    if (previousLink) previousLink.hidden = disabled;
  }

  function setVersionSwitchControlsDisabled(disabled) {
    disableShortcuts(disabled);
    root.classList.toggle("version-switching", disabled);
    if (disabled) {
      panel.setAttribute("aria-busy", "true");
      versionNotice.setAttribute("aria-busy", "true");
    } else {
      panel.removeAttribute("aria-busy");
      versionNotice.removeAttribute("aria-busy");
    }
    versionSwitch.disabled = disabled;
    versionLater.disabled = disabled;
    filter.disabled = disabled;
    headClose.disabled = disabled;
    if (disabled) {
      homeLink.setAttribute("aria-disabled", "true");
      homeLink.setAttribute("tabindex", "-1");
    } else {
      homeLink.removeAttribute("aria-disabled");
      homeLink.removeAttribute("tabindex");
    }
    var links = list.querySelectorAll("a.item");
    for (var i = 0; i < links.length; i++) {
      if (disabled) {
        links[i].setAttribute("aria-disabled", "true");
        links[i].setAttribute("tabindex", "-1");
      } else {
        links[i].removeAttribute("aria-disabled");
        links[i].removeAttribute("tabindex");
      }
    }
    versionSwitch.textContent = disabled ? "Switching…" : "Switch and reload";
  }

  function clearVersionSwitchRequest() {
    if (versionSwitchDeadline !== null) {
      window.clearTimeout(versionSwitchDeadline);
      versionSwitchDeadline = null;
    }
    versionSwitchAbort = null;
  }

  function failVersionSwitch(requestSerial) {
    if (requestSerial !== versionSwitchSerial || !versionSwitching) {
      return;
    }
    versionSwitching = false;
    var wasAutomatic = automaticSwitch;
    automaticSwitch = false;
    clearSwitchIntent();
    clearVersionSwitchRequest();
    setVersionSwitchControlsDisabled(false);
    if (!wasAutomatic) root.classList.add("version-error");
    if (!wasAutomatic && !snapshotActive && !versionNotice.hidden) {
      versionSwitch.focus();
    }
    // The POST may have reached the server before a timeout. Reconcile from
    // the authoritative active generation instead of guessing what happened.
    checkVersion();
  }

  function clearSwitchIntent() {
    if (!switchURL) return;
    window.fetch(switchURL, { method: "DELETE", cache: "no-store", credentials: "same-origin",
      headers: { "X-ShinyHub-Version-Switch": "1" } }).catch(function () {});
  }

  function cancelVersionSwitch() {
    if (!versionSwitching) {
      return;
    }
    versionSwitchSerial += 1;
    versionSwitching = false;
    if (automaticSwitch) autoAttemptGeneration = "";
    automaticSwitch = false;
    clearSwitchIntent();
    if (versionSwitchAbort) {
      versionSwitchAbort.abort();
    }
    clearVersionSwitchRequest();
    setVersionSwitchControlsDisabled(false);
    root.classList.remove("version-error");
  }

  function switchVersion(automatic) {
    automatic = automatic === true;
    if (automatic && !autoSwitchEligible()) return;
    if (versionSwitching || !switchURL) {
      return;
    }
    versionSwitching = true;
    automaticSwitch = automatic;
    if (automatic) autoAttemptGeneration = activeGeneration;
    var requestSerial = ++versionSwitchSerial;
    root.classList.remove("version-error");
    setVersionSwitchControlsDisabled(true);
    versionSwitchAbort = typeof window.AbortController === "function"
      ? new window.AbortController()
      : null;
    var requestOptions = {
      method: "POST",
      cache: "no-store",
      credentials: "same-origin",
      headers: { "X-ShinyHub-Version-Switch": "1" }
    };
    if (automatic) requestOptions.headers["X-ShinyHub-Automatic-Switch"] = "1";
    if (versionSwitchAbort) {
      requestOptions.signal = versionSwitchAbort.signal;
    }
    versionSwitchDeadline = window.setTimeout(guard(function () {
      if (requestSerial !== versionSwitchSerial || !versionSwitching) {
        return;
      }
      if (versionSwitchAbort) {
        versionSwitchAbort.abort();
      }
      failVersionSwitch(requestSerial);
    }), VERSION_SWITCH_TIMEOUT_MS);
    window.fetch(switchURL, requestOptions).then(
      function (response) {
        if (requestSerial !== versionSwitchSerial || !versionSwitching) {
          if (response.ok) clearSwitchIntent();
          return;
        }
        if (!response.ok) {
          throw new Error("version switch returned " + response.status);
        }
        if (automatic && !autoSwitchEligible()) { cancelVersionSwitch(); return; }
        if (automatic) {
          try { window.sessionStorage.setItem(AUTO_UPDATE_KEY + currentSlug, JSON.stringify({ from: servedGeneration, to: activeGeneration, at: Date.now() })); } catch (_) {}
        }
        clearVersionSwitchRequest();
        announcer.textContent = "Switching to the ready app version";
        window.location.reload();
      }
    ).catch(
      function () {
        failVersionSwitch(requestSerial);
      }
    );
  }

  function setPlacing(next) {
    placing = !!next;
    // Keep the menu under the pointer as the toolbar previews a new edge.
    positionMenu.setAttribute("data-anchor", position);
    root.setAttribute("data-position", position);
    updatePositionControls();
    revealBar(!placing);
    root.classList.toggle("placing", placing);
    positionMenu.setAttribute("aria-hidden", placing ? "false" : "true");
    moveBtn.setAttribute("aria-expanded", placing ? "true" : "false");
    if (placing && open) {
      setOpen(false);
    }
    if (placing && bookmarkOpen) {
      setBookmarkOpen(false, false);
    }
  }

  function placeFocus() {
    var wanted = [];
    if (versionReady && !snapshotActive && !versionNotice.hidden) {
      // Announce the consequence before a visitor can activate a reload.
      wanted.push(versionNotice);
    }
    if (!filterWrap.hidden && !mobileViewport()) {
      wanted.push(filter);
    }
    wanted.push(list.querySelector("a.item"));
    if (!views.hidden) wanted.push(views.querySelector("[aria-pressed=true]"));

    for (var i = 0; i < wanted.length; i++) {
      if (wanted[i] && wanted[i].offsetParent !== null) {
        wanted[i].focus();
        return true;
      }
    }
    // Loading, empty or failed: nothing here is worth landing on yet, so the
    // panel holds focus itself until something is.
    panel.focus();
    return false;
  }

  var setOpen = guard(function (next) {
    if (open === next) {
      return;
    }
    open = next;
    revealBar(!open);
    if (open && placing) {
      setPlacing(false);
    }
    if (open) {
      setBookmarkOpen(false, false);
      setSessionOpen(false, false);
    }
    root.classList.toggle("open", open);
    panel.setAttribute("aria-hidden", open ? "false" : "true");
    openBtn.setAttribute("aria-expanded", open ? "true" : "false");
    if (open) {
      // Focus inside a shadow root is reported by the root, not by the
      // document: document.activeElement retargets to the host, which here is
      // a plain div that cannot take focus back. Reading the root first is
      // what makes the bar button restorable, and it is the only way to see
      // it at all - a keyboard visitor opens the panel from that button, so
      // the document's answer is the host every single time. Falling through
      // to the document covers the visitor who was in the app when they
      // clicked, whose focus is genuinely outside the root.
      lastFocus = shadow.activeElement || document.activeElement;
      panel.scrollTop = 0;
      if (loaded) render();
      else load();
      pendingFocus = !placeFocus();
    } else if (lastFocus && typeof lastFocus.focus === "function") {
      // Returning focus to the app is not politeness, it is the difference
      // between a keyboard user resuming where they were and being dropped at
      // the top of a document they had already navigated into.
      lastFocus.focus();
      lastFocus = null;
    }
  });

  function setSessionOpen(next, returnFocus) {
    next = !!next && snapshotActive && !root.classList.contains("dismissed");
    if (sessionOpen === next) {
      return;
    }
    sessionOpen = next;
    considerAutomaticSwitch();
    if (sessionOpen) {
      setOpen(false);
      setBookmarkOpen(false, false);
      setPlacing(false);
      revealBar(false);
    }
    root.classList.toggle("session-open", sessionOpen);
    sessionPanel.setAttribute("aria-hidden", sessionOpen ? "false" : "true");
    sessionBtn.setAttribute("aria-expanded", sessionOpen ? "true" : "false");
    if (sessionOpen) {
      sessionPrimary.focus();
    } else {
      revealBar(true);
      if (returnFocus !== false && snapshotActive) {
        sessionBtn.focus();
      }
    }
  }

  function setBookmarkOpen(next, returnFocus) {
    next = !!next && !!bookmarkCapabilities && !snapshotActive && !root.classList.contains("dismissed");
    if (bookmarkOpen === next) {
      return;
    }
    bookmarkOpen = next;
    considerAutomaticSwitch();
    if (bookmarkOpen) {
      setOpen(false);
      setSessionOpen(false, false);
      setPlacing(false);
      bookmarkEditing = false;
      bookmarkSelection = Object.create(null);
      for (var i = 0; i < bookmarkCapabilities.fields.length; i++) {
        bookmarkSelection[bookmarkCapabilities.fields[i].id] = true;
      }
      renderBookmark();
      revealBar(false);
    } else {
      finishBookmarkRequest();
      bookmarkRejected = null;
      setBookmarkError("", "");
    }
    root.classList.toggle("bookmark-open", bookmarkOpen);
    bookmarkPanel.setAttribute("aria-hidden", bookmarkOpen ? "false" : "true");
    bookmarkBtn.setAttribute("aria-expanded", bookmarkOpen ? "true" : "false");
    if (bookmarkOpen) {
      (bookmarkPrimary.disabled ? bookmarkClose : bookmarkPrimary).focus();
    } else {
      revealBar(true);
      if (returnFocus !== false && bookmarkCapabilities && !snapshotActive) {
        (root.classList.contains("bookmark-ready") ? bookmarkBtn : openBtn).focus();
      }
    }
  }

  function setSnapshotActive(next) {
    var noticeHadFocus = versionNotice.contains(shadow.activeElement);
    var wasSnapshotActive = snapshotActive;
    snapshotActive = !!next;
    considerAutomaticSwitch();
    if (snapshotActive) {
      // Snapshot recovery is the higher-priority decision. Do not leave its
      // visible controls behind a version request lock or accept a version
      // response that began while the live session was still authoritative.
      cancelVersionSwitch();
      cancelVersionCheck();
    }
    root.classList.toggle("session-snapshot", snapshotActive);
    versionNotice.hidden = !versionReady || snapshotActive;
    updateSwitcherStatus();
    restoreBtn.setAttribute(
      "aria-label",
      versionReady && !snapshotActive
        ? "Show the app switcher; a different app version is ready"
        : "Show the app switcher"
    );
    if (!snapshotActive) {
      setSessionOpen(false, false);
      if (wasSnapshotActive && versionReady) {
        announcer.textContent = "A different app version is ready";
      }
      if (wasSnapshotActive && servedGeneration && versionURL && !document.hidden) {
        checkVersion();
      }
    } else {
      setBookmarkOpen(false, false);
      if (noticeHadFocus && open) {
        placeFocus();
      }
    }
    revealBar(!snapshotActive);
    announceChatHost();
  }

  function offerSessionOwner(owner) {
    if (typeof window.CustomEvent !== "function") {
      return;
    }
    window.dispatchEvent(
      new window.CustomEvent(SESSION_OWNER_EVENT, { detail: { owner: owner } })
    );
  }

  openBtn.addEventListener("click", guard(function () {
    setSessionOpen(false, false);
    setOpen(!open);
  }));

  versionLater.addEventListener("click", guard(function () {
    setOpen(false);
  }));

  versionSwitch.addEventListener("click", guard(switchVersion));

  sessionBtn.addEventListener("click", guard(function () {
    setSessionOpen(!sessionOpen);
  }));

  bookmarkBtn.addEventListener("click", guard(function () {
    setBookmarkOpen(!bookmarkOpen);
  }));

  function toggleChat() {
    if (!chatReady || snapshotActive || typeof window.CustomEvent !== "function") return;
    setOpen(false);
    setSessionOpen(false, false);
    setBookmarkOpen(false, false);
    setPlacing(false);
    window.dispatchEvent(new window.CustomEvent(CHAT_TOGGLE_EVENT, {
      detail: { version: CHAT_PROTOCOL_VERSION }
    }));
  }
  chatBtn.addEventListener("click", guard(toggleChat));
  chatClose.addEventListener("click", guard(toggleChat));
  chatNew.addEventListener("click", guard(function () {
    if (!chatReady || typeof window.CustomEvent !== "function") return;
    window.dispatchEvent(new window.CustomEvent(CHAT_NEW_EVENT, {
      detail: { version: CHAT_PROTOCOL_VERSION }
    }));
  }));

  bookmarkClose.addEventListener("click", guard(function () {
    setBookmarkOpen(false);
  }));

  bookmarkChange.addEventListener("click", guard(function () {
    bookmarkEditing = !bookmarkEditing;
    renderBookmark();
    if (bookmarkEditing) {
      var firstCheck = bookmarkFields.querySelector("input");
      if (firstCheck) firstCheck.focus();
    } else {
      bookmarkChange.focus();
    }
  }));

  bookmarkPrimary.addEventListener("click", guard(requestBookmark));

  sessionClose.addEventListener("click", guard(function () {
    setSessionOpen(false);
  }));

  sessionRestart.addEventListener("click", guard(function () {
    window.location.reload();
  }));


  var hintTimer;
  // Hover leaves focus in the hosted app. Observe Escape only for the life
  // of the hint and let the app continue handling its own keys.
  function dismissHint(ev) {
    if (ev.key === "Escape") hideHint();
  }

  function hideHint() {
    window.clearTimeout(hintTimer);
    window.removeEventListener("keydown", dismissHint, true);
    miniHint.hidden = true;
  }

  var showHint = guard(function () {
    if (placing || drag || !closeBtn.offsetWidth) return;
    var box = bar.getBoundingClientRect();
    var button = closeBtn.getBoundingClientRect();
    miniHint.hidden = false;
    window.addEventListener("keydown", dismissHint, true);
    var w = miniHint.offsetWidth;
    var h = miniHint.offsetHeight;
    var x = button.left + (button.width - w) / 2;
    var y = box.top > window.innerHeight / 2 ? box.top - h - 8 : box.bottom + 8;
    if (position === "left-center" || position === "right-center") {
      x = position === "left-center" ? box.right + 9 : box.left - w - 9;
      y = button.top + (button.height - h) / 2;
    }
    miniHint.style.left = Math.max(12, Math.min(window.innerWidth - w - 12, x)) + "px";
    miniHint.style.top = Math.max(6, Math.min(window.innerHeight - h - 6, y)) + "px";
  });

  closeBtn.addEventListener("pointerenter", guard(function (ev) {
    if (ev.pointerType !== "touch") hintTimer = window.setTimeout(showHint, 320);
  }));
  closeBtn.addEventListener("focus", guard(function () {
    if (closeBtn.matches(":focus-visible")) showHint();
  }));
  ["pointerleave", "pointerdown", "blur"].forEach(function (name) {
    closeBtn.addEventListener(name, hideHint);
  });
  window.addEventListener("resize", hideHint);
  window.addEventListener("blur", hideHint);

  // The actual controls update immediately. An inert copy clips the fading
  // content while the grid travels at its natural size between the two docks.
  var finishMotion;
  function geometry(element) {
    var box = element.getBoundingClientRect();
    var icon = (element === bar ? switchMark : restoreBtn).querySelector("svg").getBoundingClientRect();
    return {
      frame: {
        left: box.left + "px", top: box.top + "px", width: box.width + "px", height: box.height + "px",
        borderRadius: window.getComputedStyle(element).borderRadius
      },
      grid: { transform: "translate(" + (icon.left - box.left) + "px," + (icon.top - box.top) + "px)" }
    };
  }

  var prepareMotion = guard(function (from) {
    hideHint();
    if (finishMotion) finishMotion();
    if (from.animate && from.offsetWidth && !window.matchMedia("(prefers-reduced-motion: reduce)").matches) {
      return geometry(from);
    }
  });

  function playMotion(start, to) {
    if (!start || !to.offsetWidth) return;
    var end = geometry(to);
    var closing = to === restoreBtn;
    var expanded = closing ? start.frame : end.frame;
    var shell = div("mini-motion");
    var copy = bar.cloneNode(true);
    copy.style.width = expanded.width;
    copy.style.height = expanded.height;
    var grid = restoreBtn.querySelector("svg").cloneNode(true);
    shell.inert = true;
    shell.setAttribute("aria-hidden", "true");
    shell.append(copy, grid);
    var timing = { duration: 180, easing: "cubic-bezier(.35,0,.2,1)", fill: "both" };
    var motion = shell.animate([start.frame, end.frame], timing);
    grid.animate([start.grid, end.grid], timing);
    copy.animate(closing ? [{ opacity: 1 }, { opacity: 0, offset: 0.34 }, { opacity: 0 }] :
      [{ opacity: 0 }, { opacity: 0, offset: 0.68 }, { opacity: 1 }], timing);
    function finish() {
      if (finishMotion !== finish) return;
      shell.remove();
      to.style.removeProperty("opacity");
      finishMotion = null;
    }
    motion.onfinish = motion.oncancel = finishMotion = finish;
    root.appendChild(shell);
    to.style.opacity = "0";
  }

  closeBtn.addEventListener("click", guard(function () {
    var start = prepareMotion(bar);
    setSessionOpen(false, false);
    setBookmarkOpen(false, false);
    setOpen(false);
    setPlacing(false);
    rememberDismissal(true);
    root.classList.add("dismissed");
    announceChatHost();
    restoreBtn.focus();
    if (snapshotActive) {
      offerSessionOwner("overlay");
    }
    playMotion(start, restoreBtn);
  }));

  restoreBtn.addEventListener("click", guard(function () {
    var start = prepareMotion(restoreBtn);
    rememberDismissal(false);
    root.classList.remove("dismissed");
    announceChatHost();
    revealBar(true);
    openBtn.focus();
    if (snapshotActive) {
      offerSessionOwner("switcher");
    }
    playMotion(start, bar);
  }));

  moveBtn.addEventListener("click", guard(function (ev) {
    if (suppressMoveClick && ev.detail) {
      suppressMoveClick = false;
      return;
    }
    setSessionOpen(false, false);
    setBookmarkOpen(false, false);
    setPlacing(!placing);
    if (placing && positionButtons.length) {
      for (var i = 0; i < positionButtons.length; i++) {
        if (positionButtons[i].getAttribute("aria-checked") === "true") {
          positionButtons[i].focus();
          break;
        }
      }
    }
  }));

  function previewPosition(ev) {
    if (placing) root.setAttribute("data-position", ev.currentTarget.getAttribute("data-position"));
  }
  positionMenu.addEventListener("pointerleave", guard(function () {
    if (placing) root.setAttribute("data-position", position);
  }));
  for (var pbi = 0; pbi < positionButtons.length; pbi++) {
    positionButtons[pbi].addEventListener("pointerenter", guard(previewPosition));
    positionButtons[pbi].addEventListener("focus", guard(previewPosition));
    positionButtons[pbi].addEventListener("click", guard(function (ev) {
      setPosition(ev.currentTarget.getAttribute("data-position"));
      setPlacing(false);
      moveBtn.focus();
    }));
  }

  var drag = null;
  var suppressMoveClick = false;

  function nearestPosition(x, y) {
    var width = window.innerWidth || document.documentElement.clientWidth || 1;
    var height = window.innerHeight || document.documentElement.clientHeight || 1;
    var points = {
      "top-center": [width / 2, 32],
      "top-right": [width - 48, 32],
      "left-center": [32, height / 2],
      "right-center": [width - 32, height / 2]
    };
    var closest = POSITIONS[0];
    var best = Infinity;
    for (var i = 0; i < POSITIONS.length; i++) {
      var box = guides[i].getBoundingClientRect();
      var point = box.width ? [box.left + box.width / 2, box.top + box.height / 2] : points[POSITIONS[i]];
      var dx = x - point[0];
      var dy = y - point[1];
      var distance = dx * dx + dy * dy;
      // A narrow boundary buffer prevents flicker between neighboring docks.
      if (drag && drag.moved && drag.preview === POSITIONS[i]) distance *= 0.92;
      if (distance < best) {
        best = distance;
        closest = POSITIONS[i];
      }
    }
    return closest;
  }

  function markNearest(next) {
    for (var i = 0; i < guides.length; i++) {
      guides[i].classList.toggle(
        "nearest",
        guides[i].getAttribute("data-position") === next
      );
    }
  }

  moveBtn.addEventListener("pointerdown", guard(function (ev) {
    if (ev.button !== undefined && ev.button !== 0) {
      return;
    }
    if (drag) return;
    suppressMoveClick = false;
    drag = {
      id: ev.pointerId,
      startX: ev.clientX,
      startY: ev.clientY,
      preview: position,
      moved: false
    };
    setSessionOpen(false, false);
    setBookmarkOpen(false, false);
    setPlacing(false);
    setOpen(false);
    revealBar(false);
    if (typeof moveBtn.setPointerCapture === "function") {
      moveBtn.setPointerCapture(ev.pointerId);
    }
  }));

  moveBtn.addEventListener("pointermove", guard(function (ev) {
    if (!drag || (ev.pointerId !== undefined && ev.pointerId !== drag.id)) {
      return;
    }
    var dx = ev.clientX - drag.startX;
    var dy = ev.clientY - drag.startY;
    if (!drag.moved && dx * dx + dy * dy < 25) {
      return;
    }
    drag.moved = true;
    ev.preventDefault();
    root.classList.add("dragging");
    drag.preview = nearestPosition(ev.clientX, ev.clientY);
    root.setAttribute("data-position", drag.preview);
    markNearest(drag.preview);
  }));

  function finishDrag(ev) {
    if (!drag || (ev.pointerId !== undefined && ev.pointerId !== drag.id)) return;
    if (drag.moved && ev.type === "pointerup") setPosition(drag.preview);
    else root.setAttribute("data-position", position);
    suppressMoveClick = drag.moved;
    drag = null;
    root.classList.remove("dragging");
    markNearest("");
    revealBar(true);
  }

  moveBtn.addEventListener("pointerup", guard(finishDrag));
  moveBtn.addEventListener("pointercancel", guard(finishDrag));
  moveBtn.addEventListener("lostpointercapture", guard(finishDrag));
  window.addEventListener("blur", guard(finishDrag));

  bar.addEventListener("pointerenter", guard(function () {
    revealBar(false);
  }));
  bar.addEventListener("pointerleave", guard(function () {
    revealBar(true);
  }));
  bar.addEventListener("focusin", guard(function () {
    revealBar(false);
  }));
  bar.addEventListener("focusout", guard(function () {
    revealBar(true);
  }));
  window.addEventListener("resize", guard(function () {
    revealBar(true);
    keepPanelFocusVisible();
  }));
  window.addEventListener("pageshow", guard(function (ev) {
    resetNavigation();
    if (ev.persisted && open && loaded) {
      render();
      placeFocus();
    }
  }));
  window.addEventListener(SESSION_EVENT, guard(function (ev) {
    var detail = ev && ev.detail ? ev.detail : {};
    if (detail.state === "connected") {
      setSnapshotActive(false);
      return;
    }
    if (detail.state !== "snapshot") {
      return;
    }
    setSnapshotActive(true);
    if (root.classList.contains("dismissed")) {
      return;
    }
    if (ev.cancelable) {
      ev.preventDefault();
    }
    if (detail.focus) {
      sessionBtn.focus();
    }
  }));

  // The overlay owns recovery timing; the switcher owns the app's opt-in and
  // work-in-progress guards. No owner, legacy adapter, or uncertain state means
  // manual recovery. This handshake never changes generations or cookies.
  window.addEventListener("shinyhub:session-recovery", guard(function (ev) {
    if (ev.cancelable && restorableView() &&
        savedBookmark(bookmarkRecoveryStatus) && bookmarkSavedURL === window.location.href) {
      ev.preventDefault();
    }
  }));

  window.addEventListener(BOOKMARK_CAPABILITIES_EVENT, guard(function (ev) {
    var capabilities = validBookmarkCapabilities(ev && ev.detail);
    if (!capabilities) {
      return;
    }
    if (bookmarkCapabilities && bookmarkCapabilities.session !== capabilities.session) {
      bookmarkSyncStatus = null;
      bookmarkRecoveryStatus = null;
      bookmarkSavedURL = "";
      // A rejection describes the session that made it, not the new one.
      bookmarkRejected = null;
    }
    bookmarkCapabilities = capabilities;
    root.classList.toggle("bookmark-ready", capabilities.fields.length > 0 || capabilities.adjustments.length > 0);
    considerAutomaticSwitch();
    root.classList.toggle("bookmark-adjusted", capabilities.adjustments.length > 0);
    renderBookmarkChrome();
    if (bookmarkOpen) {
      var retained = Object.create(null);
      capabilities.fields.forEach(function (field) {
        retained[field.id] = bookmarkSelection[field.id] !== false;
      });
      bookmarkSelection = retained;
      renderBookmark();
    }
    revealBar(true);
  }));

  window.addEventListener(CHAT_CAPABILITIES_EVENT, guard(function (ev) {
    var detail = ev && ev.detail;
    if (!detail || detail.version !== CHAT_PROTOCOL_VERSION || typeof detail.enabled !== "boolean") return;
    chatReady = detail.enabled;
    if (!chatReady) {
      chatOpen = false;
      setChatModal(false);
    }
    if (chatReady && detail.panel && detail.panel.nodeType === 1 && detail.panel.ownerDocument === document && detail.panel !== host) {
      chatBody = detail.panel;
      chatBody.setAttribute("slot", chatContent.name);
      host.appendChild(chatBody);
      chatPanelTitle.textContent = String(detail.title || "Ask this app").slice(0, 80);
    }
    root.classList.toggle("chat-native", chatReady && !!chatBody);
    root.classList.toggle("chat-ready", chatReady);
    root.classList.toggle("chat-open", chatOpen);
    chatBtn.setAttribute("aria-expanded", chatOpen ? "true" : "false");
    revealBar(true);
    announceChatHost();
  }));

  window.addEventListener(CHAT_STATE_EVENT, guard(function (ev) {
    var detail = ev && ev.detail;
    if (!detail || detail.version !== CHAT_PROTOCOL_VERSION || typeof detail.open !== "boolean") return;
    var chatWasOpen = chatOpen;
    chatOpen = detail.open;
    considerAutomaticSwitch();
    root.classList.toggle("chat-open", chatOpen);
    if (chatBody && chatWasOpen !== chatOpen) setChatModal(chatOpen);
    chatBtn.setAttribute("aria-expanded", chatOpen ? "true" : "false");
    if (!chatOpen && detail.focus && chatReady && !root.classList.contains("dismissed")) chatBtn.focus();
  }));
  window.addEventListener(CHAT_BUSY_EVENT, guard(function (ev) {
    var detail = ev && ev.detail;
    if (!detail || detail.version !== CHAT_PROTOCOL_VERSION || typeof detail.busy !== "boolean") return;
    chatBusy = detail.busy;
    chatNew.disabled = detail.busy;
    considerAutomaticSwitch();
  }));

  window.addEventListener(BOOKMARK_SYNC_STATUS_EVENT, guard(function (ev) {
    var detail = ev && ev.detail ? ev.detail : {};
    if (detail.version !== BOOKMARK_PROTOCOL_VERSION) return;
    if (detail.state !== "saved" && detail.state !== "error" && detail.state !== "pending") return;
    // Disconnect marks live sync pending, but does not erase a URL that was
    // already saved. Only the explicit disconnect reason can retain it; edits,
    // errors, old adapters, and mismatched revisions invalidate recovery.
    var saved = bookmarkRecoveryStatus || bookmarkSyncStatus;
    bookmarkRecoveryStatus = detail.state === "pending" && detail.code === "disconnected" &&
      savedBookmark(saved) && detail.pendingSync === true &&
      detail.session === saved.session && detail.syncRevision === saved.syncRevision &&
      Number.isInteger(detail.browserRevision) && detail.browserRevision === saved.browserRevision
      ? saved : null;
    if (detail.state === "saved") bookmarkSavedURL = window.location.href;
    bookmarkSyncStatus = detail;
    bookmarkSyncError = detail.state === "error";
    bookmarkSyncWarning.hidden = !bookmarkSyncError;
    root.classList.toggle("bookmark-sync-error", bookmarkSyncError);
    renderBookmarkChrome();
    considerAutomaticSwitch();
    if (bookmarkSyncError) {
      announcer.textContent = "Latest filter changes are not saved in the page URL";
    }
  }));

  window.addEventListener(BOOKMARK_RESULT_EVENT, guard(function (ev) {
    var detail = ev && ev.detail ? ev.detail : {};
    if (
      detail.version !== BOOKMARK_PROTOCOL_VERSION ||
      detail.requestId !== bookmarkPending ||
      typeof detail.url !== "string" ||
      !detail.url
    ) {
      return;
    }
    var url = detail.url;
    var requestId = detail.requestId;
    // The visitor can abandon a copy while the clipboard is still answering
    // (closing the panel, or the timeout) and start another; a late answer
    // belongs to the abandoned request and must not finish the new one.
    copyBookmarkURL(url).then(
      guard(function () {
        if (bookmarkPending !== requestId) return;
        finishBookmarkRequest();
        var adjusted = bookmarkCapabilities && bookmarkCapabilities.adjustments.length > 0;
        setBookmarkPrimary("Copied", "copied");
        var complete = bookmarkCapabilities &&
          selectedBookmarkIDs().length === bookmarkCapabilities.fields.length;
        announcer.textContent = adjusted && complete && !bookmarkEditing
          ? "Link to the current view copied"
          : "View link copied";
        window.setTimeout(guard(function () {
          if (bookmarkOpen && !bookmarkPending) renderBookmarkSummary();
        }), 1800);
      }),
      guard(function () {
        if (bookmarkPending !== requestId) return;
        finishBookmarkRequest();
        setBookmarkError("The link is ready, but this browser blocked automatic copying. Copy it from the field below.", url);
      })
    );
  }));

  window.addEventListener(BOOKMARK_ERROR_EVENT, guard(function (ev) {
    var detail = ev && ev.detail ? ev.detail : {};
    if (detail.version !== BOOKMARK_PROTOCOL_VERSION || detail.requestId !== bookmarkPending) {
      return;
    }
    var labels = bookmarkPendingLabels;
    finishBookmarkRequest();
    bookmarkRejected = rejectedBookmarkFields(detail, labels);
    if (bookmarkRejected) {
      setBookmarkError(bookmarkRejectionMessage(), "");
      return;
    }
    setBookmarkError(
      typeof detail.message === "string" && detail.message
        ? detail.message.slice(0, 300)
        : "The app could not create this link. Try again.",
      ""
    );
  }));

  headClose.addEventListener("click", guard(function () {
    setOpen(false);
  }));

  scrim.addEventListener("click", guard(function () {
    if (versionSwitching) {
      return;
    }
    if (placing) {
      setPlacing(false);
      moveBtn.focus();
      return;
    }
    if (chatOpen && chatBody) {
      toggleChat();
      return;
    }
    if (bookmarkOpen) {
      setBookmarkOpen(false);
      return;
    }
    if (sessionOpen) {
      setSessionOpen(false);
      return;
    }
    setOpen(false);
  }));

  filter.addEventListener("input", guard(function () {
    renderList();
  }));

  panel.addEventListener("keydown", guard(function (ev) {
    if (navigating || versionSwitching || ev.isComposing || ev.altKey || ev.metaKey || ev.ctrlKey || ev.shiftKey) return;
    var fromSearch = ev.target === filter;
    if (!fromSearch && !ev.target.matches("a.item")) return;
    if (ev.key !== "ArrowDown" && ev.key !== "ArrowUp" && !(fromSearch && ev.key === "Enter")) return;
    var links = Array.from(list.querySelectorAll("a.item"));
    if (!links.length) return;
    ev.preventDefault();
    ev.stopPropagation();
    if (ev.key === "Enter") {
      if (filter.value.trim() && !links[0].classList.contains("current")) links[0].click();
      return;
    }
    var index = links.indexOf(ev.target) + (ev.key === "ArrowUp" ? -1 : 1);
    if (index < 0 && !fromSearch && !filterWrap.hidden) filter.focus();
    else links[index < 0 ? links.length - 1 : index % links.length].focus();
  }));

  // Key handling is bound on the shadow root, not the document: an app that
  // listens for its own shortcuts on document must not see the visitor typing
  // into our filter box, and we must not see theirs.
  root.addEventListener("keydown", guard(function (ev) {
    if (navigating || versionSwitching) {
      return;
    }
    if (drag && ev.key === "Escape") {
      ev.stopPropagation();
      finishDrag(ev);
      return;
    }
    if (chatOpen && chatBody) {
      if (ev.key === "Escape") {
        ev.stopPropagation();
        toggleChat();
        return;
      }
      if (ev.key !== "Tab") return;
      var chatItems = [chatNew, chatExpand, chatClose, chatResize].filter(function (item) {
        return !item.hidden && !item.disabled;
      });
      var chatCandidates = chatBody.querySelectorAll("button:not([disabled]), input:not([disabled]), textarea:not([disabled]), select:not([disabled]), a[href], [tabindex='0']");
      for (var ci = 0; ci < chatCandidates.length; ci++) {
        if (!chatCandidates[ci].hidden && chatCandidates[ci].offsetParent !== null) chatItems.push(chatCandidates[ci]);
      }
      var chatTarget = typeof ev.composedPath === "function" ? ev.composedPath()[0] : ev.target;
      if (ev.shiftKey && chatTarget === chatItems[0]) {
        ev.preventDefault();
        chatItems[chatItems.length - 1].focus();
      } else if (!ev.shiftKey && chatTarget === chatItems[chatItems.length - 1]) {
        ev.preventDefault();
        chatItems[0].focus();
      }
      return;
    }
    if (bookmarkOpen) {
      if (ev.key === "Escape") {
        ev.stopPropagation();
        setBookmarkOpen(false);
        return;
      }
      if (ev.key !== "Tab") {
        return;
      }
      var bookmarkCandidates = bookmarkPanel.querySelectorAll(
        "button:not([disabled]), input:not([disabled]), textarea:not([disabled])"
      );
      var bookmarkItems = [];
      for (var bi = 0; bi < bookmarkCandidates.length; bi++) {
        if (!bookmarkCandidates[bi].hidden && bookmarkCandidates[bi].offsetParent !== null) {
          bookmarkItems.push(bookmarkCandidates[bi]);
        }
      }
      if (!bookmarkItems.length) {
        return;
      }
      var firstBookmarkItem = bookmarkItems[0];
      var lastBookmarkItem = bookmarkItems[bookmarkItems.length - 1];
      if (ev.shiftKey && shadow.activeElement === firstBookmarkItem) {
        ev.preventDefault();
        lastBookmarkItem.focus();
      } else if (!ev.shiftKey && shadow.activeElement === lastBookmarkItem) {
        ev.preventDefault();
        firstBookmarkItem.focus();
      }
      return;
    }
    if (sessionOpen && ev.key === "Escape") {
      ev.stopPropagation();
      setSessionOpen(false);
      return;
    }
    if (placing) {
      if (ev.key === "Escape") {
        ev.stopPropagation();
        setPlacing(false);
        moveBtn.focus();
        return;
      }
      if (ev.key === "Tab") {
        setPlacing(false);
        return;
      }
      var activePosition = positionButtons.indexOf(shadow.activeElement);
      if (activePosition === -1) {
        return;
      }
      var nextPosition = activePosition;
      if (ev.key === "ArrowDown" || ev.key === "ArrowRight") {
        nextPosition = (activePosition + 1) % positionButtons.length;
      } else if (ev.key === "ArrowUp" || ev.key === "ArrowLeft") {
        nextPosition = (activePosition - 1 + positionButtons.length) % positionButtons.length;
      } else if (ev.key === "Home") {
        nextPosition = 0;
      } else if (ev.key === "End") {
        nextPosition = positionButtons.length - 1;
      } else {
        return;
      }
      ev.preventDefault();
      ev.stopPropagation();
      for (var mi = 0; mi < positionButtons.length; mi++) {
        positionButtons[mi].setAttribute("tabindex", mi === nextPosition ? "0" : "-1");
      }
      positionButtons[nextPosition].focus();
      return;
    }
    if (!open) {
      return;
    }
    if (ev.key === "Escape") {
      ev.stopPropagation();
      setOpen(false);
      openBtn.focus();
      return;
    }
    if (ev.key !== "Tab") {
      return;
    }
    var items = focusable();
    if (!items.length) {
      return;
    }
    var firstItem = items[0];
    var lastItem = items[items.length - 1];
    var active = shadow.activeElement;
    if (ev.shiftKey && active === firstItem) {
      ev.preventDefault();
      lastItem.focus();
    } else if (!ev.shiftKey && active === lastItem) {
      ev.preventDefault();
      firstItem.focus();
    }
  }));

  if (servedGeneration && versionURL) {
    checkVersion();
    document.addEventListener("visibilitychange", guard(function () {
      hiddenSince = document.hidden ? Date.now() : null;
      if (!document.hidden && automaticallyUpdated) announcer.textContent = "Updated to the latest version";
      considerAutomaticSwitch();
      if (!document.hidden || autoSwitchEnabled) { checkVersion(); }
      else { cancelVersionCheck(); }
    }));
    window.addEventListener("pagehide", guard(function () {
      pageActive = false;
      considerAutomaticSwitch();
      cancelVersionCheck();
      cancelVersionSwitch();
    }));
    window.addEventListener("pageshow", guard(function () {
      pageActive = true;
      hiddenSince = document.hidden ? Date.now() : null;
      if (!document.hidden && automaticallyUpdated) announcer.textContent = "Updated to the latest version";
      considerAutomaticSwitch();
      if (!document.hidden || autoSwitchEnabled) {
        checkVersion();
      }
    }));
  }
  try {
    var updateMarker = JSON.parse(window.sessionStorage.getItem(AUTO_UPDATE_KEY + currentSlug) || "null");
    if (updateMarker && servedGeneration && updateMarker.from === servedGeneration) {
      autoAttemptGeneration = updateMarker.to;
    }
    if (servedGeneration) window.sessionStorage.removeItem(AUTO_UPDATE_KEY + currentSlug);
    if (updateMarker && servedGeneration && updateMarker.from !== servedGeneration &&
        Date.now() - updateMarker.at >= 0 && Date.now() - updateMarker.at < 300000) {
      automaticallyUpdated = true;
      var updateLine = div("automatic-update-notice");
      updateLine.setAttribute("role", "status");
      updateLine.appendChild(document.createTextNode("Updated to the latest version"));
      var updateDismiss = document.createElement("button");
      updateDismiss.type = "button";
      updateDismiss.className = "version-later";
      updateDismiss.textContent = "Dismiss";
      updateDismiss.setAttribute("aria-label", "Dismiss update notice");
      updateDismiss.addEventListener("click", guard(function () {
        automaticallyUpdated = false;
        if (shadow.activeElement === updateDismiss) openBtn.focus();
        updateLine.remove();
        updateSwitcherStatus();
      }));
      updateLine.appendChild(updateDismiss);
      panel.insertBefore(updateLine, filterWrap);
    }
  } catch (_) {}
  updateSwitcherStatus();
  revealBar(true);
  if (typeof window.CustomEvent === "function") {
    window.dispatchEvent(new window.CustomEvent(BOOKMARK_DISCOVER_EVENT, {
      detail: { version: BOOKMARK_PROTOCOL_VERSION, source: "shinyhub" }
    }));
    window.dispatchEvent(new window.CustomEvent(CHAT_DISCOVER_EVENT, {
      detail: { version: CHAT_PROTOCOL_VERSION, source: "shinyhub" }
    }));
  }
})();
