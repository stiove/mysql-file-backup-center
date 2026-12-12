package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"backupcenter/internal/filepull"
	"backupcenter/internal/protocol"
)

//go:embed schema.sql
var schema string

type server struct {
	ID              int        `json:"id"`
	Name            string     `json:"name"`
	Platform        string     `json:"platform"`
	Slot            int        `json:"-"`
	SSHHost         string     `json:"ssh_host"`
	SSHPort         int        `json:"ssh_port"`
	SSHUser         string     `json:"ssh_user"`
	SSHFingerprint  string     `json:"ssh_fingerprint"`
	MySQLHost       string     `json:"mysql_host"`
	MySQLPort       int        `json:"mysql_port"`
	MySQLUser       string     `json:"mysql_user"`
	Databases       []string   `json:"databases"`
	ActiveDatabases []string   `json:"active_databases"`
	State           string     `json:"state"`
	ScheduledAt     *time.Time `json:"scheduled_at"`
	LastError       string     `json:"last_error"`
	ReaderHost      string     `json:"reader_host"`
	ReaderPort      int        `json:"reader_port"`
	ReaderUser      string     `json:"reader_user"`
	Lag             *int64     `json:"lag_seconds"`
	LagState        string     `json:"lag_state"`
	ReceiverRunning bool       `json:"receiver_running"`
	ApplierRunning  bool       `json:"applier_running"`
	LastCheckedAt   *time.Time `json:"last_checked_at"`
	Bank            string     `json:"-"`
	RetiringBank    string     `json:"-"`
	Sealed          []byte     `json:"-"`
}

type secrets struct {
	SSHKey        string `json:"ssh_key"`
	SSHPassword   string `json:"ssh_password"`
	MySQLPassword string `json:"mysql_password"`
}

type policy struct {
	ID              int64      `json:"id"`
	ServerID        int        `json:"server_id"`
	Name            string     `json:"name"`
	RemoteRoot      string     `json:"remote_root"`
	Mode            string     `json:"mode"`
	SpeedKiB        int        `json:"speed_kib"`
	IntervalMinutes int        `json:"interval_minutes"`
	State           string     `json:"state"`
	LastError       string     `json:"last_error"`
	LastScanAt      *time.Time `json:"last_scan_at"`
	NextRunAt       time.Time  `json:"next_run_at"`
	ArchivedCount   int64      `json:"archived_count"`
	LocalPath       string     `json:"local_path"`
}

type store struct {
	*sql.DB
	cipher.AEAD
}

const serverColumns = `id,name,platform,COALESCE(replica_slot,0),ssh_host,ssh_port,ssh_user,ssh_fingerprint,mysql_host,mysql_port,mysql_user,
	sealed_credentials,desired_databases,active_databases,bank,state,scheduled_at,last_error,retiring_bank`

const policyColumns = `p.id,p.server_id,p.name,p.remote_root,p.mode,p.speed_kib,p.interval_minutes,
	p.state,p.last_error,p.last_scan_at,p.next_run_at,(SELECT COUNT(*) FROM archived_files f WHERE f.policy_id=p.id)`

type rowScanner interface {
	Scan(...any) error
}

// initialize 在确认连接到项目自己的 MySQL 后创建配置表。
func (s store) initialize(ctx context.Context) error {
	for _, query := range strings.Split(schema, ";") {
		if strings.TrimSpace(query) == "" {
			continue
		}
		if _, err := s.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	var upgraded bool
	if err := s.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='servers' AND COLUMN_NAME='replica_slot')`).Scan(&upgraded); err != nil {
		return err
	}
	if !upgraded {
		if _, err := s.ExecContext(ctx, `ALTER TABLE servers
			ADD COLUMN platform ENUM('linux','windows','mysql') NOT NULL DEFAULT 'linux',
			ADD COLUMN replica_slot TINYINT UNSIGNED NULL UNIQUE`); err != nil {
			return err
		}
	}
	// 旧归档的落盘名就是原名，虚拟列让两类记录共享同一个查重索引。
	var localPathAdded bool
	if err := s.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='archived_files' AND COLUMN_NAME='local_relative_path')`).Scan(&localPathAdded); err != nil {
		return err
	}
	if !localPathAdded {
		if _, err := s.ExecContext(ctx, `ALTER TABLE archived_files
			ADD COLUMN local_relative_path TEXT NULL,
			ADD COLUMN local_path_hash BINARY(32) GENERATED ALWAYS AS
				(UNHEX(SHA2(UPPER(COALESCE(local_relative_path,relative_path)),256))) VIRTUAL,
			ADD KEY idx_archive_local_path (policy_id,local_path_hash)`); err != nil {
			return fmt.Errorf("升级文件归档路径索引: %w", err)
		}
	}
	// 升级被中断时可重复补齐旧实例原有的连接端口。
	_, err := s.ExecContext(ctx, `UPDATE servers SET replica_slot=id
		WHERE replica_slot IS NULL AND mysql_host<>'' AND id BETWEEN 1 AND ?`, slotCount)
	return err
}

// newStore 封装备份凭据的认证加密。
func newStore(db *sql.DB, key []byte) (store, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return store{}, err
	}
	aead, err := cipher.NewGCM(block)
	return store{DB: db, AEAD: aead}, err
}

// encrypt 每次使用独立的随机数加密源服务器的凭据。
func (s store) encrypt(values secrets) ([]byte, error) {
	plain, err := json.Marshal(values)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, s.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return s.Seal(nonce, nonce, plain, nil), nil
}

