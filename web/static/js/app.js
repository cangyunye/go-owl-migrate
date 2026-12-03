/* ============================================================
   owl-migrate · console front-end runtime
   ============================================================ */

/* ── api: fetch wrappers ─────────────────────────────────── */
const api = {
    _token: '',
    setToken(t) { this._token = t || ''; try { localStorage.setItem('owl-token', this._token); } catch (e) {} },
    getToken() { try { return localStorage.getItem('owl-token') || ''; } catch (e) { return this._token; } },
    async _handle(resp) {
        if (resp.status === 401) {
            const ev = new CustomEvent('owl-auth-required');
            window.dispatchEvent(ev);
            throw new Error('unauthorized');
        }
        if (!resp.ok) {
            const err = await resp.json().catch(() => ({}));
            throw new Error(err.error || `${resp.status} ${resp.statusText}`);
        }
        return resp.json();
    },
    _headers(extra) {
        const h = Object.assign({}, extra || {});
        const t = this.getToken();
        if (t) h['Authorization'] = 'Bearer ' + t;
        return h;
    },
    get(path) { return fetch(path, { headers: this._headers() }).then(r => this._handle(r)); },
    post(path, body) {
        return fetch(path, { method: 'POST', headers: this._headers({ 'Content-Type': 'application/json' }), body: JSON.stringify(body || {}) }).then(r => this._handle(r));
    },
    put(path, body) {
        return fetch(path, { method: 'PUT', headers: this._headers({ 'Content-Type': 'application/json' }), body: JSON.stringify(body || {}) }).then(r => this._handle(r));
    },
    del(path) { return fetch(path, { method: 'DELETE', headers: this._headers() }).then(r => this._handle(r)); },
    /* Download URLs can't send an Authorization header (plain <a href>
       navigation), so the token travels as a query param — the server accepts
       it on download routes only.
       IMPORTANT: `path` must be the COMPLETE query — build every parameter
       into the argument (`downloadURL(x + '?format=' + fmt)`). Appending
       anything to the RETURN value would glue it onto the token
       (`...&token=TOKENzip`) and the download 401s. The web package has a
       static guard test enforcing this. */
    downloadURL(path) {
        const t = this.getToken();
        if (!t) return path;
        return path + (path.indexOf('?') >= 0 ? '&' : '?') + 'token=' + encodeURIComponent(t);
    },
    /* WebSocket handshakes cannot carry an Authorization header, so the
       token travels as a query param (server accepts it on the ws route). */
    wsURL(path) {
        const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
        let url = proto + '//' + location.host + path;
        const t = this.getToken();
        if (t) url += (path.indexOf('?') >= 0 ? '&' : '?') + 'token=' + encodeURIComponent(t);
        return url;
    }
};

/* ── util ────────────────────────────────────────────────── */
function humanSize(bytes) {
    if (bytes === null || bytes === undefined) return '-';
    if (bytes < 1024) return bytes + ' B';
    if (bytes < 1024 * 1024) return (bytes / 1024).toFixed(1) + ' KB';
    if (bytes < 1024 * 1024 * 1024) return (bytes / 1024 / 1024).toFixed(1) + ' MB';
    return (bytes / 1024 / 1024 / 1024).toFixed(2) + ' GB';
}

function escapeHtml(s) {
    return String(s).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
}

/* ── theme ───────────────────────────────────────────────── */
const theme = {
    current() { return document.documentElement.getAttribute('data-theme') || 'dark'; },
    set(t) {
        document.documentElement.setAttribute('data-theme', t);
        try { localStorage.setItem('owl-theme', t); } catch (e) {}
    },
    toggle() { this.set(this.current() === 'dark' ? 'light' : 'dark'); }
};

