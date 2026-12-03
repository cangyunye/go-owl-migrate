/* ============================================================
   owl-migrate · shared capabilities, dialect grouping & channel guidance
   Consumes GET /api/v1/capabilities so every form (datasources, config,
   metadata, export-metadata, drivers) shows consistent Native vs Agent
   readiness, grouped dialects, and actionable guidance.
   ============================================================ */

import { escapeHtml } from './util.js';

let capCache = null;
let capCacheKey = '';

export function invalidateCapabilities() {
    capCache = null;
    capCacheKey = '';
}

export async function fetchCapabilities(force = false, jarsDir = '') {
    const key = jarsDir || '';
    if (!force && capCache && capCacheKey === key) return capCache;
    const qs = key ? '?jars_dir=' + encodeURIComponent(key) : '';
    try {
        const data = await window.api.get('/api/v1/capabilities' + qs);
        capCache = data;
        capCacheKey = key;
        return data;
    } catch (e) {
        return { java: { found: false }, agent_jar: { found: false }, types: [] };
    }
}

export function getCapability(capData, dbType) {
    if (!capData || !Array.isArray(capData.types) || !dbType) return null;
    const low = dbType.toLowerCase();
    const alias = low === 'goldendb' ? 'goldendb-mysql'
        : low === 'oceanbase' ? 'oceanbase-mysql'
        : low === 'postgresql' ? 'postgres'
        : low;
    return capData.types.find(t => t.type === low) || capData.types.find(t => t.type === alias) || null;
}

const DIALECT_LABELS = {
    mysql: 'mysql — MySQL',
    postgres: 'postgres — PostgreSQL',
    oracle: 'oracle — Oracle',
    sqlite3: 'sqlite3 — SQLite 嵌入式文件',
    duckdb: 'duckdb — DuckDB 嵌入式文件',
    'goldendb-mysql': 'goldendb-mysql — GoldenDB（MySQL 模式，默认）',
    'goldendb-oracle': 'goldendb-oracle — GoldenDB（Oracle 模式）',
    goldendb: 'goldendb — GoldenDB（同 goldendb-mysql 别名）',
    'oceanbase-mysql': 'oceanbase-mysql — OceanBase（MySQL 租户）',
    'oceanbase-oracle': 'oceanbase-oracle — OceanBase（Oracle 租户）',
    oceanbase: 'oceanbase — OceanBase（同 oceanbase-mysql 别名）',
    opengaussdb: 'opengaussdb — openGaussDB（PG 兼容）',
    'opengaussdb-mysql': 'opengaussdb-mysql — openGaussDB（B/MySQL 模式）',
    'opengaussdb-oracle': 'opengaussdb-oracle — openGaussDB（A/Oracle 模式）',
    panweidb: 'panweidb — PanWeiDB（PG 兼容）',
    'panweidb-mysql': 'panweidb-mysql — PanWeiDB（MySQL 模式）',
    'panweidb-oracle': 'panweidb-oracle — PanWeiDB（Oracle 模式）',
    dm: 'dm — 达梦 DM8（Agent JDBC）',
    kingbase: 'kingbase — 人大金仓 Kingbase（Agent JDBC）',
    timesten: 'timesten — Oracle TimesTen（Agent JDBC）',
};

const STD_TYPES = ['mysql', 'postgres', 'oracle', 'sqlite3', 'duckdb'];
const COMPOUND_TYPES = [
    'goldendb-mysql', 'goldendb-oracle', 'goldendb',
    'oceanbase-mysql', 'oceanbase-oracle', 'oceanbase',
    'opengaussdb', 'opengaussdb-mysql', 'opengaussdb-oracle',
    'panweidb', 'panweidb-mysql', 'panweidb-oracle',
];
const BUILTIN_AGENT_TYPES = ['dm', 'kingbase', 'timesten'];

export function dialectOptionLabel(type, cap) {
    if (DIALECT_LABELS[type]) return DIALECT_LABELS[type];
    if (cap && cap.display_name) return type + ' — ' + cap.display_name;
    return type + (cap && cap.family ? ' — 自定义 (' + cap.family + ' 族)' : '');
}

