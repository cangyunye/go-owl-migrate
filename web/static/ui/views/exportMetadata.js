/* owl-migrate SPA · export-metadata view
   Visual object checkboxes (auto-disabled per dialect capability from the
   resolved YAML metadata profile), structured scope selector, grouped dialects,
   Native/Agent guidance, and csv/xlsx/sql export.
   ============================================================ */

import { escapeHtml } from '../util.js';
import {
    fetchCapabilities,
    getCapability,
    populateGroupedDialectSelect,
    renderChannelGuidanceHTML,
} from '../capabilities.js';

const ALL_OBJECTS = [
    { key: 'tables', label: '表 (tables)', core: true },
    { key: 'columns', label: '列 (columns)', core: true },
    { key: 'primary_keys', label: '主键 (primary_keys)', core: true },
    { key: 'indexes', label: '索引 (indexes)' },
    { key: 'foreign_keys', label: '外键 (foreign_keys)' },
    { key: 'views', label: '视图 (views)' },
    { key: 'mviews', label: '物化视图 (mviews)' },
    { key: 'sequences', label: '序列 (sequences)' },
    { key: 'synonyms', label: '同义词 (synonyms)' },
    { key: 'triggers', label: '触发器 (triggers)' },
    { key: 'functions', label: '函数/过程 (functions)' },
    { key: 'packages', label: '包规范 (packages)' },
    { key: 'package_bodies', label: '包体 (package_bodies)' },
];

let dsnExamples = {};

