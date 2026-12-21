/* ============================================================
   owl-migrate SPA · 驱动与元数据方案 (#/drivers)
   1) Environment readiness (Java / owl-agent.jar / jars_dir) + JDBC JAR upload/management
   2) Observable YAML Metadata Query & Canonical IR Mapping editor + New DB wizard
   3) Live Metadata Query Dry-Run Sandbox (SQL -> raw rows -> mapped SchemaModel IR)
   ============================================================ */

import { escapeHtml } from '../util.js';
import { fetchCapabilities, invalidateCapabilities } from '../capabilities.js';

const NEW_DB_TEMPLATE = (name, family) => {
    const ext = family === 'oracle' ? 'oracle-narrow' : family === 'postgres' ? 'postgres' : 'mysql';
    const ph = family === 'oracle' ? ':N' : family === 'postgres' ? '$N' : '?';
    const syn = family === 'mysql' ? 'mysql-tcp' : family === 'postgres' ? 'pg-kv' : 'url';
    const drv = family === 'mysql' ? 'com.example.jdbc.Driver' : family === 'postgres' ? 'org.postgresql.Driver' : 'oracle.jdbc.OracleDriver';
    const tpl = family === 'mysql'
        ? 'jdbc:mysql://{host}:{port}/{database}?useSSL=false&characterEncoding=UTF-8'
        : family === 'postgres'
            ? 'jdbc:postgresql://{host}:{port}/{database}'
            : 'jdbc:oracle:thin:@//{host}:{port}/{database}';
    return `version: 1
name: ${name}
display_name: "${name} (自定义库)"
description: "基于 ${ext} 扩展的自定义数据库（支持按需覆盖表/列/视图/同义词/序列等元数据查询）"
extends: ${ext}
family: ${family}
placeholder: "${ph}"
schema_case: preserve

jdbc:
  driver_class: ${drv}
  jar_globs: ["${name}-jdbc-*.jar"]
  url_template: "${tpl}"
  dsn_raw: false
  dsn_syntax: ${syn}

# 按需覆盖任意对象查询（未写的对象自动继承 extends 里的查询方案）：
# 可用对象：schemas, tables, columns, primary_keys, indexes, foreign_keys,
#          views, mviews, sequences, synonyms, triggers, functions, packages, package_bodies
queries:
  tables:
    on_error: fail
  views:
    on_error: warn_empty
  sequences:
    on_error: warn_empty
  synonyms:
    on_error: warn_empty
`;
};

function getHashParam(key) {
    const h = location.hash || '';
    const qi = h.indexOf('?');
    if (qi < 0) return '';
    return new URLSearchParams(h.slice(qi + 1)).get(key) || '';
}

