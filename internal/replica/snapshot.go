package replica

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

// snapshotCoordinate 兼容 mysqldump 输出的新旧位点语法。
var snapshotCoordinate = regexp.MustCompile(`^-- (?:CHANGE REPLICATION SOURCE TO|CHANGE MASTER TO) (?:SOURCE|MASTER)_LOG_FILE='([^']+)', (?:SOURCE|MASTER)_LOG_POS=([0-9]+);`)

// mysqlClientError 从命令行诊断提取错误编号，避免向后台传出 SQL 或密码。
var mysqlClientError = regexp.MustCompile(`(?:ERROR |Got error: |\()([0-9]{4,5})(?:[): ]|$)`)

// streamSnapshot 将 mysqldump 流直接传给备用实例，磁盘无需额外保留整个 SQL 文件。
func streamSnapshot(ctx context.Context, cfg Config, targetAddr, targetPassword, sourceVersion string) (string, uint64, error) {
	sourceCredentials, err := clientCredentials(cfg.SourceAddr, cfg.SourceUser, cfg.SourcePassword)
	if err != nil {
		return "", 0, err
	}
	defer os.Remove(sourceCredentials)
	targetCredentials, err := clientCredentials(targetAddr, "root", targetPassword)
	if err != nil {
		return "", 0, err
	}
	defer os.Remove(targetCredentials)

	processCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	dumpBinary := "mysqldump"
	dumpArgs := []string{
		"--defaults-file=" + sourceCredentials, "--single-transaction",
		"--quick", "--set-gtid-purged=OFF", "--no-tablespaces",
		"--column-statistics=0", "--skip-lock-tables", "--hex-blob", "--routines", "--events",
	}
	// 8.0 的源库需要仍使用 SHOW MASTER STATUS 的导出程序。
	if strings.HasPrefix(sourceVersion, "8.0.") {
		dumpBinary = os.Getenv("MYSQLDUMP_80")
		if dumpBinary == "" {
			dumpBinary = "/opt/mysql80/bin/mysqldump"
		}
		dumpArgs = append(dumpArgs, "--master-data=2")
	} else {
		dumpArgs = append(dumpArgs, "--source-data=2", "--init-command=SET SESSION lock_wait_timeout=30")
	}
	dumpArgs = append(dumpArgs, "--databases", "--")
	dumpArgs = append(dumpArgs, cfg.Databases...)
	dump := exec.CommandContext(processCtx, dumpBinary, dumpArgs...)
	dump.WaitDelay = 5 * time.Second
	dumpErrors := &limitedDiagnostics{}
	dump.Stderr = dumpErrors
	out, err := dump.StdoutPipe()
	if err != nil {
		return "", 0, err
	}
	if err := dump.Start(); err != nil {
		return "", 0, fmt.Errorf("启动 mysqldump: %w", err)
	}
	dumpStream := bufio.NewReaderSize(out, 32*1024)
	var header bytes.Buffer
	file, pos, err := readCoordinate(dumpStream, &header)
	if err != nil {
		// 取消仍在工作的导出，等待退出后再读取子进程诊断。
		cancel()
		if exitErr := dump.Wait(); exitErr != nil && (ctx.Err() != nil || dumpErrors.code() != "" || header.Len() == 0) {
			return "", 0, commandError(ctx, "导出源库快照", exitErr, dumpErrors)
		}
		return "", 0, err
	}
	// 显式管道使导入异常退出时能立即关闭导出进程与剩余数据流。
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		cancel()
		dump.Wait()
		return "", 0, err
	}
	defer readEnd.Close()
	defer writeEnd.Close()
	restore := exec.CommandContext(processCtx, "mysql", "--defaults-file="+targetCredentials,
		"--binary-mode", "--local-infile=0", "--init-command=SET SESSION sql_log_bin=0")
	restore.WaitDelay = 5 * time.Second
	restore.Stdin = readEnd
	restoreErrors := &limitedDiagnostics{}
	restore.Stderr = restoreErrors
	if err := restore.Start(); err != nil {
		cancel()
		dump.Wait()
		return "", 0, fmt.Errorf("启动 mysql 导入: %w", err)
	}
	readEnd.Close()
	copyDone := make(chan error, 1)
	go func() {
		_, err := io.Copy(writeEnd, io.MultiReader(&header, dumpStream))
		copyDone <- errors.Join(err, writeEnd.Close())
	}()
	restoreErr := restore.Wait()
	if restoreErr != nil {
		cancel()
		out.Close()
		writeEnd.Close()
	}
	copyErr := <-copyDone
	dumpErr := dump.Wait()
	if restoreErr != nil {
		return "", 0, commandError(ctx, "导入备用实例快照", restoreErr, restoreErrors)
	}
	if dumpErr != nil {
		return "", 0, commandError(ctx, "导出源库快照", dumpErr, dumpErrors)
	}
	if copyErr != nil {
		return "", 0, fmt.Errorf("传输快照: %w", copyErr)
	}
	return file, pos, nil
}

