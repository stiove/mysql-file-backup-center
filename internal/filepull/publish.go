package filepull

import "os"

// publishLink 在文件系统支持时用硬链接实现原子发布和不覆盖语义。
func publishLink(root *os.Root, source, destination string) error {
	if err := root.Link(source, destination); err != nil {
		return err
	}
	return root.Remove(source)
}
