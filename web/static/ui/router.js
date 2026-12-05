/* ============================================================
   owl-migrate · SPA router (ES module)
   Hash-router + token prompt overlay.
   - app.js (classic, not a module) provides window.api / toast /
     theme / jobUI / highlightSQL / highlightYAML via <script>.
   - ES modules are strict; access those globals via window.
   ============================================================ */

import { render as renderHome } from './views/home.js';
import { render as renderJobs } from './views/jobs.js';
import { render as renderJobDetail } from './views/jobDetail.js';
import { render as renderArtifacts } from './views/artifacts.js';
import { render as renderDDL } from './views/ddl.js';
import { render as renderSelect } from './views/select.js';
import { render as renderInsert } from './views/insert.js';
import { render as renderMigrate } from './views/migrate.js';
import { render as renderExport } from './views/export.js';
import { render as renderImport } from './views/import.js';
import { render as renderDiff } from './views/diff.js';
import { render as renderExportMetadata } from './views/exportMetadata.js';
import { render as renderMetadata } from './views/metadata.js';
import { render as renderConfig } from './views/config.js';
import { render as renderDataSources } from './views/datasources.js';
import { render as renderDrivers } from './views/drivers.js';
import { render as renderAIChat } from './views/aiChat.js';

/* ── jobUI singleton originals ────────────────────────────────
   jobUI is created by app.js (classic script, runs before these
   ES modules). Since view modules' overrides are installed at
   render-time (not module-eval), the kernel methods below are still
   the originals at this point. If window.jobUI is somehow absent,
   fall back to undefined so the reset is a no-op rather than a throw. */
const ORIG_LOG_LINE = window.jobUI && window.jobUI.logLine;
const ORIG_FINISH = window.jobUI && window.jobUI.finish;
const ORIG_ON_COMPLETE = window.jobUI && window.jobUI.onComplete;
const ORIG_ON_EVENT = window.jobUI && window.jobUI.onEvent;

/* ── nav metadata for active-link + crumb ────────────────── */
const NAV = [
    { route: '/', active: '/', title: '首页' },
    { route: '/ai', active: '/ai', title: 'AI 助手' },
    { route: '/config', active: '/config', title: '配置' },
    { route: '/datasources', active: '/datasources', title: '数据源' },
    { route: '/drivers', active: '/drivers', title: '驱动与方案' },
    { route: '/metadata', active: '/metadata', title: '元数据' },
    { route: '/export-metadata', active: '/export-metadata', title: '元数据导出' },
    { route: '/ddl', active: '/ddl', title: 'DDL' },
    { route: '/select', active: '/select', title: 'SELECT' },
    { route: '/insert', active: '/insert', title: 'INSERT' },
    { route: '/migrate', active: '/migrate', title: '迁移' },
    { route: '/export', active: '/export', title: '导出' },
    { route: '/import', active: '/import', title: '导入' },
    { route: '/diff', active: '/diff', title: '差异比对' },
    { route: '/jobs', active: '/jobs', title: '任务' },
    { route: '/artifacts', active: '/artifacts', title: '产物' }
];

