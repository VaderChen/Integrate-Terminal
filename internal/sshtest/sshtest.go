// Package sshtest 提供連線測試用的本機 SSH／SFTP 伺服器，以及可模擬延遲、
// 斷線與無回應的 TCP 線路。只供測試匯入，不會編入應用程式。
package sshtest

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/binary"
	"io"
	"net"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

const (
	User     = "tester"
	Password = "local-test-only"
)

// Server 是只監聽 loopback 的 SSH 伺服器，SFTP 以 Dir 為起始目錄。
type Server struct {
	Dir     string
	HostKey ssh.PublicKey
	// Connections 與 Execs 分別累計完成握手的連線數與遠端命令執行次數。
	Connections atomic.Int64
	Execs       atomic.Int64
	// ExecDelay 模擬登入 shell 的啟動時間。
	ExecDelay time.Duration
	// StallSessions 讓伺服器完成握手後不再回應工作階段要求。
	StallSessions atomic.Bool
	// IgnoreGlobalRequests 模擬不回覆心跳的舊式設備。
	IgnoreGlobalRequests atomic.Bool
	// RunCommands 讓伺服器在 Dir 以 /bin/sh 執行收到的命令；未啟用時只回傳 Dir。
	RunCommands atomic.Bool
	// Rewrite 在執行前修改命令，用來模擬不同的遠端環境；必須在開始傳輸前設定。
	Rewrite func(command string) string
	// Shell 收到互動 shell 要求後接手通道；未設定時回顯輸入。
	Shell func(ssh.Channel)

	listener net.Listener
}

// NewServer 啟動伺服器；withRSA 額外提供 RSA 主機金鑰。
func NewServer(t testing.TB, withRSA bool) *Server {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	config := &ssh.ServerConfig{PasswordCallback: func(meta ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
		if meta.User() == User && string(password) == Password {
			return nil, nil
		}
		return nil, io.ErrUnexpectedEOF
	}}
	config.AddHostKey(signer)
	if withRSA {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		rsaSigner, err := ssh.NewSignerFromKey(key)
		if err != nil {
			t.Fatal(err)
		}
		config.AddHostKey(rsaSigner)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// 解析符號連結，讓 SFTP 與命令看到相同的路徑。
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{Dir: dir, HostKey: signer.PublicKey(), listener: listener}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go server.serve(conn, config)
		}
	}()
	return server
}

func (s *Server) Addr() string { return s.listener.Addr().String() }

func (s *Server) serve(raw net.Conn, config *ssh.ServerConfig) {
	defer raw.Close()
	conn, channels, requests, err := ssh.NewServerConn(raw, config)
	if err != nil {
		return
	}
	defer conn.Close()
	s.Connections.Add(1)
	go func() {
		for request := range requests {
			if request.WantReply && !s.IgnoreGlobalRequests.Load() {
				_ = request.Reply(false, nil)
			}
		}
	}()
	for incoming := range channels {
		if s.StallSessions.Load() {
			continue
		}
		channel, requests, err := incoming.Accept()
		if err != nil {
			return
		}
		go s.session(channel, requests)
	}
}

func (s *Server) session(channel ssh.Channel, requests <-chan *ssh.Request) {
	for request := range requests {
		switch request.Type {
		case "subsystem":
			_ = request.Reply(true, nil)
			go func() {
				defer channel.Close()
				server, err := sftp.NewServer(channel, sftp.WithServerWorkingDirectory(s.Dir))
				if err == nil {
					_ = server.Serve()
				}
			}()
		case "exec":
			s.Execs.Add(1)
			_ = request.Reply(true, nil)
			if s.RunCommands.Load() {
				var payload struct{ Command string }
				_ = ssh.Unmarshal(request.Payload, &payload)
				go s.run(channel, payload.Command)
				continue
			}
			go func() {
				time.Sleep(s.ExecDelay)
				_, _ = io.WriteString(channel, s.Dir+"\n")
				_, _ = channel.SendRequest("exit-status", false, []byte{0, 0, 0, 0})
				_ = channel.Close()
			}()
		case "shell":
			_ = request.Reply(true, nil)
			go func() {
				defer channel.Close()
				if s.Shell != nil {
					s.Shell(channel)
					return
				}
				_, _ = io.Copy(channel, channel)
			}()
		default:
			if request.WantReply {
				_ = request.Reply(true, nil)
			}
		}
	}
}