// readCoordinate 仅缓冲 dump 文件头，不读取包含业务数据的长行。
func readCoordinate(stream *bufio.Reader, header *bytes.Buffer) (string, uint64, error) {
	for header.Len() < 128*1024 {
		line, err := stream.ReadSlice('\n')
		if err != nil {
			return "", 0, errors.New("快照输出中没有复制位点")
		}
		header.Write(line)
		match := snapshotCoordinate.FindSubmatch(line)
		if len(match) != 3 {
			continue
		}
		pos, err := strconv.ParseUint(string(match[2]), 10, 64)
		if err != nil || pos < 4 {
			break
		}
		return string(match[1]), pos, nil
	}
	return "", 0, errors.New("无法解析快照对应的 binlog 位点")
}

// clientCredentials 使用权限为 0600 的临时选项文件，避免把密码放进命令行。
func clientCredentials(addr, user, password string) (string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", err
	}
	if strings.ContainsRune(user, 0) || strings.ContainsRune(password, 0) {
		return "", errors.New("MySQL 凭据不能包含空字节")
	}
	dir := ""
	if info, err := os.Stat("/dev/shm"); err == nil && info.IsDir() {
		dir = "/dev/shm"
	}
	file, err := os.CreateTemp(dir, "backup-mysql-*.cnf")
	if err != nil {
		return "", err
	}
	name := file.Name()
	_, writeErr := fmt.Fprintf(file, "[client]\nprotocol=tcp\nssl-mode=PREFERRED\nmax-allowed-packet=1G\nhost=%s\nport=%s\nuser=%s\npassword=%s\n[mysql]\nconnect-timeout=8\n",
		quoteClientValue(host), quoteClientValue(port), quoteClientValue(user), quoteClientValue(password))
	if err := errors.Join(writeErr, file.Close()); err != nil {
		os.Remove(name)
		return "", err
	}
	return name, nil
}

// quoteClientValue 保留密码中的空格、引号和反斜线。
func quoteClientValue(value string) string {
	replacer := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\n", "\\n", "\r", "\\r", "\t", "\\t", "\b", "\\b")
	return "\"" + replacer.Replace(value) + "\""
}

// limitedDiagnostics 只保存命令行开头有限的诊断文本供错误号解析。
type limitedDiagnostics struct {
	message []byte
}

// Write 捕获出错条目并限制内存占用。
func (d *limitedDiagnostics) Write(data []byte) (int, error) {
	if remain := 4096 - len(d.message); remain > 0 {
		d.message = append(d.message, data[:min(remain, len(data))]...)
	}
	return len(data), nil
}

// code 提取安全显示的 MySQL 错误号。
func (d *limitedDiagnostics) code() string {
	match := mysqlClientError.FindSubmatch(d.message)
	if len(match) != 2 {
		return ""
	}
	return string(match[1])
}

// commandError 生成不携带 SQL 内容的任务失败说明。
func commandError(ctx context.Context, operation string, err error, diagnostics *limitedDiagnostics) error {
	if ctx.Err() != nil {
		return fmt.Errorf("%s: %w", operation, ctx.Err())
	}
	if code := diagnostics.code(); code != "" {
		return fmt.Errorf("%s失败（MySQL %s）", operation, code)
	}
	return fmt.Errorf("%s失败: %w", operation, err)
}

// statementError 隐藏可能含凭据的语句错误信息。
func statementError(operation string, err error) error {
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		return fmt.Errorf("%s失败（MySQL %d）", operation, mysqlErr.Number)
	}
	return fmt.Errorf("%s失败: %w", operation, err)
}
