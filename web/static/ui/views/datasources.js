/* owl-migrate SPA · 数据源 view
   Manages reusable database connection profiles (web-UI only). Each profile
   stores type + schema + channel + optional compat_mode/jars_dir + encrypted DSN.
   Uses GET /api/v1/capabilities so all built-in, agent-only (dm/kingbase/timesten),
   and custom YAML profile databases are selectable with live Native/Agent guidance.
   ============================================================ */

import { escapeHtml, modalFocus } from '../util.js';
import {
    fetchCapabilities,
    populateGroupedDialectSelect,
    renderChannelGuidanceHTML,
    renderChannelLegendHTML,
} from '../capabilities.js';
import {
    dsnFamilyOf,
    defaultPortFor,
    dbFieldLabelFor,
    needsTenantField,
    needsCompatMode,
    buildDSNFromFields,
} from '../dsnModal.js';

export async function render(root /*Element*/, params) {
    const capData = await fetchCapabilities();

    root.innerHTML = ''
        + '<div class="page-head reveal" style="--i:0">'
        +   '<div>'
        +     '<div class="overline">准备 · 数据源</div>'
        +     '<h1>数据源</h1>'
        +     '<p class="subtitle">保存可复用的数据库连接（含 Native / Agent 通道偏好），配置页、元数据与 YAML 试跑一键选用</p>'
        +   '</div>'
        +   '<div class="panel-actions">'
        +     '<a href="#/drivers" class="btn-ghost">管理驱动与元数据方案</a>'
        +     '<button type="button" class="btn-primary" id="btn-new-ds">新建数据源</button>'
        +   '</div>'
        + '</div>'

        + '<div class="panel reveal" style="--i:1">'
        +   '<div class="panel-head"><span class="panel-title">数据源列表</span></div>'
        +   '<table class="data-table config-lib-table">'
        +     '<thead><tr><th scope="col">名称</th><th scope="col">类型</th><th scope="col">通道</th><th scope="col">Schema</th><th scope="col">备注</th><th scope="col">更新时间</th><th scope="col">操作</th></tr></thead>'
        +     '<tbody id="ds-list-body"></tbody>'
        +   '</table>'
        +   '<p class="field-help" style="margin-top:12px">'
        +     '提示：DSN 密码在服务端加密存储，列表与详情不回显；达梦 / 金仓 / 自定义 JDBC 库请将通道设为 <code>auto</code> 或 <code>agent</code>，并在「驱动与方案」上传对应 JDBC JAR。'
        +   '</p>'
        + '</div>';

    const btnNew = root.querySelector('#btn-new-ds');
    const tbody = root.querySelector('#ds-list-body');

    btnNew.addEventListener('click', () => dsModal(root, null, refresh));

    async function refresh() {
        try {
            const list = await window.api.get('/api/v1/datasources') || [];
            renderList(tbody, list, root, refresh, capData);
        } catch (e) {
            tbody.innerHTML = '<tr><td colspan="7" class="lib-empty">' + escapeHtml((e && e.message) || '加载失败') + '</td></tr>';
        }
    }

    await refresh();
}

