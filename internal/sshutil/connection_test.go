package sshutil

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"IntegTERM/internal/model"
	"IntegTERM/internal/sshtest"
)

func dialTestServer(t *testing.T, server *sshtest.Server, link *sshtest.Link, alive keepAlive) *Client {
	t.Helper()
	client, err := dial("tcp", link.Addr(), &ssh.ClientConfig{
		User:            sshtest.User,
		Auth:            []ssh.AuthMethod{ssh.Password(sshtest.Password)},
		HostKeyCallback: ssh.FixedHostKey(server.HostKey),
		// 只信任 Server.HostKey，避免協商出其他類型。
		HostKeyAlgorithms: []string{server.HostKey.Type()},
		Timeout:           5 * time.Second,
	}, alive)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func closedWithin(client *Client, limit time.Duration) bool {
	select {
	case <-client.done:
		return true
	case <-time.After(limit):
		return false
	}
}

func waitAnswered(t *testing.T, client *Client) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); !client.answered.Load(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("伺服器沒有回覆第一次心跳")
		}
	}
}

func TestKeepAliveClosesSilentConnection(t *testing.T) {
	server := sshtest.NewServer(t, false)
	link := sshtest.NewLink(t, server.Addr(), 0)
	client := dialTestServer(t, server, link, keepAlive{interval: 30 * time.Millisecond, maxMissed: 2})
	waitAnswered(t, client)
	link.Silence(true)
	if !closedWithin(client, 2*time.Second) {
		t.Fatal("失去回應的連線沒有被關閉")
	}
	if !client.Unresponsive() || client.Alive() {
		t.Fatal("沒有標示為失去回應")
	}
}

func TestKeepAliveKeepsQuietConnection(t *testing.T) {
	for _, ignoreProbe := range []bool{false, true} {
		server := sshtest.NewServer(t, false)
		// 從未回覆心跳的設備無法分辨閒置與斷線，不能因此中斷正常連線。
		server.IgnoreGlobalRequests.Store(ignoreProbe)
		link := sshtest.NewLink(t, server.Addr(), 0)
		client := dialTestServer(t, server, link, keepAlive{interval: 20 * time.Millisecond, maxMissed: 2})
		if closedWithin(client, 400*time.Millisecond) || client.Unresponsive() {
			t.Fatalf("閒置但正常的連線被關閉（忽略心跳=%v）", ignoreProbe)
		}
		if !client.aliveAfter(0, 50*time.Millisecond) {
			t.Fatalf("正常連線被判定為失效（忽略心跳=%v）", ignoreProbe)
		}
	}
}

func TestAliveDetectsStaleConnectionBeforeUse(t *testing.T) {
	server := sshtest.NewServer(t, false)
	link := sshtest.NewLink(t, server.Addr(), 0)
	client := dialTestServer(t, server, link, defaultKeepAlive)
	waitAnswered(t, client)
	if !client.Alive() {
		t.Fatal("剛建立的連線應可使用")
	}
	link.Silence(true)
	started := time.Now()
	if client.aliveAfter(0, 100*time.Millisecond) {
		t.Fatal("沒有發現失效連線")
	}
	if time.Since(started) > time.Second || !closedWithin(client, time.Second) {
		t.Fatal("失效連線沒有及時關閉")
	}
}

func TestWithinInterruptsStalledSetup(t *testing.T) {
	server := sshtest.NewServer(t, false)
	server.StallSessions.Store(true)
	link := sshtest.NewLink(t, server.Addr(), 0)
	client := dialTestServer(t, server, link, defaultKeepAlive)
	started := time.Now()
	err := client.Within(100*time.Millisecond, func() error {
		_, err := client.NewSession()
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "沒有完成連線設定") || time.Since(started) > 2*time.Second {
		t.Fatalf("設定步驟沒有依期限中斷：%v（%v）", err, time.Since(started))
	}
}

func testSite(link *sshtest.Link) model.Site {
	return model.Site{Host: "127.0.0.1", Port: link.Port(), Username: sshtest.User, Password: sshtest.Password}
}

func TestDialSitePrefersRecordedHostKeyType(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	server := sshtest.NewServer(t, true)
	link := sshtest.NewLink(t, server.Addr(), 0)

	// 尚未信任的主機仍須先確認。
	var trust *HostTrustRequiredError
	if _, err := DialSite(testSite(link)); !errors.As(err, &trust) || len(trust.PreviousFingerprints) != 0 {
		t.Fatalf("未知主機沒有要求確認：%v", err)
	}
	if err := ApproveHost(knownhosts.Normalize(link.Addr()), string(ssh.MarshalAuthorizedKey(server.HostKey))); err != nil {
		t.Fatal(err)
	}
	client, err := DialSite(testSite(link))
	if err != nil {
		t.Fatalf("已信任的 %s 金鑰被誤判：%v", server.HostKey.Type(), err)
	}
	_ = client.Close()
}

func TestDialSiteStillReportsChangedHostKey(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	server := sshtest.NewServer(t, true)
	link := sshtest.NewLink(t, server.Addr(), 0)
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	other, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	if err := ApproveHost(knownhosts.Normalize(link.Addr()), string(ssh.MarshalAuthorizedKey(other))); err != nil {
		t.Fatal(err)
	}
	var trust *HostTrustRequiredError
	if _, err := DialSite(testSite(link)); !errors.As(err, &trust) {
		t.Fatalf("更換主機金鑰沒有被攔下：%v", err)
	}
	if len(trust.PreviousFingerprints) != 1 || trust.PreviousFingerprints[0] != ssh.FingerprintSHA256(other) || trust.FingerprintSHA256 != ssh.FingerprintSHA256(server.HostKey) {
		t.Fatalf("指紋提示不正確：%+v", trust)
	}
}

func TestKnownHostKeyOrderKeepsEveryDefaultAlgorithm(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	server := sshtest.NewServer(t, false)
	address := net.JoinHostPort("example.test", "22")
	if got := KnownHostKeyAlgorithms(address); got != nil {
		t.Fatalf("沒有紀錄時應沿用預設：%v", got)
	}
	if err := ApproveHost("example.test", string(ssh.MarshalAuthorizedKey(server.HostKey))); err != nil {
		t.Fatal(err)
	}
	got := KnownHostKeyAlgorithms(address)
	position := make(map[string]int)
	for i, algorithm := range got {
		if _, duplicate := position[algorithm]; duplicate {
			t.Fatalf("重複的演算法：%s", algorithm)
		}
		position[algorithm] = i
	}
	// 只調整順序，不得縮減可連線的舊設備範圍。
	for _, algorithm := range append(ssh.SupportedAlgorithms().HostKeys, ssh.InsecureAlgorithms().HostKeys...) {
		if _, ok := position[algorithm]; !ok {
			t.Fatalf("缺少演算法：%s", algorithm)
		}
	}
	if position[ssh.KeyAlgoED25519] > position[ssh.KeyAlgoRSASHA256] || position[ssh.CertAlgoED25519v01] > position[ssh.KeyAlgoED25519] {
		t.Fatalf("順序不正確：%v", got)
	}
}