/**
 * Populates a <select> with cleanly grouped <optgroup> sections instead of a
 * raw alphabetical wall of internal dialect names.
 */
export function populateGroupedDialectSelect(selectEl, typeNames, capData, selectedVal) {
    const capMap = {};
    if (capData && Array.isArray(capData.types)) {
        capData.types.forEach(c => { capMap[c.type] = c; });
    }
    const all = Array.from(new Set(
        (typeNames && typeNames.length ? typeNames : Object.keys(capMap))
    ));

    const std = [];
    const compound = [];
    const agentExt = [];

    all.forEach(t => {
        if (STD_TYPES.indexOf(t) >= 0) std.push(t);
        else if (COMPOUND_TYPES.indexOf(t) >= 0) compound.push(t);
        else agentExt.push(t);
    });

    std.sort((a, b) => STD_TYPES.indexOf(a) - STD_TYPES.indexOf(b));
    compound.sort((a, b) => COMPOUND_TYPES.indexOf(a) - COMPOUND_TYPES.indexOf(b));
    agentExt.sort((a, b) => {
        const ia = BUILTIN_AGENT_TYPES.indexOf(a), ib = BUILTIN_AGENT_TYPES.indexOf(b);
        if (ia >= 0 && ib >= 0) return ia - ib;
        if (ia >= 0) return -1;
        if (ib >= 0) return 1;
        return a.localeCompare(b);
    });

    selectEl.innerHTML = '';
    const appendGroup = (label, list) => {
        if (!list.length) return;
        const g = document.createElement('optgroup');
        g.label = label;
        list.forEach(t => {
            const o = document.createElement('option');
            o.value = t;
            const cap = capMap[t];
            let suffix = '';
            if (cap) {
                if (cap.native) suffix = ' [Native]';
                else if (cap.agent) suffix = cap.jar_path ? ' [Agent✓]' : ' [需JAR]';
            }
            o.textContent = dialectOptionLabel(t, cap) + suffix;
            g.appendChild(o);
        });
        selectEl.appendChild(g);
    };

    appendGroup('常用标准库', std);
    appendGroup('国产与复合方言（GoldenDB / OceanBase / openGauss / PanWeiDB）', compound);
    appendGroup('JDBC Agent 扩展与自定义库', agentExt);

    if (selectedVal) {
        if (!Array.from(selectEl.options).some(o => o.value === selectedVal)) {
            const extra = document.createElement('option');
            extra.value = selectedVal;
            extra.textContent = selectedVal;
            selectEl.appendChild(extra);
        }
        selectEl.value = selectedVal;
    }
}

/**
 * Builds an inline Native vs Agent guidance card explaining exactly which
 * channel will run, whether Java / owl-agent.jar / driver JAR are ready, and
 * linking directly to #/drivers for JAR upload or YAML metadata debugging.
 */
