package session

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"IntegTERM/internal/model"
	"IntegTERM/internal/sshtest"
	"IntegTERM/internal/sshutil"
	"IntegTERM/internal/transport"
)

const testTabID = "tab-reconnect"

func shortenRetryDelay(t *testing.T, delay time.Duration) {
	t.Helper()
	previous := firstRetryDelay
	firstRetryDelay = delay
	t.Cleanup(func() { firstRetryDelay = previous })
}

func trustTestServer(t *testing.T, server *sshtest.Server, link *sshtest.Link) model.Tab {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	if err := sshutil.ApproveHost(knownhosts.Normalize(link.Addr()), string(ssh.MarshalAuthorizedKey(server.HostKey))); err != nil {
		t.Fatal(err)
	}
	return model.Tab{ID: testTabID, Title: "測試站台", Protocol: "sftp", Host: "127.0.0.1", Port: link.Port(), Username: sshtest.User, Password: sshtest.Password}
}

func connectTestTab(t *testing.T, server *sshtest.Server, roundTrip time.Duration) (*Manager, *sshtest.Link) {
	t.Helper()
	link := sshtest.NewLink(t, server.Addr(), roundTrip)
	manager := NewManager()
	if _, err := manager.Connect(trustTestServer(t, server, link)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Disconnect(testTabID) })
	return manager, link
}

func testPayload(size int) []byte {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i ^ i>>8 ^ i>>16)
	}
	return data
}

func TestFileTabRecoversAfterConnectionDrops(t *testing.T) {
	server := sshtest.NewServer(t, false)
	manager, link := connectTestTab(t, server, 0)
	if err := os.WriteFile(filepath.Join(server.Dir, "a.txt"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	for round := int64(1); round <= 3; round++ {
		link.Drop()
		entries, err := manager.ListRemote(testTabID, server.Dir)
		if err != nil || len(entries) != 1 || entries[0].Name != "a.txt" {
			t.Fatalf("第 %d 次斷線後沒有恢復：%v %v", round, entries, err)
		}
		if got := server.Connections.Load(); got != round+1 {
			t.Fatalf("連線次數 = %d，預期 %d", got, round+1)
		}
	}
}

func TestReconnectFailureIsReportedAndLaterRecovers(t *testing.T) {
	server := sshtest.NewServer(t, false)
	manager, link := connectTestTab(t, server, 0)
	link.Refuse(true)
	link.Drop()
	if _, err := manager.ListRemote(testTabID, server.Dir); err == nil {
		t.Fatal("無法重連時應回報錯誤")
	}
	link.Refuse(false)
	if _, err := manager.ListRemote(testTabID, server.Dir); err != nil {
		t.Fatalf("網路恢復後仍無法使用：%v", err)
	}
}

func TestReconnectRejectsChangedHostKey(t *testing.T) {
	server := sshtest.NewServer(t, false)
	manager, link := connectTestTab(t, server, 0)
	impostor := sshtest.NewServer(t, false)
	link.Redirect(impostor.Addr())
	link.Drop()
	var trust *sshutil.HostTrustRequiredError
	_, err := manager.ListRemote(testTabID, server.Dir)
	if !errors.As(err, &trust) {
		t.Fatalf("重連時沒有驗證主機金鑰：%v", err)
	}
	if strings.Contains(err.Error(), "{") || !strings.Contains(err.Error(), "指紋") {
		t.Fatalf("錯誤訊息不適合直接顯示：%v", err)
	}
	if impostor.Connections.Load() != 0 {
		t.Fatal("對未受信任的主機完成了登入")
	}
}

func dropAfter(link *sshtest.Link, reached func() bool) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for deadline := time.Now().Add(10 * time.Second); !reached() && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
		link.Drop()
	}()
	return done
}

func TestUploadRestartsAfterConnectionDrops(t *testing.T) {
	shortenRetryDelay(t, 10*time.Millisecond)
	server := sshtest.NewServer(t, false)
	manager, link := connectTestTab(t, server, 20*time.Millisecond)
	data := testPayload(8 << 20)
	source := filepath.Join(t.TempDir(), "上傳.bin")
	if err := os.WriteFile(source, data, 0o600); err != nil {
		t.Fatal(err)
	}
	start := link.Sent()
	dropped := dropAfter(link, func() bool { return link.Sent()-start > 2<<20 })
	if err := manager.UploadPaths(testTabID, []string{source}, server.Dir); err != nil {
		t.Fatal(err)
	}
	<-dropped
	if server.Connections.Load() != 2 {
		t.Fatalf("測試沒有在傳輸中斷線：連線 %d 次", server.Connections.Load())
	}
	if got, err := os.ReadFile(filepath.Join(server.Dir, "上傳.bin")); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("重傳後內容不正確：%d bytes，%v", len(got), err)
	}
	if items := manager.SampleTransfers(); len(items) != 1 || items[0].Status != "done" || items[0].Progress != 100 {
		t.Fatalf("傳輸狀態不正確：%+v", items)
	}
}

