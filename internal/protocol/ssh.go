package protocol

import (
	"context"
	"crypto/subtle"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"

	"golang.org/x/crypto/ssh"
)

type Credentials struct {
	Host        string
	Port        int
	User        string
	Fingerprint string
	Key         string
	Password    string
}

// Connect 用固定指纹验证公网主机，并给拨号和握手设置超时。
func (c Credentials) Connect(ctx context.Context) (*ssh.Client, error) {
	auth := make([]ssh.AuthMethod, 0, 2)
	if c.Key != "" {
		signer, err := ssh.ParsePrivateKey([]byte(c.Key))
		if err != nil {
			if _, encrypted := err.(*ssh.PassphraseMissingError); encrypted && c.Password != "" {
				signer, err = ssh.ParsePrivateKeyWithPassphrase([]byte(c.Key), []byte(c.Password))
			}
			if err != nil {
				return nil, fmt.Errorf("SSH 私钥不能读取：%w", err)
			}
		}
		auth = append(auth, ssh.PublicKeys(signer))
	} else if c.Password != "" {
		auth = append(auth, ssh.Password(c.Password))
	}
	config := &ssh.ClientConfig{
		User: c.User,
		Auth: auth,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			actual := ssh.FingerprintSHA256(key)
			if subtle.ConstantTimeCompare([]byte(actual), []byte(c.Fingerprint)) != 1 {
				return fmt.Errorf("SSH 主机指纹不符，实际为 %s", actual)
			}
			return nil
		},
	}
	address := net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
	dialer := &net.Dialer{Timeout: 12 * time.Second}
	connection, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	_ = connection.SetDeadline(time.Now().Add(15 * time.Second))
	stop := context.AfterFunc(ctx, func() { _ = connection.Close() })
	defer stop()
	clientConn, channels, requests, err := ssh.NewClientConn(connection, address, config)
	if err != nil {
		_ = connection.Close()
		return nil, err
	}
	_ = connection.SetDeadline(time.Time{})
	return ssh.NewClient(clientConn, channels, requests), nil
}

// Tunnel 将一个内网连接转发给这台公网服务器上的 MySQL。
func Tunnel(ctx context.Context, incoming net.Conn, credentials Credentials, remote string) {
	defer incoming.Close()
	client, err := credentials.Connect(ctx)
	if err != nil {
		return
	}
	defer client.Close()
	stop := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stop()

	dialContext, cancel := context.WithTimeout(ctx, 12*time.Second)
	target, err := client.DialContext(dialContext, "tcp", remote)
	cancel()
	if err != nil {
		return
	}
	defer target.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(target, incoming)
		// MySQL 连接关闭时同时结束两个方向的数据转发。
		_ = target.Close()
	}()
	_, _ = io.Copy(incoming, target)
	_ = incoming.Close()
	<-done
}
