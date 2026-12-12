package main

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"time"

	"backupcenter/internal/filepull"
	"backupcenter/internal/replica"
	"golang.org/x/sys/unix"
	"golang.org/x/time/rate"
)

type sample struct {
	bank            string
	checked         time.Time
	receiver        bool
	applier         bool
	lag             *int64
	state           string
	problem         string
	unappliedSince  time.Time
	unreceivedSince time.Time
	sourceFile      string
	sourcePos       uint64
}

// nextMidnight 计算下一个北京时间零点。
func nextMidnight(now time.Time) time.Time {
	year, month, day := now.Date()
	return time.Date(year, month, day+1, 0, 0, 0, 0, now.Location())
}

// nightEnd 返回当前日的备份窗口截止时间。
func nightEnd(now time.Time) time.Time {
	year, month, day := now.Date()
	return time.Date(year, month, day, 4, 0, 0, 0, now.Location())
}

// inNight 定义北京时间 00:00 到 04:00 之间的传输窗口。
func inNight(now time.Time) bool {
	return now.Before(nightEnd(now))
}

// resume 重新登记被服务退出中断的任务。
func (a *app) resume(ctx context.Context) error {
	if _, err := a.store.ExecContext(ctx, `UPDATE servers SET state='queued',
		scheduled_at=NOW(),last_error='服务重启，重新初始化备用从库' WHERE state='initializing'`); err != nil {
		return err
	}
	_, err := a.store.ExecContext(ctx, `UPDATE policies SET state='scheduled',
		next_run_at=NOW(),last_error='服务重启，等待继续拉取' WHERE state='running'`)
	return err
}

