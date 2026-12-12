package filepull

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

func TestTimestampArchives(t *testing.T) {
	options := Options{PolicyID: 1, RemoteRoot: t.TempDir(), LocalRoot: t.TempDir()}
	index := &testIndex{entries: make(map[string]Entry)}
	names := []string{
		"storage/outExcel/2024-12-23 20:32:34后反规则.xlsx",
		"storage/outExcel/2024-07-29 13:29:37后反规则.xlsx",
		"storage/outExcel/2025-06-05 14:02:46后反规则.xlsx",
		"storage/outExcel/2024-12-22 15:16:46后反规则.xlsx",
		"storage/outExcel/comprehensives/2026-07-26 13:14:30导出综合查询.xlsx",
		"业务:报表/导出?明细.xlsx",
		"业务-报表/导出_明细.xlsx",
		"重名/20:32:34后反规则.xlsx",
		"重名/20-32-34后反规则.xlsx",
		"CON.txt", "结尾空格. ", `反\斜杠.xlsx`, ".backup-state/测试.txt",
	}
	for _, name := range names {
		source := filepath.Join(options.RemoteRoot, name)
		if err := os.MkdirAll(filepath.Dir(source), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(source, []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	report, err := Run(t.Context(), connectTestSFTP(t), options, index)
	if err != nil || report.New != int64(len(names)) || report.Failed != 0 {
		t.Fatalf("首轮归档: %+v %v", report, err)
	}
	for _, name := range names[:5] {
		if got := index.entries[name].LocalPath; got != strings.ReplaceAll(name, ":", "-") {
			t.Fatalf("%q 的落盘名为 %q", name, got)
		}
	}
	const literal = "重名/20-32-34后反规则.xlsx"
	if index.entries[literal].LocalPath != literal || !strings.Contains(index.entries["重名/20:32:34后反规则.xlsx"].LocalPath, "~") {
		t.Fatal("同批文件应优先保留已经兼容的原名")
	}
	for _, name := range names {
		local := index.entries[name].LocalPath
		for _, part := range strings.Split(local, "/") {
			if !windowsName(part) || part == stateDir {
				t.Fatalf("本地路径无效: %q", local)
			}
		}
		payload, err := os.ReadFile(filepath.Join(options.LocalRoot, local))
		if err != nil || string(payload) != name {
			t.Fatalf("归档错位: %s -> %s: %v", name, local, err)
		}
	}
	report, err = Run(t.Context(), connectTestSFTP(t), options, index)
	if err != nil || report.Skipped != int64(len(names)) || report.TransferredBytes != 0 {
		t.Fatalf("重复扫描: %+v %v", report, err)
	}
}

func TestConvertedNameCollisionAndRecovery(t *testing.T) {
	options := Options{PolicyID: 2, RemoteRoot: t.TempDir(), LocalRoot: t.TempDir()}
	index := &testIndex{entries: make(map[string]Entry)}
	const original = "20:32:34后反规则.xlsx"
	const literal = "20-32-34后反规则.xlsx"
	for _, name := range []string{literal, original} {
		if err := os.WriteFile(filepath.Join(options.RemoteRoot, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
		index.fail = name == original
		report, err := Run(t.Context(), connectTestSFTP(t), options, index)
		if name == literal && (err != nil || report.New != 1) {
			t.Fatalf("普通文件归档失败: %+v %v", report, err)
		}
		if name == original && (err == nil || report.Failed != 1) {
			t.Fatalf("未重现发布后登记失败: %+v %v", report, err)
		}
	}
	if err := os.Remove(filepath.Join(options.RemoteRoot, original)); err != nil {
		t.Fatal(err)
	}
	index.fail = false
	report, err := Run(t.Context(), connectTestSFTP(t), options, index)
	if err != nil || report.New != 1 || report.TransferredBytes != 0 {
		t.Fatalf("补登记失败: %+v %v", report, err)
	}
	mapped := index.entries[original].LocalPath
	if mapped == literal || !strings.HasSuffix(mapped, ".xlsx") || !strings.Contains(mapped, "~") {
		t.Fatalf("冲突路径未正确区分: %q", mapped)
	}
	for _, name := range []string{literal, original} {
		payload, err := os.ReadFile(filepath.Join(options.LocalRoot, index.entries[name].LocalPath))
		if err != nil || string(payload) != name {
			t.Fatalf("同名内容不匹配: %q %v", payload, err)
		}
	}
}

func TestConvertedNameResume(t *testing.T) {
	const original = "13:14:30导出综合查询.xlsx"
	payload := bytes.Repeat([]byte("data"), 10000)
	options := Options{PolicyID: 4, RemoteRoot: t.TempDir(), LocalRoot: t.TempDir(), Limiter: rate.NewLimiter(64, 1024)}
	index := &testIndex{entries: make(map[string]Entry)}
	if err := os.WriteFile(filepath.Join(options.RemoteRoot, original), payload, 0600); err != nil {
		t.Fatal(err)
	}
	client := connectTestSFTP(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	first, err := Run(ctx, client, options, index)
	if err == nil || first.TransferredBytes != 1024 {
		t.Fatalf("断点创建失败: %+v %v", first, err)
	}
	options.Limiter = nil
	second, err := Run(t.Context(), connectTestSFTP(t), options, index)
	if err != nil || first.TransferredBytes+second.TransferredBytes != int64(len(payload)) {
		t.Fatalf("续传失败: %+v %v", second, err)
	}
	got, err := os.ReadFile(filepath.Join(options.LocalRoot, "13-14-30导出综合查询.xlsx"))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("续传后文件不一致: %v", err)
	}
}

func TestArchiveNameBoundary(t *testing.T) {
	for _, name := range []string{".", "..", "a/b", "a\x00b", "\xff", ""} {
		if sourceName(name) {
			t.Fatalf("接受了无效源名称 %q", name)
		}
	}
	for _, name := range []string{`<>:"\|?*`, "LPT1.xls", "dir.", "...", "a\nb", strings.Repeat("文", 100) + ".xlsx"} {
		local := archivePath(name, false)
		if !windowsName(local) || local != archivePath(name, false) {
			t.Fatalf("无效转换: %q -> %q", name, local)
		}
		if strings.HasSuffix(name, ".xlsx") && !strings.HasSuffix(local, ".xlsx") {
			t.Fatalf("截短后扩展名丢失: %q", local)
		}
	}
}