func (s *Server) run(channel ssh.Channel, command string) {
	defer channel.Close()
	if s.Rewrite != nil {
		command = s.Rewrite(command)
	}
	process := exec.Command("/bin/sh", "-c", command)
	process.Dir = s.Dir
	process.Stdout, process.Stderr = channel, channel.Stderr()
	// 不使用 Stdin 欄位：命令提早結束時 Wait 不應等待用戶端關閉輸入。
	stdin, err := process.StdinPipe()
	if err == nil {
		err = process.Start()
	}
	if err != nil {
		return
	}
	go func() {
		_, _ = io.Copy(stdin, channel)
		_ = stdin.Close()
	}()
	_ = process.Wait()
	status := make([]byte, 4)
	binary.BigEndian.PutUint32(status, uint32(process.ProcessState.ExitCode()))
	_, _ = channel.SendRequest("exit-status", false, status)
}

// Link 是用戶端與伺服器之間的線路，可在測試中途改變狀態。
type Link struct {
	listener net.Listener
	delay    time.Duration
	target   atomic.Pointer[string]
	silent   atomic.Bool
	refuse   atomic.Bool
	sent     atomic.Int64

	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

// NewLink 建立轉送至 target 的線路，roundTrip 平均分配到兩個方向。
func NewLink(t testing.TB, target string, roundTrip time.Duration) *Link {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	link := &Link{listener: listener, delay: roundTrip / 2, conns: make(map[net.Conn]struct{})}
	link.Redirect(target)
	t.Cleanup(func() { _ = listener.Close(); link.Drop() })
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			if link.refuse.Load() {
				_ = client.Close()
				continue
			}
			server, err := net.Dial("tcp", *link.target.Load())
			if err != nil {
				_ = client.Close()
				continue
			}
			link.mu.Lock()
			link.conns[client], link.conns[server] = struct{}{}, struct{}{}
			link.mu.Unlock()
			go link.forward(server, client, &link.sent)
			go link.forward(client, server, nil)
		}
	}()
	return link
}

func (l *Link) Port() int { return l.listener.Addr().(*net.TCPAddr).Port }

func (l *Link) Addr() string { return l.listener.Addr().String() }

// Drop 立即中斷所有既有連線，之後仍可重新連線。
func (l *Link) Drop() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for conn := range l.conns {
		_ = conn.Close()
	}
	clear(l.conns)
}

// Silence 讓線路保持開啟但不再傳遞資料，模擬休眠、NAT 逾時或網路切換。
func (l *Link) Silence(on bool) { l.silent.Store(on) }

// Refuse 控制線路是否拒絕新連線。
func (l *Link) Refuse(on bool) { l.refuse.Store(on) }

// Redirect 將之後的新連線轉送到另一個伺服器。
func (l *Link) Redirect(target string) { l.target.Store(&target) }

// Sent 回傳用戶端送往伺服器的累計位元組數。
func (l *Link) Sent() int64 { return l.sent.Load() }

func (l *Link) forward(destination, source net.Conn, counter *atomic.Int64) {
	type packet struct {
		data []byte
		due  time.Time
	}
	queue := make(chan packet, 4096)
	go func() {
		defer destination.Close()
		for item := range queue {
			time.Sleep(time.Until(item.due))
			if l.silent.Load() {
				continue
			}
			if _, err := destination.Write(item.data); err != nil {
				_ = source.Close()
				for range queue {
				}
				return
			}
		}
	}()
	defer close(queue)
	buffer := make([]byte, 64*1024)
	for {
		n, err := source.Read(buffer)
		if n > 0 {
			if counter != nil {
				counter.Add(int64(n))
			}
			queue <- packet{append([]byte(nil), buffer[:n]...), time.Now().Add(l.delay)}
		}
		if err != nil {
			return
		}
	}
}