/* ── toast ───────────────────────────────────────────────── */
const toast = {
    show(title, msg, type) {
        type = type || 'info';
        const root = document.getElementById('toast-root');
        if (!root) { if (type === 'err') alert(title + (msg ? ': ' + msg : '')); return; }
        const el = document.createElement('div');
        el.className = 'toast ' + (type === 'ok' ? 'ok' : type === 'err' ? 'err' : type === 'warn' ? 'warn' : '');
        el.innerHTML = '<div><div class="toast-title">' + escapeHtml(title) + '</div>' +
            (msg ? '<div>' + escapeHtml(msg) + '</div>' : '') + '</div>';
        root.appendChild(el);
        setTimeout(() => {
            el.classList.add('out');
            setTimeout(() => el.remove(), 260);
        }, type === 'err' ? 6000 : 3200);
    },
    ok(title, msg) { this.show(title, msg, 'ok'); },
    err(title, msg) { this.show(title, msg, 'err'); },
    warn(title, msg) { this.show(title, msg, 'warn'); }
};

/* ── SQL / YAML lightweight highlighting ─────────────────── */
const highlightSQL = (function () {
    const KW = new Set(('SELECT FROM WHERE INSERT INTO VALUES CREATE TABLE ALTER DROP INDEX VIEW ' +
        'PRIMARY KEY NOT NULL DEFAULT AND OR ORDER BY GROUP HAVING LIMIT OFFSET FETCH NEXT ROWS ONLY ' +
        'TRUNCATE CONSTRAINT FOREIGN REFERENCES UNIQUE SEQUENCE TRIGGER FUNCTION PROCEDURE PACKAGE ' +
        'SYNONYM MATERIALIZED COMMENT ON AS IS BEGIN END CASCADE SET WITH CURSOR OPEN CLOSE LOOP EXIT ' +
        'WHEN THEN ELSE IF DECLARE RETURN RETURNS NUMBER VARCHAR2 VARCHAR CHAR DATE TIMESTAMP CLOB BLOB ' +
        'INTEGER INT BIGINT SMALLINT DECIMAL NUMERIC TEXT BOOLEAN FLOAT DOUBLE PRECISION NVARCHAR NCHAR ' +
        'GRANT REVOKE TO IDENTIFIED TABLESPACE STORAGE PCTFREE INITRANS LOGGING NOLOGGING PARALLEL ' +
        'USING BTREE ASC DESC IN EXISTS BETWEEN LIKE ISNULL COALESCE CAST INTERVAL DAY MONTH YEAR HOUR ' +
        'MINUTE SECOND ZONE LOCAL GLOBAL TEMPORARY PRESERVE COMMIT ROLLBACK SAVEPOINT UPDATE DELETE').split(' '));
    const RE = /(--[^\n]*)|('(?:[^']|'')*')|("(?:[^"]|"")*")|(\b\d+(?:\.\d+)?\b)|([A-Za-z_][A-Za-z0-9_$#]*)/g;
    return function (text) {
        return escapeHtml(text).replace(RE, function (m, com, str, qi, num, word) {
            if (com) return '<span class="tk-com">' + m + '</span>';
            if (str) return '<span class="tk-str">' + m + '</span>';
            if (qi) return '<span class="tk-qi">' + m + '</span>';
            if (num) return '<span class="tk-num">' + m + '</span>';
            if (word && KW.has(word.toUpperCase())) return '<span class="tk-kw">' + m + '</span>';
            return m;
        });
    };
})();

