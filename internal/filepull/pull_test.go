package filepull

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/time/rate"
)

// testIndex 允许重现发完文件却因数据库暂不可用而索引写入失败的情形。
type testIndex struct {
	entries map[string]Entry
	fail    bool
}

func (i *testIndex) Lookup(_ context.Context, _ int64, relative string) (bool, error) {
	_, ok := i.entries[relative]
	return ok, nil
}

func (i *testIndex) LocalInUse(_ context.Context, _ int64, localPath string) (bool, error) {
	for _, entry := range i.entries {
		if strings.EqualFold(entry.LocalPath, localPath) {
			return true, nil
		}
	}
	return false, nil
}

func (i *testIndex) Record(_ context.Context, entry Entry) error {
	if i.fail {
		return errors.New("数据库暂不可用")
	}
	i.entries[entry.RelativePath] = entry
	return nil
}

// connectTestSFTP 在本机回环地址启动一次性 SSH/SFTP 连接。
func connectTestSFTP(t *testing.T) *ssh.Client {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	serverCfg := &ssh.ServerConfig{NoClientAuth: true}
	serverCfg.AddHostKey(signer)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		sshConn, channels, global, err := ssh.NewServerConn(conn, serverCfg)
		if err != nil {
			t.Error(err)
			return
		}
		defer sshConn.Close()
		go ssh.DiscardRequests(global)
		channel, ok := <-channels
		if !ok {
			return
		}
		stream, requests, err := channel.Accept()
		if err != nil {
			return
		}
		defer stream.Close()
		request, ok := <-requests
		if !ok {
			return
		}
		var subsystem struct{ Name string }
		if request.Type != "subsystem" || ssh.Unmarshal(request.Payload, &subsystem) != nil || subsystem.Name != "sftp" {
			_ = request.Reply(false, nil)
			return
		}
		if request.Reply(true, nil) != nil {
			return
		}
		server, err := sftp.NewServer(stream, sftp.ReadOnly())
		if err == nil {
			defer server.Close()
			_ = server.Serve()
		}
	}()

	client, err := ssh.Dial("tcp", listener.Addr().String(), &ssh.ClientConfig{
		User: "test", HostKeyCallback: ssh.FixedHostKey(signer.PublicKey()), Timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// TestPublishedFileIsReindexed 测试文件已发布后即使源端删除也能补写索引。
func TestPublishedFileIsReindexed(t *testing.T) {
	source := t.TempDir()
	options := Options{PolicyID: 1, RemoteRoot: source, LocalRoot: t.TempDir()}
	index := &testIndex{entries: make(map[string]Entry), fail: true}
	original := []byte("首次归档")
	if err := os.WriteFile(filepath.Join(source, "item.txt"), original, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("item.txt", filepath.Join(source, "link.txt")); err != nil {
		t.Fatal(err)
	}
	report, err := Run(t.Context(), connectTestSFTP(t), options, index)
	if err == nil || report.New != 0 || report.Failed != 1 || len(index.entries) != 0 {
		t.Fatalf("需要上报索引写入失败: %+v, %v", report, err)
	}
	got, err := os.ReadFile(filepath.Join(options.LocalRoot, "item.txt"))
	if err != nil || !bytes.Equal(got, original) {
		t.Fatalf("归档文件已完整发布: %q, %v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(options.LocalRoot, "link.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("符号链接应跳过: %v", err)
	}
	if err := os.Remove(filepath.Join(source, "item.txt")); err != nil {
		t.Fatal(err)
	}
	index.fail = false
	report, err = Run(t.Context(), connectTestSFTP(t), options, index)
	if err != nil || report.New != 1 || index.entries["item.txt"].Size != int64(len(original)) {
		t.Fatalf("应补写索引: %+v, %v", report, err)
	}
	if err := os.WriteFile(filepath.Join(source, "item.txt"), []byte("第二份文件"), 0600); err != nil {
		t.Fatal(err)
	}
	report, err = Run(t.Context(), connectTestSFTP(t), options, index)
	if err != nil || report.Skipped != 1 || report.TransferredBytes != 0 {
		t.Fatalf("应跳过已归档路径: %+v, %v", report, err)
	}
	got, err = os.ReadFile(filepath.Join(options.LocalRoot, "item.txt"))
	if err != nil || !bytes.Equal(got, original) {
		t.Fatalf("首次归档内容应保持完整: %q, %v", got, err)
	}
	// 本地手工清理后，保留索引来避免自动补回旧文件。
	if err := os.Remove(filepath.Join(options.LocalRoot, "item.txt")); err != nil {
		t.Fatal(err)
	}
	report, err = Run(t.Context(), connectTestSFTP(t), options, index)
	if err != nil || report.Skipped != 1 || report.TransferredBytes != 0 {
		t.Fatalf("手工清理的路径应继续跳过: %+v, %v", report, err)
	}
}

// TestIncompleteTransferResumes 测试夜间窗口结束后的断点续传。
func TestIncompleteTransferResumes(t *testing.T) {
	source := t.TempDir()
	local := t.TempDir()
	payload := bytes.Repeat([]byte("0123456789"), 10000)
	if err := os.WriteFile(filepath.Join(source, "large.bin"), payload, 0600); err != nil {
		t.Fatal(err)
	}

	index := &testIndex{entries: make(map[string]Entry)}
	options := Options{PolicyID: 1, RemoteRoot: source, LocalRoot: local, Limiter: rate.NewLimiter(64, 1024)}
	client := connectTestSFTP(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	report, err := Run(ctx, client, options, index)
	if err == nil || report.TransferredBytes != 1024 || len(index.entries) != 0 {
		t.Fatalf("只应保留部分内容: %+v, %v", report, err)
	}
	options.Limiter = nil
	report, err = Run(t.Context(), connectTestSFTP(t), options, index)
	if err != nil || report.New != 1 || report.TransferredBytes != int64(len(payload))-1024 {
		t.Fatalf("应从首轮进度继续读: %+v, %v", report, err)
	}
	got, err := os.ReadFile(filepath.Join(local, "large.bin"))
	if err != nil || !bytes.Equal(got, payload) || len(index.entries["large.bin"].SHA256) != 64 {
		t.Fatalf("归档内容与源文件应一致: %d 字节, %v", len(got), err)
	}
}

// TestExistingDestinationIsPreserved 测试目标路径已占用时拒绝覆盖或登记。
func TestExistingDestinationIsPreserved(t *testing.T) {
	source := t.TempDir()
	local := t.TempDir()
	for _, pair := range []struct{ directory, content string }{{source, "new"}, {local, "old"}} {
		if err := os.WriteFile(filepath.Join(pair.directory, "file"), []byte(pair.content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	index := &testIndex{entries: make(map[string]Entry)}
	options := Options{PolicyID: 1, RemoteRoot: source, LocalRoot: local}
	for attempt := range 2 {
		report, err := Run(t.Context(), connectTestSFTP(t), options, index)
		if err == nil || report.New != 0 || len(index.entries) != 0 {
			t.Fatal(fmt.Errorf("执行 %d 应拒绝提交已有文件: %+v, %v", attempt+1, report, err))
		}
	}
	got, err := os.ReadFile(filepath.Join(local, "file"))
	if err != nil || string(got) != "old" {
		t.Fatalf("原有目标应保持不变: %q, %v", got, err)
	}
}
