package filepull

import (
	"errors"
	"path"
	"strings"
)

func RemotePath(platform, input string) (string, error) {
	if strings.ContainsAny(input, "\x00\r\n") {
		return "", errors.New("远程目录包含无效字符")
	}
	if platform == "linux" {
		if !path.IsAbs(input) || path.Clean(input) == "/" {
			return "", errors.New("请填写 Linux 绝对目录，例如 /srv/uploads")
		}
		return path.Clean(input), nil
	}
	// Windows OpenSSH 在 SFTP 协议中用 /D:/目录 表示带盘符的绝对路径。
	drivePath := strings.TrimPrefix(strings.ReplaceAll(input, `\`, "/"), "/")
	if platform != "windows" || len(drivePath) < 4 || drivePath[1:3] != ":/" ||
		!strings.ContainsAny(drivePath[:1], "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz") {
		return "", errors.New(`请填写带盘符的 Windows 目录，例如 D:\uploads`)
	}
	for _, component := range strings.Split(drivePath[3:], "/") {
		if component != "" && !windowsName(component) {
			return "", errors.New("Windows 目录中含有无效名称或路径跳转")
		}
	}
	directory := path.Clean("/" + drivePath[3:])
	if directory == "/" {
		return "", errors.New("请选择盘符下的具体目录")
	}
	return "/" + strings.ToUpper(drivePath[:1]) + ":" + directory, nil
}