// loop 周期性领取到期任务。
func (a *app) loop(ctx context.Context) {
	ticker := time.NewTicker(4 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		a.dispatch(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// dispatch 启动各来源独立的复制初始化和文件任务。
func (a *app) dispatch(ctx context.Context) {
	check, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	servers, err := a.store.servers(check)
	if err != nil {
		log.Printf("读取数据库队列：%v", err)
		return
	}
	now := time.Now().In(a.location)
	for _, s := range servers {
		if s.RetiringBank != "" {
			if _, exists := a.fileJobs.LoadOrStore(-s.ID, true); !exists {
				go a.retire(ctx, s)
			}
			continue
		}
		if (s.State != "queued" && s.State != "retry") || s.ScheduledAt == nil || s.ScheduledAt.After(now) {
			continue
		}
		a.edit.Lock()
		result, err := a.store.ExecContext(check, `UPDATE servers SET state='initializing',last_error=''
			WHERE id=? AND state IN ('queued','retry') AND scheduled_at<=NOW() AND retiring_bank=''`, s.ID)
		a.edit.Unlock()
		if err != nil {
			log.Printf("领取数据库任务 %d：%v", s.ID, err)
			continue
		}
		if count, _ := result.RowsAffected(); count == 1 {
			go a.initializeReplica(ctx, s.ID)
		}
	}

	rows, err := a.store.QueryContext(check, `SELECT p.id,p.server_id FROM policies p
		WHERE p.state <> 'running' AND p.next_run_at<=NOW() AND (p.mode='limited' OR ?)
		ORDER BY p.next_run_at,p.id`, inNight(now))
	if err != nil {
		log.Printf("读取文件队列：%v", err)
		return
	}
	type duePolicy struct {
		id     int64
		server int
	}
	var pending []duePolicy
	for rows.Next() {
		var entry duePolicy
		if err := rows.Scan(&entry.id, &entry.server); err != nil {
			break
		}
		pending = append(pending, entry)
	}
	_ = rows.Close()
	for _, entry := range pending {
		if value, ok := a.snapshots.Load(entry.server); ok && value.(sample).state == "degraded" {
			// 先让持续复制追上，避免高速文件拉取进一步推迟恢复点。
			continue
		}
		if _, exists := a.fileJobs.LoadOrStore(entry.server, true); exists {
			continue
		}
		result, err := a.store.ExecContext(check, `UPDATE policies SET state='running',last_error=''
			WHERE id=? AND state<>'running' AND next_run_at<=NOW() AND (mode='limited' OR ?)`, entry.id, inNight(now))
		if err == nil {
			if count, _ := result.RowsAffected(); count == 1 {
				go a.pullFiles(ctx, entry.id, entry.server)
				continue
			}
		}
		a.fileJobs.Delete(entry.server)
	}
}

// initializeReplica 只有备用从库追上时才把新的连接地址发布到后台。
func (a *app) initializeReplica(ctx context.Context, id int) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Hour)
	defer cancel()
	value, err := a.store.server(ctx, id)
	if err != nil {
		a.complete(`UPDATE servers SET state='retry',scheduled_at=DATE_ADD(NOW(), INTERVAL 5 MINUTE),
			last_error=? WHERE id=?`, shortError(err), id)
		return
	}
	bank := "a"
	if value.Bank == bank {
		bank = "b"
	}
	creds, err := a.store.decrypt(value)
	if err == nil {
		err = a.replicas.Initialize(ctx, replica.Config{
			Slot: value.Slot, Bank: bank, SourceAddr: value.mysqlAddress(), SourceUser: value.MySQLUser,
			Direct:         value.Platform == "mysql",
			SourcePassword: creds.MySQLPassword, Databases: value.Databases, ReaderPassword: a.readerPass,
		})
	}
	if err != nil {
		a.complete(`UPDATE servers SET state='retry',scheduled_at=DATE_ADD(NOW(), INTERVAL 5 MINUTE),
			last_error=? WHERE id=?`, shortError(err), id)
		return
	}
	a.complete(`UPDATE servers SET state='running',scheduled_at=NULL,
		active_databases=desired_databases,bank=?,retiring_bank=?,last_error='' WHERE id=? AND state='initializing'`, bank, value.Bank, id)
}

// retire 停止旧从库继续接收写入，其磁盘上的副本保留到此槽下次重用。
func (a *app) retire(ctx context.Context, value server) {
	defer a.fileJobs.Delete(-value.ID)
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	if err := a.replicas.Stop(ctx, value.Slot, value.RetiringBank); err != nil {
		log.Printf("停止旧从库 %d-%s：%v", value.ID, value.RetiringBank, err)
		return
	}
	a.complete(`UPDATE servers SET retiring_bank='' WHERE id=? AND retiring_bank=?`, value.ID, value.RetiringBank)
}

// pullFiles 以每台服务器一个任务的方式实施限速和夜间截止。
func (a *app) pullFiles(ctx context.Context, id int64, serverID int) {
	defer a.fileJobs.Delete(serverID)
	p, err := a.getPolicy(ctx, id)
	if err != nil {
		a.complete(`UPDATE policies SET state='retry',last_error=?,
			next_run_at=DATE_ADD(NOW(), INTERVAL 1 MINUTE) WHERE id=?`, shortError(err), id)
		return
	}
	now := time.Now().In(a.location)
	deadline := now.Add(24 * time.Hour)
	if p.Mode == "night" {
		deadline = nightEnd(now)
	}
	job, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	var limiter *rate.Limiter
	if p.Mode == "limited" {
		limiter = rate.NewLimiter(rate.Limit(p.SpeedKiB*1024), 128*1024)
	}
	// 正在传输的任务看到复制告警时，让出网络并保存续传进度。
	paused := make(chan struct{}, 1)
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-job.Done():
				return
			case <-ticker.C:
				if v, ok := a.snapshots.Load(serverID); ok && v.(sample).state == "degraded" {
					paused <- struct{}{}
					cancel()
					return
				}
			}
		}
	}()
	err = a.transfer(job, p, limiter)
	done := time.Now().In(a.location)
	next, state, detail := done.Add(time.Duration(p.IntervalMinutes)*time.Minute), "idle", ""
	if p.Mode == "night" {
		next = nextMidnight(now)
	}
	switch {
	case p.Mode == "night" && !done.Before(deadline):
		state, detail = "paused", "夜间窗口已结束，下一个窗口继续"
	case len(paused) > 0:
		next, state, detail = done.Add(time.Minute), "paused", "复制延迟偏高，等待从库追上"
	case err != nil:
		next, state, detail = done.Add(time.Minute), "retry", shortError(err)
	}
	a.complete(`UPDATE policies SET state=?,last_error=?,last_scan_at=NOW(),next_run_at=?
		WHERE id=? AND state='running'`, state, detail, next.UTC(), id)
}

// transfer 建立单次 SFTP 会话，文件和索引由归档工作器提交。
func (a *app) transfer(ctx context.Context, p policy, limiter *rate.Limiter) error {
	value, err := a.store.server(ctx, p.ServerID)
	if err != nil {
		return err
	}
	key, err := a.store.sshConfig(value)
	if err != nil {
		return err
	}
	client, err := key.Connect(ctx)
	if err != nil {
		return err
	}
	defer client.Close()
	_, err = filepull.Run(ctx, client, filepull.Options{
		PolicyID: p.ID, RemoteRoot: p.RemoteRoot,
		LocalRoot: filepath.Join(a.archiveRoot, policyFolder(p.ServerID, p.ID)), Limiter: limiter,
	}, a.store)
	return err
}

