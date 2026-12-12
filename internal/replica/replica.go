// Package replica 管理容器内的 MySQL 原生异步复制。
package replica

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

// Manager 按源实例槽位管理两套本地只读从库。
type Manager struct {
	Password   string
	PublicHost string
	TunnelHost string
	PortBase   int
}

// Config 指定当前备用实例与需要从同一个快照开始复制的库。
type Config struct {
	Slot           int
	Bank           string
	SourceAddr     string
	Direct         bool
	SourceUser     string
	SourcePassword string
	Databases      []string
	ReaderPassword string
}

// Status 区分日志接收与执行，位点供监控任务计算持续延迟。
type Status struct {
	ReceiverRunning bool   `json:"receiver_running"`
	ApplierRunning  bool   `json:"applier_running"`
	LagSeconds      *int64 `json:"lag_seconds"`
	Error           string `json:"error"`
	ReceivedFile    string `json:"-"`
	ReceivedPos     uint64 `json:"-"`
	AppliedFile     string `json:"-"`
	AppliedPos      uint64 `json:"-"`
	ioErrno         int
	sqlErrno        int
}

// mysqlConn 通过固定超时与参数插值运行 MySQL 管理语句。
func mysqlConn(addr, user, password string) (*sql.DB, error) {
	cfg := mysql.NewConfig()
	cfg.Net = "tcp"
	cfg.Addr = addr
	cfg.User = user
	cfg.Passwd = password
	cfg.Timeout = 5 * time.Second
	cfg.ReadTimeout = 25 * time.Second
	cfg.WriteTimeout = 15 * time.Second
	cfg.InterpolateParams = true
	cfg.TLSConfig = "preferred"
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(connector), nil
}

// instance 仅允许操作 Compose 内预先分配的复制实例。
func (m Manager) instance(slot int, bank string) (string, error) {
	if slot < 1 || slot > 4 || (bank != "a" && bank != "b") {
		return "", errors.New("无效的实例槽位或副本编号")
	}
	return fmt.Sprintf("replica-%d-%s:3306", slot, bank), nil
}

// Inspect 检测通过 SSH 转发访问的 MySQL，并列出账号可见的业务库。
func (m Manager) Inspect(ctx context.Context, addr, user, password string) ([]string, error) {
	db, err := mysqlConn(addr, user, password)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if err := verifySource(ctx, db); err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, "SHOW DATABASES")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	databases := make([]string, 0)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		if businessDB(name) {
			databases = append(databases, name)
		}
	}
	return databases, rows.Err()
}

// verifySource 验证复制需要的实例版本与完整的行格式 binlog。
func verifySource(ctx context.Context, db *sql.DB) error {
	var version, format, includeDB, excludeDB string
	var logBin bool
	if err := db.QueryRowContext(ctx, "SELECT @@version, @@global.log_bin, @@global.binlog_format").Scan(&version, &logBin, &format); err != nil {
		return fmt.Errorf("检测源 MySQL: %w", err)
	}
	if !(strings.HasPrefix(version, "8.0.") || strings.HasPrefix(version, "8.4.")) || strings.Contains(strings.ToLower(version), "mariadb") {
		return fmt.Errorf("复制源需要 MySQL 8.0 或 8.4，当前版本为 %s", version)
	}
	if !logBin || format != "ROW" {
		return errors.New("复制源需要开启 log_bin，并使用 ROW 格式")
	}
	_, _, includeDB, excludeDB, err := sourcePosition(ctx, db)
	if err != nil {
		return err
	}
	if includeDB != "" || excludeDB != "" {
		return errors.New("复制源启用了实例级 binlog 库过滤，请确认日志覆盖后再接入")
	}
	return nil
}

// SourcePosition 读取源实例当前日志位置。
func (m Manager) SourcePosition(ctx context.Context, addr, user, password string) (string, uint64, error) {
	db, err := mysqlConn(addr, user, password)
	if err != nil {
		return "", 0, err
	}
	defer db.Close()
	file, pos, _, _, err := sourcePosition(ctx, db)
	return file, pos, err
}

// sourcePosition 同时兼容 8.0 和 8.4 的日志位点查询语句。
func sourcePosition(ctx context.Context, db *sql.DB) (string, uint64, string, string, error) {
	row, err := queryRowMap(ctx, db, "SHOW BINARY LOG STATUS")
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) && mysqlErr.Number == 1064 {
		row, err = queryRowMap(ctx, db, "SHOW MASTER STATUS")
	}
	if err != nil {
		return "", 0, "", "", fmt.Errorf("读取源库 binlog 位点: %w", err)
	}
	file := row["File"]
	pos, err := strconv.ParseUint(row["Position"], 10, 64)
	if file == "" || err != nil || pos < 4 {
		return "", 0, "", "", errors.New("源库没有可用的 binlog 位点")
	}
	return file, pos, row["Binlog_Do_DB"], row["Binlog_Ignore_DB"], nil
}

