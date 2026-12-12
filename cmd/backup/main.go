package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata"

	"backupcenter/internal/protocol"
	"backupcenter/internal/replica"
	mysql "github.com/go-sql-driver/mysql"
)

const (
	// 四台公网主库分别对应四个内部隧道端口。
	slotCount  = 4
	tunnelBase = 13300
	readerBase = 13310
)

type app struct {
	store       store
	replicas    replica.Manager
	archiveRoot string
	displayRoot string
	webRoot     string
	publicHost  string
	adminUser   string
	adminPass   string
	readerPass  string
	location    *time.Location
	edit        sync.Mutex
	snapshots   sync.Map
	fileJobs    sync.Map
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

// run 启动单个后台实例、复制隧道和网页服务。
func run() error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	location, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return err
	}
	key, err := base64.StdEncoding.DecodeString(os.Getenv("BACKUP_KEY"))
	if err != nil || len(key) != 32 {
		return errors.New("BACKUP_KEY 必须是 32 字节随机值的标准 Base64")
	}

	adminPassword := os.Getenv("ADMIN_PASSWORD")
	readerPassword := os.Getenv("READER_PASSWORD")
	replicaPassword := os.Getenv("REPLICA_ROOT_PASSWORD")
	appPassword := os.Getenv("APP_DB_PASSWORD")
	if len(adminPassword) < 12 || len(readerPassword) < 12 || len(replicaPassword) < 12 || len(appPassword) < 12 {
		return errors.New("后台、查询、复制管理和配置库的密码至少需要 12 个字符")
	}

	dbConfig := mysql.NewConfig()
	dbConfig.User = "backup_app"
	dbConfig.Passwd = appPassword
	dbConfig.Net = "tcp"
	dbConfig.Addr = env("APP_DB_ADDR", "metadata:3306")
	dbConfig.DBName = "backup_center"
	dbConfig.ParseTime = true
	dbConfig.Timeout = 5 * time.Second
	dbConfig.Params = map[string]string{"time_zone": "'+00:00'"}
	connector, err := mysql.NewConnector(dbConfig)
	if err != nil {
		return err
	}
	db := sql.OpenDB(connector)
	defer db.Close()
	db.SetMaxOpenConns(24)
	db.SetMaxIdleConns(8)
	db.SetConnMaxLifetime(15 * time.Minute)
	ready, stop := context.WithTimeout(ctx, 60*time.Second)
	defer stop()
	for {
		if err = db.PingContext(ready); err == nil {
			break
		}
		select {
		case <-ready.Done():
			return fmt.Errorf("连接配置库失败：%w", err)
		case <-time.After(2 * time.Second):
		}
	}

	// 独占连接上的 MySQL 锁阻止两个调度器同时更新同一批任务。
	lock, err := db.Conn(ready)
	if err != nil {
		return err
	}
	defer lock.Close()
	var gotLock sql.NullInt64
	if err := lock.QueryRowContext(ready, "SELECT GET_LOCK('backup_center_scheduler',0)").Scan(&gotLock); err != nil {
		return err
	}
	if gotLock.Int64 != 1 {
		return errors.New("已有备份管理服务连接到这个配置库")
	}
	defer lock.ExecContext(context.Background(), "DO RELEASE_LOCK('backup_center_scheduler')")

	repository, err := newStore(db, key)
	if err != nil {
		return err
	}
	if err := repository.initialize(ready); err != nil {
		return err
	}

	a := &app{
		store: repository,
		replicas: replica.Manager{
			Password: replicaPassword, PublicHost: env("READER_HOST", "127.0.0.1"),
			TunnelHost: env("TUNNEL_HOST", "backup"), PortBase: readerBase,
		},
		archiveRoot: env("ARCHIVE_ROOT", "/backups"),
		displayRoot: env("BACKUP_DISPLAY_DIR", "D:/Backup"),
		webRoot:     env("WEB_ROOT", "/app/web"),
		publicHost:  env("READER_HOST", "127.0.0.1"),
		adminUser:   env("ADMIN_USER", "admin"),
		adminPass:   adminPassword,
		readerPass:  readerPassword,
		location:    location,
	}
	if err := os.MkdirAll(a.archiveRoot, 0750); err != nil {
		return fmt.Errorf("创建归档目录：%w", err)
	}
	if _, err := os.Stat(filepath.Join(a.webRoot, "index.html")); err != nil {
		return fmt.Errorf("读取 Vue 构建文件：%w", err)
	}
	if err := a.resume(ready); err != nil {
		return err
	}
	if err := a.listenTunnels(ctx); err != nil {
		return err
	}
	go a.loop(ctx)
	go a.monitor(ctx)
	// 配置库连接消失时结束调度，交给 Docker 重启后重新获取锁。
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				check, end := context.WithTimeout(ctx, 5*time.Second)
				err := lock.PingContext(check)
				end()
				if err != nil {
					log.Printf("配置库锁连接断开：%v", err)
					cancel()
					return
				}
			}
		}
	}()

	httpServer := &http.Server{
		Addr:              env("HTTP_ADDR", ":8080"),
		Handler:           a.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       20 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       45 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdown, end := context.WithTimeout(context.Background(), 20*time.Second)
		defer end()
		_ = httpServer.Shutdown(shutdown)
	}()
	log.Printf("ulam_backup 已启动，监听 %s", httpServer.Addr)
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// listenTunnels 只在 Docker 网络上提供固定端口。
func (a *app) listenTunnels(ctx context.Context) error {
	listeners := make([]net.Listener, 0, slotCount)
	for slot := 1; slot <= slotCount; slot++ {
		listener, err := net.Listen("tcp", fmt.Sprintf(":%d", tunnelBase+slot))
		if err != nil {
			for _, opened := range listeners {
				_ = opened.Close()
			}
			return err
		}
		listeners = append(listeners, listener)
		go func() {
			defer listener.Close()
			stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
			defer stop()
			for {
				connection, err := listener.Accept()
				if err != nil {
					return
				}
				go a.forward(ctx, connection, slot)
			}
		}()
	}
	return nil
}

// forward 从最新配置取得公网机凭据，再建立该连接的专用隧道。
func (a *app) forward(ctx context.Context, connection net.Conn, slot int) {
	lookup, end := context.WithTimeout(ctx, 5*time.Second)
	s, err := scanServer(a.store.QueryRowContext(lookup, "SELECT "+serverColumns+" FROM servers WHERE replica_slot=? AND platform<>'mysql'", slot))
	end()
	if err != nil {
		_ = connection.Close()
		return
	}
	credentials, err := a.store.sshConfig(s)
	if err != nil {
		_ = connection.Close()
		return
	}
	protocol.Tunnel(ctx, connection, credentials, sourceAddress(s))
}

// env 提供容器默认值和本地联调覆盖。
func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