export async function render(root /*Element*/, params) {
    let capData = null;

    root.innerHTML = ''
        + '<div class="page-head reveal" style="--i:0">'
        +   '<div>'
        +     '<div class="overline">准备 · 元数据导出</div>'
        +     '<h1>元数据导出</h1>'
        +     '<p class="subtitle">从源库提取元数据并导出为 CSV / XLSX / SQL 文件 — 按所选库能力自动筛选支持的对象</p>'
        +   '</div>'
        + '</div>'

        + '<div class="panel reveal" style="--i:1">'
        +   '<div class="panel-head"><span class="panel-title">导出参数</span></div>'
        +   '<div class="field">'
        +     '<label>数据库类型</label>'
        +     '<select id="em-src-type"></select>'
        +   '</div>'
        +   '<div class="field">'
        +     '<label>连接通道</label>'
        +     '<select id="em-src-channel">'
        +       '<option value="auto">auto（推荐：有原生走原生，缺失走 Agent）</option>'
        +       '<option value="native">native（仅原生 Go 驱动）</option>'
        +       '<option value="agent">agent（强制 JDBC Agent）</option>'
        +     '</select>'
        +     '<div id="em-cap-guide"></div>'
        +   '</div>'
        +   '<div class="field">'
        +     '<label>DSN</label>'
        +     '<select id="em-ds-pick" class="hidden" style="margin-bottom:6px"><option value="">— 手动输入 DSN —</option></select>'
        +     '<input type="text" id="em-src-dsn" class="mono" placeholder="user:pass@tcp(host:3306)/dbname 或 oracle://user:pass@host:1521/service">'
        +     '<div class="field-help" id="em-dsn-hint"></div>'
        +   '</div>'
        +   '<div class="field">'
        +     '<label>Schema</label>'
        +     '<input type="text" id="em-src-schema" class="mono" placeholder="SCOTT / public / mydb">'
        +   '</div>'
        +   '<div class="field">'
        +     '<label>导出格式</label>'
        +     '<select id="em-format">'
        +       '<option value="csv">CSV（多文件）</option>'
        +       '<option value="xlsx">XLSX（单工作簿）</option>'
        +       '<option value="sql">SQL（INSERT 语句，仅 Oracle 族）</option>'
        +     '</select>'
        +   '</div>'
        +   '<div class="field">'
        +     '<label>导出范围</label>'
        +     '<div class="grid-3">'
        +       '<select id="em-scope-mode">'
        +         '<option value="all">整个当前 Schema (all)</option>'
        +         '<option value="table">按表名通配符筛选 (table:GLOB)</option>'
        +         '<option value="schema">指定其他 Schema (schema:NAME)</option>'
        +         '<option value="custom">自定义原始表达式</option>'
        +       '</select>'
        +       '<input type="text" id="em-scope-arg" class="mono" placeholder="例如: EMP,DEPT* 或 SCOTT" style="display:none">'
        +       '<input type="text" id="em-scope-preview" class="mono" readonly value="all" title="最终传给后端的 scope 表达式">'
        +     '</div>'
        +   '</div>'
        +   '<div class="field">'
        +     '<div style="display:flex;justify-content:space-between;align-items:center;gap:8px;flex-wrap:wrap">'
        +       '<label style="margin:0">对象类型（按当前数据库 YAML 方案自动禁用不支持项）</label>'
        +       '<div style="display:flex;gap:6px">'
        +         '<button type="button" class="btn-ghost btn-sm" id="em-obj-all">全选支持项</button>'
        +         '<button type="button" class="btn-ghost btn-sm" id="em-obj-core">仅核心(表/列/主键)</button>'
        +         '<button type="button" class="btn-ghost btn-sm" id="em-obj-clear">清空(默认全部)</button>'
        +       '</div>'
        +     '</div>'
        +     '<div class="obj-check-grid" id="em-obj-grid"></div>'
        +     '<div class="field-help">全部未勾选表示导出该方言支持的全部对象；如仅用于排障或数据导出，点「仅核心」可跳过视图/包/触发器等外围字典。</div>'
        +   '</div>'
        +   '<div class="form-actions">'
        +     '<button class="btn-primary" id="btn-export" type="button">'
        +       '<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4"/><polyline points="7 10 12 15 17 10"/><line x1="12" x2="12" y1="15" y2="3"/></svg>'
        +       '导出元数据'
        +     '</button>'
        +     '<span id="em-status" class="status-msg"></span>'
        +   '</div>'
        + '</div>'

        + '<div class="panel reveal" style="--i:2;display:none" id="em-result">'
        +   '<div class="panel-head">'
        +     '<span class="panel-title">导出结果 <span class="badge badge-green" id="em-count"></span></span>'
        +     '<a id="em-download" class="btn-primary btn-sm" href="' + window.api.downloadURL('/api/v1/metadata/export/download') + '">下载 ZIP</a>'
        +   '</div>'
        +   '<div id="em-files"></div>'
        + '</div>'

        + '<div class="panel reveal" style="--i:3" id="em-history">'
        +   '<div class="panel-head"><span class="panel-title">历史导出 <span class="badge" id="emh-count"></span></span></div>'
        +   '<div class="field-help" style="margin-bottom:10px">仅保留最近 10 次 · 最长 7 天 · 刷新页面后仍可浏览下载</div>'
        +   '<div id="emh-list" class="gen-history"></div>'
        + '</div>';

    const sel = root.querySelector('#em-src-type');
    const chSel = root.querySelector('#em-src-channel');
    const capGuideEl = root.querySelector('#em-cap-guide');
    const dsPick = root.querySelector('#em-ds-pick');
    const dsnInput = root.querySelector('#em-src-dsn');
    const schemaInput = root.querySelector('#em-src-schema');
    const hint = root.querySelector('#em-dsn-hint');
    const scopeMode = root.querySelector('#em-scope-mode');
    const scopeArg = root.querySelector('#em-scope-arg');
    const scopePreview = root.querySelector('#em-scope-preview');
    const objGrid = root.querySelector('#em-obj-grid');
    const formatSel = root.querySelector('#em-format');
    const resultEl = root.querySelector('#em-result');
    const countEl = root.querySelector('#em-count');
    const filesEl = root.querySelector('#em-files');
    const statusEl = root.querySelector('#em-status');
    const btn = root.querySelector('#btn-export');
    const historyList = root.querySelector('#emh-list');
    const historyCount = root.querySelector('#emh-count');

    function computeScope() {
        const mode = scopeMode.value;
        const arg = (scopeArg.value || '').trim();
        let val = 'all';
        if (mode === 'table') val = arg ? 'table:' + arg : 'all';
        else if (mode === 'schema') val = arg ? 'schema:' + arg : 'all';
        else if (mode === 'custom') val = arg || 'all';
        scopePreview.value = val;
        return val;
    }

    function updateScopeUI() {
        const mode = scopeMode.value;
        scopeArg.style.display = mode === 'all' ? 'none' : '';
        if (mode === 'table') scopeArg.placeholder = '表名通配符，如 EMP,DEPT*';
        else if (mode === 'schema') scopeArg.placeholder = '目标 Schema 名，如 SCOTT';
        else if (mode === 'custom') scopeArg.placeholder = '如 schema:SCOTT:table:EMP,DEPT*';
        computeScope();
    }
    scopeMode.addEventListener('change', updateScopeUI);
    scopeArg.addEventListener('input', computeScope);
    updateScopeUI();

    function renderObjectCheckboxes() {
        const cap = getCapability(capData, sel.value);
        const supported = (cap && Array.isArray(cap.supported_objects) && cap.supported_objects.length)
            ? new Set(cap.supported_objects)
            : null;
        const prevChecked = new Set(Array.from(objGrid.querySelectorAll('input:checked')).map(i => i.value));
        objGrid.innerHTML = '';
        ALL_OBJECTS.forEach(o => {
            const ok = !supported || supported.has(o.key);
            const lbl = document.createElement('label');
            lbl.className = 'obj-check-item' + (ok ? '' : ' disabled');
            lbl.title = ok ? '' : '当前方言 YAML 方案未定义 ' + o.key + ' 查询';
            const chk = document.createElement('input');
            chk.type = 'checkbox';
            chk.value = o.key;
            chk.disabled = !ok;
            if (ok && prevChecked.has(o.key)) chk.checked = true;
            lbl.appendChild(chk);
            const sp = document.createElement('span');
            sp.textContent = o.label;
            lbl.appendChild(sp);
            objGrid.appendChild(lbl);
        });
    }

    root.querySelector('#em-obj-all').addEventListener('click', () => {
        objGrid.querySelectorAll('input:not(:disabled)').forEach(i => { i.checked = true; });
    });
    root.querySelector('#em-obj-core').addEventListener('click', () => {
        const core = new Set(['tables', 'columns', 'primary_keys']);
        objGrid.querySelectorAll('input:not(:disabled)').forEach(i => { i.checked = core.has(i.value); });
    });
    root.querySelector('#em-obj-clear').addEventListener('click', () => {
        objGrid.querySelectorAll('input').forEach(i => { i.checked = false; });
    });

    function selectedObjectsString() {
        const checked = Array.from(objGrid.querySelectorAll('input:checked')).map(i => i.value);
        return checked.join(',');
    }

    function updateHint() {
        const dialect = sel.value;
        const example = dsnExamples[dialect];
        hint.textContent = example ? '格式示例：' + dsnExamples[dialect] : '';
        hint.classList.toggle('has-example', !!example);
        capGuideEl.innerHTML = renderChannelGuidanceHTML(capData, dialect, chSel.value);
        renderObjectCheckboxes();
    }

    async function doExport() {
        statusEl.textContent = '导出中…'; statusEl.className = 'status-msg';
        btn.disabled = true;
        try {
            const resp = await window.api.post('/api/v1/metadata/export', {
                source: {
                    type: sel.value,
                    dsn: dsnInput.value,
                    schema: schemaInput.value,
                    channel: chSel.value || 'auto',
                },
                format: formatSel.value,
                scope: computeScope(),
                objects: selectedObjectsString(),
            });
            resultEl.style.display = 'block';
            countEl.textContent = resp.table_count + ' 张表 · ' + resp.count + ' 个文件';
            let html = '<div class="file-tabs">'
                + (resp.files || []).map(f =>
                    '<span class="file-tab" title="' + escapeHtml(String(f.content || '').length) + ' bytes">'
                    + escapeHtml(f.name) + '</span>').join('')
                + '</div>';
            if (resp.errors && resp.errors.length) {
                html += '<p class="status-msg fail" style="margin-top:10px">'
                    + resp.errors.map(escapeHtml).join('<br>') + '</p>';
            }
            filesEl.innerHTML = html;
            statusEl.textContent = '✓ 导出完成'; statusEl.className = 'status-msg ok';
            window.toast.ok('元数据导出完成', resp.table_count + ' 张表，' + resp.count + ' 个文件');
            loadHistory();
        } catch (e) {
            statusEl.textContent = '✗ ' + (e && e.message || e); statusEl.className = 'status-msg fail';
            window.toast.err('导出失败', e && e.message || '');
        } finally {
            btn.disabled = false;
        }
    }

    async function loadHistory() {
        try {
            const data = await window.api.get('/api/v1/generations?kind=metadata');
            const items = data.items || [];
            historyCount.textContent = items.length + ' 次';
            if (!items.length) {
                historyList.innerHTML = '<p class="field-help">暂无历史导出</p>';
                return;
            }
            historyList.innerHTML = items.map(it => {
                const d = (it.detail || {});
                const t = it.created_at ? new Date(it.created_at.replace(' ', 'T') + 'Z').toLocaleString() : '—';
                const src = it.source_label || '未知来源';
                const meta = [d.format, d.table_count != null ? d.table_count + ' 表' : null, it.file_count + ' 文件']
                    .filter(Boolean).join(' · ');
                const size = window.humanSize ? window.humanSize(it.size_bytes) : it.size_bytes + ' B';
                return '<div class="gen-row">'
                    + '<span class="gen-time">' + escapeHtml(t) + '</span>'
                    + '<span class="gen-src">' + escapeHtml(src) + '</span>'
                    + '<span class="gen-meta">' + escapeHtml(meta || '') + '</span>'
                    + '<span class="gen-size">' + escapeHtml(size) + '</span>'
                    + '<span class="gen-actions">'
                    +   '<a href="#" data-browse="' + it.id + '">浏览</a>'
                    +   '<a href="' + window.api.downloadURL('/api/v1/metadata/export/download?id=' + it.id) + '">下载</a>'
                    + '</span>'
                    + '</div>';
            }).join('');

            historyList.querySelectorAll('a[data-browse]').forEach(a => {
                a.addEventListener('click', async (e) => {
                    e.preventDefault();
                    try {
                        const f = await window.api.get('/api/v1/generations/' + a.dataset.browse + '/files');
                        const files = f.files || [];
                        resultEl.style.display = 'block';
                        countEl.textContent = f.source_label + ' · ' + files.length + ' 个文件';
                        filesEl.innerHTML = '<div class="file-tabs">'
                            + files.map(x => '<span class="file-tab" title="' + escapeHtml(String(x.content || '').length) + ' bytes">'
                                + escapeHtml(x.name) + '</span>').join('')
                            + '</div>';
                    } catch (err) {
                        window.toast && window.toast.err('读取历史导出失败', (err && err.message) || '');
                    }
                });
            });
        } catch (e) { /* history is best-effort */ }
    }

    btn.addEventListener('click', doExport);
    sel.addEventListener('change', updateHint);
    chSel.addEventListener('change', updateHint);

    try {
        const [data, caps] = await Promise.all([
            window.api.get('/api/v1/scenarios'),
            fetchCapabilities(),
        ]);
        capData = caps;
        dsnExamples = data.dsn_examples || {};
        const dialects = ((data.scenarios && data.scenarios[0] && data.scenarios[0].fields)
            .find(f => f.name === 'source_type') || {}).options || [];
        populateGroupedDialectSelect(sel, dialects, capData, 'mysql');
    } catch (e) {
        window.toast && window.toast.err('加载数据库类型失败', e && e.message || '');
    }

    try {
        const cur = await window.api.get('/api/v1/config/current');
        const vs = (cur && cur.values) || {};
        if (cur && !cur.empty) {
            if (vs.source_type) sel.value = vs.source_type;
            if (vs.source_dsn) dsnInput.value = vs.source_dsn;
            if (vs.source_schema) schemaInput.value = vs.source_schema;
            if (vs.source_channel) chSel.value = vs.source_channel;
        }
    } catch (e) { /* best-effort */ }

    try {
        const dsList = await window.api.get('/api/v1/datasources') || [];
        if (dsList.length) {
            dsPick.classList.remove('hidden');
            dsList.forEach(function (d) {
                const o = document.createElement('option');
                o.value = d.name;
                o.textContent = d.name + ' · ' + (d.type || '?') + (d.schema ? ' · ' + d.schema : '');
                dsPick.appendChild(o);
            });
        }
        dsPick.addEventListener('change', async function () {
            if (!this.value) { dsnInput.value = ''; updateHint(); return; }
            try {
                const p = await window.api.post('/api/v1/datasources/' + encodeURIComponent(this.value) + '/pick', {});
                if (p.type) sel.value = p.type;
                if (p.schema && !schemaInput.value) schemaInput.value = p.schema;
                if (p.channel) chSel.value = p.channel;
                dsnInput.value = p.ref || ('datasource:' + this.value);
                updateHint();
                hint.textContent = '已选数据源 ' + this.value + '，DSN 由服务端解密';
                hint.classList.add('has-example');
            } catch (e) {
                window.toast && window.toast.err('读取数据源失败', (e && e.message) || '');
            }
        });
    } catch (e) { /* best-effort */ }

    updateHint();
    loadHistory();
}
