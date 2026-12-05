/* owl-migrate SPA · diff start view (ES module): #/diff
   ============================================================
   Picks the two databases of a compare: the configured source/target, a
   saved data source, or a DSN typed here. A side left on "当前配置" is not
   sent at all — the server takes it from the active config, because the
   browser only ever holds masked DSNs.
   The compare itself is read-only on both databases.
   ============================================================ */
import { escapeHtml } from '../util.js';
import { familyOf } from './diffShared.js';

function sideHtml(side, title, hint) {
    const name = side === 'left' ? '左库' : '右库';
    return '<div class="diff-side" id="side-' + side + '">'
        + '<div class="diff-side-head"><b>' + title + '</b><span>' + hint + '</span></div>'
        + '<div class="field"><label>' + name + '来源</label><select id="src-' + side + '"></select></div>'
        + '<div id="manual-' + side + '" style="display:none">'
        +   '<div class="field"><label>数据库类型</label><select id="type-' + side + '"></select></div>'
        +   '<div class="field"><label>DSN</label>'
        +     '<input type="text" id="dsn-' + side + '" class="mono" spellcheck="false" autocomplete="off">'
        +     '<div class="field-help" id="dsn-hint-' + side + '"></div></div>'
        +   '<div class="field"><label>Schema</label>'
        +     '<input type="text" id="schema-' + side + '" class="mono" spellcheck="false" autocomplete="off">'
        +     '<div class="field-help">MySQL 填数据库名（留空取 DSN 里的库）· PostgreSQL / Oracle 必填 · SQLite / DuckDB 留空</div></div>'
        + '</div></div>';
}

function optionsHtml() {
    const fmt = (v, label) => '<label class="check"><input type="checkbox" class="opt-format" value="' + v + '"> ' + label + '</label>';
    return '<div class="diff-two">'
        +   '<div class="field"><label>比对表范围</label>'
        +     '<textarea id="opt-tables" class="mono" rows="3" spellcheck="false" placeholder="每行一个：app.* · *.orders · orders（留空 = 全部）"></textarea></div>'
        +   '<div class="field"><label>不参与比对的列</label>'
        +     '<textarea id="opt-ignore" class="mono" rows="3" spellcheck="false" placeholder="每行一个：updated_at · *.note"></textarea></div>'
        + '</div>'
        + '<div class="diff-nums">'
        +   '<label>批大小<input type="number" id="opt-batch" min="1" placeholder="2000"></label>'
        +   '<label>并发表数<input type="number" id="opt-workers" min="1" placeholder="4"></label>'
        +   '<label>每表最多记录差异<input type="number" id="opt-maxdiffs" min="0" placeholder="100000（0 = 不限）"></label>'
        + '</div>'
        + '<div class="form-row">'
        +   '<label>读取方式</label>'
        +   '<select id="opt-snapshot"><option value="none">逐批独立读取（默认）</option><option value="consistent">整表一致性快照</option></select>'
        +   '<label class="check"><input type="checkbox" id="opt-reverify"> 扫描后复核差异，剔除活库上的瞬时漂移</label>'
        + '</div>'
        + '<div class="form-row">'
        +   '<label>时间精度</label>'
        +   '<select id="opt-precision"><option value="">精确比较</option><option value="second">对齐到秒</option>'
        +     '<option value="millisecond">对齐到毫秒</option><option value="microsecond">对齐到微秒</option>'
        +     '<option value="nanosecond">对齐到纳秒</option></select>'
        + '</div>'
        + '<div class="form-row"><label>报告格式</label>'
        +   fmt('json', 'JSON') + fmt('html', 'HTML') + fmt('csv', 'CSV') + fmt('xlsx', 'XLSX')
        + '</div>';
}

