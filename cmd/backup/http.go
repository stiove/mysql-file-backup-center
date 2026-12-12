package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"backupcenter/internal/filepull"
	mysql "github.com/go-sql-driver/mysql"
	"github.com/pkg/sftp"
)

var simpleHost = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
var databaseName = regexp.MustCompile(`^[\pL\pN_$-]{1,64}$`)

type serverInput struct {
	server
	secrets
}

type fileInput struct {
	ServerID        int    `json:"server_id"`
	Name            string `json:"name"`
	RemoteRoot      string `json:"remote_root"`
	Mode            string `json:"mode"`
	SpeedKiB        int    `json:"speed_kib"`
	IntervalMinutes int    `json:"interval_minutes"`
}

type archiveItem struct {
	PolicyID     int64     `json:"policy_id"`
	PolicyName   string    `json:"policy_name"`
	ServerName   string    `json:"server_name"`
	RelativePath string    `json:"relative_path"`
	LocalPath    string    `json:"local_path"`
	Size         int64     `json:"size"`
	ModifiedAt   time.Time `json:"modified_at"`
	ArchivedAt   time.Time `json:"archived_at"`
	Present      bool      `json:"present"`
}

// routes 只公开静态页面和登录入口，业务接口统一验证会话。
func (a *app) routes() http.Handler {
	router := http.NewServeMux()
	router.HandleFunc("GET /api/status", a.status)
	router.HandleFunc("POST /api/servers", a.saveServer)
	router.HandleFunc("PUT /api/servers/{id}", a.saveServer)
	router.HandleFunc("POST /api/servers/{id}/test", a.testServer)
	router.HandleFunc("PUT /api/servers/{id}/databases", a.selectDatabases)
	router.HandleFunc("POST /api/servers/{id}/run", a.selectDatabases)
	router.HandleFunc("POST /api/policies", a.savePolicy)
	router.HandleFunc("PUT /api/policies/{id}", a.savePolicy)
	router.HandleFunc("POST /api/policies/{id}/run", a.runPolicy)
	router.HandleFunc("GET /api/files", a.files)
	sessions := &sessionStore{tokens: make(map[string]time.Time)}
	public := http.NewServeMux()
	public.HandleFunc("POST /api/login", func(w http.ResponseWriter, r *http.Request) {
		a.login(sessions, w, r)
	})
	public.HandleFunc("POST /api/logout", sessions.logout)
	public.HandleFunc("GET /api/session", func(w http.ResponseWriter, r *http.Request) {
		username := ""
		if sessions.valid(r) {
			username = a.adminUser
		}
		writeJSON(w, http.StatusOK, map[string]string{"username": username})
	})
	public.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		if !sessions.valid(r) && !a.basicAuth(r) {
			fail(w, http.StatusUnauthorized, "登录已过期，请重新登录")
			return
		}
		router.ServeHTTP(w, r)
	})
	staticFiles := http.NewServeMux()
	staticFiles.Handle("GET /", http.FileServer(http.Dir(a.webRoot)))
	public.Handle("/", staticFiles)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		if r.Method == http.MethodPost || r.Method == http.MethodPut {
			mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			origin := r.Header.Get("Origin")
			if mediaType != "application/json" || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
				fail(w, http.StatusForbidden, "管理请求必须由本页面发送")
				return
			}
			if origin != "" {
				parsed, err := url.Parse(origin)
				if err != nil || parsed.Host != r.Host {
					fail(w, http.StatusForbidden, "管理请求域名不一致")
					return
				}
			}
		}
		public.ServeHTTP(w, r)
	})
}

// writeJSON 输出管理接口数据。
func writeJSON(w http.ResponseWriter, code int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(value)
}

// fail 提供前端可显示的错误。
func fail(w http.ResponseWriter, code int, message string) {
	writeJSON(w, code, map[string]string{"error": message})
}

