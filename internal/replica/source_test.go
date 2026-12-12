package replica

import "testing"

func TestReplicationAddress(t *testing.T) {
	manager := Manager{TunnelHost: "backup"}
	for _, test := range []struct {
		config Config
		host   string
		port   int
	}{
		{Config{SourceAddr: "127.0.0.1:13302"}, "backup", 13302},
		{Config{SourceAddr: "host.docker.internal:3306", Direct: true}, "host.docker.internal", 3306},
		{Config{SourceAddr: "[2001:db8::2]:3307", Direct: true}, "2001:db8::2", 3307},
	} {
		host, port, err := manager.localSourceAddr(test.config)
		if err != nil || host != test.host || port != test.port {
			t.Errorf("source %q: got %s:%d, %v", test.config.SourceAddr, host, port, err)
		}
	}
}
