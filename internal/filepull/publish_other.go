//go:build !linux

package filepull

import "os"

// publish 在非 Linux 开发环境使用原子硬链接发布。
func publish(root *os.Root, source, destination string) error {
	return publishLink(root, source, destination)
}
