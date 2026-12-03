/* ============================================================
   owl-migrate · shared DSN family & assembly helpers
   Unifies structured DSN building across datasources.js and config.js:
   - Accurate default ports + auto-update on DB type switch
   - OceanBase tenant / cluster support
   - Proper RFC3986 encoding for special characters in URL passwords
   - Raw JDBC URL mode for URLFromDSN / custom kv profiles
   ============================================================ */

import { getCapability } from './capabilities.js';

export function dsnFamilyOf(type, capData) {
    const t = (type || '').toLowerCase();
    if (t === 'sqlite3' || t === 'duckdb') return 'file';
    if (t === 'oceanbase-oracle') return 'oceanbase-oracle';
    if (t === 'oceanbase' || t === 'oceanbase-mysql') return 'oceanbase-mysql';
    if (t === 'oracle' || t === 'goldendb-oracle' || t === 'dm' || t === 'dameng') return 'oracle';
    if (t === 'mysql' || t === 'mariadb' || t === 'goldendb' || t === 'goldendb-mysql') return 'mysql';
    if (t === 'timesten') return 'raw';
    if (t === 'postgres' || t === 'postgresql' || t.startsWith('opengaussdb') || t.startsWith('panweidb') || t === 'kingbase') {
        return 'postgres';
    }
    const cap = getCapability(capData, t);
    if (cap) {
        if (cap.url_from_dsn) return 'raw';
        if (cap.family === 'oracle' || cap.family === 'mysql' || cap.family === 'postgres') return cap.family;
    }
    return 'postgres';
}

export function defaultPortFor(type, capData) {
    const t = (type || '').toLowerCase();
    const map = {
        mysql: '3306', mariadb: '3306', goldendb: '3306', 'goldendb-mysql': '3306',
        oceanbase: '2881', 'oceanbase-mysql': '2881', 'oceanbase-oracle': '2881',
        oracle: '1521', 'goldendb-oracle': '1521',
        dm: '5236', dameng: '5236',
        kingbase: '54321',
        postgres: '5432', postgresql: '5432',
        opengaussdb: '5432', 'opengaussdb-mysql': '5432', 'opengaussdb-oracle': '5432',
        panweidb: '5432', 'panweidb-mysql': '5432', 'panweidb-oracle': '5432',
    };
    if (map[t]) return map[t];
    const fam = dsnFamilyOf(t, capData);
    if (fam === 'mysql') return '3306';
    if (fam === 'oracle') return '1521';
    if (fam === 'postgres') return '5432';
    return '';
}

export function dbFieldLabelFor(type, capData) {
    const fam = dsnFamilyOf(type, capData);
    switch (fam) {
        case 'file': return '数据库文件路径 *';
        case 'raw': return '完整连接串 / JDBC URL *';
        case 'oracle': return '服务名 / SID *';
        case 'oceanbase-oracle': return '服务名 / Schema *';
        case 'oceanbase-mysql': return '数据库名（租户库） *';
        default: return '数据库名 *';
    }
}

export function needsTenantField(type) {
    const t = (type || '').toLowerCase();
    return t === 'oceanbase' || t === 'oceanbase-mysql' || t === 'oceanbase-oracle';
}

export function needsCompatMode(type) {
    const t = (type || '').toLowerCase();
    return t.startsWith('oceanbase') || t.startsWith('goldendb');
}

/**
 * Builds a DSN string from structured fields, matching internal/dsnfields and
 * properly encoding special characters in URL-style credentials.
 */
export function buildDSNFromFields(type, f, capData) {
    const fam = dsnFamilyOf(type, capData);
    if (fam === 'file' || fam === 'raw') {
        return (f.raw_dsn || f.database || '').trim();
    }
    let user = (f.username || '').trim();
    const tenant = (f.tenant || '').trim();
    const cluster = (f.cluster || '').trim();
    if (needsTenantField(type) && tenant && user.indexOf('@') < 0) {
        user += '@' + tenant;
        if (cluster && user.indexOf('#') < 0) user += '#' + cluster;
    }
    const pass = f.password || '';
    const host = (f.host || '').trim();
    const port = (f.port || '').trim() || defaultPortFor(type, capData);
    const db = (f.database || '').trim();
    const extra = (f.extra || '').trim();

    if (!host) return '';

    let dsn = '';
    if (fam === 'mysql' || fam === 'oceanbase-mysql') {
        const auth = user + (pass ? ':' + pass : '');
        dsn = auth + '@tcp(' + host + ':' + port + ')/' + db;
        if (extra) dsn += '?' + extra;
        return dsn;
    }
    if (fam === 'oracle' || fam === 'oceanbase-oracle') {
        const scheme = fam === 'oceanbase-oracle' ? 'oceanbase-oracle' : 'oracle';
        const auth = encodeURIComponent(user) + (pass ? ':' + encodeURIComponent(pass) : '');
        dsn = scheme + '://' + auth + '@' + host + ':' + port + '/' + encodeURIComponent(db);
        if (extra) dsn += '?' + extra;
        return dsn;
    }
    // postgres family: URL syntax safely handles special characters via encodeURIComponent
    const auth = encodeURIComponent(user) + (pass ? ':' + encodeURIComponent(pass) : '');
    dsn = 'postgres://' + auth + '@' + host + ':' + port + '/' + encodeURIComponent(db);
    dsn += '?' + (extra || 'sslmode=disable');
    return dsn;
}
