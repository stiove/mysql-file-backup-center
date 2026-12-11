package replica

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Initialize 在备用实例加载一个完整快照，等执行位置追上源库后返回。
func (m Manager) Initialize(ctx context.Context, cfg Config) (err error) {
	addr, err := m.instance(cfg.Slot, cfg.Bank)
	if err != nil {
		return err
	}
	if len(cfg.Databases) == 0 {
		return errors.New("至少选择一个业务数据库")
	}
	if utf8.RuneCountInString(cfg.SourcePassword) > 32 {
		return errors.New("MySQL 原生复制账号密码最多支持 32 个字符")
	}
	host, port, err := m.localSourceAddr(cfg.SourceAddr)
	if err != nil {
		return err
	}
	source, err := mysqlConn(cfg.SourceAddr, cfg.SourceUser, cfg.SourcePassword)
	if err != nil {
		return err
	}
	defer source.Close()
	if err := verifySource(ctx, source); err != nil {
		return err
	}
	if err := verifyRoutineAccess(ctx, source); err != nil {
		return err
	}
	if err := verifyDatabases(ctx, source, cfg.Databases); err != nil {
		return err
	}
	target, err := mysqlConn(addr, "root", m.Password)
	if err != nil {
		return err
	}
	defer target.Close()

	// 核对两端标识，避免初始化过程对源实例执行写操作。
	var sourceID, targetID uint32
	var sourceUUID, targetUUID, gtidMode, version string
	var skipReplicaStart bool
	if err := source.QueryRowContext(ctx, "SELECT @@server_uuid, @@server_id, @@version").Scan(&sourceUUID, &sourceID, &version); err != nil {
		return fmt.Errorf("读取源库标识: %w", err)
	}
	// 保留源连接实际协商的 TLS 模式，兼容账号单独要求 SSL 的配置。
	var tlsKey, tlsCipher string
	if err := source.QueryRowContext(ctx, "SHOW SESSION STATUS LIKE 'Ssl_cipher'").Scan(&tlsKey, &tlsCipher); err != nil {
		return fmt.Errorf("检查源库 TLS: %w", err)
	}
	if err := target.QueryRowContext(ctx, "SELECT @@server_uuid, @@server_id, @@gtid_mode, @@skip_replica_start").Scan(&targetUUID, &targetID, &gtidMode, &skipReplicaStart); err != nil {
		return fmt.Errorf("读取备用实例标识: %w", err)
	}
	if sourceUUID == targetUUID || sourceID == targetID || sourceID == 0 || targetID == 0 {
		return errors.New("源库和备用实例必须使用不同的非零 server_id 和不同的 server_uuid")
	}
	if gtidMode != "OFF_PERMISSIVE" {
		return errors.New("备用实例 GTID 模式需要设为 OFF_PERMISSIVE")
	}
	if !skipReplicaStart {
		return errors.New("备用实例需要开启 skip_replica_start，等待后台恢复库过滤后才能启动复制")
	}

	// 出错时关闭备用通道并恢复只读，原服务实例由调度器保留。
	if err := clearChannel(ctx, target); err != nil {
		return fmt.Errorf("清理备用复制通道: %w", err)
	}
	defer func() {
		if err == nil {
			return
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, readOnlyErr := target.ExecContext(cleanup, "SET PERSIST super_read_only = ON")
		err = errors.Join(err, readOnlyErr, clearChannel(cleanup, target))
	}()
	if err := prepareTarget(ctx, target); err != nil {
		return err
	}
	dumpFile, dumpPos, err := streamSnapshot(ctx, cfg, addr, m.Password, version)
	if err != nil {
		return err
	}
	if err := configureReader(ctx, target, cfg.Databases, cfg.ReaderPassword); err != nil {
		return err
	}
	checkFile, checkPos, _, _, err := sourcePosition(ctx, source)
	if err != nil {
		return err
	}
	var currentSourceUUID string
	if err := source.QueryRowContext(ctx, "SELECT @@server_uuid").Scan(&currentSourceUUID); err != nil {
		return fmt.Errorf("复核快照源库: %w", err)
	}
	if sourceUUID != currentSourceUUID || !PositionReached(checkFile, checkPos, dumpFile, dumpPos) {
		return errors.New("快照期间源实例或 binlog 发生变化")
	}

	if err := saveFilter(ctx, target, cfg.Databases); err != nil {
		return err
	}
	if err := applyFilter(ctx, target, cfg.Databases); err != nil {
		return err
	}
	// 密码由驱动作为参数插值，失败只报告 MySQL 错误编号。
	const configure = "CHANGE REPLICATION SOURCE TO SOURCE_HOST=?, SOURCE_PORT=?, SOURCE_USER=?, SOURCE_PASSWORD=?, SOURCE_AUTO_POSITION=0, SOURCE_LOG_FILE=?, SOURCE_LOG_POS=?, SOURCE_CONNECT_RETRY=3, SOURCE_HEARTBEAT_PERIOD=2, SOURCE_SSL=?, GET_SOURCE_PUBLIC_KEY=1, REQUIRE_ROW_FORMAT=1"
	if _, err := target.ExecContext(ctx, configure, host, port, cfg.SourceUser, cfg.SourcePassword, dumpFile, dumpPos, tlsCipher != ""); err != nil {
		return statementError("配置复制源", err)
	}
	if _, err := target.ExecContext(ctx, "SET PERSIST super_read_only = ON"); err != nil {
		return fmt.Errorf("启用持久只读: %w", err)
	}
	if _, err := target.ExecContext(ctx, "START REPLICA"); err != nil {
		return fmt.Errorf("启动复制: %w", err)
	}
	return waitForPosition(ctx, target, checkFile, checkPos)
}

// verifyRoutineAccess 防止 mysqldump 以成功状态悄悄跳过账号看不到的存储过程。
func verifyRoutineAccess(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var roles string
	if err := conn.QueryRowContext(ctx, "SELECT CURRENT_ROLE()").Scan(&roles); err != nil {
		return err
	}
	statement := "SHOW GRANTS FOR CURRENT_USER"
	if roles != "NONE" {
		// CURRENT_ROLE 返回服务端已引用的活动角色标识符。
		statement += " USING " + roles
	}
	rows, err := conn.QueryContext(ctx, statement)
	if err != nil {
		return fmt.Errorf("核对源库例程权限: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var grant string
		if err := rows.Scan(&grant); err != nil {
			return err
		}
		privileges, remainder, global := strings.Cut(strings.TrimPrefix(grant, "GRANT "), " ON *.* ")
		if !global || !strings.HasPrefix(grant, "GRANT ") || !strings.HasPrefix(remainder, "TO ") {
			continue
		}
		for privilege := range strings.SplitSeq(privileges, ",") {
			switch strings.TrimSpace(privilege) {
			case "SHOW_ROUTINE", "SELECT", "ALL PRIVILEGES":
				return nil
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return errors.New("备份账号需要全局 SHOW_ROUTINE 权限以完整导出函数和存储过程")
}

// verifyDatabases 确认已选库可见，并避免对不支持一致性快照的表开始初始化。
func verifyDatabases(ctx context.Context, db *sql.DB, names []string) error {
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if !businessDB(name) || seen[name] {
			return errors.New("所选库必须是不同的业务数据库")
		}
		seen[name] = true
		var visible int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.SCHEMATA WHERE BINARY SCHEMA_NAME = BINARY ?", name).Scan(&visible); err != nil {
			return fmt.Errorf("验证数据库 %q: %w", name, err)
		}
		if visible == 0 {
			return fmt.Errorf("账号无法访问数据库 %q", name)
		}
		var tableName, engine string
		const findUnsupported = "SELECT TABLE_NAME, ENGINE FROM information_schema.TABLES WHERE BINARY TABLE_SCHEMA = BINARY ? AND TABLE_TYPE = 'BASE TABLE' AND ENGINE <> 'InnoDB' LIMIT 1"
		err := db.QueryRowContext(ctx, findUnsupported, name).Scan(&tableName, &engine)
		if err == nil {
			return fmt.Errorf("%s.%s 使用 %s，当前一致性初始化仅支持 InnoDB", name, tableName, engine)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("检查数据库 %q 的存储引擎: %w", name, err)
		}
	}
	return nil
}

// prepareTarget 清空独立备用实例的上次快照和本地 GTID 记录。
func prepareTarget(ctx context.Context, db *sql.DB) error {
	for _, statement := range []string{
		"SET GLOBAL super_read_only = OFF",
		"SET GLOBAL read_only = OFF",
		"SET GLOBAL event_scheduler = OFF",
		"SET PERSIST partial_revokes = ON",
		"DROP USER IF EXISTS 'backup_reader'@'%'",
		"RESET BINARY LOGS AND GTIDS",
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("准备备用实例（%s）: %w", statement, err)
		}
	}
	rows, err := db.QueryContext(ctx, "SHOW DATABASES")
	if err != nil {
		return err
	}
	// 汇总库名后再执行写语句，避免占用查询结果的连接。
	var databases []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		if businessDB(name) {
			databases = append(databases, name)
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, name := range databases {
		if _, err := db.ExecContext(ctx, "DROP DATABASE "+ident(name)); err != nil {
			return fmt.Errorf("清理备用实例中的数据库 %q: %w", name, err)
		}
	}
	return nil
}

// configureReader 只给查询账号授予选定业务库的读取权限。
func configureReader(ctx context.Context, db *sql.DB, names []string, password string) error {
	if password == "" {
		return errors.New("只读查询密码不能为空")
	}
	if _, err := db.ExecContext(ctx, "CREATE USER 'backup_reader'@'%' IDENTIFIED BY ?", password); err != nil {
		return statementError("创建只读账号", err)
	}
	for _, name := range names {
		statement := "GRANT SELECT, SHOW VIEW ON " + ident(name) + ".* TO 'backup_reader'@'%'"
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("授权查询数据库 %q: %w", name, err)
		}
	}
	return nil
}

// waitForPosition 等待副本执行完成快照后的源库采样点。
func waitForPosition(ctx context.Context, db *sql.DB, targetFile string, targetPos uint64) error {
	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		current, err := status(waitCtx, db)
		if err != nil {
			return fmt.Errorf("等待复制追赶: %w", err)
		}
		switch {
		case current.ReceiverRunning && current.ApplierRunning &&
			PositionReached(current.AppliedFile, current.AppliedPos, targetFile, targetPos) &&
			current.LagSeconds != nil && *current.LagSeconds <= 60:
			return nil
		case !current.ApplierRunning && current.sqlErrno != 0:
			return errors.New(current.Error)
		case !current.ReceiverRunning && (current.ioErrno == 1236 || current.ioErrno == 1045 || current.ioErrno == 1044):
			return errors.New(current.Error)
		}
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("备用实例未在期限内追平: %w", waitCtx.Err())
		case <-ticker.C:
		}
	}
}