export async function renderStart(root) {
    root.innerHTML = ''
        + '<div class="page-head reveal" style="--i:0">'
        +   '<div>'
        +     '<div class="overline">执行 · 差异比对</div>'
        +     '<h1>差异比对</h1>'
        +     '<p class="subtitle">比较两个同族数据库的数据：以左库为主线按键分批读取、逐行比对右库；差异可选择同步到任意一侧</p>'
        +   '</div>'
        + '</div>'
        + '<div class="panel reveal" style="--i:1">'
        +   '<div class="panel-head"><span class="panel-title">要比对的两个数据库</span>'
        +     '<span class="field-help" style="margin:0 0 0 auto">两侧须为同族数据库（MySQL ↔ MySQL …）· 比对只读，不改任何数据</span></div>'
        +   '<div class="diff-sides">'
        +     sideHtml('left', '左库 · 基库', '比对以这一侧为主线推进')
        +     sideHtml('right', '右库', '与左库逐行比对')
        +   '</div>'
        +   '<details class="diff-advanced"><summary>高级选项</summary>' + optionsHtml() + '</details>'
        +   '<div class="form-actions">'
        +     '<button class="btn-primary" id="btn-start" type="button">开始比对</button>'
        +     '<span id="diff-status" class="status-msg"></span>'
        +   '</div>'
        + '</div>';

    const q = sel => root.querySelector(sel);
    const statusEl = q('#diff-status');
    const show = (msg, kind) => {
        statusEl.textContent = msg;
        statusEl.className = 'status-msg' + (kind ? ' ' + kind : '');
    };

    let st = {}, dsList = [], dsnExamples = {}, cfg = {}, dialects = [];
    try {
        const [a, b, c, d, e] = await Promise.all([
            window.api.get('/api/v1/config/status'),
            window.api.get('/api/v1/datasources'),
            window.api.get('/api/v1/scenarios'),
            window.api.get('/api/v1/config'),
            window.api.get('/api/v1/dialects'),
        ]);
        st = a || {};
        dsList = b || [];
        dsnExamples = (c && c.dsn_examples) || {};
        cfg = d || {};
        dialects = e || [];
    } catch (err) {
        show('✗ 加载配置失败：' + ((err && err.message) || err), 'fail');
    }
    if (!root.isConnected) return;

    const dsType = new Map(dsList.map(d => [d.name, d.type]));
    /* configSide is the active config's endpoint identity for one side. */
    const configSide = side => (side === 'left' ? st.source : st.target) || null;
    const describe = info => {
        if (!info || !info.type) return '';
        const label = info.label || info.ref || '';
        const schema = info.schema && info.schema !== info.database ? ' [' + info.schema + ']' : '';
        return info.type + (label ? ' · ' + label : '') + schema;
    };

    for (const side of ['left', 'right']) {
        const sel = q('#src-' + side);
        const own = configSide(side);
        if (own && own.type) {
            sel.add(new Option('当前配置的' + (side === 'left' ? '源库' : '目标库') + ' — ' + describe(own), 'config'));
        }
        dsList.forEach(d => {
            sel.add(new Option('数据源 ' + d.name + ' · ' + d.type + (d.schema ? ' · ' + d.schema : ''), 'ds:' + d.name));
        });
        sel.add(new Option('手动输入 DSN…', 'manual'));

        const types = q('#type-' + side);
        dialects.forEach(t => types.add(new Option(t, t)));
        const hint = () => {
            const ex = dsnExamples[types.value];
            const el = q('#dsn-hint-' + side);
            el.textContent = ex ? '格式示例：' + ex : '';
            el.classList.toggle('has-example', !!ex);
        };
        types.addEventListener('change', hint);
        sel.addEventListener('change', () => {
            q('#manual-' + side).style.display = sel.value === 'manual' ? '' : 'none';
            hint();
        });
    }

    /* The left side defaults to the configured source (else the first saved
       data source); the right side to whatever shares the left's family —
       the usual migration config pairs two different families. */
    const leftSel = q('#src-left'), rightSel = q('#src-right');
    const has = (sel, value) => Array.from(sel.options).some(o => o.value === value);
    if (has(leftSel, 'config')) leftSel.value = 'config';
    else if (dsList.length) leftSel.value = 'ds:' + dsList[0].name;
    else leftSel.value = 'manual';

    const leftType = () => {
        if (leftSel.value === 'config') return configSide('left') && configSide('left').type;
        if (leftSel.value.indexOf('ds:') === 0) return dsType.get(leftSel.value.slice(3));
        return q('#type-left').value;
    };
    let rightTouched = false;
    const rightDefault = () => {
        const fam = familyOf(leftType());
        const target = configSide('right');
        if (target && target.type && familyOf(target.type) === fam && has(rightSel, 'config')) {
            rightSel.value = 'config';
            return;
        }
        const ds = dsList.find(d => familyOf(d.type) === fam && 'ds:' + d.name !== leftSel.value);
        if (ds) {
            rightSel.value = 'ds:' + ds.name;
            return;
        }
        rightSel.value = 'manual';
        const same = Array.from(q('#type-right').options).find(o => familyOf(o.value) === fam);
        if (same) q('#type-right').value = same.value;
    };
    rightDefault();
    const syncManual = () => {
        q('#manual-left').style.display = leftSel.value === 'manual' ? '' : 'none';
        q('#manual-right').style.display = rightSel.value === 'manual' ? '' : 'none';
    };
    rightSel.addEventListener('change', () => { rightTouched = true; syncManual(); });
    leftSel.addEventListener('change', () => { if (!rightTouched) rightDefault(); syncManual(); });
    syncManual();
    if (leftSel.value === 'manual' && !q('#type-left').value) q('#type-left').value = dialects[0] || '';

    /* Prefill the options with the active config's diff section. */
    const d = cfg.diff || {};
    q('#opt-tables').value = ((d.tables && d.tables.include) || []).join('\n');
    q('#opt-ignore').value = (d.ignore_columns || []).join('\n');
    q('#opt-batch').value = d.batch_size || '';
    q('#opt-workers').value = d.max_workers || '';
    q('#opt-maxdiffs').value = (d.max_diff_rows_per_table === undefined || d.max_diff_rows_per_table === null)
        ? '' : d.max_diff_rows_per_table;
    q('#opt-snapshot').value = d.snapshot || 'none';
    q('#opt-reverify').checked = !!d.reverify;
    q('#opt-precision').value = (d.normalize && d.normalize.time_precision) || '';
    const formats = (d.report_formats && d.report_formats.length) ? d.report_formats : ['json', 'html'];
    root.querySelectorAll('.opt-format').forEach(cb => { cb.checked = formats.indexOf(cb.value) >= 0; });

    /* A side left on "当前配置" is not sent: the server fills it in. */
    function sidePayload(side) {
        const v = q('#src-' + side).value;
        if (v === 'config') return null;
        if (v.indexOf('ds:') === 0) return { type: dsType.get(v.slice(3)), dsn: 'datasource:' + v.slice(3) };
        return {
            type: q('#type-' + side).value,
            dsn: q('#dsn-' + side).value.trim(),
            schema: q('#schema-' + side).value.trim(),
        };
    }

    function optionsPayload() {
        const o = {};
        const lines = sel => q(sel).value.split('\n').map(s => s.trim()).filter(Boolean);
        const num = (sel, name) => {
            const raw = q(sel).value.trim();
            if (raw !== '') o[name] = Number(raw);
        };
        if (lines('#opt-tables').length) o.tables = lines('#opt-tables');
        if (lines('#opt-ignore').length) o.ignore_columns = lines('#opt-ignore');
        num('#opt-batch', 'batch_size');
        num('#opt-workers', 'max_workers');
        num('#opt-maxdiffs', 'max_diff_rows_per_table');
        if (q('#opt-snapshot').value !== 'none') o.snapshot = q('#opt-snapshot').value;
        if (q('#opt-reverify').checked) o.reverify = true;
        if (q('#opt-precision').value) o.normalize = { time_precision: q('#opt-precision').value };
        const checked = Array.from(root.querySelectorAll('.opt-format:checked')).map(cb => cb.value);
        if (checked.length) o.report_formats = checked;
        return Object.keys(o).length ? o : null;
    }

    q('#btn-start').addEventListener('click', async () => {
        const left = sidePayload('left'), right = sidePayload('right');
        const lt = left ? left.type : (configSide('left') || {}).type;
        const rt = right ? right.type : (configSide('right') || {}).type;
        if (!lt || !rt || familyOf(lt) !== familyOf(rt)) {
            show('✗ 两侧必须是同族数据库（左 ' + escapeHtml(lt || '未选') + ' / 右 ' + escapeHtml(rt || '未选') + '）', 'fail');
            return;
        }
        if ((left && !left.dsn) || (right && !right.dsn)) {
            show('✗ 手动输入的数据库需要 DSN', 'fail');
            return;
        }
        const body = {};
        if (left) body.left = left;
        if (right) body.right = right;
        const options = optionsPayload();
        if (options) body.options = options;
        const btn = q('#btn-start');
        btn.disabled = true;
        show('正在启动比对…', '');
        try {
            const resp = await window.api.post('/api/v1/diff', body);
            location.hash = '#/diff/' + encodeURIComponent(resp.job_id);
        } catch (err) {
            show('✗ 启动失败：' + ((err && err.message) || err), 'fail');
            window.toast.err('启动比对失败', (err && err.message) || '');
        } finally {
            btn.disabled = false;
        }
    });
}
