package filepull

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"syscall"
	"time"
)

const stateDir = ".backup-state"

// progress 记录远端文件指纹、可继续下载的字节和已确认文件的摘要。
type progress struct {
	Path      string `json:"path"`
	Alternate bool   `json:"alternate,omitempty"`
	Size      int64  `json:"size"`
	Mtime     int64  `json:"mtime"`
	Written   int64  `json:"written"`
	SHA256    string `json:"sha256,omitempty"`
}

func (m progress) matches(info fs.FileInfo) bool {
	return info.Mode().IsRegular() && m.Size == info.Size() && m.Mtime == info.ModTime().Unix()
}

// stateName 用完整路径派生断点文件名，避免相同文件名及大小写冲突。
func stateName(relative string) string {
	checksum := sha256.Sum256([]byte(relative))
	return path.Join(stateDir, hex.EncodeToString(checksum[:])+".json")
}

func partName(relative string) string {
	return strings.TrimSuffix(stateName(relative), ".json") + ".part"
}

func (p *puller) discard(relative string) {
	_ = p.root.Remove(partName(relative))
	_ = p.root.Remove(stateName(relative))
}

func (p *puller) readProgress(relative string) (progress, error) {
	return p.loadProgress(stateName(relative))
}

// loadProgress 同时校验路径和状态，便于重启后独立补登记。
func (p *puller) loadProgress(name string) (progress, error) {
	var record progress
	file, err := p.root.Open(name)
	if err != nil {
		return record, err
	}
	defer file.Close()
	if err := json.NewDecoder(io.LimitReader(file, 32768)).Decode(&record); err != nil {
		return record, fmt.Errorf("读取归档断点: %w", err)
	}
	if err := validateProgress(record, name); err != nil {
		return record, err
	}
	return record, nil
}

func validateProgress(record progress, name string) error {
	if !fs.ValidPath(record.Path) || record.Path == "." || strings.ContainsRune(record.Path, 0) || len(record.Path) > 3800 {
		return errors.New("断点相对路径无效")
	}
	for index, segment := range strings.Split(record.destination(), "/") {
		if !windowsName(segment) || (index == 0 && strings.EqualFold(segment, stateDir)) {
			return errors.New("断点相对路径无效")
		}
	}
	if name != stateName(record.Path) || record.Size < 0 || record.Written < 0 || record.Written > record.Size {
		return errors.New("断点文件和记录不匹配")
	}
	if record.SHA256 != "" {
		digest, err := hex.DecodeString(record.SHA256)
		if err != nil || len(digest) != sha256.Size || record.Written != record.Size {
			return errors.New("断点文件的完成校验状态无效")
		}
	}
	return nil
}

func (record progress) destination() string {
	return archivePath(record.Path, record.Alternate)
}

func (p *puller) chooseDestination(ctx context.Context, record *progress, siblings map[string]struct{}) error {
	local := record.destination()
	base := path.Base(local)
	_, sibling := siblings[strings.ToUpper(base)]
	claimed := base != path.Base(record.Path) && sibling
	if !claimed {
		var err error
		claimed, err = p.index.LocalInUse(ctx, p.options.PolicyID, local)
		if err != nil {
			return fmt.Errorf("查询归档目标: %w", err)
		}
	}
	if !claimed && local != record.Path {
		_, err := p.root.Lstat(local)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		claimed = err == nil
	}
	if claimed {
		record.Alternate = true
		local = record.destination()
		taken, err := p.index.LocalInUse(ctx, p.options.PolicyID, local)
		if err != nil {
			return err
		}
		if taken {
			return errors.New("归档目标和备用名称均已被占用")
		}
	}
	if len(local) > 3800 {
		return errors.New("转换后的归档相对路径过长")
	}
	return nil
}

// writeProgress 用原子替换写入断点，保留上一条完整记录直到新记录落盘。
func (p *puller) writeProgress(record progress) error {
	name := stateName(record.Path)
	temporary := name + ".tmp"
	if err := p.root.Remove(temporary); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	file, err := p.root.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer p.root.Remove(temporary)
	encodeErr := json.NewEncoder(file).Encode(record)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(encodeErr, syncErr, closeErr); err != nil {
		return err
	}
	if err := p.root.Rename(temporary, name); err != nil {
		return err
	}
	return p.syncDirectory(stateDir)
}

