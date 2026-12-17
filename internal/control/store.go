package control

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite" // 纯 Go 实现，不需要 CGO

	"github.com/5ibug/meshnet/internal/key"
)

// store 把服务端数据保存在 SQLite 中。
//
// 运行时数据仍以内存中的 map 为准；每次 saveLocked 时把内存中的数据与上次写入的内容比对，
// 只写入变化的行（新增 / 修改用 INSERT OR REPLACE，消失的行删除），在一个事务里完成。
type store struct {
	db *sql.DB
	// 上次写入数据库的每一行的内容摘要，用于找出变化的行
	users    map[string]string
	devices  map[string]string
	releases map[string]string
	settings map[string]string
	relays   map[string]string
}

const schemaVersion = 6

var migrations = []string{
	// 1：初始结构
	`CREATE TABLE users (
		name          TEXT PRIMARY KEY,
		password_hash BLOB NOT NULL,
		admin         INTEGER NOT NULL DEFAULT 0,
		disabled      INTEGER NOT NULL DEFAULT 0,
		created       TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE devices (
		id         TEXT PRIMARY KEY,
		user       TEXT NOT NULL,
		name       TEXT NOT NULL,
		os         TEXT NOT NULL DEFAULT '',
		node_key   TEXT NOT NULL UNIQUE,
		ip         TEXT NOT NULL,
		token_hash TEXT NOT NULL DEFAULT '',
		created    TEXT NOT NULL DEFAULT '',
		last_seen  TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX devices_user ON devices(user);
	CREATE TABLE releases (
		version      TEXT PRIMARY KEY,
		notes        TEXT NOT NULL DEFAULT '',
		force        INTEGER NOT NULL DEFAULT 0,
		published    INTEGER NOT NULL DEFAULT 0,
		created      TEXT NOT NULL DEFAULT '',
		published_at TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE release_files (
		version  TEXT NOT NULL REFERENCES releases(version) ON DELETE CASCADE,
		platform TEXT NOT NULL,
		name     TEXT NOT NULL,
		size     INTEGER NOT NULL DEFAULT 0,
		sha256   TEXT NOT NULL DEFAULT '',
		external TEXT NOT NULL DEFAULT '',
		uploaded TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (version, platform)
	);
	CREATE TABLE settings (
		key   TEXT PRIMARY KEY,
		value TEXT NOT NULL
	);`,
	// 2：子网路由（设备申请的网段 / 已批准的网段，逗号分隔）
	`ALTER TABLE devices ADD COLUMN routes TEXT NOT NULL DEFAULT '';
	ALTER TABLE devices ADD COLUMN approved_routes TEXT NOT NULL DEFAULT '';`,
	// 3：独立中继节点
	`CREATE TABLE relay_nodes (
		id           INTEGER PRIMARY KEY,
		code         TEXT NOT NULL UNIQUE,
		name         TEXT NOT NULL,
		url          TEXT NOT NULL,
		enabled      INTEGER NOT NULL DEFAULT 1,
		secret_hash  TEXT NOT NULL DEFAULT '',
		join_hash    TEXT NOT NULL DEFAULT '',
		join_expires TEXT NOT NULL DEFAULT '',
		hostname     TEXT NOT NULL DEFAULT '',
		created      TEXT NOT NULL DEFAULT ''
	);`,
	// 4：中继节点的 STUN 端口（0 表示不提供）
	`ALTER TABLE relay_nodes ADD COLUMN stun_port INTEGER NOT NULL DEFAULT 3478;`,
	// 5：设备最近一次上报的客户端版本
	`ALTER TABLE devices ADD COLUMN version TEXT NOT NULL DEFAULT '';`,
	// 6：账号自定义网段、用户自建中继节点、设备的机器标识、公告与已读记录
	`ALTER TABLE users ADD COLUMN prefix TEXT NOT NULL DEFAULT '';
	ALTER TABLE relay_nodes ADD COLUMN owner TEXT NOT NULL DEFAULT '';
	ALTER TABLE devices ADD COLUMN machine_id TEXT NOT NULL DEFAULT '';
	CREATE TABLE messages (
		id      INTEGER PRIMARY KEY,
		kind    TEXT NOT NULL,
		title   TEXT NOT NULL,
		body    TEXT NOT NULL DEFAULT '',
		author  TEXT NOT NULL DEFAULT '',
		created TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE message_reads (
		message_id INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
		reader     TEXT NOT NULL,
		user       TEXT NOT NULL DEFAULT '',
		device     TEXT NOT NULL DEFAULT '',
		time       TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (message_id, reader)
	);`,
}

