package filepull

import "testing"

func TestRemotePath(t *testing.T) {
	for _, input := range []string{`D:\业务附件\2026\`, "d:/业务附件/2026", "/D:/业务附件//2026"} {
		got, err := RemotePath("windows", input)
		if err != nil || got != "/D:/业务附件/2026" {
			t.Errorf("RemotePath(%q) = %q, %v", input, got, err)
		}
	}
	for _, input := range []string{`D:\`, `D:files`, `/D:/../data`, `\\host\share`, `C:\AUX`, `C:\logs:stream`, `/srv/files`} {
		if _, err := RemotePath("windows", input); err == nil {
			t.Errorf("accepted invalid Windows path %q", input)
		}
	}
	if got, err := RemotePath("linux", "/srv//附件/"); err != nil || got != "/srv/附件" {
		t.Fatalf("Linux path = %q, %v", got, err)
	}
}