function renderList(tbody, list, root, refresh) {
    tbody.innerHTML = '';
    if (!list.length) {
        tbody.innerHTML = '<tr><td colspan="7" class="lib-empty">暂无数据源，点击右上角「新建数据源」添加</td></tr>';
        return;
    }
    list.forEach(function (ds) {
        const tr = document.createElement('tr');

        const tdName = document.createElement('td');
        tdName.className = 'mono';
        tdName.textContent = ds.name;
        const connText = ds.host
            ? ds.host + (ds.port ? ':' + ds.port : '') + (ds.database ? '/' + ds.database : '')
            : (ds.database || '');
        if (connText) {
            const conn = document.createElement('div');
            conn.className = 'ds-conn';
            conn.textContent = connText;
            tdName.appendChild(conn);
        }
        tr.appendChild(tdName);

        const tdType = document.createElement('td');
        tdType.className = 'mono';
        tdType.textContent = ds.type || '-';
        tr.appendChild(tdType);

        const tdCh = document.createElement('td');
        const chVal = ds.channel || 'auto';
        tdCh.innerHTML = '<span class="badge ' + (chVal === 'agent' ? 'badge-accent' : '') + '">' + escapeHtml(chVal) + '</span>';
        tr.appendChild(tdCh);

        const tdSchema = document.createElement('td');
        tdSchema.className = 'mono';
        tdSchema.textContent = ds.schema || '-';
        tr.appendChild(tdSchema);

        const tdRemark = document.createElement('td');
        tdRemark.textContent = ds.remark || '-';
        tr.appendChild(tdRemark);

        const tdUpdated = document.createElement('td');
        tdUpdated.className = 'mono';
        tdUpdated.style.color = 'var(--text-2)';
        tdUpdated.textContent = (ds.updated || '').replace('T', ' ').slice(0, 19);
        tr.appendChild(tdUpdated);

        const tdActions = document.createElement('td');
        tdActions.className = 'lib-actions';
        tdActions.appendChild(dsButton('测试连接', 'btn-ghost', function () {
            testConn(ds.type, 'datasource:' + ds.name, ds.schema, ds.channel || 'auto', ds.compat_mode || '', ds.agent_jars_dir || '');
        }));
        tdActions.appendChild(dsButton('编辑', 'btn-ghost', function () {
            dsModal(root, ds, refresh);
        }));
        tdActions.appendChild(dsButton('删除', 'btn-danger', function () { delDS(ds.name, refresh); }));
        tr.appendChild(tdActions);

        tbody.appendChild(tr);
    });
}

function dsButton(text, cls, onclick) {
    const b = document.createElement('button');
    b.type = 'button';
    b.className = cls;
    b.textContent = text;
    b.addEventListener('click', onclick);
    return b;
}

async function testConn(type, dsn, schema, channel, compatMode, agentJarsDir, formFields, editName) {
    if (!type) { window.toast.warn('请选择类型', ''); return false; }
    if (!dsn && !formFields) { window.toast.warn('请填写 DSN', ''); return false; }
    window.toast.show('正在测试连接…', '', 'info');
    try {
        const resp = await window.api.post('/api/v1/conn/test', {
            type,
            dsn: dsn || '',
            fields: formFields || null,
            edit_name: editName || '',
            schema: schema || '',
            channel: channel || 'auto',
            compat_mode: compatMode || '',
            agent_jars_dir: agentJarsDir || '',
        });
        if (resp.error) {
            const detail = resp.error + (resp.hint ? '\n💡 ' + resp.hint : '');
            window.toast.err('连接失败（通道：' + (resp.resolved_channel || channel || 'auto') + '）', detail);
            return false;
        }
        const chTag = resp.resolved_channel ? ' [' + resp.resolved_channel + ']' : '';
        window.toast.ok('连接成功' + chTag, resp.latency != null ? resp.latency + 'ms' : '');
        return resp;
    } catch (e) {
        window.toast.err('连接失败', (e && e.message) || String(e));
        return false;
    }
}

async function delDS(name, refresh) {
    if (!window.confirm('确认删除数据源 "' + name + '"？')) return;
    try {
        await window.api.del('/api/v1/datasources/' + encodeURIComponent(name));
        window.toast.ok('已删除：' + name, '');
        refresh();
    } catch (e) {
        window.toast.err('删除失败', (e && e.message) || '');
    }
}