// checksum 可被夜间任务截止时间打断。
func (p *puller) checksum(ctx context.Context, name string, size int64) (string, error) {
	file, err := p.root.Open(name)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() != size {
		return "", errors.New("本地归档文件大小或类型不匹配")
	}
	digest := sha256.New()
	buffer := make([]byte, 128*1024)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		bytes, readErr := file.Read(buffer)
		if bytes > 0 {
			_, _ = digest.Write(buffer[:bytes])
		}
		if errors.Is(readErr, io.EOF) {
			return hex.EncodeToString(digest.Sum(nil)), nil
		}
		if readErr != nil {
			return "", readErr
		}
	}
}

// commit 先发布文件，再写索引。两者之间的崩溃由持久化断点补偿。
func (p *puller) commit(ctx context.Context, record progress) error {
	final := record.destination()
	if err := p.root.MkdirAll(path.Dir(final), 0750); err != nil {
		return err
	}
	if err := publish(p.root, partName(record.Path), final); err != nil {
		return fmt.Errorf("发布归档文件: %w", err)
	}
	return p.record(ctx, record)
}

func (p *puller) record(ctx context.Context, record progress) error {
	final := record.destination()
	if err := p.syncDirectory(path.Dir(final)); err != nil {
		return err
	}
	if err := p.index.Record(ctx, Entry{
		PolicyID:     p.options.PolicyID,
		RelativePath: record.Path,
		LocalPath:    final,
		Size:         record.Size,
		ModifiedAt:   time.Unix(record.Mtime, 0).UTC(),
		SHA256:       record.SHA256,
	}); err != nil {
		return fmt.Errorf("登记已发布文件: %w", err)
	}
	p.discard(record.Path)
	return nil
}

// reconcile 在远端扫描前修复发布和写索引之间的中断，即使原文件已被删除也能补登记。
func (p *puller) reconcile(ctx context.Context) error {
	dir, err := p.root.Open(stateDir)
	if err != nil {
		return err
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		record, err := p.loadProgress(path.Join(stateDir, name))
		if err != nil {
			p.fail(name, err)
			continue
		}
		if record.SHA256 == "" {
			continue
		}
		known, err := p.index.Lookup(ctx, p.options.PolicyID, record.Path)
		if err != nil {
			return fmt.Errorf("查询待登记文件: %w", err)
		}
		if known {
			p.discard(record.Path)
			continue
		}
		if err := p.recoverCompleted(ctx, record); err != nil {
			p.fail(record.Path, err)
			continue
		}
		p.report.New++
	}
	return nil
}

// recoverCompleted 校验已完成文件，重复发布时确认目标确实来自自己的临时文件。
func (p *puller) recoverCompleted(ctx context.Context, record progress) error {
	part := partName(record.Path)
	final := record.destination()
	finalInfo, finalErr := p.root.Lstat(final)
	partInfo, partErr := p.root.Lstat(part)
	if finalErr != nil && !errors.Is(finalErr, fs.ErrNotExist) {
		return finalErr
	}
	if partErr != nil && !errors.Is(partErr, fs.ErrNotExist) {
		return partErr
	}
	if finalErr == nil && partErr == nil && !os.SameFile(finalInfo, partInfo) {
		return errors.New("归档名称已存在且属于另一个文件")
	}
	file := final
	if finalErr != nil {
		file = part
	}
	info, err := p.root.Lstat(file)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("归档文件需要是普通文件")
	}
	digest, err := p.checksum(ctx, file, record.Size)
	if err != nil {
		return err
	}
	if digest != record.SHA256 {
		return errors.New("归档文件摘要校验不通过")
	}
	if finalErr == nil {
		return p.record(ctx, record)
	}
	return p.commit(ctx, record)
}

// syncDirectory 落盘目录项，允许 Windows 挂载不支持目录 fsync。
func (p *puller) syncDirectory(name string) error {
	dir, err := p.root.Open(name)
	if err != nil {
		return err
	}
	defer dir.Close()
	err = dir.Sync()
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) {
		return nil
	}
	return err
}
