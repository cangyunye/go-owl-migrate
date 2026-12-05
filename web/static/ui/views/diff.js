/* owl-migrate SPA · diff view (ES module)
   ============================================================
   Two routes share this module:
     #/diff         pick two databases of the same family and start a
                    compare (diffStart.js)
     #/diff/<job>   browse a compare job — KPI strip, table list, drill-down
                    (diffDetail.js), sync picked rows or tables to either
                    side, report downloads, sync history.

   Everything shown is read from the compare's diff.db through
   /api/v1/diff/*; a statement only ever runs in the worker the master
   spawns, and only after its plan was previewed and confirmed here.
   ============================================================ */
import { statusBadge, escapeHtml, modalFocus } from '../util.js';
import { renderStart } from './diffStart.js';
import { createDetail } from './diffDetail.js';
import { STATUS_LABEL, ISSUE_LABEL, isActive, n, enc, esc, syncSummary, syncTone } from './diffShared.js';

const PAGE = 50;
const TO_NAME = { right: '右库', left: '左库', merge: '左右两库' };
const ATTENTION = ['SCHEMA_DIFF', 'NO_KEY', 'KEY_MISMATCH', 'FAILED', 'INTERRUPTED', 'PENDING', 'SKIPPED'];
let confirmEsc = null;

export function render(root /*Element*/, params) {
    const jobId = params && params[0] ? decodeURIComponent(params[0]) : '';
    document.body.classList.remove('modal-open');
    if (jobId) return renderReport(root, jobId);
    renderStart(root);
    return function cleanup() {
        if (confirmEsc) document.removeEventListener('keydown', confirmEsc);
    };
}

/* ── #/diff/<job> ──────────────────────────────────────────── */