/* ── create / edit modal (shared with config.js & aiChat.js) ── */
export async function dsModal(root, record, onChange) {
    const isEdit = !!record;
    let detail = null;
    if (isEdit) {
        try {
            detail = await window.api.get('/api/v1/datasources/' + encodeURIComponent(record.name));
        } catch (e) { detail = null; }
    }
    const src = detail || record || {};
    const df = (detail && detail.fields) || {};
    const capData = await fetchCapabilities();
    const allTypes = (capData && Array.isArray(capData.types)) ? capData.types.map(t => t.type) : [];

    const overlay = document.createElement('div');
    overlay.className = 'dsn-modal-overlay';
    overlay.innerHTML = ''
        + '<div class="dsn-modal" role="dialog" aria-modal="true" aria-labelledby="ds-modal-title">'
        +   '<div class="dsn-modal-head"><h3 id="ds-modal-title">' + (isEdit ? '编辑数据源' : '新建数据源') + '</h3>'
        +     '<button type="button" class="btn-ghost dsn-modal-x" aria-label="关闭">×</button></div>'
        +   '<div class="dsn-modal-body">'
        +     '<div class="field"><label for="ds-f-name">名称 *</label><input id="ds-f-name" name="ds-name" type="text" spellcheck="false" placeholder="例如: prod-goldendb"></div>'
        +     '<div class="field"><label for="ds-f-type">数据库类型 *</label><select id="ds-f-type" name="ds-type"></select></div>'
        +     '<div class="field"><label for="ds-f-channel">连接通道</label>'
        +       '<select id="ds-f-channel" name="ds-channel">'
        +         '<option value="auto">auto（推荐：优先原生驱动，缺失自动切 Agent JDBC）</option>'
        +         '<option value="native">native（仅 Go 原生驱动，零 JVM）</option>'
        +         '<option value="agent">agent（强制走 JVM + JDBC JAR）</option>'
        +       '</select>'
        +       renderChannelLegendHTML()
        +       '<div id="ds-cap-guide"></div>'
        +     '</div>'
        +     '<div class="field" id="ds-compat-wrap" style="display:none"><label for="ds-f-compat">租户兼容模式（可选）</label>'
        +       '<select id="ds-f-compat" name="ds-compat"><option value="">自动探测</option><option value="mysql">mysql</option><option value="oracle">oracle</option></select>'
        +     '</div>'
        +     '<div class="field"><label for="ds-f-schema">Schema</label><input id="ds-f-schema" name="ds-schema" type="text" spellcheck="false" placeholder="Oracle: 用户名; MySQL/GoldenDB: 库名; PG: schema 名"></div>'
        +     '<div class="field" id="ds-raw-toggle-wrap" style="margin-bottom:4px">'
        +       '<label style="display:flex;align-items:center;gap:6px;font-weight:400;font-size:12.5px">'
        +         '<input type="checkbox" id="ds-f-raw-mode"> 直接填写原始 DSN / JDBC URL（适用 TimesTen 或自定义 kv/JDBC 串）'
        +       '</label>'
        +     '</div>'
        +     '<div class="field" id="ds-raw-dsn-wrap" style="display:none"><label for="ds-f-raw-dsn">原始 DSN / JDBC URL *</label>'
        +       '<input id="ds-f-raw-dsn" name="ds-raw-dsn" type="text" class="mono" spellcheck="false" placeholder="如 jdbc:... 或完整连接串">'
        +     '</div>'
        +     '<div class="field" data-conn><label for="ds-f-username">用户名 *</label><input id="ds-f-username" name="ds-username" type="text" spellcheck="false" autocomplete="off"></div>'
        +     '<div class="field" data-tenant style="display:none"><label for="ds-f-tenant">租户名 (OceanBase)</label><input id="ds-f-tenant" name="ds-tenant" type="text" spellcheck="false" placeholder="如 test / oracle_tenant（直连 OBServer 必填）"></div>'
        +     '<div class="field" data-tenant style="display:none"><label for="ds-f-cluster">集群名 (OBProxy 多集群可选)</label><input id="ds-f-cluster" name="ds-cluster" type="text" spellcheck="false" placeholder="如 obcluster（2881 直连留空）"></div>'
        +     '<div class="field" data-conn><label for="ds-f-password" id="ds-password-label">密码 *</label>'
        +       '<input id="ds-f-password" name="ds-password" type="password" spellcheck="false" autocomplete="new-password">'
        +       (isEdit ? '<div class="field-help" id="ds-password-hint"></div>' : '')
        +     '</div>'
        +     '<div class="field" data-conn><label for="ds-f-host">主机 *</label><input id="ds-f-host" name="ds-host" type="text" spellcheck="false" autocomplete="off"></div>'
        +     '<div class="field" data-conn><label for="ds-f-port">端口</label><input id="ds-f-port" name="ds-port" type="text" spellcheck="false" autocomplete="off" inputmode="numeric"></div>'
        +     '<div class="field" data-db><label for="ds-f-database" id="ds-db-label">数据库名 *</label><input id="ds-f-database" name="ds-database" type="text" spellcheck="false" autocomplete="off"></div>'
        +     '<div class="field" data-fam="extra"><label for="ds-f-extra">连接参数</label>'
        +       '<input id="ds-f-extra" name="ds-extra" type="text" spellcheck="false" autocomplete="off" class="mono" placeholder="可选，如 sslmode=disable / charset=utf8mb4">'
        +     '</div>'
        +     '<div class="field"><label for="ds-f-jars-dir">专属 Agent JAR 目录（可选）</label><input id="ds-f-jars-dir" name="ds-jars-dir" type="text" class="mono" spellcheck="false" placeholder="留空使用「驱动与方案」中的全局 JAR 目录"></div>'
        +     '<div class="field"><label for="ds-f-remark">备注</label><input id="ds-f-remark" name="ds-remark" type="text" spellcheck="false" placeholder="可选"></div>'
        +     '<div class="field-help">密码在服务端加密保存，列表与编辑不回显。</div>'
        +   '</div>'
        +   '<div class="dsn-modal-actions">'
        +     '<button type="button" class="btn-ghost" id="ds-test" style="margin-right:auto">测试连接</button>'
        +     '<button type="button" class="btn-ghost" id="ds-cancel">取消</button>'
        +     '<button type="button" class="btn-primary" id="ds-save">保存</button>'
        +   '</div>'
        + '</div>';
    root.appendChild(overlay);
    document.body.classList.add('modal-open');
    overlay.classList.add('open');
    const dsFocus = modalFocus(overlay);
    dsFocus.open();

    const nameEl = overlay.querySelector('[name="ds-name"]');
    const typeEl = overlay.querySelector('[name="ds-type"]');
    const channelEl = overlay.querySelector('[name="ds-channel"]');
    const compatEl = overlay.querySelector('[name="ds-compat"]');
    const schemaEl = overlay.querySelector('[name="ds-schema"]');
    const rawToggleEl = overlay.querySelector('#ds-f-raw-mode');
    const rawDsnEl = overlay.querySelector('[name="ds-raw-dsn"]');
    const usernameEl = overlay.querySelector('[name="ds-username"]');
    const tenantEl = overlay.querySelector('[name="ds-tenant"]');
    const clusterEl = overlay.querySelector('[name="ds-cluster"]');
    const passwordEl = overlay.querySelector('[name="ds-password"]');
    const hostEl = overlay.querySelector('[name="ds-host"]');
    const portEl = overlay.querySelector('[name="ds-port"]');
    const databaseEl = overlay.querySelector('[name="ds-database"]');
    const extraEl = overlay.querySelector('[name="ds-extra"]');
    const jarsDirEl = overlay.querySelector('[name="ds-jars-dir"]');
    const remarkEl = overlay.querySelector('[name="ds-remark"]');
    const capGuideEl = overlay.querySelector('#ds-cap-guide');
    const saveBtn = overlay.querySelector('#ds-save');
    const cancelBtn = overlay.querySelector('#ds-cancel');
    const testBtn = overlay.querySelector('#ds-test');
    const passwordLabel = overlay.querySelector('#ds-password-label');
    const passwordHint = overlay.querySelector('#ds-password-hint');

    const defaultType = src.type || (allTypes.includes('mysql') ? 'mysql' : (allTypes[0] || 'mysql'));
    populateGroupedDialectSelect(typeEl, allTypes, capData, defaultType);

    nameEl.value = src.name || '';
    nameEl.disabled = isEdit;
    channelEl.value = src.channel || 'auto';
    compatEl.value = src.compat_mode || '';
    schemaEl.value = src.schema || '';

    // Decompose OceanBase user@tenant#cluster if present
    let initUser = df.username || '';
    let initTenant = '';
    let initCluster = '';
    if (needsTenantField(defaultType) && initUser.indexOf('@') >= 0) {
        const hashIdx = initUser.indexOf('#');
        if (hashIdx >= 0) { initCluster = initUser.slice(hashIdx + 1); initUser = initUser.slice(0, hashIdx); }
        const atIdx = initUser.indexOf('@');
        if (atIdx >= 0) { initTenant = initUser.slice(atIdx + 1); initUser = initUser.slice(0, atIdx); }
    }
    usernameEl.value = initUser;
    tenantEl.value = initTenant;
    clusterEl.value = initCluster;
    hostEl.value = df.host || '';
    portEl.value = df.port || '';
    databaseEl.value = df.database || '';
    extraEl.value = df.extra || '';
    jarsDirEl.value = src.agent_jars_dir || '';
    remarkEl.value = src.remark || '';

    if (isEdit) {
        passwordEl.placeholder = '留空保持不变';
        passwordEl.value = '';
        if (detail && detail.password_set) {
            passwordLabel.textContent = '密码（已设置，留空保持不变）';
            if (passwordHint) passwordHint.textContent = '已设置密码，留空则沿用原密码。';
        } else {
            passwordLabel.textContent = '密码 *';
            if (passwordHint) passwordHint.textContent = '未设置密码，请填写。';
        }
    } else {
        passwordEl.placeholder = '必填';
        passwordLabel.textContent = '密码 *';
    }

    let lastAutoPort = '';

    function refreshGuide() {
        capGuideEl.innerHTML = renderChannelGuidanceHTML(capData, typeEl.value, channelEl.value);
    }

    function applyFamily() {
        const t = typeEl.value;
        const fam = dsnFamilyOf(t, capData);
        const forceRaw = fam === 'raw';
        if (forceRaw) rawToggleEl.checked = true;
        const isRaw = rawToggleEl.checked;
        const isFile = fam === 'file';
        const showTenant = !isRaw && needsTenantField(t);

        overlay.querySelector('#ds-raw-toggle-wrap').style.display = isFile ? 'none' : '';
        overlay.querySelector('#ds-raw-dsn-wrap').style.display = (!isFile && isRaw) ? '' : 'none';
        overlay.querySelectorAll('[data-conn]').forEach(el => { el.style.display = (isFile || isRaw) ? 'none' : ''; });
        overlay.querySelectorAll('[data-tenant]').forEach(el => { el.style.display = showTenant ? '' : 'none'; });
        overlay.querySelector('[data-db]').style.display = isRaw ? 'none' : '';
        overlay.querySelector('[data-fam="extra"]').style.display = (isFile || isRaw) ? 'none' : '';
        overlay.querySelector('#ds-compat-wrap').style.display = needsCompatMode(t) ? '' : 'none';

        const dbLabel = overlay.querySelector('#ds-db-label');
        if (dbLabel) dbLabel.textContent = dbFieldLabelFor(t, capData);

        // Auto-update port whenever the user hasn't typed a custom port.
        const defPort = defaultPortFor(t, capData);
        if (!isEdit && (!portEl.value || portEl.value === lastAutoPort) && defPort) {
            portEl.value = defPort;
            lastAutoPort = defPort;
        }
        refreshGuide();
    }

    typeEl.addEventListener('change', applyFamily);
    channelEl.addEventListener('change', refreshGuide);
    rawToggleEl.addEventListener('change', applyFamily);
    applyFamily();
    nameEl.focus();

    function readFields() {
        let user = usernameEl.value.trim();
        const tenant = tenantEl.value.trim();
        const cluster = clusterEl.value.trim();
        if (needsTenantField(typeEl.value) && tenant && user.indexOf('@') < 0) {
            user += '@' + tenant;
            if (cluster && user.indexOf('#') < 0) user += '#' + cluster;
        }
        return {
            username: user,
            password: passwordEl.value,
            host: hostEl.value.trim(),
            port: portEl.value.trim(),
            database: databaseEl.value.trim(),
            extra: extraEl.value.trim(),
            tenant,
            cluster,
            raw_dsn: rawDsnEl.value.trim(),
        };
    }

    function close() {
        overlay.classList.remove('open');
        document.body.classList.remove('modal-open');
        dsFocus.close();
        if (overlay.parentNode) overlay.parentNode.removeChild(overlay);
    }

    cancelBtn.addEventListener('click', close);
    overlay.querySelector('.dsn-modal-x').addEventListener('click', close);
    overlay.addEventListener('click', e => { if (e.target === overlay) close(); });
    overlay.addEventListener('keydown', e => { if (e.key === 'Escape') close(); });

    testBtn.addEventListener('click', async () => {
        if (!typeEl.value) { window.toast.warn('请选择类型', ''); return; }
        const f = readFields();
        const isRaw = rawToggleEl.checked;
        const ch = channelEl.value || 'auto';
        const cm = compatEl.value || '';
        const jd = jarsDirEl.value.trim();
        let dsnToTest = '';
        let formFields = null;
        if (isRaw) {
            dsnToTest = f.raw_dsn || (isEdit ? 'datasource:' + src.name : '');
        } else if (isEdit && !f.password) {
            /* Edited fields + blank password: the server recovers the stored
               password and tests THE FORM VALUES — testing the saved DSN
               instead would report success for values the user just changed. */
            formFields = {
                username: f.username, password: '', host: f.host,
                port: f.port, database: f.database, extra: f.extra || '',
            };
        } else {
            dsnToTest = buildDSNFromFields(typeEl.value, f, capData);
        }
        if (!dsnToTest && !formFields) { window.toast.warn('请填写完整的连接信息', ''); return; }
        const resp = await testConn(typeEl.value, dsnToTest, schemaEl.value.trim(), ch, cm, jd, formFields, isEdit ? src.name : '');
        if (resp && resp.schemas && resp.schemas.length && !schemaEl.value.trim()) {
            schemaEl.placeholder = '可用 Schema: ' + resp.schemas.slice(0, 6).join(', ');
        }
    });

    saveBtn.addEventListener('click', async () => {
        const name = (nameEl.value || '').trim();
        const type = typeEl.value;
        const schema = schemaEl.value.trim();
        const channel = channelEl.value || 'auto';
        const compat_mode = compatEl.value || '';
        const agent_jars_dir = jarsDirEl.value.trim();
        const remark = remarkEl.value.trim();
        const f = readFields();
        const fam = dsnFamilyOf(type, capData);
        const isRaw = rawToggleEl.checked;

        if (!name) { window.toast.warn('请填写名称', ''); nameEl.focus(); return; }
        if (!type) { window.toast.warn('请选择类型', ''); return; }

        let payload = { name, type, schema, channel, compat_mode, agent_jars_dir, remark };
        if (isRaw) {
            if (!isEdit && !f.raw_dsn) { window.toast.warn('请填写原始 DSN / JDBC URL', ''); rawDsnEl.focus(); return; }
            payload.dsn = f.raw_dsn;
        } else if (fam === 'file') {
            if (!f.database) { window.toast.warn('请填写数据库文件路径', ''); databaseEl.focus(); return; }
            payload.fields = { database: f.database };
        } else {
            if (!f.host) { window.toast.warn('请填写主机', ''); hostEl.focus(); return; }
            if (!f.username) { window.toast.warn('请填写用户名', ''); usernameEl.focus(); return; }
            if (!isEdit && !f.password) { window.toast.warn('请填写密码', ''); passwordEl.focus(); return; }
            if (!f.database) { window.toast.warn('请填写' + dbFieldLabelFor(type, capData).replace(' *', ''), ''); databaseEl.focus(); return; }
            payload.fields = {
                username: f.username,
                password: f.password,
                host: f.host,
                port: f.port,
                database: f.database,
                extra: f.extra,
            };
        }

        saveBtn.disabled = true;
        try {
            if (isEdit) {
                await window.api.put('/api/v1/datasources/' + encodeURIComponent(src.name), payload);
                window.toast.ok('已更新数据源：' + src.name, '');
            } else {
                await window.api.post('/api/v1/datasources', payload);
                window.toast.ok('已新建数据源：' + name, '');
            }
            close();
            if (onChange) onChange();
        } catch (e) {
            window.toast.err('保存失败', (e && e.message) || String(e));
        } finally {
            saveBtn.disabled = false;
        }
    });
}