/* ── route table: ordered; first match wins ───────────────── */
const routes = [
    { re: /^\/$/, render: renderHome, active: '/', title: '首页' },
    { re: /^\/config$/, render: renderConfig, active: '/config', title: '配置' },
    { re: /^\/datasources$/, render: renderDataSources, active: '/datasources', title: '数据源' },
    { re: /^\/drivers$/, render: renderDrivers, active: '/drivers', title: '驱动与方案' },
    { re: /^\/ai$/, render: renderAIChat, active: '/ai', title: 'AI 助手' },
    { re: /^\/metadata$/, render: renderMetadata, active: '/metadata', title: '元数据' },
    { re: /^\/jobs$/, render: renderJobs, active: '/jobs', title: '任务' },
    { re: /^\/jobs\/([^/]+)$/, render: renderJobDetail, active: '/jobs', title: '任务详情' },
    { re: /^\/artifacts$/, render: renderArtifacts, active: '/artifacts', title: '产物' },
    { re: /^\/ddl$/, render: renderDDL, active: '/ddl', title: 'DDL' },
    { re: /^\/select$/, render: renderSelect, active: '/select', title: 'SELECT' },
    { re: /^\/insert$/, render: renderInsert, active: '/insert', title: 'INSERT' },
    { re: /^\/migrate$/, render: renderMigrate, active: '/migrate', title: '迁移' },
    { re: /^\/export$/, render: renderExport, active: '/export', title: '导出' },
    { re: /^\/import$/, render: renderImport, active: '/import', title: '导入' },
    { re: /^\/diff$/, render: renderDiff, active: '/diff', title: '差异比对' },
    { re: /^\/diff\/([^/]+)$/, render: renderDiff, active: '/diff', title: '差异比对' },
    { re: /^\/export-metadata$/, render: renderExportMetadata, active: '/export-metadata', title: '元数据导出' }
];

function renderComingSoon(root, params, route) {
    const label = params ? params[0] : '';
    let html = '<div class="page-head"><h1>即将推出</h1></div>'
        + '<div class="panel">'
        +   '<p>视图 <code>' + (route || '/') + '</code> 尚未实现。</p>';
    if (label) html += '<p>参数：<code>' + label + '</code></p>';
    html += '</div>';
    root.innerHTML = html;
}

function setActiveNav(active) {
    const links = document.querySelectorAll('#spa-nav .nav-link');
    links.forEach(link => {
        const r = link.getAttribute('data-route');
        link.classList.toggle('active', r === active);
    });
}

function setCrumb(title) {
    const el = document.getElementById('crumb-current');
    if (el) el.textContent = title;
}

/* A view's render may return a cleanup function (stop timers/sockets);
   it runs before the next route takes over, so leaving a polling view
   (job detail refreshes every 2s, artifacts every 10s) stops the timers
   instead of leaking them for the lifetime of the tab. */
let currentCleanup = null;

function route(hash) {
    if (currentCleanup) {
        try { currentCleanup(); } catch (e) { /* cleanup must not block routing */ }
        currentCleanup = null;
    }
    // jobUI is a singleton; reset its override hooks to the kernel
    // originals before every render so a prior view's overrides (e.g.
    // migrate's stage advance) never fire against a different view's DOM.
    window.jobUI.logLine = ORIG_LOG_LINE;
    window.jobUI.finish = ORIG_FINISH;
    window.jobUI.onComplete = ORIG_ON_COMPLETE;
    window.jobUI.onEvent = ORIG_ON_EVENT;
    /* A job keeps running server-side; only the view's socket must not leak
       into the next route (or a later start would overwrite it silently). */
    if (window.jobUI.ws) {
        try { window.jobUI.ws.close(); } catch (e) { /* already closed */ }
        window.jobUI.ws = null;
    }

    const rawHash = (hash || '').replace(/^#/, '') || '/';
    const qIdx = rawHash.indexOf('?');
    const path = qIdx >= 0 ? rawHash.slice(0, qIdx) : rawHash;
    const viewEl = document.getElementById('view');
    if (!viewEl) return;

    for (const r of routes) {
        const m = path.match(r.re);
        if (m) {
            const params = m.slice(1);
            setActiveNav(r.active);
            setCrumb(r.title);
            const cleanup = r.render(viewEl, params);
            if (typeof cleanup === 'function') currentCleanup = cleanup;
            viewEl.scrollTop = 0;
            return;
        }
    }

    // Unknown route → "coming soon" placeholder so nav doesn't dead-end.
    setActiveNav(null);
    setCrumb('未找到');
    renderComingSoon(viewEl, null, path);
}

/* ── token prompt: provided globally by app.js (window.authPrompt),
   shared by SSR pages and the SPA. No local definition here. ──── */

/* ── register hashchange + first render ───────────────────── */
window.addEventListener('hashchange', () => route(location.hash));
// ES modules execute after HTML is parsed, so #view is already present.
route(location.hash);