function skeleton(jobId) {
    return ''
        + '<div class="page-head reveal" style="--i:0">'
        +   '<div>'
        +     '<div class="overline">执行 · 差异比对</div>'
        +     '<h1>差异比对</h1>'
        +     '<p class="subtitle" id="diff-sub">加载比对结果…</p>'
        +   '</div>'
        +   '<div class="panel-actions">'
        +     '<a class="btn-ghost btn-sm" href="#/diff">新比对</a>'
        +     '<button class="btn-ghost btn-sm" id="diff-rejob" type="button" style="display:none">重新比对</button>'
        +     '<button class="btn-ghost btn-sm" id="diff-resume" type="button" style="display:none">继续比对</button>'
        +     '<a class="btn-ghost btn-sm" id="diff-joblink" href="#/jobs/' + enc(jobId) + '">任务详情</a>'
        +     '<button class="btn-danger btn-sm" id="btn-cancel" type="button" style="display:none">取消</button>'
        +     '<span id="diff-status" class="status-msg"></span>'
        +   '</div>'
        + '</div>'
        + '<div class="panel reveal" style="--i:1;display:none" id="diff-progress">'
        +   '<div class="panel-head"><span class="panel-title">比对进度</span><span class="live-dot"></span></div>'
        +   '<div id="progress-log" class="term" role="log" aria-live="polite"></div>'
        + '</div>'
        + '<div class="summary-strip reveal" style="--i:2" id="diff-kpis"></div>'
        + '<div id="diff-warnings"></div>'
        + '<div class="panel reveal" style="--i:3">'
        +   '<div class="panel-head">'
        +     '<span class="panel-title">表清单 <span class="badge badge-accent" id="diff-tcount"></span></span>'
        +     '<div class="panel-actions">'
        +       '<select id="sync-to" title="整表同步的去向">'
        +         '<option value="right">→ 同步到右库</option>'
        +         '<option value="left">→ 同步到左库</option>'
        +         '<option value="merge">⇄ 双向合并</option>'
        +       '</select>'
        +       '<button class="btn-ghost btn-sm" id="sync-selected" type="button">同步勾选的表</button>'
        +       '<button class="btn-ghost btn-sm" id="sync-all" type="button">全部差异</button>'
        +     '</div>'
        +   '</div>'
        +   '<div class="diff-syncbar">'
        +     '<label class="check"><input type="checkbox" id="opt-allow-delete"> 允许删除</label>'
        +     '<label>合并策略 <select id="opt-conflict">'
        +       '<option value="left">冲突取左库</option><option value="right">冲突取右库</option><option value="newer">取较新的一侧</option>'
        +     '</select></label>'
        +     '<input type="text" id="opt-newer-col" class="mono" placeholder="较新判定列，如 updated_at" spellcheck="false" autocomplete="off" style="display:none">'
        +     '<label>出错时 <select id="opt-on-error"><option value="stop">停止（默认）</option><option value="skip_row">跳过该行继续</option></select></label>'
        +     '<label class="check"><input type="checkbox" id="opt-sql"> 只生成 SQL 脚本（不写库）</label>'
        +   '</div>'
        +   '<div class="meta-toolbar">'
        +     '<select id="tbl-filter">'
        +       '<option value="all">全部状态</option><option value="diff">有数据差异</option><option value="one">仅单侧有表</option>'
        +       '<option value="attention">结构不同 / 无键 / 未完成</option><option value="clean">一致</option>'
        +     '</select>'
        +     '<input type="text" id="tbl-text" class="mono" placeholder="筛选表名…" spellcheck="false" autocomplete="off">'
        +     '<span class="field-help" id="tbl-selinfo" style="margin:0"></span>'
        +   '</div>'
        +   '<table class="data-table diff-tables">'
        +     '<thead><tr>'
        +       '<th><input type="checkbox" id="tbl-check-all" title="勾选本页可同步的表"></th>'
        +       '<th>表</th><th>状态</th><th>比对键</th><th class="num">左行数</th><th class="num">右行数</th>'
        +       '<th class="num">仅左库有</th><th class="num">仅右库有</th><th class="num">值不同</th>'
        +       '<th>同步情况</th><th></th>'
        +     '</tr></thead>'
        +     '<tbody id="diff-tbody"></tbody>'
        +   '</table>'
        +   '<div class="pager" id="tbl-pager" style="display:none"><span class="field-help" id="tbl-pinfo" style="margin:0"></span>'
        +     '<button class="btn-ghost btn-sm" id="tbl-prev" type="button">上一页</button>'
        +     '<button class="btn-ghost btn-sm" id="tbl-next" type="button">下一页</button>'
        +   '</div>'
        + '</div>'
        + '<div class="panel reveal" style="--i:4;display:none" id="diff-detail"></div>'
        + '<div class="diff-bottom">'
        +   '<div class="panel reveal" style="--i:5"><div class="panel-head"><span class="panel-title">报告下载</span></div>'
        +     '<div id="diff-downloads"></div></div>'
        +   '<div class="panel reveal" style="--i:5"><div class="panel-head"><span class="panel-title">同步记录</span></div>'
        +     '<div id="diff-syncs"></div></div>'
        + '</div>'
        + '<div class="dsn-modal-overlay" id="diff-confirm">'
        +   '<div class="dsn-modal" role="dialog" aria-modal="true" aria-labelledby="diff-confirm-title">'
        +     '<div class="dsn-modal-head"><h3 id="diff-confirm-title">确认同步</h3>'
        +       '<button type="button" class="btn-ghost dsn-modal-x" id="diff-confirm-x" aria-label="关闭">×</button></div>'
        +     '<div class="dsn-modal-body" id="diff-confirm-body"></div>'
        +     '<div class="dsn-modal-actions">'
        +       '<button type="button" class="btn-ghost" id="diff-confirm-cancel">取消</button>'
        +       '<button type="button" class="btn-primary" id="diff-confirm-go">确认</button>'
        +     '</div>'
        +   '</div>'
        + '</div>';
}