// decrypt 只在实际访问服务器时解密。
func (s store) decrypt(v server) (secrets, error) {
	var values secrets
	if len(v.Sealed) < s.NonceSize() {
		return values, errors.New("服务器凭据损坏")
	}
	plain, err := s.Open(nil, v.Sealed[:s.NonceSize()], v.Sealed[s.NonceSize():], nil)
	if err != nil {
		return values, errors.New("无法解密服务器凭据，请检查 BACKUP_KEY")
	}
	return values, json.Unmarshal(plain, &values)
}

// sshConfig 组装用于固定主机身份的 SSH 连接配置。
func (s store) sshConfig(v server) (protocol.Credentials, error) {
	values, err := s.decrypt(v)
	return protocol.Credentials{
		Host: v.SSHHost, Port: v.SSHPort, User: v.SSHUser, Fingerprint: v.SSHFingerprint,
		Key: values.SSHKey, Password: values.SSHPassword,
	}, err
}

// scanServer 把内部队列状态和数据库选择映射到管理接口。
func scanServer(row rowScanner) (server, error) {
	var v server
	var desired, active []byte
	err := row.Scan(&v.ID, &v.Name, &v.Platform, &v.Slot, &v.SSHHost, &v.SSHPort, &v.SSHUser, &v.SSHFingerprint,
		&v.MySQLHost, &v.MySQLPort, &v.MySQLUser, &v.Sealed, &desired, &active, &v.Bank,
		&v.State, &v.ScheduledAt, &v.LastError, &v.RetiringBank)
	if err != nil {
		return v, err
	}
	if err := json.Unmarshal(desired, &v.Databases); err != nil {
		return v, err
	}
	return v, json.Unmarshal(active, &v.ActiveDatabases)
}

// server 返回单台已配置服务器。
func (s store) server(ctx context.Context, id int) (server, error) {
	return scanServer(s.QueryRowContext(ctx, "SELECT "+serverColumns+" FROM servers WHERE id=?", id))
}

func (s store) availableSlot(ctx context.Context) (int, error) {
	var slot int
	err := s.QueryRowContext(ctx, `WITH RECURSIVE slots(id) AS (
		SELECT 1 UNION ALL SELECT id+1 FROM slots WHERE id < ?
	) SELECT id FROM slots WHERE NOT EXISTS (
		SELECT 1 FROM servers WHERE replica_slot=slots.id
	) ORDER BY id LIMIT 1`, slotCount).Scan(&slot)
	return slot, err
}

// servers 按槽位列出服务器。
func (s store) servers(ctx context.Context) ([]server, error) {
	rows, err := s.QueryContext(ctx, "SELECT "+serverColumns+" FROM servers ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]server, 0)
	for rows.Next() {
		v, err := scanServer(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, v)
	}
	return result, rows.Err()
}

// scanPolicy 保留文件策略的扫描、计划和归档统计。
func scanPolicy(row rowScanner) (policy, error) {
	var p policy
	err := row.Scan(&p.ID, &p.ServerID, &p.Name, &p.RemoteRoot, &p.Mode, &p.SpeedKiB,
		&p.IntervalMinutes, &p.State, &p.LastError, &p.LastScanAt, &p.NextRunAt, &p.ArchivedCount)
	return p, err
}

// policies 供后台和任务调度器加载持久化的文件策略。
func (s store) policies(ctx context.Context) ([]policy, error) {
	rows, err := s.QueryContext(ctx, "SELECT "+policyColumns+" FROM policies p ORDER BY p.id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]policy, 0)
	for rows.Next() {
		p, err := scanPolicy(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, p)
	}
	return result, rows.Err()
}

// Lookup 判断文件路径是否曾成功归档。
func (s store) Lookup(ctx context.Context, policyID int64, path string) (bool, error) {
	digest := sha256.Sum256([]byte(path))
	var recordedPath string
	err := s.QueryRowContext(ctx, "SELECT relative_path FROM archived_files WHERE policy_id=? AND path_hash=?",
		policyID, digest[:]).Scan(&recordedPath)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err == nil && recordedPath != path {
		return false, errors.New("文件路径哈希冲突")
	}
	return err == nil, err
}

// LocalInUse 同时检查历史路径，避免已清理文件的路径被其他来源复用。
func (s store) LocalInUse(ctx context.Context, policyID int64, localPath string) (bool, error) {
	var claimed bool
	err := s.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM archived_files
		WHERE policy_id=? AND local_path_hash=UNHEX(SHA2(UPPER(CONVERT(? USING utf8mb4) COLLATE utf8mb4_0900_bin),256)))`,
		policyID, localPath).Scan(&claimed)
	return claimed, err
}

// Record 在文件完成落盘后登记索引，允许重试同一个文件。
func (s store) Record(ctx context.Context, entry filepull.Entry) error {
	digest := sha256.Sum256([]byte(entry.RelativePath))
	var localPath sql.NullString
	if entry.LocalPath != "" && entry.LocalPath != entry.RelativePath {
		localPath = sql.NullString{String: entry.LocalPath, Valid: true}
	}
	_, err := s.ExecContext(ctx, `INSERT INTO archived_files
		(policy_id,path_hash,relative_path,local_relative_path,size,modified_at,sha256) VALUES (?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE id=id`, entry.PolicyID, digest[:], entry.RelativePath, localPath, entry.Size,
		entry.ModifiedAt.UTC(), entry.SHA256)
	return err
}

// policyFolder 使用固定目录名，服务器和策略显示名称可以独立修改。
func policyFolder(serverID int, policyID int64) string {
	return filepath.Join(fmt.Sprintf("server-%d", serverID), fmt.Sprintf("files-%d", policyID))
}