// decode 限制管理请求大小并拒绝多份 JSON。
func decode(w http.ResponseWriter, r *http.Request, into any) bool {
	body := http.MaxBytesReader(w, r.Body, 96<<10)
	decoder := json.NewDecoder(body)
	if err := decoder.Decode(into); err != nil || decoder.Decode(new(any)) != io.EOF {
		fail(w, http.StatusBadRequest, "请求内容不是有效的 JSON")
		return false
	}
	return true
}

// dbError 将常见配置冲突转换为稳定的接口错误。
func dbError(w http.ResponseWriter, err error) {
	var mysqlErr *mysql.MySQLError
	switch {
	case errors.Is(err, sql.ErrNoRows):
		fail(w, http.StatusNotFound, "找不到对应的配置")
	case errors.As(err, &mysqlErr) && mysqlErr.Number == 1062:
		fail(w, http.StatusConflict, "名称已存在")
	default:
		fail(w, http.StatusInternalServerError, "无法读取或更新配置库")
	}
}

// affected 检查任务是否在此次请求之前已经被领取。
func affected(w http.ResponseWriter, result sql.Result, err error) bool {
	if err != nil {
		dbError(w, err)
		return false
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		fail(w, http.StatusConflict, "任务状态已变化，请刷新后重试")
		return false
	}
	return true
}

// status 汇总持久化进度、实时复制状态和归档盘容量。
func (a *app) status(w http.ResponseWriter, r *http.Request) {
	servers, err := a.store.servers(r.Context())
	if err != nil {
		dbError(w, err)
		return
	}
	policies, err := a.store.policies(r.Context())
	if err != nil {
		dbError(w, err)
		return
	}
	for i := range servers {
		s := &servers[i]
		s.LagState = "unknown"
		if s.Bank == "" {
			continue
		}
		s.ReaderHost = a.publicHost
		s.ReaderPort = readerBase + s.Slot*2
		if s.Bank == "b" {
			s.ReaderPort++
		}
		s.ReaderUser = "backup_reader"
		if value, ok := a.snapshots.Load(s.ID); ok {
			current := value.(sample)
			if current.bank != s.Bank || time.Since(current.checked) > 35*time.Second {
				continue
			}
			s.ReceiverRunning, s.ApplierRunning = current.receiver, current.applier
			s.Lag, s.LagState, s.LastCheckedAt = current.lag, current.state, &current.checked
			if s.LastError == "" {
				s.LastError = current.problem
			}
		}
	}
	for i := range policies {
		policies[i].LocalPath = a.displayPath(policies[i].ServerID, policies[i].ID, "")
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"disk": a.disk(), "servers": servers, "policies": policies,
		"first_midnight": nextMidnight(time.Now().In(a.location)), "time_zone": a.location.String(),
	})
}