function renderReport(root, jobId) {
    root.innerHTML = skeleton(jobId);
    const q = sel => root.querySelector(sel);
    const base = () => '/api/v1/diff/' + enc(jobId);
    const confirmFocus = modalFocus(q('#diff-confirm'));

    let pollTimer = null;
    let report = null;
    let filter = 'all', textFilter = '', pageNo = 1;
    const pickedTables = new Set();
    let tracked = null;      // { id, kind } — a job started here and still running
    let modalReq = null;
    let failReason = null;   // why the compare job stopped, once looked up

    const show = (msg, kind) => {
        const el = q('#diff-status');
        el.textContent = msg;
        el.className = 'status-msg' + (kind ? ' ' + kind : '');
    };

    const detail = createDetail(q('#diff-detail'), { jobId, planAndConfirm });

    /* ── polling: the compare job and whatever was started here ── */

    function ensurePolling() {
        if (!pollTimer) pollTimer = setInterval(tick, 2000);
    }

    function stopPolling() {
        if (pollTimer) clearInterval(pollTimer);
        pollTimer = null;
    }

    /* The compare is running while its own job is, or while a job that
       continues it is (a stopped compare is resumed into this job's database). */
    const compareActive = () => (tracked && tracked.kind === 'compare')
        || !!(report && report.job && isActive(report.job.status));

    async function tick() {
        if (!root.isConnected) {
            stopPolling();
            return;
        }
        try {
            if (compareActive()) await loadReport();
            if (tracked) {
                const job = await window.api.get('/api/v1/jobs/' + enc(tracked.id));
                if (isActive(job.status)) return;
                const done = tracked;
                tracked = null;
                await loadReport();
                await detail.refresh();
                notifyDone(done, job.status);
                show('', '');
            }
        } catch (e) { /* the next tick retries */ }
        if (!tracked && !compareActive()) stopPolling();
    }

    function notifyDone(done, status) {
        const what = done.kind === 'sync' ? '同步任务 ' + done.id : '比对任务 ' + done.id;
        if (status === 'completed') window.toast.ok(done.kind === 'sync' ? '同步完成' : '比对完成', what);
        else if (status === 'completed_with_errors') window.toast.warn(done.kind === 'sync' ? '同步完成（部分失败）' : '比对完成（部分表失败）', what + ' · 见任务详情');
        else if (status === 'failed') window.toast.err(done.kind === 'sync' ? '同步失败' : '比对失败', what + ' · 见任务详情');
        else window.toast.warn('任务已' + (status === 'cancelled' ? '取消' : '中断'), what);
    }

    /* ── the report ── */

    async function loadReport() {
        const rep = await window.api.get(base());
        if (!root.isConnected) return;
        if (rep.resume_of) {
            // A continued compare writes into the job it continues.
            location.hash = '#/diff/' + enc(rep.resume_of);
            return;
        }
        const wasActive = compareActive();
        report = rep;
        /* Opened while a job that continues this compare runs: follow it. */
        const running = (rep.continuations || []).find(c => isActive(c.status));
        if (!tracked && running) tracked = { id: running.job_id, kind: 'compare' };
        renderAll();
        if (compareActive()) {
            ensurePolling();
            if (!wasActive) attachProgress();
        } else if (wasActive) {
            q('#diff-progress').style.display = 'none';
            notifyDone({ kind: 'compare', id: jobId }, rep.job.status);
        }
    }

    /* attachProgress streams the worker's events into the log while it runs. */
    function attachProgress() {
        const ui = window.jobUI;
        q('#diff-progress').style.display = '';
        ui.jobId = jobId;
        ui.bind('#progress-log');
        ui.logLine('info', '比对任务运行中', jobId);
        try { ui.connect(jobId); } catch (e) { /* polling still refreshes */ }
    }

    function renderAll() {
        renderHead();
        renderKpis();
        renderTables();
        renderDownloads();
        renderSyncs();
    }

    function renderHead() {
        const job = (report && report.job) || {};
        const sub = q('#diff-sub');
        if (!report.ready) {
            sub.textContent = report.resume_of ? '' : (isActive(job.status) ? '比对任务运行中，等待结果…' : '该任务没有比对结果');
        } else {
            sub.innerHTML = '左库（基库）<b>' + escapeHtml(report.left.label || report.left.type || '—') + '</b>'
                + ' &nbsp;⇄&nbsp; 右库 <b>' + escapeHtml(report.right.label || report.right.type || '—') + '</b>'
                + ' &nbsp;' + statusBadge(job.status)
                + ' &nbsp;比对结果 <b>' + escapeHtml(report.status || '—') + '</b>';
        }
        /* What the page shows is the latest job that wrote this database. */
        const last = (report.continuations || []).slice(-1)[0];
        const status = (tracked && tracked.kind === 'compare') ? 'running' : (last ? last.status : job.status);
        const live = isActive(status);
        const stopped = ['interrupted', 'cancelled', 'failed'].indexOf(status) >= 0;
        q('#diff-rejob').style.display = live ? 'none' : '';
        q('#diff-resume').style.display = (stopped && report.ready) ? '' : 'none';
        q('#btn-cancel').style.display = live ? '' : 'none';
        q('#diff-status').textContent = tracked ? (tracked.kind === 'sync' ? '同步任务 ' : '比对任务 ') + tracked.id + ' 运行中…' : '';
        if (report.ready) {
            sub.innerHTML = sub.innerHTML.replace(statusBadge(job.status), statusBadge(status));
        }
        renderWarnings(job);
    }

    function renderWarnings(job) {
        const el = q('#diff-warnings');
        let html = ((report && report.warnings) || []).map(w => '<div class="field-note">⚠ ' + escapeHtml(w) + '</div>').join('');
        if (job.status === 'failed' && report && report.ready) {
            html += '<div class="field-note">⚠ 比对任务失败' + (failReason ? '：' + escapeHtml(failReason) : '') + '，已完成部分的结果如下。</div>';
            if (failReason === null) failureReason();
        }
        el.innerHTML = html;
    }

    /* failureReason finds the worker's last error message for the page. */
    async function failureReason() {
        try {
            const events = await window.api.get('/api/v1/jobs/' + enc(jobId) + '/events') || [];
            const errs = events.filter(e => /error|fatal/i.test(e.event_type || ''));
            failReason = errs.length ? (errs[errs.length - 1].message || '') : '';
        } catch (e) {
            failReason = '';
        }
        if (root.isConnected && report) renderWarnings(report.job || {});
    }

    function renderKpis() {
        const el = q('#diff-kpis');
        if (!report.ready) {
            el.innerHTML = '';
            return;
        }
        const t = report.totals || {};
        const kv = (label, value, cls) => '<div><div class="summary-kv-k">' + label + '</div>'
            + '<div class="summary-kv-v' + (cls ? ' ' + cls : '') + '">' + value + '</div></div>';
        el.innerHTML = ''
            + kv('比对表', n(t.tables))
            + kv('一致', n(t.equal), 'st-ok')
            + kv('有数据差异', n(t.different + t.only_left_tables + t.only_right_tables), (t.different + t.only_left_tables + t.only_right_tables) ? 'st-warn' : '')
            + kv('仅左库有的行', n(t.only_left_rows))
            + kv('仅右库有的行', n(t.only_right_rows))
            + kv('值不同的行', n(t.modified_rows))
            + kv('结构不同 / 无键', n(t.schema_diff + t.no_key))
            + kv('失败 / 中断', n(t.failed), t.failed ? 'st-fail' : '');
    }

    /* ── the table list ── */

    function visibleTables() {
        let list = (report && report.tables) || [];
        if (filter === 'diff') list = list.filter(t => t.status === 'DIFFERENT');
        else if (filter === 'one') list = list.filter(t => t.status === 'ONLY_LEFT' || t.status === 'ONLY_RIGHT');
        else if (filter === 'attention') list = list.filter(t => ATTENTION.indexOf(t.status) >= 0);
        else if (filter === 'clean') list = list.filter(t => t.status === 'EQUAL');
        if (textFilter) list = list.filter(t => t.table_key.toLowerCase().indexOf(textFilter) >= 0);
        return list;
    }

    function tableRow(t) {
        const key = esc(t.table_key);
        const syncable = t.diff_stored > 0;
        const tone = { EQUAL: 'st-ok', DIFFERENT: 'st-warn', FAILED: 'st-fail', INTERRUPTED: 'st-warn', PENDING: 'st-run' }[t.status] || '';
        const notes = (t.schema_issues || [])
            .filter(is => is.severity !== 'info')
            .map(is => (is.column ? is.column + '：' : '') + (ISSUE_LABEL[is.kind] || is.kind) + ' — ' + is.message)
            .concat(t.warnings || []);
        if (t.error) notes.push('错误：' + t.error);
        let html = '<tr data-key="' + key + '">'
            + '<td>' + (syncable
                ? '<input type="checkbox" class="tbl-pick" data-key="' + key + '"' + (pickedTables.has(t.table_key) ? ' checked' : '') + '>'
                : '') + '</td>'
            + '<td class="mono" style="font-weight:600"><a href="#" class="tbl-open" data-key="' + key + '">' + escapeHtml(t.table_key) + '</a>'
            + (t.right_table && t.right_table !== t.table_key
                ? '<div class="field-help">右库 ' + escapeHtml(t.right_table) + '</div>'
                : '')
            + '</td>'
            + '<td><span class="' + tone + '">' + escapeHtml(STATUS_LABEL[t.status] || t.status) + '</span></td>'
            + '<td class="mono">' + escapeHtml((t.key_columns || []).join(', ') || '—') + '</td>'
            + '<td class="num">' + n(t.left_rows) + '</td><td class="num">' + n(t.right_rows) + '</td>'
            + '<td class="num diff-nleft">' + n(t.only_left) + '</td>'
            + '<td class="num diff-nright">' + n(t.only_right) + '</td>'
            + '<td class="num diff-nmod">' + n(t.modified) + '</td>'
            + '<td class="diff-synccell"><span class="' + syncTone(t.sync_counts) + '">' + (syncable ? escapeHtml(syncSummary(t.sync_counts)) : '—') + '</span></td>'
            + '<td><a href="#" class="btn-ghost btn-sm tbl-open" data-key="' + key + '">详情</a></td>'
            + '</tr>';
        if (notes.length) {
            html += '<tr class="diff-notice"><td></td><td colspan="10">' + notes.map(x => '· ' + escapeHtml(x)).join('<br>') + '</td></tr>';
        }
        return html;
    }

    function renderTables() {
        const tbody = q('#diff-tbody');
        const emptyRow = text => '<tr><td colspan="11" class="lib-empty" style="text-align:center;color:var(--text-3);padding:18px">' + text + '</td></tr>';
        const ready = report && report.ready;
        const list = ready ? visibleTables() : [];
        const total = ready ? (report.tables || []).length : 0;
        const pages = Math.max(1, Math.ceil(list.length / PAGE));
        if (pageNo > pages) pageNo = pages;
        const rows = list.slice((pageNo - 1) * PAGE, pageNo * PAGE);
        q('#diff-tcount').textContent = ready ? (list.length === total ? String(total) : list.length + ' / ' + total) : '—';
        tbody.innerHTML = !ready
            ? emptyRow('比对任务尚未产出结果…')
            : (rows.map(tableRow).join('') || emptyRow('没有符合筛选条件的表'));
        const pager = q('#tbl-pager');
        pager.style.display = list.length > PAGE ? '' : 'none';
        q('#tbl-pinfo').textContent = '共 ' + list.length + ' 张 · 第 ' + pageNo + '/' + pages + ' 页';
        q('#tbl-prev').disabled = pageNo <= 1;
        q('#tbl-next').disabled = pageNo >= pages;
        const all = q('#tbl-check-all');
        const page = rows.filter(t => t.diff_stored > 0);
        all.disabled = !page.length;
        all.checked = page.length > 0 && page.every(t => pickedTables.has(t.table_key));
        selInfo();
    }

    function selInfo() {
        const keys = Array.from(pickedTables).filter(k => (report.tables || []).some(t => t.table_key === k && t.diff_stored > 0));
        q('#tbl-selinfo').textContent = keys.length ? '已勾选 ' + keys.length + ' 张可同步的表' : '';
        return keys;
    }

    /* ── syncing ── */

    function settings() {
        return {
            allow_delete: q('#opt-allow-delete').checked,
            conflict: q('#opt-conflict').value,
            newer_col: q('#opt-newer-col').value.trim(),
            on_error: q('#opt-on-error').value,
            sql: q('#opt-sql').checked,
        };
    }

    /* buildRequest is the body of the preview and of the start endpoint.
       wholeTable: only what a previous sync left open is applied — a table
       picked as a whole must not count its finished rows again. */
    function buildRequest(to, selection, wholeTable) {
        const s = settings();
        const req = { source: jobId, to: to, selection: selection };
        if (wholeTable) req.pending_only = true;
        if (s.allow_delete) req.allow_delete = true;
        if (s.sql) req.sql = true;
        if (s.on_error !== 'stop') req.on_error = s.on_error;
        if (to === 'merge') {
            req.conflict = s.conflict;
            if (s.conflict === 'newer') req.newer_column = s.newer_col;
        }
        return req;
    }

    async function planAndConfirm(req) {
        req.source = jobId; // the drill-down panel only knows the table and the rows
        if (!report || !report.ready) {
            window.toast.warn('比对结果尚未就绪', '等比对任务完成后再同步');
            return;
        }
        let pv;
        try {
            pv = await window.api.post(base() + '/sync/preview', req);
        } catch (e) {
            window.toast.err('无法同步', (e && e.message) || '');
            return;
        }
        const tables = (pv.plan && pv.plan.tables) || [];
        if (!tables.length) {
            window.toast.warn('没有可同步的差异', '所选范围内没有待处理的差异');
            return;
        }
        modalReq = req;
        renderConfirm(req, pv);
        q('#diff-confirm').classList.add('open');
        document.body.classList.add('modal-open');
        confirmFocus.open();
        q('#diff-confirm-go').focus();
    }

    function renderConfirm(req, pv) {
        const plan = pv.plan;
        const tables = (plan && plan.tables) || [];
        const row = (label, value) => '<div class="confirm-row"><span class="confirm-label">' + label + '</span><span class="confirm-value">' + value + '</span></div>';
        const note = (text, danger) => '<div class="field-note' + (danger ? ' diff-note-danger' : '') + '">' + text + '</div>';
        const dest = req.to === 'right' ? pv.right.label : (req.to === 'left' ? pv.left.label : pv.left.label + ' &nbsp;⇄&nbsp; ' + pv.right.label);
        let html = row('写入目标', '<b>' + TO_NAME[req.to] + '</b> ' + escapeHtml(dest));
        html += row('方式', req.sql ? '只生成 SQL 脚本，不写数据库' : '直接执行：写前复核目标行，回滚 SQL 随任务保存');
        html += row('语句', '插入 ' + n(plan.inserts) + ' · 更新 ' + n(plan.updates) + ' · 删除 ' + n(plan.deletes)
            + (plan.skipped_deletes ? ' · <span class="st-warn">拒绝删除 ' + n(plan.skipped_deletes) + '</span>' : ''));
        html += '<table class="data-table diff-plan"><thead><tr><th>表</th><th>方向</th><th class="num">插入</th>'
            + '<th class="num">更新</th><th class="num">删除</th><th class="num">拒绝删除</th></tr></thead><tbody>';
        tables.forEach(t => {
            const dir = { l2r: '→ 右库', r2l: '→ 左库', newer: '取较新一侧' }[t.direction] || t.direction;
            html += '<tr><td class="mono">' + escapeHtml(t.table_key) + '</td><td>' + escapeHtml(dir) + '</td>'
                + '<td class="num">' + n(t.inserts) + '</td><td class="num">' + n(t.updates) + '</td>'
                + '<td class="num">' + n(t.deletes) + '</td><td class="num">' + n(t.skipped_deletes) + '</td></tr>';
            (t.notices || []).forEach(x => { html += '<tr class="diff-notice"><td colspan="6">· ' + escapeHtml(x) + '</td></tr>'; });
        });
        html += '</tbody></table>';
        if (plan.skipped_deletes) html += note('⚠ ' + n(plan.skipped_deletes) + ' 条删除会被跳过：未勾选「允许删除」。');
        if (plan.deletes && !req.sql) html += note('⚠ 将在目标库执行 ' + n(plan.deletes) + ' 条 DELETE；这些行当前的值先写进回滚脚本。', true);
        if (req.to === 'merge') html += note('双向合并只补齐两侧缺失的行、按策略处理值不同的行，不删除任何数据。');
        const body = q('#diff-confirm-body');
        body.innerHTML = html;
        const go = q('#diff-confirm-go');
        go.className = plan.deletes ? 'btn-danger' : 'btn-primary';
        go.textContent = req.sql ? '生成 SQL 脚本' : (req.to === 'merge' ? '确认双向合并' : '确认同步到' + TO_NAME[req.to]);
        q('#diff-confirm-title').textContent = req.sql ? '确认生成同步脚本' : '确认同步';
    }

    function closeConfirm() {
        q('#diff-confirm').classList.remove('open');
        document.body.classList.remove('modal-open');
        confirmFocus.close();
    }

    async function startSync(req) {
        try {
            const resp = await window.api.post('/api/v1/diff-sync', req);
            tracked = { id: resp.job_id, kind: 'sync' };
            show('同步任务 ' + resp.job_id + ' 运行中…', '');
            ensurePolling();
            renderSyncs();
        } catch (e) {
            window.toast.err('同步启动失败', (e && e.message) || '');
        }
    }

    /* ── reports and the sync panel ── */

    function renderDownloads() {
        const el = q('#diff-downloads');
        const job = (report && report.job) || {};
        if (!report.ready || isActive(job.status)) {
            el.innerHTML = '<div class="field-help">比对完成后可下载</div>';
            return;
        }
        const link = (fmt, label) => '<a class="btn-ghost btn-sm" href="'
            + window.api.downloadURL(base() + '/report/download?format=' + fmt) + '">' + label + '</a>';
        el.innerHTML = '<div class="diff-links">' + link('html', 'HTML 报告') + link('json', 'JSON') + link('xlsx', 'Excel')
            + link('csv', 'CSV 汇总') + link('rows', 'CSV 差异明细') + '</div>'
            + '<div class="field-help">同步任务的回滚脚本与 SQL 脚本在它的任务详情里下载。</div>';
    }

    function renderSyncs() {
        const el = q('#diff-syncs');
        const jobs = ((report && report.sync_jobs) || []).slice().reverse();
        let html = '';
        if (tracked) {
            html += '<div class="status-msg">任务 <a class="mono" href="#/jobs/' + enc(tracked.id) + '">' + escapeHtml(tracked.id) + '</a> 运行中…</div>';
        }
        if (jobs.length) {
            html += '<table class="data-table"><thead><tr><th>同步任务</th><th>去向</th><th>方式</th><th>状态</th><th>创建</th></tr></thead><tbody>';
            jobs.forEach(j => {
                html += '<tr><td class="mono"><a href="#/jobs/' + enc(j.job_id) + '">' + escapeHtml(j.job_id) + '</a></td>'
                    + '<td>' + TO_NAME[j.to] + '</td><td>' + (j.sql ? 'SQL 脚本' : '直接执行') + '</td>'
                    + '<td>' + statusBadge(j.status) + '</td>'
                    + '<td class="mono">' + escapeHtml((j.created_at || '').replace('T', ' ').slice(0, 19)) + '</td></tr>';
            });
            html += '</tbody></table>';
        } else if (!tracked) {
            html += '<div class="field-help">尚无同步任务</div>';
        }
        html += '<div id="diff-history"><div class="field-help">同步历史加载中…</div></div>';
        el.innerHTML = html;
        if (!report || !report.ready) {
            q('#diff-history').innerHTML = '';
            return;
        }
        window.api.get(base() + '/sync/history?limit=50').then(log => {
            if (!root.isConnected || !q('#diff-history')) return;
            const entries = log || [];
            q('#diff-history').innerHTML = entries.length
                ? '<div class="field-help" style="margin-top:12px">逐行记录（最近 ' + entries.length + ' 条）</div>'
                    + '<table class="data-table"><thead><tr><th>时间</th><th>表</th><th>差异行</th><th>动作</th><th>结果</th><th>说明</th></tr></thead><tbody>'
                    + entries.map(x => '<tr><td class="mono">' + escapeHtml(x.created_at) + '</td><td class="mono">' + escapeHtml(x.table_key)
                        + '</td><td class="num">' + n(x.row_id) + '</td><td class="mono">' + escapeHtml(x.direction) + ' ' + escapeHtml(x.action) + '</td>'
                        + '<td>' + syncBadge(x.action) + '</td><td class="field-help" style="margin:0">' + escapeHtml(x.detail) + '</td></tr>').join('')
                    + '</tbody></table>'
                : '';
        }).catch(() => { if (q('#diff-history')) q('#diff-history').innerHTML = ''; });
    }

    /* ── wiring ── */

    q('#tbl-filter').addEventListener('change', e => { filter = e.target.value; pageNo = 1; renderTables(); });
    let textTimer = null;
    q('#tbl-text').addEventListener('input', e => {
        clearTimeout(textTimer);
        const value = e.target.value;
        textTimer = setTimeout(() => { if (root.isConnected) { textFilter = value.trim().toLowerCase(); pageNo = 1; renderTables(); } }, 200);
    });
    q('#tbl-prev').addEventListener('click', () => { pageNo--; renderTables(); });
    q('#tbl-next').addEventListener('click', () => { pageNo++; renderTables(); });
    q('#tbl-check-all').addEventListener('change', e => {
        visibleTables().slice((pageNo - 1) * PAGE, pageNo * PAGE).forEach(t => {
            if (t.diff_stored <= 0) return;
            if (e.target.checked) pickedTables.add(t.table_key); else pickedTables.delete(t.table_key);
        });
        renderTables();
    });
    q('#diff-tbody').addEventListener('change', e => {
        const cb = e.target.closest('.tbl-pick');
        if (!cb) return;
        if (cb.checked) pickedTables.add(cb.dataset.key); else pickedTables.delete(cb.dataset.key);
        selInfo();
    });
    q('#diff-tbody').addEventListener('click', e => {
        const link = e.target.closest('.tbl-open');
        if (!link) return;
        e.preventDefault();
        detail.open(link.dataset.key);
    });
    q('#opt-conflict').addEventListener('change', () => {
        q('#opt-newer-col').style.display = q('#opt-conflict').value === 'newer' ? '' : 'none';
    });
    q('#sync-selected').addEventListener('click', () => {
        const keys = selInfo();
        if (!keys.length) {
            window.toast.warn('未勾选表', '先在表清单中勾选有差异的表');
            return;
        }
        const to = q('#sync-to').value;
        planAndConfirm(buildRequest(to, { tables: keys.map(k => ({ table: k })) }, true));
    });
    q('#sync-all').addEventListener('click', () => {
        planAndConfirm(buildRequest(q('#sync-to').value, { all: true }, true));
    });
    q('#diff-confirm-go').addEventListener('click', () => {
        const req = modalReq;
        closeConfirm();
        if (req) startSync(req);
    });
    q('#diff-confirm-cancel').addEventListener('click', closeConfirm);
    q('#diff-confirm-x').addEventListener('click', closeConfirm);
    q('#diff-confirm').addEventListener('click', e => { if (e.target === q('#diff-confirm')) closeConfirm(); });
    if (confirmEsc) document.removeEventListener('keydown', confirmEsc);
    confirmEsc = e => { if (e.key === 'Escape' && q('#diff-confirm') && q('#diff-confirm').classList.contains('open')) closeConfirm(); };
    document.addEventListener('keydown', confirmEsc);

    /* A new compare with this one's configuration. */
    q('#diff-rejob').addEventListener('click', async () => {
        show('正在启动新的比对…', '');
        try {
            const resp = await window.api.post('/api/v1/diff?from=' + enc(jobId), {});
            location.hash = '#/diff/' + enc(resp.job_id);
        } catch (e) {
            show('✗ 启动失败：' + ((e && e.message) || e), 'fail');
        }
    });
    /* A stopped compare continues where its checkpoint lies; it keeps
       writing into this job's database, so the page stays here. */
    q('#diff-resume').addEventListener('click', async () => {
        show('正在启动…', '');
        try {
            const resp = await window.api.post('/api/v1/diff?resume_from=' + enc(jobId), {});
            tracked = { id: resp.job_id, kind: 'compare' };
            ensurePolling();
            renderHead();
        } catch (e) {
            show('✗ 启动失败：' + ((e && e.message) || e), 'fail');
        }
    });
    q('#btn-cancel').addEventListener('click', () => {
        /* The running job: a continuing compare if one was started, else this one. */
        window.jobUI.jobId = tracked && tracked.kind === 'compare' ? tracked.id : jobId;
        window.jobUI.cancel();
    });

    loadReport().catch(e => {
        q('#diff-sub').textContent = '✗ 加载比对结果失败：' + ((e && e.message) || e);
        window.toast.err('加载比对结果失败', (e && e.message) || '');
    });

    return function cleanup() {
        stopPolling();
        clearTimeout(textTimer);
        if (confirmEsc) document.removeEventListener('keydown', confirmEsc);
    };
}