export async function render(root) {
    const initialProfile = getHashParam('profile');
    let activeTab = initialProfile ? 'profiles' : 'env';
    let selectedProfile = initialProfile || 'goldendb-mysql';
    let currentDetail = null;
    let irSchema = null;
    let dsList = [];
    let profilesList = [];
    let capData = null;

    root.innerHTML = ''
        + '<div class="page-head reveal" style="--i:0">'
        +   '<div>'
        +     '<div class="overline">准备 · 驱动与元数据方案</div>'
        +     '<h1>驱动与元数据方案</h1>'
        +     '<p class="subtitle">管理 JDBC 驱动 JAR 与 Agent 环境 · 观测/覆写各数据库（如 GoldenDB）的 YAML 元数据查询与 IR 映射 · 在线试跑调试</p>'
        +   '</div>'
        + '</div>'

        + '<nav class="tabs reveal" style="--i:1" id="drv-tabs">'
        +   '<button type="button" class="tab' + (activeTab === 'env' ? ' active' : '') + '" data-tab="env">环境与 JDBC 驱动 JAR</button>'
        +   '<button type="button" class="tab' + (activeTab === 'profiles' ? ' active' : '') + '" data-tab="profiles">元数据查询方案 (YAML) &amp; 新增数据库</button>'
        + '</nav>'

        /* ── Tab 1: Environment & JDBC JARs ──────────────────── */
        + '<div id="drv-tab-env" style="' + (activeTab === 'env' ? '' : 'display:none') + '">'
        +   '<div class="panel reveal" style="--i:2">'
        +     '<div class="panel-head">'
        +       '<span class="panel-title">Agent 运行环境与全局设置</span>'
        +       '<button type="button" class="btn-ghost btn-sm" id="btn-ensure-agent">检测 / 下载 owl-agent.jar</button>'
        +     '</div>'
        +     '<div class="env-cards" id="env-cards"></div>'
        +     '<div class="grid-3" style="margin-top:14px">'
        +       '<div class="field"><label>全局 JAR 目录 (jars_dir)</label><input type="text" id="ag-jars-dir" class="mono" placeholder="留空默认 ~/.owl/migrate/jars"></div>'
        +       '<div class="field"><label>自定义 owl-agent.jar 路径（可选）</label><input type="text" id="ag-agent-jar" class="mono" placeholder="留空自动在 jars_dir 搜索"></div>'
        +       '<div class="field"><label>JAVA_HOME（可选）</label><input type="text" id="ag-java-home" class="mono" placeholder="留空使用 PATH 中的 java"></div>'
        +       '<div class="field"><label>JVM 选项（可选，空格分隔）</label><input type="text" id="ag-jvm-opts" class="mono" placeholder="例：-Xmx256m"></div>'
        +     '</div>'
        +     '<div class="form-actions" style="border-top:none;padding-top:4px;margin-top:0">'
        +       '<button type="button" class="btn-primary btn-sm" id="btn-save-agent">保存全局 Agent 设置</button>'
        +       '<span id="ag-save-msg" class="status-msg"></span>'
        +     '</div>'
        +   '</div>'

        +   '<div class="panel reveal" style="--i:3">'
        +     '<div class="panel-head">'
        +       '<span class="panel-title">JDBC 驱动 JAR 库 <span class="badge" id="jar-dir-badge"></span></span>'
        +       '<label class="btn-primary btn-sm" style="cursor:pointer">上传 .jar 驱动<input type="file" id="jar-file-input" accept=".jar" style="display:none"></label>'
        +     '</div>'
        +     '<div class="dropzone" id="jar-dropzone">将厂商 JDBC 驱动（如 <code>goldendb-jdbc-*.jar</code>、<code>ojdbc8.jar</code>、<code>DmJdbcDriver18.jar</code>、<code>mysql-connector-j-*.jar</code>）拖拽到此，或点击右上角上传</div>'
        +     '<table class="data-table" style="margin-top:12px">'
        +       '<thead><tr><th>文件名</th><th>大小</th><th>匹配数据库类型</th><th>路径</th><th>操作</th></tr></thead>'
        +       '<tbody id="jar-table-body"></tbody>'
        +     '</table>'
        +   '</div>'

        +   '<div class="panel reveal" style="--i:4">'
        +     '<div class="panel-head"><span class="panel-title">全数据库通道与驱动就绪矩阵</span></div>'
        +     '<table class="data-table">'
        +       '<thead><tr><th>数据库类型</th><th>语义族</th><th>Native 原生</th><th>Agent (JDBC)</th><th>驱动类 / 预期 JAR</th><th>元数据方案</th></tr></thead>'
        +       '<tbody id="cap-matrix-body"></tbody>'
        +     '</table>'
        +   '</div>'
        + '</div>'

        /* ── Tab 2: YAML Metadata Profiles & Sandbox ─────────── */
        + '<div id="drv-tab-profiles" style="' + (activeTab === 'profiles' ? '' : 'display:none') + '">'
        +   '<div class="drivers-split reveal" style="--i:2">'
        +     '<div class="panel drivers-list-panel">'
        +       '<div class="panel-head">'
        +         '<span class="panel-title">数据库方案</span>'
        +         '<button type="button" class="btn-primary btn-sm" id="btn-new-profile">+ 新增库</button>'
        +       '</div>'
        +       '<input type="text" id="prof-search" placeholder="筛选方言，如 goldendb…" style="margin-bottom:10px;width:100%">'
        +       '<div id="prof-list" class="prof-list"></div>'
        +       '<div class="field-help" id="prof-dir-hint" style="margin-top:10px"></div>'
        +     '</div>'

        +     '<div class="drivers-main">'
        +       '<div class="panel">'
        +         '<div class="panel-head">'
        +           '<div><span class="panel-title" id="prof-title">选择方案</span> <span class="badge" id="prof-source-badge"></span></div>'
        +           '<div class="panel-actions">'
        +             '<button type="button" class="btn-ghost btn-sm" id="btn-toggle-ir">IR 字段速查表</button>'
        +             '<button type="button" class="btn-ghost btn-sm" id="btn-download-yaml">下载 YAML</button>'
        +             '<button type="button" class="btn-danger btn-sm" id="btn-delete-profile" style="display:none">恢复默认</button>'
        +             '<button type="button" class="btn-primary btn-sm" id="btn-save-profile">保存 YAML</button>'
        +           '</div>'
        +         '</div>'
        +         '<p class="field-help" id="prof-desc" style="margin-bottom:10px"></p>'
        +         '<div id="ir-cheatsheet" class="ir-cheatsheet" style="display:none"></div>'
        +         '<div class="field">'
        +           '<div style="display:flex;justify-content:space-between;align-items:center;margin-bottom:4px">'
        +             '<label style="margin:0">元数据查询与 IR 映射配置 (YAML — 单一事实源)</label>'
        +             '<label style="font-size:12px;color:var(--text-2);display:flex;align-items:center;gap:6px;margin:0">'
        +               '<input type="checkbox" id="chk-raw-yaml"> 仅查看/编辑差异覆写原文（取消勾选查看完整合并后 YAML）'
        +             '</label>'
        +           '</div>'
        +           '<textarea id="prof-yaml-editor" class="mono yaml-editor" rows="20" spellcheck="false"></textarea>'
        +           '<div class="field-help">保存后立即热生效并持久化到 <code>~/.owl/migrate/profiles/&lt;name&gt;.yaml</code>；含 <code>jdbc:</code> 段的新增库会自动注册到数据源、配置页和 Agent 通道。</div>'
        +         '</div>'
        +       '</div>'

        +       '<div class="panel">'
        +         '<div class="panel-head"><span class="panel-title">在线试跑元数据查询（直接验证当前编辑器 YAML）</span></div>'
        +         '<div class="grid-4">'
        +           '<div class="field"><label>选择已保存数据源</label><select id="dr-ds"><option value="">— 手填 DSN —</option></select></div>'
        +           '<div class="field"><label>查询对象类型</label><select id="dr-object"></select></div>'
        +           '<div class="field"><label>Schema（留空用数据源默认）</label><input type="text" id="dr-schema" class="mono" placeholder="如 APP / public / mydb"></div>'
        +           '<div class="field"><label>通道</label><select id="dr-channel"><option value="auto">auto（推荐）</option><option value="native">native</option><option value="agent">agent</option></select></div>'
        +         '</div>'
        +         '<div class="field" id="dr-manual-dsn-wrap"><label>手动 DSN（未选数据源时必填）</label><input type="text" id="dr-dsn" class="mono" placeholder="user:pass@tcp(host:3306)/dbname 或 oracle://user:pass@host:1521/service"></div>'
        +         '<div class="form-actions" style="border-top:none;padding-top:0;margin-top:0">'
        +           '<button type="button" class="btn-primary btn-sm" id="btn-dry-run">试跑当前 YAML</button>'
        +           '<span id="dr-status" class="status-msg"></span>'
        +         '</div>'
        +         '<div id="dr-result" style="display:none;margin-top:12px"></div>'
        +       '</div>'
        +     '</div>'
        +   '</div>'
        + '</div>';

    // Tab switching
    root.querySelectorAll('#drv-tabs .tab').forEach(btn => {
        btn.addEventListener('click', () => {
            activeTab = btn.dataset.tab;
            root.querySelectorAll('#drv-tabs .tab').forEach(b => b.classList.toggle('active', b.dataset.tab === activeTab));
            root.querySelector('#drv-tab-env').style.display = activeTab === 'env' ? '' : 'none';
            root.querySelector('#drv-tab-profiles').style.display = activeTab === 'profiles' ? '' : 'none';
        });
    });

    // ── Tab 1 logic: Environment & JARs ───────────────────────
    async function loadEnvTab() {
        const [settings, jarsResp, caps] = await Promise.all([
            window.api.get('/api/v1/agent/settings'),
            window.api.get('/api/v1/agent/jars'),
            fetchCapabilities(true),
        ]);
        capData = caps;

        const envCards = root.querySelector('#env-cards');
        const jFound = settings.java && settings.java.found;
        const aFound = settings.agent_jar_status && settings.agent_jar_status.found;
        envCards.innerHTML = ''
            + '<div class="env-card ' + (jFound ? 'ok' : 'warn') + '">'
            +   '<div class="env-card-label">Java 运行环境 (JRE)</div>'
            +   '<div class="env-card-val mono">' + (jFound ? '✓ ' + escapeHtml(settings.java.path) : '✗ 未找到 java') + '</div>'
            +   '<div class="field-help">Native 直连不需要 Java；仅使用 Agent (JDBC) 通道时需要 JRE 8+</div>'
            + '</div>'
            + '<div class="env-card ' + (aFound ? 'ok' : 'info') + '">'
            +   '<div class="env-card-label">owl-agent.jar (JDBC Sidecar)</div>'
            +   '<div class="env-card-val mono">' + (aFound ? '✓ ' + escapeHtml(settings.agent_jar_status.path) : '⏳ 未就绪（首次连接自动下载）') + '</div>'
            +   '<div class="field-help">离线环境可点击上方上传，或配置 <code>' + escapeHtml(settings.agent_jar_url_env || 'OWLJDBC_AGENT_JAR_URL') + '</code></div>'
            + '</div>'
            + '<div class="env-card info">'
            +   '<div class="env-card-label">当前 JAR 检索目录</div>'
            +   '<div class="env-card-val mono">' + escapeHtml(settings.jars_dir || settings.default_jars_dir) + '</div>'
            +   '<div class="field-help">同时回退检索当前工作目录 (.)</div>'
            + '</div>';

        root.querySelector('#ag-jars-dir').value = (settings.saved && settings.saved.jars_dir) || settings.jars_dir || '';
        root.querySelector('#ag-agent-jar').value = (settings.saved && settings.saved.agent_jar) || '';
        root.querySelector('#ag-java-home').value = (settings.saved && settings.saved.java_home) || '';
        const savedOpts = (settings.saved && (settings.saved.jvm_opts || settings.saved.JvmOpts)) || settings.jvm_opts || [];
        root.querySelector('#ag-jvm-opts').value = savedOpts.join(' ');

        root.querySelector('#jar-dir-badge').textContent = jarsResp.jars_dir || '';
        const jarBody = root.querySelector('#jar-table-body');
        const jars = jarsResp.jars || [];
        if (!jars.length) {
            jarBody.innerHTML = '<tr><td colspan="5" class="lib-empty">暂无 JAR 文件，请上传对应数据库的 JDBC 驱动 .jar</td></tr>';
        } else {
            jarBody.innerHTML = '';
            jars.forEach(j => {
                const tr = document.createElement('tr');
                tr.innerHTML = '<td class="mono">' + escapeHtml(j.name) + (j.is_agent_jar ? ' <span class="badge badge-accent">sidecar</span>' : '') + '</td>'
                    + '<td class="mono">' + escapeHtml(window.humanSize ? window.humanSize(j.size) : j.size + ' B') + '</td>'
                    + '<td class="mono">' + escapeHtml((j.matched_types || []).join(', ') || (j.is_agent_jar ? 'owl-agent' : '未匹配到任何 glob')) + '</td>'
                    + '<td class="mono" style="color:var(--text-2);font-size:12px">' + escapeHtml(j.path) + '</td>'
                    + '<td>' + (j.deletable ? '<button type="button" class="btn-danger btn-sm" data-del-jar="' + escapeHtml(j.name) + '">删除</button>' : '<span class="field-help">只读目录</span>') + '</td>';
                jarBody.appendChild(tr);
            });
            jarBody.querySelectorAll('[data-del-jar]').forEach(b => {
                b.addEventListener('click', async () => {
                    const fn = b.dataset.delJar;
                    if (!window.confirm('确认删除 JAR 文件 ' + fn + '？')) return;
                    try {
                        await window.api.del('/api/v1/agent/jars/' + encodeURIComponent(fn));
                        invalidateCapabilities();
                        window.toast.ok('已删除 ' + fn, '');
                        await loadEnvTab();
                    } catch (e) { window.toast.err('删除失败', e.message || ''); }
                });
            });
        }

        const matBody = root.querySelector('#cap-matrix-body');
        matBody.innerHTML = '';
        (caps.types || []).forEach(c => {
            const tr = document.createElement('tr');
            const natBadge = c.native
                ? '<span class="badge badge-green">✓ 已编译</span>'
                : (c.native_tag ? '<span class="badge">缺 -tags ' + escapeHtml(c.native_tag) + '</span>' : '<span class="badge">无原生驱动</span>');
            const agBadge = !c.agent
                ? '<span class="badge">—</span>'
                : (c.jar_path ? '<span class="badge badge-green">✓ JAR 就绪</span>' : '<span class="badge badge-amber">缺驱动 JAR</span>');
            const drvInfo = c.agent
                ? '<div class="mono" style="font-size:12px">' + escapeHtml(c.driver_class || '-') + '</div>'
                  + '<div class="field-help" style="margin:0">' + escapeHtml((c.jar_globs || []).join(' | ')) + '</div>'
                : '<span class="field-help">仅嵌入式 Native</span>';
            const profLink = c.profile_name
                ? '<button type="button" class="btn-ghost btn-sm" data-open-prof="' + escapeHtml(c.profile_name) + '">' + escapeHtml(c.profile_name) + (c.profile_source === 'override' ? ' *' : '') + '</button>'
                : '<span class="field-help">PRAGMA 内置</span>';
            tr.innerHTML = '<td class="mono"><strong>' + escapeHtml(c.type) + '</strong></td>'
                + '<td class="mono">' + escapeHtml(c.family || '-') + '</td>'
                + '<td>' + natBadge + '</td>'
                + '<td>' + agBadge + '</td>'
                + '<td>' + drvInfo + '</td>'
                + '<td>' + profLink + '</td>';
            matBody.appendChild(tr);
        });
        matBody.querySelectorAll('[data-open-prof]').forEach(btn => {
            btn.addEventListener('click', () => {
                selectedProfile = btn.dataset.openProf;
                root.querySelector('#drv-tabs .tab[data-tab="profiles"]').click();
                selectProfile(selectedProfile);
            });
        });
    }

    async function uploadJarFile(file) {
        if (!file) return;
        if (!file.name.toLowerCase().endsWith('.jar')) {
            window.toast.err('文件格式错误', '仅支持上传 .jar 文件');
            return;
        }
        window.toast.show('正在上传 ' + file.name + '…', '', 'info');
        const fd = new FormData();
        fd.append('file', file);
        try {
            const resp = await fetch('/api/v1/agent/jars', {
                method: 'POST',
                headers: window.api._headers(),
                body: fd,
            }).then(r => window.api._handle(r));
            invalidateCapabilities();
            window.toast.ok('上传成功', resp.message || file.name);
            await loadEnvTab();
        } catch (e) {
            window.toast.err('上传失败', e.message || String(e));
        }
    }

    root.querySelector('#jar-file-input').addEventListener('change', e => {
        const f = e.target.files && e.target.files[0];
        if (f) uploadJarFile(f);
        e.target.value = '';
    });
    const dz = root.querySelector('#jar-dropzone');
    dz.addEventListener('dragover', e => { e.preventDefault(); dz.classList.add('dragover'); });
    dz.addEventListener('dragleave', () => dz.classList.remove('dragover'));
    dz.addEventListener('drop', e => {
        e.preventDefault(); dz.classList.remove('dragover');
        const f = e.dataTransfer && e.dataTransfer.files && e.dataTransfer.files[0];
        if (f) uploadJarFile(f);
    });

    root.querySelector('#btn-save-agent').addEventListener('click', async () => {
        const msg = root.querySelector('#ag-save-msg');
        msg.textContent = '保存中…'; msg.className = 'status-msg';
        try {
            await window.api.put('/api/v1/agent/settings', {
                jars_dir: root.querySelector('#ag-jars-dir').value.trim(),
                agent_jar: root.querySelector('#ag-agent-jar').value.trim(),
                java_home: root.querySelector('#ag-java-home').value.trim(),
                jvm_opts: root.querySelector('#ag-jvm-opts').value.trim().split(/\s+/).filter(Boolean),
            });
            invalidateCapabilities();
            msg.textContent = '✓ 已保存到 ~/.owl/migrate/agent.yaml'; msg.className = 'status-msg ok';
            window.toast.ok('Agent 全局设置已保存', '');
            await loadEnvTab();
        } catch (e) {
            msg.textContent = '✗ ' + (e.message || e); msg.className = 'status-msg fail';
        }
    });

    root.querySelector('#btn-ensure-agent').addEventListener('click', async () => {
        window.toast.show('正在检测 / 拉取 owl-agent.jar…', '', 'info');
        try {
            const resp = await window.api.post('/api/v1/agent/ensure-jar', {});
            if (resp.ok) {
                invalidateCapabilities();
                window.toast.ok('owl-agent.jar 就绪', resp.path);
                await loadEnvTab();
            } else {
                window.toast.err('下载失败（请离线手动上传）', resp.error || '');
            }
        } catch (e) {
            window.toast.err('检测失败', e.message || '');
        }
    });

    // ── Tab 2 logic: YAML Metadata Profiles & Dry-Run ─────────
    const profListEl = root.querySelector('#prof-list');
    const profSearchEl = root.querySelector('#prof-search');
    const editorEl = root.querySelector('#prof-yaml-editor');
    const chkRawEl = root.querySelector('#chk-raw-yaml');
    const drObjEl = root.querySelector('#dr-object');
    const drDsEl = root.querySelector('#dr-ds');

    function renderProfileList() {
        const kw = (profSearchEl.value || '').trim().toLowerCase();
        const filtered = profilesList.filter(p =>
            !kw || p.name.includes(kw) || (p.display_name || '').toLowerCase().includes(kw) || (p.family || '').includes(kw));
        profListEl.innerHTML = '';
        filtered.forEach(p => {
            const item = document.createElement('button');
            item.type = 'button';
            item.className = 'prof-item' + (p.name === selectedProfile ? ' active' : '');
            const srcTag = p.source === 'override' ? '<span class="badge badge-amber">已覆写</span>'
                : p.source === 'custom' ? '<span class="badge badge-accent">自定义</span>'
                : '<span class="badge">内置</span>';
            item.innerHTML = '<div class="prof-item-top"><span class="mono">' + escapeHtml(p.name) + '</span>' + srcTag + '</div>'
                + '<div class="prof-item-sub">' + escapeHtml(p.display_name || p.family) + ' · ' + (p.supported_objects ? p.supported_objects.length : 0) + ' 类查询</div>';
            item.addEventListener('click', () => selectProfile(p.name));
            profListEl.appendChild(item);
        });
    }

    profSearchEl.addEventListener('input', renderProfileList);

    async function loadProfilesList() {
        const resp = await window.api.get('/api/v1/profiles');
        profilesList = resp.profiles || [];
        root.querySelector('#prof-dir-hint').innerHTML = '自定义与覆写目录：<code>' + escapeHtml(resp.profiles_dir || '') + '</code>';
        renderProfileList();
    }

    async function selectProfile(name) {
        selectedProfile = name;
        renderProfileList();
        try {
            const detail = await window.api.get('/api/v1/profiles/' + encodeURIComponent(name));
            currentDetail = detail;
            root.querySelector('#prof-title').textContent = detail.name + (detail.profile && detail.profile.display_name ? ' — ' + detail.profile.display_name : '');
            const badge = root.querySelector('#prof-source-badge');
            badge.textContent = detail.source === 'override' ? '已覆写内置' : detail.source === 'custom' ? '用户自定义' : '内置默认';
            badge.className = 'badge ' + (detail.source === 'override' ? 'badge-amber' : detail.source === 'custom' ? 'badge-accent' : '');
            root.querySelector('#prof-desc').textContent = (detail.profile && detail.profile.description) || '';

            const delBtn = root.querySelector('#btn-delete-profile');
            if (detail.source === 'override') {
                delBtn.style.display = '';
                delBtn.textContent = '恢复内置默认';
            } else if (detail.source === 'custom') {
                delBtn.style.display = '';
                delBtn.textContent = '删除自定义库';
            } else {
                delBtn.style.display = 'none';
            }

            chkRawEl.checked = false;
            editorEl.value = detail.resolved_yaml || detail.raw_yaml || '';
        } catch (e) {
            window.toast.err('加载方案失败', e.message || '');
        }
    }

    chkRawEl.addEventListener('change', () => {
        if (!currentDetail) return;
        editorEl.value = chkRawEl.checked ? (currentDetail.raw_yaml || currentDetail.resolved_yaml || '') : (currentDetail.resolved_yaml || '');
    });

    root.querySelector('#btn-save-profile').addEventListener('click', async () => {
        if (!selectedProfile) return;
        try {
            const resp = await window.api.put('/api/v1/profiles/' + encodeURIComponent(selectedProfile), {
                yaml: editorEl.value,
            });
            invalidateCapabilities();
            window.toast.ok('已保存并热生效：' + resp.name, resp.source_path || '');
            await loadProfilesList();
            await selectProfile(resp.name);
            loadEnvTab();
        } catch (e) {
            window.toast.err('校验/保存失败', e.message || String(e));
        }
    });

    root.querySelector('#btn-delete-profile').addEventListener('click', async () => {
        if (!selectedProfile || !currentDetail) return;
        const msg = currentDetail.source === 'override'
            ? '确认删除覆写文件并恢复 ' + selectedProfile + ' 的内置默认方案？'
            : '确认删除自定义数据库 ' + selectedProfile + '？';
        if (!window.confirm(msg)) return;
        try {
            const resp = await window.api.del('/api/v1/profiles/' + encodeURIComponent(selectedProfile));
            invalidateCapabilities();
            window.toast.ok(resp.reverted ? '已恢复内置默认' : '已删除', selectedProfile);
            await loadProfilesList();
            const next = resp.reverted ? selectedProfile : (profilesList[0] ? profilesList[0].name : '');
            if (next) await selectProfile(next);
            loadEnvTab();
        } catch (e) {
            window.toast.err('操作失败', e.message || '');
        }
    });

    root.querySelector('#btn-download-yaml').addEventListener('click', () => {
        const blob = new Blob([editorEl.value], { type: 'text/yaml;charset=utf-8' });
        const a = document.createElement('a');
        a.href = URL.createObjectURL(blob);
        a.download = (selectedProfile || 'profile') + '.yaml';
        a.click();
        setTimeout(() => URL.revokeObjectURL(a.href), 1000);
    });

    root.querySelector('#btn-new-profile').addEventListener('click', () => {
        const name = window.prompt('输入新数据库类型名称（小写字母/数字/短横线，如 goldendb-v2、gbase8s、tidb）：', '');
        if (!name) return;
        const clean = name.trim().toLowerCase();
        if (!/^[a-z0-9][a-z0-9_-]{0,63}$/.test(clean)) {
            window.toast.err('名称格式错误', '仅支持小写字母、数字、短横线或下划线');
            return;
        }
        const fam = (window.prompt('选择兼容语义族（决定分页/引用/DDL 基族）：输入 mysql、oracle 或 postgres', 'oracle') || 'oracle').trim().toLowerCase();
        const family = ['mysql', 'oracle', 'postgres'].includes(fam) ? fam : 'oracle';
        selectedProfile = clean;
        currentDetail = { name: clean, source: 'custom', resolved_yaml: NEW_DB_TEMPLATE(clean, family), raw_yaml: NEW_DB_TEMPLATE(clean, family) };
        root.querySelector('#prof-title').textContent = clean + ' — 新建自定义数据库（未保存）';
        const badge = root.querySelector('#prof-source-badge');
        badge.textContent = '草稿'; badge.className = 'badge badge-accent';
        root.querySelector('#prof-desc').textContent = '编辑下方 jdbc（驱动类、jar_globs、url_template）与 queries 元数据查询后，点击「试跑当前 YAML」或「保存 YAML」即可全局注册。';
        root.querySelector('#btn-delete-profile').style.display = 'none';
        editorEl.value = currentDetail.raw_yaml;
        window.toast.ok('已生成新库模板', '可修改后试跑或直接保存');
    });

    // IR cheat sheet
    async function loadIRSchema() {
        irSchema = await window.api.get('/api/v1/profiles/ir-schema');
        drObjEl.innerHTML = '';
        (irSchema.objects || []).forEach(obj => {
            const o = document.createElement('option');
            o.value = obj.object;
            o.textContent = obj.object + ' — ' + obj.label + ' (' + obj.ir_struct + ')';
            if (obj.object === 'tables') o.selected = true;
            drObjEl.appendChild(o);
        });
        const cs = root.querySelector('#ir-cheatsheet');
        cs.innerHTML = '<div style="margin-bottom:8px;font-weight:600">通用转换结构（SchemaModel IR）可映射字段速查</div>'
            + '<div class="ir-grid">'
            + (irSchema.objects || []).map(obj =>
                '<details class="ir-card"><summary><span class="mono">' + escapeHtml(obj.object) + '</span> → <code>' + escapeHtml(obj.ir_struct) + '</code> ' + (obj.core ? '<span class="badge badge-green">导出核心</span>' : '') + '</summary>'
                + '<table class="data-table ir-mini-table"><thead><tr><th>IR 字段</th><th>类型</th><th>说明</th></tr></thead><tbody>'
                + obj.fields.map(f => '<tr><td class="mono">' + escapeHtml(f.name) + (f.required ? ' *' : '') + '</td><td class="mono">' + escapeHtml(f.type) + '</td><td>' + escapeHtml(f.description) + '</td></tr>').join('')
                + '</tbody></table></details>'
            ).join('')
            + '</div>'
            + '<div class="field-help" style="margin-top:8px">可用 <code>transform</code>：'
            + Object.entries(irSchema.transforms || {}).filter(([k]) => k).map(([k, v]) => '<code>' + escapeHtml(k) + '</code>(' + escapeHtml(v) + ')').join(' · ')
            + '</div>';
    }

    root.querySelector('#btn-toggle-ir').addEventListener('click', () => {
        const cs = root.querySelector('#ir-cheatsheet');
        cs.style.display = cs.style.display === 'none' ? 'block' : 'none';
    });

    // Dry-run sandbox
    async function loadDataSourcesForDryRun() {
        try {
            dsList = await window.api.get('/api/v1/datasources') || [];
        } catch (e) { dsList = []; }
        drDsEl.innerHTML = '<option value="">— 手填 DSN —</option>';
        dsList.forEach(ds => {
            const o = document.createElement('option');
            o.value = ds.name;
            o.textContent = ds.name + ' (' + ds.type + (ds.schema ? ' · ' + ds.schema : '') + ')';
            drDsEl.appendChild(o);
        });
    }

    drDsEl.addEventListener('change', () => {
        const ds = dsList.find(d => d.name === drDsEl.value);
        root.querySelector('#dr-manual-dsn-wrap').style.display = drDsEl.value ? 'none' : '';
        if (ds) {
            if (ds.schema && !root.querySelector('#dr-schema').value) root.querySelector('#dr-schema').value = ds.schema;
            if (ds.channel) root.querySelector('#dr-channel').value = ds.channel;
        }
    });

    root.querySelector('#btn-dry-run').addEventListener('click', async () => {
        const st = root.querySelector('#dr-status');
        const box = root.querySelector('#dr-result');
        st.textContent = '试跑中…'; st.className = 'status-msg';
        box.style.display = 'none';
        const dsName = drDsEl.value;
        const dsObj = dsList.find(d => d.name === dsName);
        try {
            const resp = await window.api.post('/api/v1/profiles/' + encodeURIComponent(selectedProfile || 'mysql') + '/dry-run', {
                datasource: dsName,
                type: dsObj ? dsObj.type : selectedProfile,
                dsn: dsName ? '' : root.querySelector('#dr-dsn').value.trim(),
                schema: root.querySelector('#dr-schema').value.trim(),
                channel: root.querySelector('#dr-channel').value,
                object_type: drObjEl.value,
                draft_yaml: editorEl.value,
                limit: 20,
            });
            box.style.display = 'block';
            if (!resp.dry_run && resp.error) {
                st.textContent = '✗ ' + resp.error; st.className = 'status-msg fail';
                box.innerHTML = '<div class="cap-guide cap-err"><strong>连接/执行失败（通道：' + escapeHtml(resp.resolved_channel || '-') + '）</strong><div class="mono" style="margin-top:4px">' + escapeHtml(resp.error) + '</div></div>';
                return;
            }
            const dr = resp.dry_run;
            const ok = dr.status === 'ok' || dr.status === 'fallback_ok';
            st.textContent = (ok ? '✓ ' : '⚠ ') + dr.status + ' · ' + dr.total_fetched + ' 行 · ' + dr.elapsed_ms + 'ms（通道: ' + (resp.resolved_channel || '-') + '）';
            st.className = 'status-msg ' + (dr.error ? 'fail' : 'ok');

            let html = '<div class="dryrun-meta">'
                + '<span class="badge ' + (dr.error ? 'badge-red' : ok ? 'badge-green' : 'badge-amber') + '">' + escapeHtml(dr.status) + '</span>'
                + '<span class="badge">通道: ' + escapeHtml(resp.resolved_channel || '-') + '</span>'
                + '<span class="badge">耗时: ' + dr.elapsed_ms + 'ms</span>'
                + '<span class="badge">行数: ' + dr.total_fetched + (dr.truncated ? '+' : '') + '</span>'
                + (dr.fallback_index > 0 ? '<span class="badge badge-amber">命中 fallback #' + dr.fallback_index + '</span>' : '')
                + '</div>';
            if (dr.warning) {
                html += '<div class="cap-guide cap-warn" style="margin-top:8px">⚠ ' + escapeHtml(dr.warning) + '</div>';
            }
            if (dr.error) {
                html += '<div class="cap-guide cap-err" style="margin-top:8px">✗ ' + escapeHtml(dr.error) + '</div>';
            }
            if (dr.executed_sql) {
                html += '<div style="margin-top:10px"><div class="field-help" style="margin-bottom:4px">实际执行 SQL（绑定参数：<code>' + escapeHtml(JSON.stringify(dr.binds || [])) + '</code>）</div>'
                    + '<pre class="inline-code mono">' + escapeHtml(dr.executed_sql) + '</pre></div>';
            }
            if (dr.raw_rows && dr.raw_rows.length) {
                const cols = dr.columns || Object.keys(dr.raw_rows[0]);
                html += '<div style="margin-top:10px"><div class="field-help" style="margin-bottom:4px">原始 SQL 返回列与样例行（前 ' + dr.raw_rows.length + ' 行）</div>'
                    + '<div style="overflow-x:auto"><table class="data-table"><thead><tr>'
                    + cols.map(c => '<th class="mono">' + escapeHtml(c) + '</th>').join('')
                    + '</tr></thead><tbody>'
                    + dr.raw_rows.map(r => '<tr>' + cols.map(c => {
                        const v = r[c.toLowerCase()];
                        return '<td class="mono">' + (v === null || v === undefined ? '<span style="color:var(--text-3)">NULL</span>' : escapeHtml(String(v))) + '</td>';
                    }).join('') + '</tr>').join('')
                    + '</tbody></table></div></div>';
            }
            if (dr.mapped_ir) {
                html += '<div style="margin-top:10px"><div class="field-help" style="margin-bottom:4px">映射后的通用 IR 结构体对象（SchemaModel）</div>'
                    + '<pre class="inline-code mono" style="max-height:280px;overflow:auto">' + escapeHtml(JSON.stringify(dr.mapped_ir, null, 2)) + '</pre></div>';
            }
            box.innerHTML = html;
        } catch (e) {
            st.textContent = '✗ ' + (e.message || e); st.className = 'status-msg fail';
        }
    });

    await Promise.all([loadEnvTab(), loadProfilesList(), loadIRSchema(), loadDataSourcesForDryRun()]);
    if (selectedProfile) {
        await selectProfile(selectedProfile);
    }
}