func TestDownloadRestartsAfterConnectionDrops(t *testing.T) {
	shortenRetryDelay(t, 10*time.Millisecond)
	server := sshtest.NewServer(t, false)
	manager, link := connectTestTab(t, server, 20*time.Millisecond)
	data := testPayload(16 << 20)
	if err := os.WriteFile(filepath.Join(server.Dir, "下載.bin"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	destination := t.TempDir()
	dropped := dropAfter(link, func() bool {
		matches, _ := filepath.Glob(filepath.Join(destination, ".integterm-download-*"))
		if len(matches) == 0 {
			return false
		}
		info, err := os.Stat(matches[0])
		return err == nil && info.Size() > 1<<20
	})
	if err := manager.DownloadPaths(testTabID, []string{server.Dir + "/下載.bin"}, destination); err != nil {
		t.Fatal(err)
	}
	<-dropped
	if server.Connections.Load() != 2 {
		t.Fatalf("測試沒有在傳輸中斷線：連線 %d 次", server.Connections.Load())
	}
	if got, err := os.ReadFile(filepath.Join(destination, "下載.bin")); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("重新下載後內容不正確：%d bytes，%v", len(got), err)
	}
	if entries, _ := os.ReadDir(destination); len(entries) != 1 {
		t.Fatalf("留下暫存檔：%v", entries)
	}
}

func TestDisconnectSucceedsAfterConnectionDrops(t *testing.T) {
	server := sshtest.NewServer(t, false)
	manager, link := connectTestTab(t, server, 0)
	link.Drop()
	time.Sleep(50 * time.Millisecond)
	if err := manager.Disconnect(testTabID); err != nil {
		t.Fatalf("已中斷的連線無法關閉：%v", err)
	}
}

func TestQueryDoesNotRepeatFailedReconnect(t *testing.T) {
	var connects atomic.Int64
	client := newReconnectingClient(model.Site{}, nil, func(model.Site) (transport.Client, error) {
		connects.Add(1)
		return nil, &net.OpError{Op: "dial", Err: errors.New("network is unreachable")}
	}, func(string, string) {})
	if _, err := client.List("/"); err == nil || connects.Load() != 1 {
		t.Fatalf("網路不通時不應連續嘗試：%v，%d 次", err, connects.Load())
	}
}

func TestDisconnectStopsPendingRetry(t *testing.T) {
	shortenRetryDelay(t, time.Minute)
	server := sshtest.NewServer(t, false)
	manager, link := connectTestTab(t, server, 0)
	source := filepath.Join(t.TempDir(), "f.bin")
	if err := os.WriteFile(source, testPayload(1024), 0o600); err != nil {
		t.Fatal(err)
	}
	link.Refuse(true)
	link.Drop()
	result := make(chan error, 1)
	go func() { result <- manager.UploadPaths(testTabID, []string{source}, server.Dir) }()
	time.Sleep(100 * time.Millisecond)
	if err := manager.Disconnect(testTabID); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("關閉分頁後傳輸不應成功")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("關閉分頁後仍在等待重試")
	}
	link.Refuse(false)
	time.Sleep(50 * time.Millisecond)
	if server.Connections.Load() != 1 {
		t.Fatal("關閉分頁後仍重新連線")
	}
}

// lostClient 模擬在操作送出後中斷的連線。
type lostClient struct {
	transport.Client
	calls *atomic.Int64
	err   error
}

func (c *lostClient) Alive() bool                   { return true }
func (c *lostClient) ConnectionLost(err error) bool { return errors.Is(err, net.ErrClosed) }
func (c *lostClient) Close() error                  { return nil }
func (c *lostClient) act() error                    { c.calls.Add(1); return c.err }
func (c *lostClient) Rename(string, string) error   { return c.act() }
func (c *lostClient) Remove(string) error           { return c.act() }
func (c *lostClient) Mkdir(string) error            { return c.act() }
func (c *lostClient) Stat(string) (model.FileEntry, error) {
	return model.FileEntry{}, c.act()
}
func (c *lostClient) Upload(string, string, func(int64, int64, int64) bool) error {
	return c.act()
}
func (c *lostClient) Download(_ string, destination io.Writer, _ func(int64, int64, int64) bool) error {
	_, _ = io.WriteString(destination, "partial")
	return c.act()
}

func newLostClient(err error) (*reconnectingClient, *atomic.Int64, *atomic.Int64) {
	calls, connects := &atomic.Int64{}, &atomic.Int64{}
	connect := func(model.Site) (transport.Client, error) {
		connects.Add(1)
		return &lostClient{calls: calls, err: err}, nil
	}
	return newReconnectingClient(model.Site{}, &lostClient{calls: calls, err: err}, connect, func(string, string) {}), calls, connects
}