const highlightYAML = (function () {
    return function (text) {
        return escapeHtml(text).split('\n').map(function (line) {
            if (/^\s*#/.test(line)) return '<span class="tk-com">' + line + '</span>';
            return line.replace(/^(\s*)([\w.\-\/]+)(:)(\s*)(.*)$/, function (m, ind, key, colon, sp, val) {
                let v = val;
                if (/^(true|false|null|~)$/i.test(val)) v = '<span class="tk-bool">' + val + '</span>';
                else if (/^-?\d+(\.\d+)?$/.test(val)) v = '<span class="tk-num">' + val + '</span>';
                else if (val) v = '<span class="tk-str">' + val + '</span>';
                return ind + '<span class="tk-key">' + key + '</span>' + colon + sp + v;
            });
        }).join('\n');
    };
})();

/* ── global config status bar (topbar chips) ─────────────── */
async function renderConfigBar() {
    const bar = document.getElementById('config-bar');
    if (!bar) return;
    try {
        const st = await api.get('/api/v1/config/status');
        /* Endpoints are named by connection identity, not just dialect: the
           same dialect on another machine/user must not look identical. */
        const idText = (info) => (info && (info.label || info.type)) || '';
        const idTitle = (info) => {
            if (!info) return '';
            const parts = [];
            if (info.type) parts.push('类型 ' + info.type);
            if (info.ref) parts.push('数据源档案 ' + info.ref);
            if (info.user) parts.push('用户 ' + info.user);
            if (info.host) parts.push('主机 ' + info.host + (info.port ? ':' + info.port : ''));
            if (info.database) parts.push('库 ' + info.database);
            if (info.schema) parts.push('Schema ' + info.schema);
            return parts.join(' · ');
        };
        const chips = [];
        const targetId = idText(st.target) || st.target_dialect || '';
        chips.push('<span class="cfg-chip" title="' + escapeHtml(idTitle(st.target) || st.path || '') +
            '"><span class="dot ' + (st.metadata_loaded ? '' : 'off') + '"></span>' +
            (targetId ? '<b>' + escapeHtml(targetId) + '</b>' : '未配置') + '</span>');
        if (st.metadata_loaded) {
            chips.push('<span class="cfg-chip hide-sm">' + st.table_count + ' 张表</span>');
        }
        const sourceId = idText(st.source) || st.source_type || '';
        if (sourceId) {
            chips.push('<span class="cfg-chip hide-sm" title="' + escapeHtml(idTitle(st.source)) + '">源 <b>' +
                escapeHtml(sourceId) + '</b></span>');
        }
        chips.push('<div class="cfg-dd">'
            + '<button type="button" class="cfg-chip cfg-dd-toggle" id="cfg-dd-btn">选择配置 <span class="cfg-dd-caret">▾</span></button>'
            + '<div class="cfg-dd-panel" id="cfg-dd-panel" hidden>'
            +   '<a class="cfg-dd-item" href="#/config"><b>✎ 编辑当前配置</b></a>'
            +   '<div class="cfg-dd-sep"></div>'
            +   '<div class="cfg-dd-list" id="cfg-dd-list"><div class="cfg-dd-empty">加载中…</div></div>'
            + '</div></div>');
        bar.innerHTML = chips.join('');
        wireConfigDropdown(bar);
    } catch (e) { /* best-effort */ }
}

/* 「选择配置」下拉：配置库条目点击即加载为当前配置；列表最多显示 10 行，
   其余滚动查看。document 级的点击外部收起与路由切换收起只注册一次。 */
document.addEventListener('click', (e) => {
    const panel = document.getElementById('cfg-dd-panel');
    if (panel && !panel.hidden && !e.target.closest('.cfg-dd')) panel.hidden = true;
});
window.addEventListener('hashchange', () => {
    const panel = document.getElementById('cfg-dd-panel');
    if (panel) panel.hidden = true;
});

function wireConfigDropdown(bar) {
    const btn = bar.querySelector('#cfg-dd-btn');
    const panel = bar.querySelector('#cfg-dd-panel');
    const list = bar.querySelector('#cfg-dd-list');
    if (!btn || !panel || !list) return;
    btn.addEventListener('click', async (e) => {
        e.stopPropagation();
        panel.hidden = !panel.hidden;
        if (panel.hidden) return;
        list.innerHTML = '<div class="cfg-dd-empty">加载中…</div>';
        try {
            const items = await api.get('/api/v1/configs');
            if (!items || !items.length) {
                list.innerHTML = '<div class="cfg-dd-empty">配置库为空<br>到配置页上传，或把表单配置「存入配置库」</div>';
                return;
            }
            list.innerHTML = items.map(c => {
                const sub = [c.scenario, [c.source_type, c.target_type].filter(Boolean).join(' → ')]
                    .filter(Boolean).join(' · ');
                return '<button type="button" class="cfg-dd-item" data-name="' + escapeHtml(c.name) + '">'
                    + '<b>' + escapeHtml(c.name) + '</b>'
                    + (sub ? '<span class="sub">' + escapeHtml(sub) + '</span>' : '')
                    + '</button>';
            }).join('');
        } catch (err) {
            list.innerHTML = '<div class="cfg-dd-empty">加载失败：' + escapeHtml((err && err.message) || String(err)) + '</div>';
        }
    });
    panel.addEventListener('click', async (e) => {
        const item = e.target.closest('.cfg-dd-item[data-name]');
        if (!item) return;
        const name = item.dataset.name;
        panel.hidden = true;
        try {
            await api.post('/api/v1/configs/' + encodeURIComponent(name) + '/load', {});
            if (window.toast) window.toast.ok('已加载配置', name);
            renderConfigBar();
        } catch (err) {
            if (window.toast) window.toast.err('加载配置失败', (err && err.message) || String(err));
        }
    });
}
renderConfigBar();

/* ── sidebar version badge: live backend version, no hardcoded drift ── */
(async function renderSidebarVersion() {
    const el = document.getElementById('sidebar-ver');
    if (!el) return;
    try {
        const v = await api.get('/api/v1/version');
        if (v && v.version) el.textContent = 'v' + v.version + ' · console';
    } catch (e) { /* keep the bare placeholder on older backends */ }
})();

/* ── sidebar collapse + theme toggle wiring ──────────────── */
(function () {
    const btn = document.getElementById('collapse-btn');
    if (document.documentElement.classList.contains('pre-collapsed')) {
        document.body.classList.add('nav-collapsed');
        document.documentElement.classList.remove('pre-collapsed');
    }
    if (btn) {
        btn.addEventListener('click', () => {
            document.body.classList.toggle('nav-collapsed');
            try {
                localStorage.setItem('owl-nav', document.body.classList.contains('nav-collapsed') ? 'collapsed' : 'expanded');
            } catch (e) {}
        });
    }
    const tbtn = document.getElementById('theme-btn');
    if (tbtn) tbtn.addEventListener('click', () => theme.toggle());
})();

const tokenPrompt = {
    overlay: null,
    _mount() {
        if (this.overlay) return this.overlay;
        const overlay = document.createElement('div');
        const os = overlay.style;
        os.position = 'fixed';
        os.inset = '0';
        os.display = 'none';
        os.alignItems = 'center';
        os.justifyContent = 'center';
        os.background = 'rgba(0, 0, 0, 0.55)';
        os.zIndex = '1000';
        os.padding = '16px';
        overlay.innerHTML = ''
            + '<div class="panel auth-panel">'
            +   '<h2>需要访问令牌</h2>'
            +   '<p>当前服务已启用令牌鉴权，请输入访问令牌以继续。</p>'
            +   '<input class="auth-input" type="password" placeholder="Bearer 令牌" spellcheck="false" autocomplete="off">'
            +   '<div class="auth-actions">'
            +     '<button class="btn-ghost auth-cancel" type="button">取消</button>'
            +     '<button class="btn-primary auth-submit" type="button">确定</button>'
            +   '</div>'
            + '</div>';
        const input = overlay.querySelector('.auth-input');
        const is = input.style;
        is.display = 'block';
        is.width = '100%';
        is.boxSizing = 'border-box';
        is.margin = '12px 0';
        is.padding = '10px 12px';
        const actions = overlay.querySelector('.auth-actions');
        actions.style.display = 'flex';
        actions.style.justifyContent = 'flex-end';
        actions.style.gap = '10px';
        document.body.appendChild(overlay);

        const submit = overlay.querySelector('.auth-submit');
        const cancel = overlay.querySelector('.auth-cancel');
        submit.addEventListener('click', () => this._submit(input.value));
        cancel.addEventListener('click', () => this.hide());
        input.addEventListener('keydown', (e) => {
            if (e.key === 'Enter') this._submit(input.value);
            if (e.key === 'Escape') this.hide();
        });
        this.overlay = overlay;
        return overlay;
    },
    _submit(token) {
        token = (token || '').trim();
        if (!token) {
            if (window.toast) window.toast.warn('请输入访问令牌', '');
            return;
        }
        if (window.api) window.api.setToken(token);
        this.hide();
        window.location.reload();
    },
    show() {
        const overlay = this._mount();
        overlay.style.display = 'flex';
        const input = overlay.querySelector('.auth-input');
        if (input) { input.value = ''; setTimeout(() => input.focus(), 0); }
    },
    hide() {
        if (this.overlay) this.overlay.style.display = 'none';
    }
};
/* Exposed on window so the SPA (router.js) and SSR pages share one prompt. */
window.authPrompt = tokenPrompt;

/* ── auth: prompt when backend rejects the token ──────────── */
window.addEventListener('owl-auth-required', () => {
    if (window.authPrompt) window.authPrompt.show();
});

/* ── jobUI: start / stream / cancel a job ────────────────── */
const jobUI = {
    jobId: null,
    ws: null,
    logEl: null,
    onComplete: null,
    /* Views may override to react to raw progress messages (e.g. stage events). */
    onEvent: null,

    bind(logSelector) { this.logEl = document.querySelector(logSelector); },

    async start(endpoint, body) {
        const resp = await api.post(endpoint, body || {});
        this.jobId = resp.job_id;
        const badge = document.getElementById('job-id-badge');
        if (badge) badge.textContent = resp.job_id;
        const panel = document.getElementById('progress-panel');
        if (panel) panel.style.display = 'block';
        const start = document.getElementById('btn-start');
        const cancel = document.getElementById('btn-cancel');
        if (start) start.style.display = 'none';
        if (cancel) cancel.style.display = 'inline-flex';
        this.logLine('info', '任务已启动', resp.job_id);
        /* The job is already running server-side; a progress-stream problem
           must not reject start() and make the caller report a false failure. */
        try { this.connect(resp.job_id); }
        catch (e) { this.logLine('warn', '进度连接失败，可稍后在任务页查看', e && e.message || ''); }
        return resp;
    },

    async cancel() {
        if (!this.jobId) return;
        await api.del('/api/v1/jobs/' + this.jobId);
        this.logLine('warn', '已发送取消请求', '');
    },

    connect(jobId) {
        this._settled = false;
        this._lastErr = '';
        this.ws = new WebSocket(api.wsURL('/api/v1/jobs/' + jobId + '/ws'));
        this.ws.onmessage = (e) => {
            let m;
            try { m = JSON.parse(e.data); } catch (err) { return; }
            if (m.type === 'progress') {
                if (m.event === 'stage') {
                    this.logLine('dim', '阶段', m.message || '');
                } else {
                    const tbl = ((m.schema || '') + (m.table ? '.' + m.table : '')).trim();
                    const hasRows = m.rows !== undefined && m.rows !== null;
                    const detail = [];
                    if (tbl && hasRows) {
                        detail.push(m.rows + ' rows');
                        /* Keep the reason on failed/skipped table events. */
                        if (m.message && /error|fail|skip/i.test(m.event + ' ' + m.message)) detail.push(m.message);
                    } else if (m.message) {
                        /* Job-level events (warning, fatal error) carry the text. */
                        detail.push(m.message);
                    }
                    if (/error|fail/i.test(m.event || '')) this._lastErr = m.message || '';
                    this.logLine('info', m.event + (tbl ? '  ' + tbl : ''), detail.join(' · '));
                }
                if (this.onEvent) this.onEvent(m);
            } else if (m.type === 'complete') {
                const partial = m.status === 'completed_with_errors';
                this.logLine(partial ? 'warn' : 'ok', partial ? '任务完成（部分表失败）' : '任务完成', m.status || '');
                if (partial) toast.warn('任务完成（部分表失败）', '请在任务详情查看失败的表');
                else toast.ok('任务完成', m.status || '');
                this.finish(partial ? 'completed_with_errors' : 'completed');
                if (this.onComplete) this.onComplete(this.jobId);
            } else if (m.type === 'cancelled') {
                this.logLine('warn', '任务已取消', '');
                toast.warn('任务已取消', '');
                this.finish('cancelled');
            } else if (m.type === 'error') {
                const reason = m.error || '';
                /* The reason usually already arrived as an error progress event. */
                const alreadyShown = reason !== '' && reason === this._lastErr;
                this.logLine('err', reason ? (alreadyShown ? '任务失败' : reason) : '任务执行失败（详情见任务页）', '');
                toast.err('任务失败', reason || '');
                this.finish('failed');
            }
        };
        /* The server closes the socket right after the terminal frame, which
           some browsers report as an error; only warn if the job never
           reached a terminal state. */
        this.ws.onerror = () => { if (!this._settled) this.logLine('warn', '进度连接异常，任务仍在后台运行', ''); };
        this.ws.onclose = () => this.logLine('dim', '连接关闭', '');
    },

    /* status is passed by the terminal frames ('completed'|'cancelled'|'failed')
       so views can render the outcome; the kernel itself just tears down. */
    finish(status) {
        this._settled = true;
        const start = document.getElementById('btn-start');
        const cancel = document.getElementById('btn-cancel');
        if (start) start.style.display = 'inline-flex';
        if (cancel) cancel.style.display = 'none';
        if (this.ws) this.ws.close();
    },

    /* structured terminal line: [tag] message  detail */
    logLine(kind, msg, detail) {
        if (!this.logEl) return;
        const line = document.createElement('span');
        line.className = 'term-line';
        const time = new Date().toTimeString().slice(0, 8);
        line.innerHTML = '<span class="ln-dim">' + time + '</span>  ' +
            '<span class="ln-' + kind + '">' + escapeHtml(msg) + '</span>' +
            (detail ? '  <span class="ln-dim">' + escapeHtml(String(detail)) + '</span>' : '');
        this.logEl.appendChild(line);
        this.logEl.scrollTop = this.logEl.scrollHeight;
    },

    log(text) { this.logLine('info', text, ''); }
};

/* ── renderGenFiles: file tabs + highlighted SQL preview ─── */
function renderGenFiles(files, listEl, previewEl) {
    listEl.innerHTML = '';
    if (!files || files.length === 0) {
        previewEl.innerHTML = '<span class="ln-dim">（无输出文件）</span>';
        return;
    }
    files.forEach((f, i) => {
        const btn = document.createElement('button');
        btn.type = 'button';
        btn.className = 'file-tab' + (i === 0 ? ' active' : '');
        btn.textContent = f.name;
        btn.addEventListener('click', () => {
            listEl.querySelectorAll('.file-tab').forEach(b => b.classList.remove('active'));
            btn.classList.add('active');
            previewEl.innerHTML = highlightSQL(f.content || '');
        });
        listEl.appendChild(btn);
    });
    previewEl.innerHTML = highlightSQL(files[0].content || '');
}

/* expose kernel globals to window so strict ES modules can use them */
window.api = api;
window.theme = theme;
window.toast = toast;
window.jobUI = jobUI;
window.highlightSQL = highlightSQL;
window.highlightYAML = highlightYAML;
window.humanSize = humanSize;
window.escapeHtml = escapeHtml;
window.renderGenFiles = renderGenFiles;
window.refreshConfigBar = renderConfigBar;
