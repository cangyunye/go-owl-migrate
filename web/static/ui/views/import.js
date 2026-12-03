/* owl-migrate SPA · import view
   Shows active target config summary + TRUNCATE safety confirmation before
   launching /api/v1/import.
   ============================================================ */

import { escapeHtml } from '../util.js';

const ORIG_LOG_LINE = window.jobUI.logLine;
const ORIG_FINISH = window.jobUI.finish;
const ORIG_ON_COMPLETE = window.jobUI.onComplete;

export function render(root /*Element*/, params) {
    window.jobUI.logLine = ORIG_LOG_LINE;
    window.jobUI.finish = ORIG_FINISH;
    window.jobUI.onComplete = ORIG_ON_COMPLETE;

    let activeValues = {};

    root.innerHTML = ''
        + '<div class="page-head reveal" style="--i:0">'
        +   '<div>'
        +     '<div class="overline">执行 · 导入</div>'
        +     '<h1>导入数据</h1>'
        +     '<p class="subtitle">将 CSV 数据导入目标库 — 使用当前配置的 import 与 target 段，支持断点续传</p>'
        +   '</div>'
        + '</div>'

        + '<div class="panel reveal" style="--i:1">'
        +   '<div class="panel-head">'
        +     '<span class="panel-title">导入任务</span>'
        +     '<a href="#/config?scenario=import" class="btn-ghost btn-sm">修改导入配置</a>'
        +   '</div>'
        +   '<div id="imp-cfg-summary" class="summary-strip" style="display:none"></div>'
        +   '<p class="panel-desc">批量事务写入目标库。失败后可在「任务」页基于检查点恢复，已完成的表将自动跳过。</p>'
        +   '<div class="form-actions" style="border-top:none;margin-top:0;padding-top:0">'
        +     '<button class="btn-primary" id="btn-start" type="button">'
        +       '<svg width="14" height="14" viewBox="0 0 24 24" fill="currentColor"><path d="M8 5v14l11-7z"/></svg>'
        +       '开始导入'
        +     '</button>'
        +     '<button class="btn-danger" id="btn-cancel" type="button" style="display:none">取消</button>'
        +   '</div>'
        + '</div>'

        + '<div id="progress-panel" class="panel reveal" style="--i:2;display:none">'
        +   '<div class="panel-head">'
        +     '<span class="panel-title">实时进度 <span class="badge badge-accent" id="job-id-badge"></span></span>'
        +     '<span class="live-dot"></span>'
        +   '</div>'
        +   '<div id="progress-log" class="term"></div>'
        + '</div>';

    async function loadActiveSummary() {
        const box = root.querySelector('#imp-cfg-summary');
        if (!box) return;
        try {
            const cur = await window.api.get('/api/v1/config/current');
            const vs = (cur && cur.values) || {};
            activeValues = vs;
            if (!cur || cur.empty || !vs.target_type) {
                box.style.display = 'block';
                box.innerHTML = '<div><div class="summary-kv-k">当前配置状态</div><div class="summary-kv-v" style="color:var(--amber)">尚未配置目标库 — <a href="#/config?scenario=import" class="cap-link">前往配置页设置 →</a></div></div>';
                return;
            }
            const willTrunc = vs.truncate_before !== 'false';
            box.style.display = 'grid';
            box.innerHTML = ''
                + '<div><div class="summary-kv-k">目标数据库 / 通道</div><div class="summary-kv-v mono">' + escapeHtml(vs.target_type) + ' · ' + escapeHtml(vs.target_channel || 'auto') + '</div></div>'
                + '<div><div class="summary-kv-k">目标 Schema</div><div class="summary-kv-v mono">' + escapeHtml(vs.target_schema || '-') + '</div></div>'
                + '<div><div class="summary-kv-k">CSV 数据目录</div><div class="summary-kv-v mono">' + escapeHtml(vs.data_dir || '自动回退最近导出目录') + '</div></div>'
                + '<div><div class="summary-kv-k">导入前清空目标表</div><div class="summary-kv-v">' + (willTrunc ? '<span class="badge badge-amber">⚠ TRUNCATE 开启</span>' : '<span class="badge badge-green">追加写入（不清空）</span>') + '</div></div>';
        } catch (e) { /* best-effort */ }
    }

    async function startImport() {
        const willTrunc = activeValues.truncate_before !== 'false';
        if (willTrunc) {
            const targetDesc = (activeValues.target_type || '目标库') + (activeValues.target_schema ? ' / ' + activeValues.target_schema : '');
            if (!window.confirm('当前配置开启了 truncate_before=true，导入前将清空 ' + targetDesc + ' 中对应表的数据。\n\n确认继续导入？')) {
                return;
            }
        }
        try { await window.jobUI.start('/api/v1/import', {}); }
        catch (e) { window.toast.err('启动失败', e && e.message || ''); }
    }

    root.querySelector('#btn-start').addEventListener('click', startImport);
    root.querySelector('#btn-cancel').addEventListener('click', () => window.jobUI.cancel());

    window.jobUI.bind('#progress-log');
    loadActiveSummary();
}
