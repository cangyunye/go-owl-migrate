/* owl-migrate SPA · diff drill-down (ES module)
   ============================================================
   The panel under the table list: one table's row differences (paged,
   filterable, selectable for a sync) and its structural differences.
   ctx = { jobId, planAndConfirm(request) } — the page owns the confirm
   dialog and the job the sync starts.
   ============================================================ */
import { escapeHtml } from '../util.js';
import { TYPE_LABEL, SYNC_LABEL, ISSUE_LABEL, BASE_NAME, n, enc, esc, fmtVal, keyText, syncBadge } from './diffShared.js';

const TYPES = ['ONLY_LEFT', 'ONLY_RIGHT', 'MODIFIED'];
const SYNC_STATES = ['PENDING', 'SYNCED', 'NOOP', 'SKIPPED', 'CONFLICT', 'FAILED'];
const PAGE = 50;

export function createDetail(panel, ctx) {
    let key = null;          // the open table
    let detail = null;       // GET …/table
    let tab = 'rows';
    let query = { type: '', sync: '', q: '', offset: 0 };
    let page = null;         // last GET …/rows
    let seq = 0;             // a superseded response is dropped
    const picked = new Map(); // table key → Set(row id)

    const q = sel => panel.querySelector(sel);
    const base = () => '/api/v1/diff/' + enc(ctx.jobId);

    /* The two sides may spell a column differently. */
    function rightName(col) {
        const c = (detail.columns || []).find(x => x.l === col);
        return c ? c.r : col;
    }

    function pickedIds() {
        return Array.from(picked.get(key) || []);
    }

    function emptyRow(text, span) {
        return '<tr><td colspan="' + span + '" class="lib-empty" style="text-align:center;color:var(--text-3);padding:16px">' + text + '</td></tr>';
    }

    async function open(tableKey) {
        key = tableKey;
        tab = 'rows';
        query = { type: '', sync: '', q: '', offset: 0 };
        page = null;
        panel.style.display = '';
        panel.innerHTML = '<div class="field-help" style="padding:14px 2px">加载差异…</div>';
        await reload();
        panel.scrollIntoView({ behavior: 'smooth', block: 'start' });
    }

    function close() {
        key = null;
        panel.style.display = 'none';
        panel.innerHTML = '';
    }

    /* reload re-reads the open table; refresh only when one is open. */
    async function reload() {
        if (!key) return;
        const my = ++seq;
        const d = await window.api.get(base() + '/table?table=' + enc(key));
        if (my !== seq) return;
        detail = d;
        await loadRows();
        render();
    }

    async function refresh() {
        if (key) await reload();
    }

    async function loadRows() {
        const my = ++seq;
        const p = new URLSearchParams();
        p.set('table', key);
        if (query.type) p.set('type', query.type);
        if (query.sync) p.set('sync_status', query.sync);
        if (query.q) p.set('q', query.q);
        p.set('limit', PAGE);
        p.set('offset', query.offset);
        const got = await window.api.get(base() + '/rows?' + p.toString());
        if (my !== seq) return;
        page = got;
        /* Rows vanished (a sync resolved them): step back onto the last page. */
        if (page.offset > 0 && page.offset >= page.total) {
            query.offset = Math.max(0, Math.floor((page.total - 1) / PAGE) * PAGE);
            return loadRows();
        }
    }

    function render() {
        if (!key || !detail) return;
        const t = detail.table;
        const tabBtn = (id, label) => '<button type="button" class="tab' + (tab === id ? ' active' : '') + '" data-tab="' + id + '" aria-pressed="' + (tab === id) + '">' + label + '</button>';
        const right = (detail.key_columns_right || []).join(', ');
        panel.innerHTML = ''
            + '<div class="panel-head">'
            +   '<span class="panel-title">表 <span class="mono">' + escapeHtml(key) + '</span></span>'
            +   '<span class="field-help" style="margin:0">' + (t.right_table && t.right_table !== key ? '右库表名 ' + escapeHtml(t.right_table) : '') + '</span>'
            +   '<div class="panel-actions" style="margin-left:auto">'
            +     '<button class="btn-ghost btn-sm dt-bulk" data-to="right" type="button">选中行 → 右库</button>'
            +     '<button class="btn-ghost btn-sm dt-bulk" data-to="left" type="button">选中行 → 左库</button>'
            +     '<button class="btn-ghost btn-sm" id="dt-close" type="button">收起</button>'
            +   '</div>'
            + '</div>'
            + (t.truncated
                ? '<div class="field-note">⚠ 该表的差异超过记录上限：只列出前 ' + n(t.diff_stored) + ' 条，其余只计数。整表同步请用上方的「全部同步」。</div>'
                : '')
            + (t.warnings || []).map(w => '<div class="field-note">⚠ ' + escapeHtml(w) + '</div>').join('')
            + (t.error ? '<div class="field-error">✗ ' + escapeHtml(t.error) + '</div>' : '')
            + '<div class="field-help" style="margin-bottom:10px">比对键 <span class="mono">' + escapeHtml((t.key_columns || []).join(', ')) + '</span>'
            +   (t.key_source ? '（来源 ' + escapeHtml(t.key_source) + '）' : '')
            +   (right && right !== (t.key_columns || []).join(', ') ? ' · 右库键 ' + escapeHtml(right) : '')
            +   ' · 左 ' + n(t.left_rows) + ' 行 / 右 ' + n(t.right_rows) + ' 行 · 匹配 ' + n(t.matched) + '</div>'
            + '<nav class="tabs">' + tabBtn('rows', '数据差异 ' + n(t.diff_stored)) + tabBtn('schema', '结构差异 ' + (t.schema_issues || []).length) + tabBtn('cols', '比对列') + '</nav>'
            + '<div id="dt-body"></div>';

        panel.querySelectorAll('.tab').forEach(b => b.addEventListener('click', () => { tab = b.dataset.tab; render(); }));
        panel.querySelectorAll('.dt-bulk').forEach(b => b.addEventListener('click', () => syncRows(pickedIds(), b.dataset.to)));
        q('#dt-close').addEventListener('click', close);
        renderBody();
    }

    function renderBody() {
        const body = q('#dt-body');
        if (tab === 'schema') body.innerHTML = schemaHtml();
        else if (tab === 'cols') body.innerHTML = colsHtml();
        else body.innerHTML = rowsHtml();
        wireBody();
    }

    /* ── rows tab ── */

    function rowsHtml() {
        const opt = (v, label, cur) => '<option value="' + v + '"' + (cur === v ? ' selected' : '') + '>' + label + '</option>';
        let html = '<div class="meta-toolbar">'
            + '<select id="dt-type"><option value="">全部类型</option>' + TYPES.map(v => opt(v, TYPE_LABEL[v], query.type)).join('') + '</select>'
            + '<select id="dt-sync"><option value="">全部同步状态</option>' + SYNC_STATES.map(v => opt(v, SYNC_LABEL[v], query.sync)).join('') + '</select>'
            + '<input type="text" id="dt-q" class="mono" placeholder="搜索键值或内容…" value="' + esc(query.q) + '" spellcheck="false" autocomplete="off">'
            + '<span class="field-help" style="margin:0" id="dt-picked">已勾选 ' + pickedIds().length + ' 行</span>'
            + '</div>'
            + '<table class="data-table diff-rows"><thead><tr>'
            +   '<th><input type="checkbox" id="dt-check-all" title="勾选本页"></th>'
            +   '<th>类型</th><th>主键</th><th>列</th><th>左库</th><th>右库</th><th>同步状态</th><th>说明</th><th></th>'
            + '</tr></thead><tbody id="dt-rows">';
        const list = (page && page.rows) || [];
        html += list.map(rowHtml).join('');
        if (!list.length) html += emptyRow(page && page.total ? '没有符合条件的差异' : '该表没有记录到数据差异', 9);
        html += '</tbody></table>';
        if (page && page.total > page.limit) {
            const pages = Math.ceil(page.total / page.limit);
            const cur = Math.floor(page.offset / page.limit) + 1;
            html += '<div class="pager"><span class="field-help" style="margin:0">共 ' + n(page.total) + ' 条 · 第 ' + cur + '/' + pages + ' 页</span>'
                + '<button class="btn-ghost btn-sm" id="dt-prev" type="button"' + (cur <= 1 ? ' disabled' : '') + '>上一页</button>'
                + '<button class="btn-ghost btn-sm" id="dt-next" type="button"' + (cur >= pages ? ' disabled' : '') + '>下一页</button></div>';
        }
        return html;
    }

    /* One stored difference. A modified row takes one line per differing
       column so the two values sit side by side. */
    function rowHtml(r) {
        const on = pickedIds().indexOf(r.id) >= 0;
        const cb = '<td><input type="checkbox" class="dt-pick" data-id="' + r.id + '"' + (on ? ' checked' : '') + '></td>';
        const type = '<td><span class="badge">' + escapeHtml(TYPE_LABEL[r.diff_type] || r.diff_type) + '</span></td>';
        const keyCell = '<td class="mono">' + escapeHtml(keyText(r.key_json)) + '</td>';
        const state = '<td>' + syncBadge(r.sync_status) + '</td>';
        const why = '<td class="field-help" style="margin:0">' + escapeHtml(r.sync_error || '') + '</td>';
        const act = '<td class="diff-rowact">'
            + '<button type="button" class="btn-ghost btn-sm dt-one" data-to="right" data-id="' + r.id + '">→ 右库</button>'
            + '<button type="button" class="btn-ghost btn-sm dt-one" data-to="left" data-id="' + r.id + '">→ 左库</button></td>';
        const blank = '<td></td><td></td><td></td><td></td>';
        const left = r.left || {}, right = r.right || {};
        if (r.diff_type === 'MODIFIED') {
            const cols = (r.diff_cols && r.diff_cols.length) ? r.diff_cols : Object.keys(left);
            return cols.map((c, i) => '<tr data-id="' + r.id + '">' + (i === 0 ? cb + type + keyCell : '<td></td><td></td><td></td>')
                + '<td class="mono">' + escapeHtml(c) + '</td>'
                + '<td class="diff-cell diff-chg">' + fmtVal(left[c]) + '</td>'
                + '<td class="diff-cell diff-chg">' + fmtVal(right[rightName(c)]) + '</td>'
                + (i === 0 ? state + why + act : blank)
                + '</tr>').join('');
        }
        const vals = r.diff_type === 'ONLY_LEFT' ? left : right;
        const text = Object.keys(vals).map(c => '<div><span class="diff-colname">' + escapeHtml(c) + '</span>' + fmtVal(vals[c]) + '</div>').join('');
        const missing = '<span class="diff-null">（无此行）</span>';
        return '<tr data-id="' + r.id + '">' + cb + type + keyCell
            + '<td class="field-help" style="margin:0">整行</td>'
            + '<td class="diff-cell">' + (r.diff_type === 'ONLY_LEFT' ? text : missing) + '</td>'
            + '<td class="diff-cell">' + (r.diff_type === 'ONLY_RIGHT' ? text : missing) + '</td>'
            + state + why + act + '</tr>';
    }

    function wireBody() {
        if (tab !== 'rows') return;
        const visible = () => ((page && page.rows) || []).map(r => r.id);
        q('#dt-check-all').addEventListener('change', e => {
            const set = picked.get(key) || new Set();
            visible().forEach(id => { if (e.target.checked) set.add(id); else set.delete(id); });
            picked.set(key, set);
            panel.querySelectorAll('.dt-pick').forEach(cb => { cb.checked = e.target.checked; });
            q('#dt-picked').textContent = '已勾选 ' + set.size + ' 行';
        });
        panel.querySelectorAll('.dt-pick').forEach(cb => cb.addEventListener('change', () => {
            const set = picked.get(key) || new Set();
            const id = Number(cb.dataset.id);
            if (cb.checked) set.add(id); else set.delete(id);
            picked.set(key, set);
            q('#dt-picked').textContent = '已勾选 ' + set.size + ' 行';
        }));
        panel.querySelectorAll('.dt-one').forEach(b => b.addEventListener('click', () => syncRows([Number(b.dataset.id)], b.dataset.to)));
        const refilter = async () => {
            query.offset = 0;
            await loadRows();
            renderBody();
        };
        q('#dt-type').addEventListener('change', e => { query.type = e.target.value; refilter(); });
        q('#dt-sync').addEventListener('change', e => { query.sync = e.target.value; refilter(); });
        let timer = null;
        q('#dt-q').addEventListener('input', e => {
            clearTimeout(timer);
            const value = e.target.value;
            timer = setTimeout(async () => {
                if (!q('#dt-q')) return;
                query.q = value.trim();
                await refilter();
                const input = q('#dt-q');
                if (input) { input.focus(); input.setSelectionRange(input.value.length, input.value.length); }
            }, 350);
        });
        const prev = q('#dt-prev'), next = q('#dt-next');
        if (prev) prev.addEventListener('click', async () => { query.offset = Math.max(0, query.offset - PAGE); await loadRows(); renderBody(); });
        if (next) next.addEventListener('click', async () => { query.offset += PAGE; await loadRows(); renderBody(); });
    }

    /* syncRows hands the picked rows to the page: it previews and confirms. */
    function syncRows(ids, to) {
        if (!ids.length) {
            window.toast.warn('未勾选差异行', '先在列表中勾选要同步的行');
            return;
        }
        ctx.planAndConfirm({ to: to, selection: { tables: [{ table: key, row_ids: ids }] } });
    }

    /* ── structure tab ── */

    function schemaHtml() {
        const t = detail.table;
        const issues = t.schema_issues || [];
        const sev = s => {
            const cls = s === 'error' ? 'st-fail' : (s === 'warn' ? 'st-warn' : '');
            return '<span class="' + cls + '">' + escapeHtml(s === 'error' ? '错误' : (s === 'warn' ? '注意' : '提示')) + '</span>';
        };
        let html = '<table class="data-table"><thead><tr><th>类别</th><th>列</th><th>左库</th><th>右库</th><th>说明</th></tr></thead><tbody>';
        html += issues.map(is => '<tr><td>' + sev(is.severity) + ' ' + escapeHtml(ISSUE_LABEL[is.kind] || is.kind) + '</td>'
            + '<td class="mono">' + esc(is.column) + '</td><td class="mono">' + esc(is.left) + '</td>'
            + '<td class="mono">' + esc(is.right) + '</td><td>' + escapeHtml(is.message) + '</td></tr>').join('');
        if (!issues.length) html += emptyRow('两侧表结构一致', 5);
        html += '</tbody></table>';
        return html;
    }

    /* ── compared columns tab ── */

    function colsHtml() {
        const cols = detail.columns || [];
        let html = '<table class="data-table"><thead><tr><th>左库列</th><th>右库列</th><th>类型</th><th>角色</th></tr></thead><tbody>';
        html += cols.map(c => {
            const role = c.k ? '比对键 #' + c.k : (c.c ? '随行携带（不比对；插入时一并写入）' : '比对列');
            return '<tr><td class="mono">' + esc(c.l) + '</td><td class="mono">' + esc(c.r) + '</td>'
                + '<td class="mono">' + esc(BASE_NAME[c.b] || c.b) + (c.x ? '（两侧类型不同，按文本比较）' : '') + '</td>'
                + '<td>' + role + '</td></tr>';
        }).join('');
        if (!cols.length) html += emptyRow('该表未逐行比对', 4);
        return html + '</tbody></table>';
    }

    return { open, close, refresh };
}