// queryRowMap 按列名读取 SHOW 返回值，兼容不同版本的附加列。
func queryRowMap(ctx context.Context, db *sql.DB, query string) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	values := make([]sql.NullString, len(columns))
	targets := make([]any, len(columns))
	for index := range columns {
		targets[index] = &values[index]
	}
	if err := rows.Scan(targets...); err != nil {
		return nil, err
	}
	result := make(map[string]string, len(columns))
	for index, column := range columns {
		result[column] = values[index].String
	}
	return result, rows.Err()
}

// Status 查询实例健康与收发位点。
func (m Manager) Status(ctx context.Context, slot int, bank string) (Status, error) {
	addr, err := m.instance(slot, bank)
	if err != nil {
		return Status{}, err
	}
	db, err := mysqlConn(addr, "root", m.Password)
	if err != nil {
		return Status{}, err
	}
	defer db.Close()
	return status(ctx, db)
}

// status 读取单条默认通道的运行状态。
func status(ctx context.Context, db *sql.DB) (Status, error) {
	row, err := queryRowMap(ctx, db, "SHOW REPLICA STATUS")
	if err != nil {
		return Status{}, err
	}
	var result Status
	result.ReceiverRunning = row["Replica_IO_Running"] == "Yes"
	result.ApplierRunning = row["Replica_SQL_Running"] == "Yes"
	result.ReceivedFile = row["Source_Log_File"]
	result.ReceivedPos, _ = strconv.ParseUint(row["Read_Source_Log_Pos"], 10, 64)
	result.AppliedFile = row["Relay_Source_Log_File"]
	result.AppliedPos, _ = strconv.ParseUint(row["Exec_Source_Log_Pos"], 10, 64)
	result.ioErrno, _ = strconv.Atoi(row["Last_IO_Errno"])
	result.sqlErrno, _ = strconv.Atoi(row["Last_SQL_Errno"])
	if delay, err := strconv.ParseInt(row["Seconds_Behind_Source"], 10, 64); err == nil {
		result.LagSeconds = &delay
	}
	switch {
	case !result.ApplierRunning && result.sqlErrno != 0:
		result.Error = fmt.Sprintf("复制执行失败（MySQL %d）", result.sqlErrno)
	case !result.ReceiverRunning && result.ioErrno != 0:
		result.Error = fmt.Sprintf("复制接收失败（MySQL %d）", result.ioErrno)
	case len(row) == 0:
		result.Error = "复制通道尚未初始化"
	}
	return result, nil
}

// PositionReached 比较同一日志流的文件编号和字节位点。
func PositionReached(currentFile string, currentPos uint64, targetFile string, targetPos uint64) bool {
	if currentFile == "" || targetFile == "" || currentPos < 4 || targetPos < 4 {
		return false
	}
	if currentFile == targetFile {
		return currentPos >= targetPos
	}
	currentPrefix, currentSuffix, currentOK := splitPosition(currentFile)
	targetPrefix, targetSuffix, targetOK := splitPosition(targetFile)
	return currentOK && targetOK && currentPrefix == targetPrefix && currentSuffix > targetSuffix
}

// splitPosition 解析日志轮换后缀，避免用字符串顺序比较位点。
func splitPosition(name string) (string, uint64, bool) {
	lastDot := strings.LastIndexByte(name, '.')
	if lastDot <= 0 {
		return "", 0, false
	}
	number, err := strconv.ParseUint(name[lastDot+1:], 10, 64)
	return name[:lastDot], number, err == nil
}

// Stop 清理旧实例的复制通道，保留已写入的数据。
func (m Manager) Stop(ctx context.Context, slot int, bank string) error {
	addr, err := m.instance(slot, bank)
	if err != nil {
		return err
	}
	db, err := mysqlConn(addr, "root", m.Password)
	if err != nil {
		return err
	}
	defer db.Close()
	return clearChannel(ctx, db)
}

// clearChannel 确保旧通道在容器重启后也不会重新连接。
func clearChannel(ctx context.Context, db *sql.DB) error {
	row, err := queryRowMap(ctx, db, "SHOW REPLICA STATUS")
	if err != nil || len(row) == 0 {
		return err
	}
	if _, err := db.ExecContext(ctx, "STOP REPLICA"); err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, "RESET REPLICA ALL")
	return err
}

// businessDB 排除系统库和保留的复制管理库。
func businessDB(name string) bool {
	switch strings.ToLower(name) {
	case "", "information_schema", "mysql", "performance_schema", "sys", "ndbinfo", "__backup_center_replica":
		return false
	default:
		return !strings.ContainsAny(name, "\x00\r\n")
	}
}

// ident 转义元数据查询返回的 MySQL 标识符。
func ident(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

// localSourceAddr 替换监听服务名，保留当前槽位的 SSH 转发端口。
func (m Manager) localSourceAddr(cfg Config) (string, int, error) {
	host, portText, err := net.SplitHostPort(cfg.SourceAddr)
	if err != nil {
		return "", 0, err
	}
	if !cfg.Direct && m.TunnelHost != "" {
		host = m.TunnelHost
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, errors.New("无效的 MySQL 转发端口")
	}
	return host, port, nil
}