// complete 用短连接保存结果，允许取消中的任务提交最后状态。
func (a *app) complete(query string, values ...any) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	for attempt := 0; attempt < 3; attempt++ {
		if _, err := a.store.ExecContext(ctx, query, values...); err == nil {
			return
		} else {
			log.Printf("写入备份任务状态：%v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// shortError 限制单条错误文本占用的后台空间。
func shortError(err error) string {
	message := []rune(err.Error())
	if len(message) > 2000 {
		message = message[:2000]
	}
	return string(message)
}

// monitor 同时检查各主库，慢连接不拖延其他槽位的采样。
func (a *app) monitor(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		lookup, cancel := context.WithTimeout(ctx, 5*time.Second)
		servers, err := a.store.servers(lookup)
		cancel()
		if err == nil {
			for _, s := range servers {
				if s.Bank != "" {
					go a.observe(ctx, s)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// observe 对比源端、已接收和已执行的位置，避免直接相信单一延迟字段。
func (a *app) observe(ctx context.Context, s server) {
	ctx, cancel := context.WithTimeout(ctx, 9*time.Second)
	defer cancel()
	current := sample{bank: s.Bank, checked: time.Now(), state: "degraded"}
	defer func() { a.snapshots.Store(s.ID, current) }()
	if err := a.replicas.ResumeIfNeeded(ctx, s.Slot, s.Bank); err != nil {
		current.problem = "无法启动从库复制：" + shortError(err)
		return
	}
	status, err := a.replicas.Status(ctx, s.Slot, s.Bank)
	if err != nil {
		current.problem = "无法查询从库：" + shortError(err)
		return
	}
	current.receiver, current.applier = status.ReceiverRunning, status.ApplierRunning
	current.lag = status.LagSeconds
	if !current.receiver || !current.applier {
		current.problem = status.Error
		if current.problem == "" {
			current.problem = "复制接收或执行线程已停止"
		}
		return
	}
	values, err := a.store.decrypt(s)
	if err != nil {
		current.problem = shortError(err)
		return
	}
	file, pos, err := a.replicas.SourcePosition(ctx, s.mysqlAddress(), s.MySQLUser, values.MySQLPassword)
	if err != nil {
		current.problem = "无法核对主库日志位置：" + shortError(err)
		return
	}
	old := sample{}
	if v, ok := a.snapshots.Load(s.ID); ok && v.(sample).bank == s.Bank {
		old = v.(sample)
	}
	current.unreceivedSince = pendingSince(current.checked, old.unreceivedSince,
		replica.PositionReached(status.ReceivedFile, status.ReceivedPos, file, pos),
		replica.PositionReached(status.ReceivedFile, status.ReceivedPos, old.sourceFile, old.sourcePos))
	current.unappliedSince = pendingSince(current.checked, old.unappliedSince,
		replica.PositionReached(status.AppliedFile, status.AppliedPos, file, pos),
		replica.PositionReached(status.AppliedFile, status.AppliedPos, old.sourceFile, old.sourcePos))
	current.sourceFile, current.sourcePos = file, pos
	seconds := int64(0)
	if current.lag != nil {
		seconds = *current.lag
	}
	for _, since := range []time.Time{current.unreceivedSince, current.unappliedSince} {
		if !since.IsZero() && int64(current.checked.Sub(since).Seconds()) > seconds {
			seconds = int64(current.checked.Sub(since).Seconds())
		}
	}
	current.lag = &seconds
	if seconds >= 60 {
		current.problem = fmt.Sprintf("复制积压已达 %d 秒", seconds)
		return
	}
	current.state = "ok"
}

// pendingSince 以最近已验证追上的源位置作为延迟下限。
func pendingSince(now, old time.Time, atLatest, atPrevious bool) time.Time {
	if atLatest {
		return time.Time{}
	}
	if old.IsZero() || atPrevious {
		return now
	}
	return old
}

// disk 读取归档挂载的真实可用空间，空间不足由写入失败反馈。
func (a *app) disk() map[string]uint64 {
	var info unix.Statfs_t
	if err := unix.Statfs(a.archiveRoot, &info); err != nil {
		return nil
	}
	return map[string]uint64{
		"total_bytes": uint64(info.Blocks) * uint64(info.Bsize),
		"free_bytes":  uint64(info.Bavail) * uint64(info.Bsize),
	}
}