export function renderChannelGuidanceHTML(capData, dbType, channel) {
    if (!dbType) return '';
    const low = dbType.toLowerCase();
    const cap = getCapability(capData, low);
    const ch = (channel || 'auto').toLowerCase();
    const javaOk = !!(capData && capData.java && capData.java.found);
    const agentJarOk = !!(capData && capData.agent_jar && capData.agent_jar.found);

    let modeCls = 'info';
    let headline = '';
    let details = [];
    let actions = [];

    if (!cap) {
        modeCls = 'warn';
        headline = '未探测到方言能力：' + low;
        details.push('如为自定义数据库，请先在「驱动与方案」注册 YAML profile（含 jdbc 段与元数据查询）。');
        actions.push('<a href="#/drivers" class="cap-link">前往「驱动与方案」→</a>');
    } else {
        const willUseAgent = ch === 'agent' || (ch === 'auto' && !cap.native && cap.agent);
        const blockedNative = ch === 'native' && !cap.native;

        if (blockedNative) {
            modeCls = 'err';
            if (cap.native_tag) {
                headline = '当前强制 native 通道，但本二进制未编译 -tags ' + cap.native_tag + ' 原生驱动';
                details.push('建议将「连接通道」切为 auto 或 agent（走 JDBC sidecar），或使用 -tags ' + cap.native_tag + ' 重新编译。');
            } else {
                headline = low + ' 无 Go 原生驱动，无法使用 native 通道';
                details.push('请将「连接通道」切为 auto 或 agent（走 JDBC sidecar）。');
            }
        } else if (!willUseAgent && cap.native) {
            modeCls = 'ok';
            headline = 'Native 原生直连就绪（推荐，零 JVM 开销）';
            if (ch === 'auto') {
                details.push('当前通道 auto 将优先使用编译内置的 Go 原生驱动。');
            }
        } else if (willUseAgent) {
            const jarOk = !!cap.jar_path;
            const ready = javaOk && jarOk;
            modeCls = ready ? 'ok' : 'warn';
            headline = (ch === 'agent' ? '已指定 Agent (JDBC) 通道' : 'auto 将自动切换至 Agent (JDBC) 通道')
                + (ready ? ' · 环境就绪' : ' · 需补齐运行依赖');

            details.push('Java：' + (javaOk ? '✓ 已就绪' : '✗ 未检测到 java（请安装 JRE 8+ 或在「驱动与方案」设置 java_home）'));
            details.push('owl-agent.jar：' + (agentJarOk ? '✓ 已就绪' : '⏳ 首次连接自动下载（离线可在「驱动与方案」上传）'));
            const globs = (cap.jar_globs || []).join(' / ');
            if (jarOk) {
                details.push('驱动 JAR：✓ 已命中 ' + cap.jar_path);
            } else {
                details.push('驱动 JAR：✗ 缺失（预期文件名：' + (globs || '*.jar') + '）');
                actions.push('<a href="#/drivers" class="cap-link">去上传 JDBC JAR →</a>');
            }
        } else {
            modeCls = 'warn';
            headline = low + ' 暂无可用通道';
        }

        // GoldenDB / OceanBase contextual tips + direct link to YAML profile editor
        if (low.indexOf('goldendb') === 0) {
            const prof = low === 'goldendb-oracle' ? 'goldendb-oracle' : 'goldendb-mysql';
            details.push('GoldenDB 提示：goldendb 等价于 goldendb-mysql（MySQL 兼容）；Oracle 租户请选 goldendb-oracle。如遇元数据查询差异，可直接观测/覆写其 YAML 方案并试跑。');
            actions.push('<a href="#/drivers?profile=' + encodeURIComponent(prof) + '" class="cap-link">查看/试跑 ' + escapeHtml(prof) + ' 元数据 YAML →</a>');
        } else if (low.indexOf('oceanbase') === 0) {
            details.push('OceanBase 提示：用户名须带租户（如 root@tenant，走 2883 OBProxy 多集群须带 #cluster）；2881 直连 OBServer 无需集群名。');
        } else if (cap.profile_name) {
            actions.push('<a href="#/drivers?profile=' + encodeURIComponent(cap.profile_name) + '" class="cap-link">查看元数据查询 YAML (' + escapeHtml(cap.profile_name) + ') →</a>');
        }
    }

    return '<div class="cap-guide cap-' + modeCls + '">'
        + '<div class="cap-guide-head"><strong>' + escapeHtml(headline) + '</strong>'
        + (actions.length ? '<span class="cap-guide-actions">' + actions.join(' · ') + '</span>' : '')
        + '</div>'
        + (details.length ? '<ul class="cap-guide-list">' + details.map(d => '<li>' + escapeHtml(d) + '</li>').join('') + '</ul>' : '')
        + '</div>';
}

export function renderChannelLegendHTML() {
    return '<div class="field-help channel-legend">'
        + '<span><strong>auto（推荐）</strong>：有原生驱动直接直连，无原生驱动自动切 JDBC Agent</span> · '
        + '<span><strong>native</strong>：仅用编译内置 Go 驱动（零 JVM）</span> · '
        + '<span><strong>agent</strong>：强制走 JVM + JDBC JAR（适用达梦/金仓/自定义库/厂商驱动）</span>'
        + '</div>';
}