// saveServer 新建槽位或更新连接配置，保护已经启用的复制来源。
func (a *app) saveServer(w http.ResponseWriter, r *http.Request) {
	var in serverInput
	if !decode(w, r, &in) {
		return
	}
	in.Name, in.SSHHost, in.SSHUser = strings.TrimSpace(in.Name), strings.TrimSpace(in.SSHHost), strings.TrimSpace(in.SSHUser)
	in.MySQLHost, in.MySQLUser = strings.TrimSpace(in.MySQLHost), strings.TrimSpace(in.MySQLUser)
	in.SSHFingerprint = strings.TrimSpace(in.SSHFingerprint)
	if in.Platform == "" {
		in.Platform = "linux"
	}
	if in.Platform != "windows" && in.Platform != "linux" && in.Platform != "mysql" {
		fail(w, http.StatusBadRequest, "请选择 Linux、Windows 或直连 MySQL")
		return
	}
	if in.Name == "" || len(in.Name) > 100 || len(in.SSHUser) > 100 || len(in.MySQLUser) > 100 ||
		len(in.SSHKey) > 32000 || len(in.SSHPassword) > 500 || len(in.MySQLPassword) > 500 {
		fail(w, http.StatusBadRequest, "请检查连接名称和凭据长度")
		return
	}
	if in.Platform == "mysql" {
		in.SSHHost, in.SSHPort, in.SSHUser, in.SSHFingerprint = "", 0, "", ""
		in.SSHKey, in.SSHPassword = "", ""
	} else {
		fingerprint, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(in.SSHFingerprint, "SHA256:"))
		if in.SSHUser == "" || !validHost(in.SSHHost) || !validPort(in.SSHPort) ||
			!strings.HasPrefix(in.SSHFingerprint, "SHA256:") || err != nil || len(fingerprint) != 32 {
			fail(w, http.StatusBadRequest, "请检查 SSH 地址、端口、账号和 SHA256 主机指纹")
			return
		}
	}
	hasMySQL := in.Platform == "mysql" || in.MySQLHost != "" || in.MySQLUser != ""
	if hasMySQL && (in.MySQLUser == "" || !validHost(in.MySQLHost) || !validPort(in.MySQLPort)) {
		fail(w, http.StatusBadRequest, "请检查 MySQL 地址、端口和账号")
		return
	}
	if !hasMySQL {
		in.MySQLPort, in.MySQLPassword = 0, ""
	}
	a.edit.Lock()
	defer a.edit.Unlock()
	ctx := r.Context()
	var original server
	if r.Method == http.MethodPut {
		id, _ := strconv.Atoi(r.PathValue("id"))
		var err error
		original, err = a.store.server(ctx, id)
		if err != nil {
			dbError(w, err)
			return
		}
		if original.State == "initializing" {
			fail(w, http.StatusConflict, "数据库正在初始化，请完成后修改连接配置")
			return
		}
		if original.Platform != in.Platform {
			fail(w, http.StatusConflict, "连接类型已绑定，切换类型请新建连接")
			return
		}
		if !hasMySQL && len(original.Databases) != 0 {
			fail(w, http.StatusConflict, "当前连接已有数据库备份计划")
			return
		}
		if original.Bank != "" && (original.SSHHost != in.SSHHost || original.SSHPort != in.SSHPort ||
			original.MySQLHost != in.MySQLHost || original.MySQLPort != in.MySQLPort) {
			fail(w, http.StatusConflict, "该槽位已有从库，请用另一个空槽位连接新的数据源")
			return
		}
		old, err := a.store.decrypt(original)
		if err != nil {
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
		if in.SSHKey == "" {
			in.SSHKey = old.SSHKey
		}
		if in.SSHPassword == "" {
			in.SSHPassword = old.SSHPassword
		}
		if hasMySQL && in.MySQLPassword == "" {
			in.MySQLPassword = old.MySQLPassword
		}
	}
	if in.Platform != "mysql" && in.SSHKey == "" && in.SSHPassword == "" {
		fail(w, http.StatusBadRequest, "请填写 SSH 私钥或密码")
		return
	}
	slot := original.Slot
	if hasMySQL && slot == 0 {
		var err error
		slot, err = a.store.availableSlot(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			fail(w, http.StatusConflict, "当前部署的 4 个 MySQL 复制槽位均已使用，仍可添加文件服务器")
			return
		}
		if err != nil {
			dbError(w, err)
			return
		}
	}
	if !hasMySQL {
		slot = 0
	}
	sealed, err := a.store.encrypt(in.secrets)
	if err != nil {
		dbError(w, err)
		return
	}
	args := []any{in.Name, in.Platform, slot, in.SSHHost, in.SSHPort, in.SSHUser, in.SSHFingerprint, in.MySQLHost, in.MySQLPort, in.MySQLUser, sealed}
	if r.Method == http.MethodPut {
		args = append(args, original.ID)
		result, err := a.store.ExecContext(ctx, `UPDATE servers SET name=?,platform=?,replica_slot=NULLIF(?,0),ssh_host=?,ssh_port=?,ssh_user=?,ssh_fingerprint=?,
			mysql_host=?,mysql_port=?,mysql_user=?,sealed_credentials=? WHERE id=? AND state<>'initializing'`, args...)
		if !affected(w, result, err) {
			return
		}
	} else {
		result, err := a.store.ExecContext(ctx, `INSERT INTO servers
			(name,platform,replica_slot,ssh_host,ssh_port,ssh_user,ssh_fingerprint,mysql_host,mysql_port,mysql_user,sealed_credentials)
			VALUES (?,?,NULLIF(?,0),?,?,?,?,?,?,?,?)`, args...)
		if err != nil {
			dbError(w, err)
			return
		}
		id, err := result.LastInsertId()
		if err != nil {
			dbError(w, err)
			return
		}
		original.ID = int(id)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": original.ID})
}

// validHost 接受域名、IPv4 和 IPv6 地址。
func validHost(host string) bool {
	return len(host) <= 255 && (simpleHost.MatchString(host) || net.ParseIP(host) != nil)
}

// validPort 判断 TCP 端口取值。
func validPort(port int) bool {
	return port > 0 && port <= 65535
}

// testServer 分别验证 SSH 和 MySQL，并返回账号可见的业务库。
func (a *app) testServer(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.Atoi(r.PathValue("id"))
	ctx, cancel := context.WithTimeout(r.Context(), 35*time.Second)
	defer cancel()
	value, err := a.store.server(ctx, id)
	if err != nil {
		dbError(w, err)
		return
	}
	if value.Platform != "mysql" {
		key, err := a.store.sshConfig(value)
		if err != nil {
			fail(w, http.StatusBadGateway, err.Error())
			return
		}
		client, err := key.Connect(ctx)
		if err != nil {
			fail(w, http.StatusBadGateway, "SSH 连接失败："+err.Error())
			return
		}
		if value.Slot == 0 {
			defer client.Close()
			stop := context.AfterFunc(ctx, func() { _ = client.Close() })
			defer stop()
			transfer, err := sftp.NewClient(client)
			if err != nil {
				fail(w, http.StatusBadGateway, "SFTP 连接失败："+err.Error())
				return
			}
			_ = transfer.Close()
			writeJSON(w, http.StatusOK, map[string]any{"databases": []string{}})
			return
		}
		_ = client.Close()
	}
	databases, err := a.inspect(ctx, value)
	if err != nil {
		fail(w, http.StatusBadGateway, "MySQL 连接或配置检查失败："+err.Error())
		return
	}
	if databases == nil {
		databases = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"databases": databases})
}

