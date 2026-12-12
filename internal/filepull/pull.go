// Package filepull 把新出现的 SFTP 文件归档到内网磁盘。
package filepull

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/time/rate"
)

// Options 描述单条目录策略，共用限速器由上层按源服务器提供。
type Options struct {
	PolicyID   int64
	RemoteRoot string
	LocalRoot  string
	Limiter    *rate.Limiter
}

// Entry 是可搜索的已归档文件。
type Entry struct {
	PolicyID     int64
	RelativePath string
	LocalPath    string
	Size         int64
	ModifiedAt   time.Time
	SHA256       string
}

// Index 保存文件索引。Record 必须可重试，并按策略和原始相对路径去重。
type Index interface {
	Lookup(ctx context.Context, policyID int64, relativePath string) (bool, error)
	LocalInUse(ctx context.Context, policyID int64, localPath string) (bool, error)
	Record(ctx context.Context, entry Entry) error
}

// Report 统计文件扫描和传输进度。
type Report struct {
	Scanned          int64
	New              int64
	Skipped          int64
	Failed           int64
	TransferredBytes int64
}

// puller 保存当前扫描的归档目录和处理结果。
type puller struct {
	options Options
	root    *os.Root
	index   Index
	report  Report
	issues  []error
}

// Run 执行一次扫描。同一策略同时只允许运行一份，conn 是本任务独占的连接。
func Run(ctx context.Context, conn *ssh.Client, options Options, index Index) (Report, error) {
	if err := ctx.Err(); err != nil {
		return Report{}, err
	}
	if options.PolicyID <= 0 || !path.IsAbs(options.RemoteRoot) || options.LocalRoot == "" {
		return Report{}, errors.New("备份策略 ID、远端绝对目录和本地目录不能为空")
	}
	if err := os.MkdirAll(options.LocalRoot, 0750); err != nil {
		return Report{}, fmt.Errorf("创建归档目录: %w", err)
	}
	root, err := os.OpenRoot(options.LocalRoot)
	if err != nil {
		return Report{}, fmt.Errorf("打开归档目录: %w", err)
	}
	defer root.Close()
	if err := root.MkdirAll(stateDir, 0700); err != nil {
		return Report{}, fmt.Errorf("创建断点目录: %w", err)
	}

	p := &puller{options: options, root: root, index: index}
	if err := p.reconcile(ctx); err != nil {
		return p.report, err
	}
	stopCancel := context.AfterFunc(ctx, func() {
		// SFTP 的 Read 没有 Context，关闭专用连接可立即终止阻塞的远端读取。
		_ = conn.Close()
	})
	defer stopCancel()
	client, err := sftp.NewClient(conn)
	if err != nil {
		return p.report, fmt.Errorf("打开 SFTP: %w", err)
	}
	defer client.Close()
	remoteRoot := path.Clean(options.RemoteRoot)
	info, err := client.Lstat(remoteRoot)
	if err != nil {
		return p.report, fmt.Errorf("打开远端目录 %s: %w", remoteRoot, err)
	}
	if !info.IsDir() {
		return p.report, fmt.Errorf("%s 需要是目录", remoteRoot)
	}
	if err := p.scan(ctx, client, remoteRoot, ""); err != nil {
		return p.report, err
	}
	if p.report.Failed != 0 {
		return p.report, fmt.Errorf("%d 个归档操作失败: %w", p.report.Failed, errors.Join(p.issues...))
	}
	return p.report, nil
}

// scan 先校验目录项的名称，再拼接远端路径。
func (p *puller) scan(ctx context.Context, client *sftp.Client, remoteRoot, relative string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	directory := path.Join(remoteRoot, relative)
	entries, err := client.ReadDirContext(ctx, directory)
	if err != nil {
		if lastErr := ctx.Err(); lastErr != nil {
			return lastErr
		}
		p.fail(directory, err)
		return nil
	}
	// 先预留同一目录中已有的原名，转换结果不受 SFTP 返回顺序影响。
	siblings := make(map[string]struct{}, len(entries))
	for _, info := range entries {
		siblings[strings.ToUpper(info.Name())] = struct{}{}
	}
	for _, info := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !info.Mode().IsRegular() && !info.IsDir() {
			continue
		}
		name := info.Name()
		if !sourceName(name) {
			p.fail(relative, errors.New("远端目录项包含无效名称"))
			continue
		}
		child := path.Join(relative, name)
		if len(child) > 3800 {
			p.fail(child, errors.New("归档相对路径过长"))
			continue
		}
		if info.IsDir() {
			if err := p.scan(ctx, client, remoteRoot, child); err != nil {
				return err
			}
			continue
		}

		p.report.Scanned++
		known, err := p.index.Lookup(ctx, p.options.PolicyID, child)
		if err != nil {
			return fmt.Errorf("查询文件索引: %w", err)
		}
		if known {
			p.report.Skipped++
			continue
		}
		err = p.archive(ctx, client, path.Join(remoteRoot, child), child, siblings)
		if err != nil {
			if lastErr := ctx.Err(); lastErr != nil {
				return lastErr
			}
			p.fail(child, err)
			continue
		}
		p.report.New++
	}
	return nil
}

// fail 把诊断输出限制在前几个样本，失败总数仍完整计入报表。
func (p *puller) fail(name string, err error) {
	p.report.Failed++
	if len(p.issues) < 5 {
		p.issues = append(p.issues, fmt.Errorf("%s: %w", name, err))
	}
}

