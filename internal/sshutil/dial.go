package sshutil

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"golang.org/x/crypto/ssh"

	"IntegTERM/internal/model"
)

const (
	dialTimeout = 10 * time.Second
	// SetupTimeout 限制握手後建立 SFTP 或互動 shell 的時間。
	SetupTimeout = 20 * time.Second
)

// DialSite 依站台設定驗證主機金鑰並登入；終端與檔案傳輸共用相同規則。
func DialSite(site model.Site) (*Client, error) {
	authMethods := make([]ssh.AuthMethod, 0, 2)
	if site.Password != "" {
		authMethods = append(authMethods, ssh.Password(site.Password))
	}
	if site.PPKPath != "" {
		signer, err := SignerFromPPK(site.PPKPath, site.PPKPassphrase)
		if err != nil {
			return nil, fmt.Errorf("load ppk: %w", err)
		}
		authMethods = append(authMethods, ssh.PublicKeys(signer))
	}
	if len(authMethods) == 0 {
		return nil, errors.New("missing ssh auth method")
	}

	knownHosts, err := loadKnownHosts()
	if err != nil {
		return nil, err
	}
	address := net.JoinHostPort(site.Host, strconv.Itoa(site.Port))
	client, err := Dial("tcp", address, &ssh.ClientConfig{
		User:              site.Username,
		Auth:              authMethods,
		HostKeyCallback:   requireTrustedHost(knownHosts),
		HostKeyAlgorithms: preferKnownHostKeys(knownHosts, address),
		Timeout:           dialTimeout,
	})
	if err != nil {
		// 前端依固定前綴辨識指紋提示，不能保留握手錯誤的外層文字。
		var trustErr *HostTrustRequiredError
		if errors.As(err, &trustErr) {
			return nil, trustErr
		}
		return nil, err
	}
	return client, nil
}

// Dial 將既有連線逾時套用到 SSH 握手；成功後清除 deadline，避免正常長連線被中斷，
// 並改以心跳偵測已失去回應的連線。
func Dial(network, address string, config *ssh.ClientConfig) (*Client, error) {
	return dial(network, address, config, defaultKeepAlive)
}

func dial(network, address string, config *ssh.ClientConfig, alive keepAlive) (*Client, error) {
	raw, err := net.DialTimeout(network, address, config.Timeout)
	if err != nil {
		return nil, err
	}
	conn := &activityConn{Conn: raw}
	if config.Timeout > 0 {
		if err = conn.SetDeadline(time.Now().Add(config.Timeout)); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	sshConn, channels, requests, err := ssh.NewClientConn(conn, address, config)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err = conn.SetDeadline(time.Time{}); err != nil {
		_ = sshConn.Close()
		return nil, err
	}
	return newClient(ssh.NewClient(sshConn, channels, requests), conn, alive), nil
}