// selectDatabases 保存目标库，并为整个所选集合安排一致性初始化。
func (a *app) selectDatabases(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Databases []string `json:"databases"`
		Start     string   `json:"start"`
	}
	if !decode(w, r, &in) {
		return
	}
	id, _ := strconv.Atoi(r.PathValue("id"))
	ctx := r.Context()
	a.edit.Lock()
	defer a.edit.Unlock()
	current, err := a.store.server(ctx, id)
	if err != nil {
		dbError(w, err)
		return
	}
	if current.Slot == 0 {
		fail(w, http.StatusBadRequest, "请先配置 MySQL 连接")
		return
	}
	if r.Method == http.MethodPost {
		in.Databases, in.Start = current.Databases, "now"
	}
	if len(in.Databases) == 0 || len(in.Databases) > 512 || (in.Start != "" && in.Start != "now" && in.Start != "midnight") {
		fail(w, http.StatusBadRequest, "请选择至少一个业务数据库和有效的启动时间")
		return
	}
	sorted := append([]string(nil), in.Databases...)
	sort.Strings(sorted)
	for index, name := range sorted {
		if !databaseName.MatchString(name) || (index > 0 && name == sorted[index-1]) || systemSchema(name) {
			fail(w, http.StatusBadRequest, "数据库名无效、重复或属于系统库")
			return
		}
	}
	if r.Method == http.MethodPut {
		check, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		available, err := a.inspect(check, current)
		if err != nil {
			fail(w, http.StatusBadGateway, err.Error())
			return
		}
		visible := make(map[string]bool, len(available))
		for _, name := range available {
			visible[name] = true
		}
		for _, name := range sorted {
			if !visible[name] {
				fail(w, http.StatusBadRequest, "备份账号无法访问 "+name)
				return
			}
		}
	}
	now := time.Now().In(a.location)
	due := now
	if in.Start != "now" {
		due = nextMidnight(now)
	}
	selected, _ := json.Marshal(sorted)
	result, err := a.store.ExecContext(ctx, `UPDATE servers SET desired_databases=?,state='queued',scheduled_at=?,last_error=''
		WHERE id=? AND state<>'initializing'`, selected, due.UTC(), id)
	if affected(w, result, err) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "scheduled_at": due})
	}
}