// windowsName 校验路径组件，避免 Windows 保留名和替代数据流。
func windowsName(name string) bool {
	if name == "" || name == "." || name == ".." || !utf8.ValidString(name) ||
		strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
		return false
	}
	units := 0
	for _, ch := range name {
		if ch < 32 || strings.ContainsRune(`<>:"/\|?*`, ch) {
			return false
		}
		units++
		if ch > 0xffff {
			units++
		}
	}
	if units > 255 || len(name) > 255 {
		return false
	}
	stem, _, _ := strings.Cut(name, ".")
	stem = strings.ToUpper(strings.TrimRight(stem, " "))
	switch stem {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return false
	}
	if strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT") {
		digit := strings.TrimPrefix(strings.TrimPrefix(stem, "COM"), "LPT")
		if strings.Contains("123456789¹²³", digit) && utf8.RuneCountInString(digit) == 1 {
			return false
		}
	}
	return true
}

// archive 下载文件的稳定版本，已完成但等待索引写入的副本由 reconcile 处理。
func (p *puller) archive(ctx context.Context, client *sftp.Client, remoteName, relative string, siblings map[string]struct{}) error {
	info, err := client.Lstat(remoteName)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() < 0 {
		return errors.New("远端路径已变更为非普通文件")
	}
	meta := progress{Path: relative, Size: info.Size(), Mtime: info.ModTime().Unix()}
	if old, err := p.readProgress(relative); err == nil {
		if old.SHA256 != "" {
			return errors.New("已下载文件等待提交，现有副本仍受保护")
		}
		if old.Size == meta.Size && old.Mtime == meta.Mtime {
			meta.Written = old.Written
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := p.chooseDestination(ctx, &meta, siblings); err != nil {
		return err
	}

	remote, err := client.Open(remoteName)
	if err != nil {
		return err
	}
	defer remote.Close()
	if opened, err := remote.Stat(); err != nil {
		return err
	} else if !meta.matches(opened) {
		return errors.New("远端文件在打开时发生变更，等待下次扫描")
	}
	if err := p.download(ctx, remote, &meta); err != nil {
		return err
	}
	latest, err := client.Lstat(remoteName)
	if err != nil {
		return err
	}
	if !meta.matches(latest) {
		p.discard(relative)
		return errors.New("远端文件在传输期间发生变更，等待下次扫描")
	}
	meta.SHA256, err = p.checksum(ctx, partName(relative), meta.Size)
	if err != nil {
		return err
	}
	if err := p.writeProgress(meta); err != nil {
		return err
	}
	return p.commit(ctx, meta)
}

// download 安全复用已落盘的断点，并根据策略选择限速读或 SFTP 并行读。
func (p *puller) download(ctx context.Context, remote *sftp.File, meta *progress) error {
	part := partName(meta.Path)
	// 临时文件目录只保存归档器创建的普通文件，防止误写本地链接。
	if info, err := p.root.Lstat(part); err == nil && !info.Mode().IsRegular() {
		return errors.New("本地断点需要是普通文件")
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	local, err := p.root.OpenFile(part, os.O_RDWR|os.O_CREATE, 0640)
	if err != nil {
		return err
	}
	defer local.Close()
	current, err := local.Stat()
	if err != nil {
		return err
	}
	if meta.Written > current.Size() {
		meta.Written = 0
	}
	if err := local.Truncate(meta.Written); err != nil {
		return err
	}
	if err := p.writeProgress(*meta); err != nil {
		return err
	}
	if _, err := local.Seek(meta.Written, io.SeekStart); err != nil {
		return err
	}
	if _, err := remote.Seek(meta.Written, io.SeekStart); err != nil {
		return err
	}
	writer := &progressWriter{ctx: ctx, file: local, remaining: meta.Size - meta.Written}
	var written int64
	if p.options.Limiter != nil {
		reader := throttledReader{ctx: ctx, remote: remote, limiter: p.options.Limiter}
		written, err = io.CopyN(writer, &reader, writer.remaining)
	} else if writer.remaining > 0 {
		written, err = remote.WriteTo(writer)
	}
	p.report.TransferredBytes += written

	// 网络断开或窗口结束时也保存已完成的部分，下一轮按记录的字节数继续读。
	if syncErr := local.Sync(); syncErr != nil {
		return syncErr
	}
	meta.Written += written
	if stateErr := p.writeProgress(*meta); stateErr != nil {
		return stateErr
	}
	if err != nil {
		if errors.Is(err, errSourceGrew) {
			p.discard(meta.Path)
		}
		return err
	}
	if writer.remaining != 0 {
		return errors.New("远端文件比扫描时短，等待下次扫描")
	}
	return nil
}

var errSourceGrew = errors.New("远端文件比扫描时大，等待下次扫描")

// progressWriter 避免远端文件增长时把多出来的内容写进归档。
type progressWriter struct {
	ctx       context.Context
	file      *os.File
	remaining int64
}

func (w *progressWriter) Write(data []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	if int64(len(data)) > w.remaining {
		return 0, errSourceGrew
	}
	bytes, err := w.file.Write(data)
	w.remaining -= int64(bytes)
	return bytes, err
}

// throttledReader 在请求 SFTP 内容之前获取额度，按主机合并带宽使用。
type throttledReader struct {
	ctx     context.Context
	remote  *sftp.File
	limiter *rate.Limiter
}

func (r *throttledReader) Read(data []byte) (int, error) {
	allowed := len(data)
	if r.limiter.Limit() != rate.Inf {
		allowed = min(allowed, r.limiter.Burst())
		if allowed < 1 {
			return 0, errors.New("主机限速器没有可用额度")
		}
		if err := r.limiter.WaitN(r.ctx, allowed); err != nil {
			return 0, err
		}
	}
	return r.remote.Read(data[:allowed])
}
