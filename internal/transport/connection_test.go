package transport

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"IntegTERM/internal/model"
	"IntegTERM/internal/sshtest"
	"IntegTERM/internal/sshutil"
)

func connectSFTPServer(t *testing.T, server *sshtest.Server, roundTrip time.Duration) (*SFTPClient, *sshtest.Link) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	link := sshtest.NewLink(t, server.Addr(), roundTrip)
	if err := sshutil.ApproveHost(knownhosts.Normalize(link.Addr()), string(ssh.MarshalAuthorizedKey(server.HostKey))); err != nil {
		t.Fatal(err)
	}
	client := &SFTPClient{}
	if err := client.Connect(model.Site{Host: "127.0.0.1", Port: link.Port(), Username: sshtest.User, Password: sshtest.Password}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client, link
}

func patternFile(t *testing.T, size int) (string, []byte) {
	t.Helper()
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i ^ i>>8 ^ i>>16)
	}
	name := filepath.Join(t.TempDir(), "source.bin")
	if err := os.WriteFile(name, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return name, data
}

func TestSFTPUploadDoesNotWaitForEachPacket(t *testing.T) {
	server := sshtest.NewServer(t, false)
	client, _ := connectSFTPServer(t, server, 40*time.Millisecond)
	source, data := patternFile(t, 4<<20+123)
	var last int64
	started := time.Now()
	if err := client.Upload(source, server.Dir+"/out.bin", func(transferred, _, _ int64) bool { last = transferred; return true }); err != nil {
		t.Fatal(err)
	}
	// 逐包等待需要至少 128 次往返，約 5 秒。
	if elapsed := time.Since(started); elapsed > 2500*time.Millisecond {
		t.Fatalf("上傳仍逐包等待：%v", elapsed)
	}
	if got, err := os.ReadFile(server.Dir + "/out.bin"); err != nil || !bytes.Equal(got, data) || last != int64(len(data)) {
		t.Fatalf("上傳內容或進度不正確：%d bytes，進度 %d，%v", len(got), last, err)
	}
}

func TestSFTPCancelledUploadLeavesContiguousPrefix(t *testing.T) {
	server := sshtest.NewServer(t, false)
	client, _ := connectSFTPServer(t, server, 0)
	source, data := patternFile(t, 32<<20)
	started := false
	err := client.Upload(source, server.Dir+"/out.bin", func(transferred, _, _ int64) bool {
		started = started || transferred > 0
		return transferred == 0
	})
	if !errors.Is(err, ErrTransferCancelled) || !started {
		t.Fatalf("取消結果不正確：%v", err)
	}
	if got, err := os.ReadFile(server.Dir + "/out.bin"); err != nil || !bytes.Equal(got, data[:len(got)]) {
		t.Fatalf("取消後留下不連續內容：%d bytes，%v", len(got), err)
	}
}

// gapStore 在固定位置拒絕寫入，其後的區塊仍會成功，重現並行寫入的空洞。
type gapStore struct {
	mu        sync.Mutex
	failAt    int64
	end       int64
	truncated int64
}

func (s *gapStore) WriteAt(p []byte, offset int64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if offset == s.failAt {
		return 0, errors.New("disk full")
	}
	s.end = max(s.end, offset+int64(len(p)))
	return len(p), nil
}

func (s *gapStore) Filewrite(*sftp.Request) (io.WriterAt, error) { return s, nil }

func (s *gapStore) Filecmd(request *sftp.Request) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if request.Method == "Setstat" && request.AttrFlags().Size {
		s.truncated = int64(request.Attributes().Size)
	}
	return nil
}

func TestSFTPFailedUploadRemovesDataAfterGap(t *testing.T) {
	store := &gapStore{failAt: 3 * 32768, truncated: -1}
	clientConn, serverConn := net.Pipe()
	server := sftp.NewRequestServer(serverConn, sftp.Handlers{FilePut: store, FileCmd: store})
	go func() { _ = server.Serve() }()
	defer server.Close()
	raw, err := sftp.NewClientPipe(clientConn, clientConn, sftp.UseConcurrentWrites(true))
	if err != nil {
		t.Fatal(err)
	}
	source, _ := patternFile(t, 1<<20)
	client := &SFTPClient{sftpClient: raw}
	err = client.Upload(source, "/out.bin", func(int64, int64, int64) bool { return true })
	if err == nil || client.ConnectionLost(err) {
		t.Fatalf("伺服器拒絕寫入應回報為一般錯誤：%v", err)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.truncated != store.failAt {
		t.Fatalf("截斷位置 = %d，預期 %d（已寫到 %d）", store.truncated, store.failAt, store.end)
	}
}

func TestSFTPConnectDefersHomeLookup(t *testing.T) {
	server := sshtest.NewServer(t, false)
	client, _ := connectSFTPServer(t, server, 0)
	if server.Execs.Load() != 0 {
		t.Fatal("連線時不應執行遠端命令")
	}
	if first, second := client.HomeDir(), client.HomeDir(); first != server.Dir || second != server.Dir || server.Execs.Load() != 1 {
		t.Fatalf("起始目錄 = %q、%q，查詢 %d 次", first, second, server.Execs.Load())
	}
}

func TestSFTPCloseReturnsOnSilentConnection(t *testing.T) {
	server := sshtest.NewServer(t, false)
	client, link := connectSFTPServer(t, server, 0)
	link.Silence(true)
	pending := make(chan error, 1)
	go func() { _, err := client.List(server.Dir); pending <- err }()
	time.Sleep(20 * time.Millisecond)
	closed := make(chan struct{})
	go func() { _ = client.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("失效連線無法關閉")
	}
	select {
	case err := <-pending:
		if !client.ConnectionLost(err) || client.Alive() {
			t.Fatalf("沒有回報連線中斷：%v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("等待中的操作沒有返回")
	}
}

func TestSFTPServerErrorIsNotConnectionLoss(t *testing.T) {
	server := sshtest.NewServer(t, false)
	client, _ := connectSFTPServer(t, server, 0)
	if _, err := client.Stat(server.Dir + "/missing"); !errors.Is(err, os.ErrNotExist) || client.ConnectionLost(err) || !client.Alive() {
		t.Fatalf("檔案不存在被誤判為斷線：%v", err)
	}
}

func TestFTPDetectsClosedIdleConnection(t *testing.T) {
	client := connectFTPFixture(t, &ftpFixture{listing: ""})
	if !client.Alive() {
		t.Fatal("剛登入的連線應可使用")
	}
	// 測試伺服器不支援 NOOP，但仍有回應，不能視為斷線。
	client.mu.Lock()
	alive := client.aliveAfter(0, time.Second)
	client.mu.Unlock()
	if !alive {
		t.Fatal("不支援 NOOP 的伺服器被誤判為斷線")
	}
	err := client.Mkdir("/denied")
	if err == nil || client.ConnectionLost(err) {
		t.Fatalf("伺服器拒絕操作被誤判為斷線：%v", err)
	}
	_ = client.control.Conn.Close()
	client.mu.Lock()
	alive = client.aliveAfter(0, time.Second)
	client.mu.Unlock()
	if alive || client.Alive() || !client.ConnectionLost(io.EOF) {
		t.Fatal("沒有發現已中斷的控制連線")
	}
}