// dbPath 返回数据库文件路径。兼容旧参数：-data xxx.json 时使用同目录下的 xxx.db。
func dbPath(dataPath string) string {
	if p, ok := strings.CutSuffix(dataPath, ".json"); ok {
		return p + ".db"
	}
	return dataPath
}

// legacyJSONPath 返回可能存在的旧版 JSON 数据文件路径。
func legacyJSONPath(dataPath string) string {
	if strings.HasSuffix(dataPath, ".json") {
		return dataPath
	}
	return strings.TrimSuffix(dataPath, filepath.Ext(dataPath)) + ".json"
}

func openStore(path string) (*store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// 先创建文件并收紧权限：里面有密码哈希和设备令牌哈希
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600); err == nil {
		f.Close()
	}
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// 所有写入都在 Server.mu 下串行进行；单连接避免 SQLite 的写锁竞争
	db.SetMaxOpenConns(1)
	st := &store{db: db}
	if err := st.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("初始化数据库 %s 失败: %w", path, err)
	}
	return st, nil
}

func (st *store) migrate() error {
	var v int
	if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	if v > schemaVersion {
		return fmt.Errorf("数据库版本 %d 比本程序支持的 %d 新，请升级 meshcontrol", v, schemaVersion)
	}
	for ; v < schemaVersion; v++ {
		tx, err := st.db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[v]); err != nil {
			tx.Rollback()
			return fmt.Errorf("升级到版本 %d: %w", v+1, err)
		}
		if _, err := tx.Exec(`PRAGMA user_version = ` + strconv.Itoa(v+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func (st *store) Close() error { return st.db.Close() }

// isEmpty 判断数据库里是否还没有任何数据（用于决定是否从旧 JSON 文件导入）。
func (st *store) isEmpty() (bool, error) {
	var n int
	err := st.db.QueryRow(`SELECT (SELECT count(*) FROM users) + (SELECT count(*) FROM devices) + (SELECT count(*) FROM releases) + (SELECT count(*) FROM settings)`).Scan(&n)
	return n == 0, err
}

// ---------- 读取 ----------

func (st *store) load() (*persisted, error) {
	p := &persisted{}
	rows, err := st.db.Query(`SELECT name, password_hash, admin, disabled, created, prefix FROM users`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		u := &userRec{}
		var created, prefix string
		if err := rows.Scan(&u.Name, &u.PasswordHash, &u.Admin, &u.Disabled, &created, &prefix); err != nil {
			rows.Close()
			return nil, err
		}
		u.Created = parseTime(created)
		if prefix != "" {
			u.Prefix, _ = netip.ParsePrefix(prefix)
		}
		p.Users = append(p.Users, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = st.db.Query(`SELECT id, user, name, os, node_key, ip, token_hash, created, last_seen, routes, approved_routes, version, machine_id FROM devices`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		d := &deviceRec{}
		var nk, ip, created, seen, routes, approved string
		if err := rows.Scan(&d.ID, &d.User, &d.Name, &d.OS, &nk, &ip, &d.TokenHash, &created, &seen, &routes, &approved, &d.Version, &d.MachineID); err != nil {
			rows.Close()
			return nil, err
		}
		if d.NodeKey, err = key.ParsePublic(nk); err != nil {
			rows.Close()
			return nil, fmt.Errorf("设备 %s 公钥无效: %w", d.ID, err)
		}
		if d.IP, err = netip.ParseAddr(ip); err != nil {
			rows.Close()
			return nil, fmt.Errorf("设备 %s 虚拟 IP 无效: %w", d.ID, err)
		}
		d.Created, d.LastSeen = parseTime(created), parseTime(seen)
		d.Routes, d.ApprovedRoutes = parsePrefixes(routes), parsePrefixes(approved)
		p.Devices = append(p.Devices, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	byVer := map[string]*releaseRec{}
	rows, err = st.db.Query(`SELECT version, notes, force, published, created, published_at FROM releases`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		r := &releaseRec{Files: []*releaseFile{}}
		var created, pub string
		if err := rows.Scan(&r.Version, &r.Notes, &r.Force, &r.Published, &created, &pub); err != nil {
			rows.Close()
			return nil, err
		}
		r.Created, r.PublishedAt = parseTime(created), parseTime(pub)
		byVer[r.Version] = r
		p.Releases = append(p.Releases, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = st.db.Query(`SELECT version, platform, name, size, sha256, external, uploaded FROM release_files ORDER BY version, platform`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		f := &releaseFile{}
		var ver, up string
		if err := rows.Scan(&ver, &f.Platform, &f.Name, &f.Size, &f.SHA256, &f.External, &up); err != nil {
			rows.Close()
			return nil, err
		}
		f.Uploaded = parseTime(up)
		if r := byVer[ver]; r != nil {
			r.Files = append(r.Files, f)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = st.db.Query(`SELECT id, code, name, url, enabled, secret_hash, join_hash, join_expires, hostname, created, stun_port, owner FROM relay_nodes`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		n := &relayNodeRec{}
		var exp, created string
		if err := rows.Scan(&n.ID, &n.Code, &n.Name, &n.URL, &n.Enabled, &n.SecretHash, &n.JoinHash, &exp, &n.Hostname, &created, &n.STUNPort, &n.Owner); err != nil {
			rows.Close()
			return nil, err
		}
		n.JoinExpires, n.Created = parseTime(exp), parseTime(created)
		p.RelayNodes = append(p.RelayNodes, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	p.Settings = &settings{}
	var allow string
	switch err := st.db.QueryRow(`SELECT value FROM settings WHERE key = 'allow_signup'`).Scan(&allow); {
	case err == nil:
		b := allow == "1"
		p.Settings.AllowSignup = &b
	case !errors.Is(err, sql.ErrNoRows):
		return nil, err
	}
	switch err := st.db.QueryRow(`SELECT value FROM settings WHERE key = 'ticket_key'`).Scan(&p.Settings.TicketKey); {
	case err == nil, errors.Is(err, sql.ErrNoRows):
	default:
		return nil, err
	}

	// 记下已写入的内容，之后只写变化的部分
	st.remember(p)
	return p, nil
}

// remember 记录 p 中每一行的摘要，作为“数据库当前内容”。
func (st *store) remember(p *persisted) {
	st.users, st.devices, st.releases, st.settings, st.relays = map[string]string{}, map[string]string{}, map[string]string{}, map[string]string{}, map[string]string{}
	for _, n := range p.RelayNodes {
		st.relays[strconv.Itoa(n.ID)] = sig(n)
	}
	for _, u := range p.Users {
		st.users[u.Name] = userSig(u)
	}
	for _, d := range p.Devices {
		st.devices[d.ID] = deviceSig(d)
	}
	for _, r := range p.Releases {
		st.releases[r.Version] = releaseSig(r)
	}
	for k, v := range settingsMap(p.Settings) {
		st.settings[k] = v
	}
}

// settingsMap 把设置转为 settings 表中的键值。
func settingsMap(s *settings) map[string]string {
	m := map[string]string{}
	if s == nil {
		return m
	}
	if s.AllowSignup != nil {
		m["allow_signup"] = boolStr(*s.AllowSignup)
	}
	if s.TicketKey != "" {
		m["ticket_key"] = s.TicketKey
	}
	return m
}

// ---------- 写入 ----------

// save 把 p 与上次写入的内容比对，只写入变化的行。失败时整个事务回滚，摘要保持不变，下次保存会重试。
func (st *store) save(p *persisted) error {
	users, devices, releases, sets, relays := map[string]string{}, map[string]string{}, map[string]string{}, map[string]string{}, map[string]string{}
	tx, err := st.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, u := range p.Users {
		sig := userSig(u)
		users[u.Name] = sig
		if st.users[u.Name] == sig {
			continue
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO users (name, password_hash, admin, disabled, created, prefix) VALUES (?, ?, ?, ?, ?, ?)`,
			u.Name, u.PasswordHash, u.Admin, u.Disabled, fmtTime(u.Created), fmtPrefix(u.Prefix)); err != nil {
			return fmt.Errorf("保存账号 %s: %w", u.Name, err)
		}
	}
	for name := range st.users {
		if _, ok := users[name]; !ok {
			if _, err := tx.Exec(`DELETE FROM users WHERE name = ?`, name); err != nil {
				return err
			}
		}
	}

	// 先删除消失的设备：新设备可能复用了被删设备的公钥（UNIQUE 约束）
	ids := map[string]bool{}
	for _, d := range p.Devices {
		ids[d.ID] = true
	}
	for id := range st.devices {
		if !ids[id] {
			if _, err := tx.Exec(`DELETE FROM devices WHERE id = ?`, id); err != nil {
				return err
			}
		}
	}
	for _, d := range p.Devices {
		sig := deviceSig(d)
		devices[d.ID] = sig
		if st.devices[d.ID] == sig {
			continue
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO devices (id, user, name, os, node_key, ip, token_hash, created, last_seen, routes, approved_routes, version, machine_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			d.ID, d.User, d.Name, d.OS, d.NodeKey.String(), d.IP.String(), d.TokenHash, fmtTime(d.Created), fmtTime(d.LastSeen),
			fmtPrefixes(d.Routes), fmtPrefixes(d.ApprovedRoutes), d.Version, d.MachineID); err != nil {
			return fmt.Errorf("保存设备 %s: %w", d.Name, err)
		}
	}

	for _, r := range p.Releases {
		sig := releaseSig(r)
		releases[r.Version] = sig
		if st.releases[r.Version] == sig {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO releases (version, notes, force, published, created, published_at) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(version) DO UPDATE SET notes = excluded.notes, force = excluded.force, published = excluded.published,
			created = excluded.created, published_at = excluded.published_at`,
			r.Version, r.Notes, r.Force, r.Published, fmtTime(r.Created), fmtTime(r.PublishedAt)); err != nil {
			return fmt.Errorf("保存版本 %s: %w", r.Version, err)
		}
		if _, err := tx.Exec(`DELETE FROM release_files WHERE version = ?`, r.Version); err != nil {
			return err
		}
		for _, f := range r.Files {
			if _, err := tx.Exec(`INSERT INTO release_files (version, platform, name, size, sha256, external, uploaded) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				r.Version, f.Platform, f.Name, f.Size, f.SHA256, f.External, fmtTime(f.Uploaded)); err != nil {
				return fmt.Errorf("保存版本 %s 的文件: %w", r.Version, err)
			}
		}
	}
	for v := range st.releases {
		if _, ok := releases[v]; !ok {
			if _, err := tx.Exec(`DELETE FROM releases WHERE version = ?`, v); err != nil {
				return err
			}
		}
	}

	sets = settingsMap(p.Settings)
	for k, v := range sets {
		if st.settings[k] != v {
			if _, err := tx.Exec(`INSERT OR REPLACE INTO settings (key, value) VALUES (?, ?)`, k, v); err != nil {
				return err
			}
		}
	}

	// 中继节点：先删除消失的（代号有 UNIQUE 约束，新节点可能复用被删节点的代号）
	ids2 := map[string]bool{}
	for _, n := range p.RelayNodes {
		ids2[strconv.Itoa(n.ID)] = true
	}
	for id := range st.relays {
		if !ids2[id] {
			if _, err := tx.Exec(`DELETE FROM relay_nodes WHERE id = ?`, id); err != nil {
				return err
			}
		}
	}
	for _, n := range p.RelayNodes {
		id, sg := strconv.Itoa(n.ID), sig(n)
		relays[id] = sg
		if st.relays[id] == sg {
			continue
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO relay_nodes (id, code, name, url, enabled, secret_hash, join_hash, join_expires, hostname, created, stun_port, owner)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			n.ID, n.Code, n.Name, n.URL, n.Enabled, n.SecretHash, n.JoinHash, fmtTime(n.JoinExpires), n.Hostname, fmtTime(n.Created), n.STUNPort, n.Owner); err != nil {
			return fmt.Errorf("保存中继节点 %s: %w", n.Name, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	st.users, st.devices, st.releases, st.settings, st.relays = users, devices, releases, sets, relays
	return nil
}

// ---------- 旧版 JSON 数据导入 ----------

// readLegacyJSON 读取旧版本的 JSON 数据文件；文件不存在时返回 nil, nil。
func readLegacyJSON(path string) (*persisted, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var p persisted
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("解析旧数据文件 %s 失败: %w", path, err)
	}
	for _, r := range p.Releases {
		if r.Files == nil {
			r.Files = []*releaseFile{}
		}
	}
	return &p, nil
}

// ---------- 编码工具 ----------

// 行摘要：只要任一字段变化摘要就不同。用 JSON 编码，字段顺序固定。
func userSig(u *userRec) string       { return sig(u) }
func deviceSig(d *deviceRec) string   { return sig(d) }
func releaseSig(r *releaseRec) string { return sig(r) }

func sig(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%p", v) // 不会发生；保证写入
	}
	return string(b)
}

func boolStr(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t.Local()
}

func fmtPrefix(p netip.Prefix) string {
	if !p.IsValid() {
		return ""
	}
	return p.String()
}

func fmtPrefixes(ps []netip.Prefix) string {
	parts := make([]string, len(ps))
	for i, p := range ps {
		parts[i] = p.String()
	}
	return strings.Join(parts, ",")
}

func parsePrefixes(s string) []netip.Prefix {
	var out []netip.Prefix
	for _, part := range strings.Split(s, ",") {
		if p, err := netip.ParsePrefix(strings.TrimSpace(part)); err == nil {
			out = append(out, p)
		}
	}
	return out
}

// ---------- 公告 ----------
// 公告和已读记录不走整表比对的 save：已读记录随设备数增长，每次读写都直接落库。

func (st *store) loadMessages() ([]*messageRec, error) {
	rows, err := st.db.Query(`SELECT id, kind, title, body, author, created FROM messages ORDER BY id`)
	if err != nil {
		return nil, err
	}
	var out []*messageRec
	byID := map[int64]*messageRec{}
	for rows.Next() {
		m := &messageRec{reads: map[string]readRec{}}
		var created string
		if err := rows.Scan(&m.ID, &m.Kind, &m.Title, &m.Body, &m.Author, &created); err != nil {
			rows.Close()
			return nil, err
		}
		m.Created = parseTime(created)
		out = append(out, m)
		byID[m.ID] = m
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = st.db.Query(`SELECT message_id, reader, user, device, time FROM message_reads`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var reader, t string
		var r readRec
		if err := rows.Scan(&id, &reader, &r.User, &r.Device, &t); err != nil {
			return nil, err
		}
		r.Time = parseTime(t)
		if m := byID[id]; m != nil {
			m.reads[reader] = r
		}
	}
	return out, rows.Err()
}

func (st *store) saveMessage(m *messageRec) error {
	_, err := st.db.Exec(`INSERT OR REPLACE INTO messages (id, kind, title, body, author, created) VALUES (?, ?, ?, ?, ?, ?)`,
		m.ID, m.Kind, m.Title, m.Body, m.Author, fmtTime(m.Created))
	return err
}

func (st *store) deleteMessage(id int64) error {
	_, err := st.db.Exec(`DELETE FROM messages WHERE id = ?`, id)
	return err
}

func (st *store) saveReads(reader string, r readRec, ids []int64) error {
	tx, err := st.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO message_reads (message_id, reader, user, device, time) VALUES (?, ?, ?, ?, ?)`,
			id, reader, r.User, r.Device, fmtTime(r.Time)); err != nil {
			return err
		}
	}
	return tx.Commit()
}