func TestOnlyRepeatableOperationsAreRetried(t *testing.T) {
	shortenRetryDelay(t, time.Millisecond)
	keepGoing := func(int64, int64, int64) bool { return true }
	for _, tc := range []struct {
		name  string
		calls int64
		run   func(*reconnectingClient) error
	}{
		{"改名", 1, func(c *reconnectingClient) error { return c.Rename("/a", "/b") }},
		{"刪除", 1, func(c *reconnectingClient) error { return c.Remove("/a") }},
		{"建立目錄", 1, func(c *reconnectingClient) error { return c.Mkdir("/a") }},
		{"查詢", 2, func(c *reconnectingClient) error { _, err := c.Stat("/a"); return err }},
		{"上傳", transferAttempts, func(c *reconnectingClient) error { return c.Upload("a", "/a", keepGoing) }},
		// 已輸出且不可倒回的資料不能重複送出。
		{"下載到串流", 1, func(c *reconnectingClient) error { return c.Download("/a", &bytes.Buffer{}, keepGoing) }},
	} {
		client, calls, connects := newLostClient(net.ErrClosed)
		if err := tc.run(client); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("%s：錯誤 = %v", tc.name, err)
		}
		if calls.Load() != tc.calls || connects.Load() != tc.calls-1 {
			t.Fatalf("%s：執行 %d 次、重連 %d 次，預期執行 %d 次", tc.name, calls.Load(), connects.Load(), tc.calls)
		}
	}
}

func TestServerErrorDoesNotReconnect(t *testing.T) {
	client, calls, connects := newLostClient(os.ErrPermission)
	if _, err := client.Stat("/a"); !errors.Is(err, os.ErrPermission) || calls.Load() != 1 || connects.Load() != 0 {
		t.Fatalf("伺服器拒絕操作時不應重連：%v，執行 %d 次、重連 %d 次", err, calls.Load(), connects.Load())
	}
}

func TestCancelStopsTransferRetry(t *testing.T) {
	shortenRetryDelay(t, time.Minute)
	client, calls, _ := newLostClient(net.ErrClosed)
	err := client.Upload("a", "/a", func(int64, int64, int64) bool { return false })
	if !errors.Is(err, transport.ErrTransferCancelled) || calls.Load() != 1 {
		t.Fatalf("取消後仍重試：%v，執行 %d 次", err, calls.Load())
	}
}

func TestLoginFailureIsNotRetried(t *testing.T) {
	shortenRetryDelay(t, time.Millisecond)
	var connects atomic.Int64
	client := newReconnectingClient(model.Site{}, nil, func(model.Site) (transport.Client, error) {
		connects.Add(1)
		return nil, errors.New("ssh: unable to authenticate")
	}, func(string, string) {})
	if err := client.Upload("a", "/a", nil); err == nil || connects.Load() != 1 {
		t.Fatalf("登入失敗不應重複嘗試：%v，%d 次", err, connects.Load())
	}
}

func TestTelnetLargePasteDoesNotBlockEcho(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		// 邊讀邊回顯；用戶端停止讀取輸出時，伺服器也會停止讀取輸入。
		_, _ = io.CopyBuffer(struct{ io.Writer }{conn}, struct{ io.Reader }{conn}, make([]byte, 4096))
	}()
	manager := NewManager()
	id, err := manager.StartTelnetSession(nil, model.Site{Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.CloseTelnetSession(id)
	done := make(chan error, 1)
	go func() { done <- manager.WriteTelnetInput(id, strings.Repeat("x", 16<<20)) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("大量貼上使輸入與回顯互相等待")
	}
}

func TestSSHBulkOutputUsesFewLargeEvents(t *testing.T) {
	const total = 4 << 20
	line := []byte(strings.Repeat("0123456789abcde\n", 2048))
	server := sshtest.NewServer(t, false)
	server.Shell = func(channel ssh.Channel) {
		for sent := 0; sent < total; sent += len(line) {
			_, _ = channel.Write(line)
		}
		_, _ = io.Copy(io.Discard, channel)
	}
	link := sshtest.NewLink(t, server.Addr(), 0)
	tab := trustTestServer(t, server, link)
	manager := NewManager()
	id, err := manager.StartSSHSession(nil, model.Site{Host: tab.Host, Port: tab.Port, Username: tab.Username, Password: tab.Password})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.CloseSSHSession(id)
	var last uint64
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		current := manager.GetTerminalOutputSnapshot(id).Sequence
		if current > 0 && current == last {
			break
		}
		last = current
	}
	// 4 KiB 讀取需要 1024 次更新。
	if last == 0 || last > 300 {
		t.Fatalf("%d MiB 輸出產生 %d 次畫面更新", total>>20, last)
	}
}
