/* owl-migrate SPA · diff view: labels and cell helpers (ES module)
   Shared by diffStart.js (#/diff) and diff.js (#/diff/<job>). */
import { escapeHtml } from '../util.js';

export const TYPE_LABEL = { ONLY_LEFT: '仅左库有', ONLY_RIGHT: '仅右库有', MODIFIED: '值不同' };
export const SYNC_LABEL = { PENDING: '待处理', SYNCED: '已同步', NOOP: '已一致', SKIPPED: '已跳过', CONFLICT: '冲突', FAILED: '失败' };
export const STATUS_LABEL = {
    EQUAL: '一致', DIFFERENT: '有差异', SCHEMA_DIFF: '结构不同', ONLY_LEFT: '仅左库有表', ONLY_RIGHT: '仅右库有表',
    NO_KEY: '无可用键', KEY_MISMATCH: '键不一致', SKIPPED: '未比对', FAILED: '失败', PENDING: '等待中', INTERRUPTED: '已中断'
};
export const ISSUE_LABEL = {
    TABLE_ONLY_LEFT: '表仅左库有', TABLE_ONLY_RIGHT: '表仅右库有', COLUMN_ONLY_LEFT: '列仅左库有', COLUMN_ONLY_RIGHT: '列仅右库有',
    COLUMN_TYPE: '列类型不同', COLUMN_NULLABLE: '可空性不同', COLUMN_DEFAULT: '默认值不同', KEY_DIFFERENT: '比对键不同',
    INDEX_DIFFERENT: '索引不同', KEY_COLLATION: '键排序规则不同', COLUMN_CHARSET: '字符集不同', KEY_NULLABLE: '键含可空列',
    KEY_UNKNOWN: '键列不存在', KEY_USER: '指定比对键', KEY_NONE: '无可用键', COLUMN_IGNORED: '列未参与比对'
};
/* dialect.LogicalBase, in declaration order (the API sends its number). */
export const BASE_NAME = ['VARCHAR', 'CHAR', 'INT', 'BIGINT', 'SMALLINT', 'NUMERIC', 'FLOAT', 'DOUBLE', 'DATE', 'TIME', 'DATETIME',
    'TIMESTAMP', 'TIMESTAMP TZ', 'INTERVAL', 'BOOLEAN', 'CLOB', 'BLOB', 'JSON', 'XML', 'ENUM', 'BINARY', 'VARBINARY',
    'INTERVAL YM', 'INTERVAL DS', 'ROWID'];

export const isActive = s => s === 'running' || s === 'cancelling';
export const n = v => Number(v || 0).toLocaleString();
export const enc = encodeURIComponent;

/* escapeHtml leaves quotes alone; an attribute value needs them escaped. */
export function esc(s) {
    return escapeHtml(s === null || s === undefined ? '' : String(s)).replace(/"/g, '&quot;');
}

/* The wire family of a database type, mirroring the server's rule: only two
   databases of one family can be compared. */
export function familyOf(type) {
    const t = String(type || '').toLowerCase();
    if (t === 'sqlite3' || t === 'duckdb') return t;
    if (t.startsWith('panweidb') || t.startsWith('opengaussdb')) return 'postgres';
    if (t === 'mysql' || t === 'mariadb' || t.endsWith('-mysql')) return 'mysql';
    if (t === 'oracle' || t.endsWith('-oracle') || t === 'dm' || t === 'timesten') return 'oracle';
    return 'postgres';
}

export function valText(v) {
    if (v === null || v === undefined) return 'NULL';
    if (typeof v === 'object') return JSON.stringify(v);
    return String(v);
}

/* A stored value in a cell: NULL as its own marker, long text cut with the
   beginning of the full value on hover. */
export function fmtVal(v) {
    if (v === null || v === undefined) return '<span class="diff-null">NULL</span>';
    const s = valText(v);
    const max = 96;
    if (s.length <= max) return '<span class="diff-val">' + escapeHtml(s) + '</span>';
    return '<span class="diff-val" title="' + esc(s.slice(0, 600)) + '">' + escapeHtml(s.slice(0, max)) + '…</span>';
}

/* A stored key ({"id":2,"seq":5}) as one readable line. */
export function keyText(keyJson) {
    try {
        const o = JSON.parse(keyJson);
        return Object.keys(o).map(k => k + '=' + valText(o[k])).join(', ');
    } catch (e) {
        return String(keyJson);
    }
}

export function syncBadge(st) {
    const cls = { PENDING: 'st-warn', SYNCED: 'st-ok', SKIPPED: 'st-warn', CONFLICT: 'st-fail', FAILED: 'st-fail' }[st] || '';
    return '<span class="' + cls + '">' + escapeHtml(SYNC_LABEL[st] || st || '') + '</span>';
}

/* One line summarizing the sync state of a table's stored differences. */
export function syncSummary(counts) {
    const c = counts || {};
    const parts = [];
    if (c.SYNCED) parts.push('已同步 ' + n(c.SYNCED));
    if (c.NOOP) parts.push('已一致 ' + n(c.NOOP));
    if (c.CONFLICT) parts.push('冲突 ' + n(c.CONFLICT));
    if (c.FAILED) parts.push('失败 ' + n(c.FAILED));
    if (c.SKIPPED) parts.push('跳过 ' + n(c.SKIPPED));
    if (c.PENDING) parts.push('待处理 ' + n(c.PENDING));
    return parts.join(' · ');
}

/* The sync state of a row decides its colour. */
export function syncTone(counts) {
    const c = counts || {};
    if (c.FAILED || c.CONFLICT) return 'st-fail';
    if (c.SKIPPED || c.PENDING) return 'st-warn';
    return 'st-ok';
}
