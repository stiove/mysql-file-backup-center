package filepull

import (
	"errors"
	"os"
	"path"

	"golang.org/x/sys/unix"
)

// publish 使用不覆盖目标的原子重命名，内网原始副本始终优先保留。
func publish(root *os.Root, source, destination string) error {
	from, err := root.Open(path.Dir(source))
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := root.Open(path.Dir(destination))
	if err != nil {
		return err
	}
	defer to.Close()
	err = unix.Renameat2(int(from.Fd()), path.Base(source), int(to.Fd()), path.Base(destination), unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP) {
		return publishLink(root, source, destination)
	}
	return err
}