// systemSchema 保护本地 MySQL 系统库。
func systemSchema(name string) bool {
	switch strings.ToLower(name) {
	case "mysql", "sys", "information_schema", "performance_schema", "__backup_center_replica":
		return true
	}
	return false
}

// savePolicy 新建目录或修改调度方式，稳定的归档目录不随显示名称变化。
func (a *app) savePolicy(w http.ResponseWriter, r *http.Request) {
	var in fileInput
	if !decode(w, r, &in) {
		return
	}
	in.Name, in.RemoteRoot = strings.TrimSpace(in.Name), strings.TrimSpace(in.RemoteRoot)
	if len(in.RemoteRoot) > 2000 || in.Name == "" || len(in.Name) > 100 ||
		(in.Mode != "limited" && in.Mode != "night") ||
		(in.Mode == "limited" && (in.SpeedKiB < 1 || in.SpeedKiB > 1048576 || in.IntervalMinutes < 1 || in.IntervalMinutes > 1440)) {
		fail(w, http.StatusBadRequest, "请检查专用源目录、限速和扫描周期")
		return
	}
	ctx := r.Context()
	source, err := a.store.server(ctx, in.ServerID)
	if err != nil {
		dbError(w, err)
		return
	}
	if source.Platform == "mysql" {
		fail(w, http.StatusBadRequest, "直连 MySQL 仅支持数据库备份，请选择文件服务器")
		return
	}
	in.RemoteRoot, err = filepull.RemotePath(source.Platform, in.RemoteRoot)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	now := time.Now().In(a.location)
	if in.Mode == "night" {
		in.SpeedKiB, in.IntervalMinutes = 0, 1440
	}
	var id int64
	if r.Method == http.MethodPost {
		result, err := a.store.ExecContext(ctx, `INSERT INTO policies
			(server_id,name,remote_root,mode,speed_kib,interval_minutes,next_run_at)
			VALUES (?,?,?,?,?,?,?)`, in.ServerID, in.Name, in.RemoteRoot, in.Mode, in.SpeedKiB,
			in.IntervalMinutes, nextMidnight(now).UTC())
		if err != nil {
			dbError(w, err)
			return
		}
		id, _ = result.LastInsertId()
	} else {
		id, _ = strconv.ParseInt(r.PathValue("id"), 10, 64)
		existing, err := a.getPolicy(ctx, id)
		if err != nil {
			dbError(w, err)
			return
		}
		if existing.ServerID != in.ServerID || existing.RemoteRoot != in.RemoteRoot {
			fail(w, http.StatusConflict, "切换源服务器或目录时请新增一条目录策略")
			return
		}
		due := existing.NextRunAt
		if in.Mode == "night" && !inNight(now) {
			due = nextMidnight(now)
		}
		result, err := a.store.ExecContext(ctx, `UPDATE policies SET name=?,mode=?,speed_kib=?,interval_minutes=?,
			next_run_at=? WHERE id=? AND state<>'running'`,
			in.Name, in.Mode, in.SpeedKiB, in.IntervalMinutes, due.UTC(), id)
		if !affected(w, result, err) {
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

// runPolicy 安排一次扫描，夜间策略始终遵守窗口限制。
func (a *app) runPolicy(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	p, err := a.getPolicy(r.Context(), id)
	if err != nil {
		dbError(w, err)
		return
	}
	due := time.Now().In(a.location)
	if p.Mode == "night" && !inNight(due) {
		due = nextMidnight(due)
	}
	result, err := a.store.ExecContext(r.Context(), `UPDATE policies SET next_run_at=?,state='scheduled',last_error=''
		WHERE id=? AND state<>'running'`, due.UTC(), id)
	if affected(w, result, err) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "scheduled_at": due})
	}
}

