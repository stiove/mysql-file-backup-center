package replica

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// saveFilter 保存默认通道的选库配置，供服务器重启后重新应用。
func saveFilter(ctx context.Context, db *sql.DB, names []string) error {
	data, err := json.Marshal(names)
	if err != nil {
		return err
	}
	for _, query := range []string{
		"CREATE DATABASE IF NOT EXISTS __backup_center_replica",
		"CREATE TABLE IF NOT EXISTS __backup_center_replica.channel_filter (id TINYINT PRIMARY KEY, database_names JSON NOT NULL) ENGINE=InnoDB",
	} {
		if _, err := db.ExecContext(ctx, query); err != nil {
			return fmt.Errorf("创建复制过滤记录: %w", err)
		}
	}
	const replace = "REPLACE INTO __backup_center_replica.channel_filter (id, database_names) VALUES (1, ?)"
	if _, err := db.ExecContext(ctx, replace, string(data)); err != nil {
		return fmt.Errorf("保存复制过滤: %w", err)
	}
	return nil
}

// applyFilter 使用库名精确匹配，库名中的下划线按普通字符处理。
func applyFilter(ctx context.Context, db *sql.DB, names []string) error {
	if len(names) == 0 {
		return errors.New("复制通道没有保存可用的数据库过滤")
	}
	filterDBs := make([]string, 0, len(names))
	for _, name := range names {
		if !businessDB(name) {
			return errors.New("复制过滤包含无效的数据库名称")
		}
		filterDBs = append(filterDBs, ident(name))
	}
	filter := "CHANGE REPLICATION FILTER REPLICATE_DO_DB = (" + strings.Join(filterDBs, ", ") + ")"
	if _, err := db.ExecContext(ctx, filter); err != nil {
		return fmt.Errorf("配置复制库过滤: %w", err)
	}
	return nil
}

// ResumeIfNeeded 恢复重启时消失的过滤设置，再启动已经配置的活动通道。
func (m Manager) ResumeIfNeeded(ctx context.Context, slot int, bank string) error {
	addr, err := m.instance(slot, bank)
	if err != nil {
		return err
	}
	db, err := mysqlConn(addr, "root", m.Password)
	if err != nil {
		return err
	}
	defer db.Close()
	row, err := queryRowMap(ctx, db, "SHOW REPLICA STATUS")
	if err != nil || len(row) == 0 {
		return err
	}
	if row["Replica_SQL_Running"] != "No" || row["Replica_IO_Running"] != "No" {
		return nil
	}
	if row["Last_SQL_Errno"] != "0" || row["Last_IO_Errno"] != "0" {
		return nil
	}
	// 从库在可查询的同时保持只读，包括 MySQL 启动参数忽略持久变量的情形。
	if _, err := db.ExecContext(ctx, "SET GLOBAL super_read_only = ON"); err != nil {
		return fmt.Errorf("恢复只读保护: %w", err)
	}
	// 复制进程重启后的动态过滤为空，现有连接位点由 MySQL 自行保留。
	if row["Replicate_Do_DB"] == "" {
		var raw []byte
		const selectFilter = "SELECT database_names FROM __backup_center_replica.channel_filter WHERE id=1"
		if err := db.QueryRowContext(ctx, selectFilter).Scan(&raw); err != nil {
			return fmt.Errorf("读取持久化复制过滤: %w", err)
		}
		var names []string
		if err := json.Unmarshal(raw, &names); err != nil {
			return fmt.Errorf("解析持久化复制过滤: %w", err)
		}
		if err := applyFilter(ctx, db, names); err != nil {
			return err
		}
	}
	if _, err := db.ExecContext(ctx, "START REPLICA"); err != nil {
		return fmt.Errorf("重启复制通道: %w", err)
	}
	return nil
}
