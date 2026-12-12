package filepull

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"strings"
	"unicode/utf8"
)

func sourceName(name string) bool {
	return name != "" && name != "." && name != ".." && utf8.ValidString(name) && !strings.ContainsAny(name, "/\x00")
}

func archivePath(relative string, alternate bool) string {
	segments := strings.Split(relative, "/")
	for index, name := range segments {
		last := index == len(segments)-1
		reserved := index == 0 && strings.EqualFold(name, stateDir)
		if !reserved && windowsName(name) && !(last && alternate) {
			continue
		}
		clean := strings.Map(func(ch rune) rune {
			switch {
			case ch == ':':
				return '-'
			case ch < 32 || strings.ContainsRune(`<>"/\|?*`, ch):
				return '_'
			default:
				return ch
			}
		}, name)
		clean = strings.TrimRight(clean, " .")
		if reserved || clean == "" || !windowsName(clean) {
			clean = "_" + clean
		}
		// 目录在递归扫描间保持稳定，文件只在碰撞或截短时附加后缀。
		if !last || alternate || len(clean) > 255 {
			identity := name
			if last {
				identity = relative
			}
			digest := sha256.Sum256([]byte(identity))
			suffix := "~" + hex.EncodeToString(digest[:8])
			ext := path.Ext(clean)
			if len(ext) > 64 || ext == clean {
				ext = ""
			}
			stem := strings.TrimSuffix(clean, ext)
			for len(stem)+len(suffix)+len(ext) > 255 {
				_, width := utf8.DecodeLastRuneInString(stem)
				stem = stem[:len(stem)-width]
			}
			clean = stem + suffix + ext
		}
		segments[index] = clean
	}
	return strings.Join(segments, "/")
}