// getPolicy 返回策略的配置和最新任务状态。
func (a *app) getPolicy(ctx context.Context, id int64) (policy, error) {
	return scanPolicy(a.store.QueryRowContext(ctx, "SELECT "+policyColumns+" FROM policies p WHERE p.id=?", id))
}

// files 根据文件名和目录分页查找已归档记录，并实时检查文件是否仍在本地。
func (a *app) files(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	policyID, _ := strconv.ParseInt(r.URL.Query().Get("policy_id"), 10, 64)
	if page < 1 || page > 1000000 {
		page = 1
	}
	if len(q) > 1000 || policyID < 0 {
		fail(w, http.StatusBadRequest, "搜索条件太长或目录无效")
		return
	}
	filter := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(q)
	const pageSize = 50
	rows, err := a.store.QueryContext(r.Context(), `SELECT f.policy_id,p.name,s.id,s.name,f.relative_path,
		COALESCE(f.local_relative_path,f.relative_path),
		f.size,f.modified_at,f.archived_at FROM archived_files f
		JOIN policies p ON p.id=f.policy_id JOIN servers s ON s.id=p.server_id
		WHERE (?=0 OR p.id=?) AND (?='' OR f.relative_path LIKE ? ESCAPE '!' OR f.local_relative_path LIKE ? ESCAPE '!')
		ORDER BY f.id DESC LIMIT ? OFFSET ?`, policyID, policyID, q, "%"+filter+"%", "%"+filter+"%", pageSize+1, (page-1)*pageSize)
	if err != nil {
		dbError(w, err)
		return
	}
	defer rows.Close()
	items := make([]archiveItem, 0)
	for rows.Next() {
		var item archiveItem
		var serverID int
		var localRelative string
		if err := rows.Scan(&item.PolicyID, &item.PolicyName, &serverID, &item.ServerName, &item.RelativePath,
			&localRelative, &item.Size, &item.ModifiedAt, &item.ArchivedAt); err != nil {
			dbError(w, err)
			return
		}
		item.LocalPath = a.displayPath(serverID, item.PolicyID, localRelative)
		relative := filepath.FromSlash(localRelative)
		if filepath.IsLocal(relative) {
			info, err := os.Stat(filepath.Join(a.archiveRoot, policyFolder(serverID, item.PolicyID), relative))
			item.Present = err == nil && info.Mode().IsRegular()
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		dbError(w, err)
		return
	}
	more := len(items) > pageSize
	if more {
		items = items[:pageSize]
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "page": page, "has_more": more})
}

// displayPath 生成 Windows 用户可以直接复制到资源管理器的路径。
func (a *app) displayPath(serverID int, policyID int64, relative string) string {
	root := strings.TrimRight(a.displayRoot, "/\\")
	joined := root + "/" + filepath.ToSlash(policyFolder(serverID, policyID))
	if relative != "" {
		joined += "/" + relative
	}
	if len(root) >= 2 && (root[1] == ':' || strings.HasPrefix(root, "\\\\")) {
		return strings.ReplaceAll(joined, "/", "\\")
	}
	return joined
}

// sourceAddress 是在公网 SSH 主机上访问 MySQL 所使用的地址。
func sourceAddress(v server) string {
	return net.JoinHostPort(v.MySQLHost, strconv.Itoa(v.MySQLPort))
}

func (s server) mysqlAddress() string {
	if s.Platform == "mysql" {
		return sourceAddress(s)
	}
	return fmt.Sprintf("127.0.0.1:%d", tunnelBase+s.Slot)
}

// inspect 校验账号能否通过固定的 SSH 隧道读取 MySQL 库列表。
func (a *app) inspect(ctx context.Context, v server) ([]string, error) {
	values, err := a.store.decrypt(v)
	if err != nil {
		return nil, err
	}
	return a.replicas.Inspect(ctx, v.mysqlAddress(), v.MySQLUser, values.MySQLPassword)
}
