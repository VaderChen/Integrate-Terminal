package session

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"IntegTERM/internal/model"
	"IntegTERM/internal/sshutil"
	"IntegTERM/internal/transport"
)

// 傳輸中斷後最多重試 4 次，等待時間逐次加倍（1、2、4、8 秒）。
const transferAttempts = 5

var firstRetryDelay = time.Second

// connectionState 由支援失效偵測的傳輸實作提供。
type connectionState interface {
	Alive() bool
	ConnectionLost(err error) bool
}

// reconnectingClient 保留分頁的站台設定，在連線失效時以相同設定重新登入。
// 重連沿用主機金鑰驗證；指紋不符或登入失敗會直接回報，不會重試。
//
// 只有重做不會改變結果的操作才自動重試。刪除、改名等操作在送出後斷線，
// 無法確認伺服器是否已執行，因此回報錯誤，由下一次操作使用新連線。
type reconnectingClient struct {
	site    model.Site
	connect func(model.Site) (transport.Client, error)
	log     func(message, status string)

	// renewMu 讓同時發現斷線的操作共用一次重連；不可在持有 mu 時取得。
	renewMu sync.Mutex
	mu      sync.Mutex
	client  transport.Client
	closed  chan struct{}
}

// hostKeyChangedError 用於重連時指紋不符。一般操作沒有指紋確認流程，
// 因此顯示處理方式，而不是供連線對話框解析的資料；原始錯誤仍可用 errors.As 取得。
type hostKeyChangedError struct {
	cause *sshutil.HostTrustRequiredError
}

func (e *hostKeyChangedError) Error() string {
	return fmt.Sprintf("重新連線時主機指紋未通過驗證（%s），請關閉分頁後重新連線並核對指紋", e.cause.FingerprintSHA256)
}

func (e *hostKeyChangedError) Unwrap() error { return e.cause }

func newReconnectingClient(site model.Site, client transport.Client, connect func(model.Site) (transport.Client, error), log func(message, status string)) *reconnectingClient {
	return &reconnectingClient{site: site, client: client, connect: connect, log: log, closed: make(chan struct{})}
}

func (c *reconnectingClient) isClosed() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

func (c *reconnectingClient) current() transport.Client {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.client
}

// live 傳回可用的連線，必要時先重新登入。
func (c *reconnectingClient) live() (transport.Client, error) {
	c.renewMu.Lock()
	defer c.renewMu.Unlock()
	if c.isClosed() {
		return nil, net.ErrClosed
	}
	if client := c.current(); client != nil {
		if state, ok := client.(connectionState); !ok || state.Alive() {
			return client, nil
		}
		c.discard(client)
	}
	client, err := c.connect(c.site)
	if err != nil {
		var trust *sshutil.HostTrustRequiredError
		if errors.As(err, &trust) {
			err = &hostKeyChangedError{trust}
		}
		c.log(fmt.Sprintf("%s 重新連線失敗: %v", c.site.Name, err), "failed")
		return nil, err
	}
	c.mu.Lock()
	if c.isClosed() {
		c.mu.Unlock()
		_ = client.Close()
		return nil, net.ErrClosed
	}
	c.client = client
	c.mu.Unlock()
	c.log(fmt.Sprintf("%s 連線中斷，已重新連線", c.site.Name), "done")
	return client, nil
}

// discard 移除已失效的連線；其他操作可能已換上新連線，只移除相同的一個。
func (c *reconnectingClient) discard(client transport.Client) {
	c.mu.Lock()
	if c.client == client {
		c.client = nil
	}
	c.mu.Unlock()
	_ = client.Close()
}

// failure 說明操作失敗的階段，用來決定能否重試；成功時沒有意義。
type failure int

const (
	rejected    failure = iota // 伺服器拒絕、登入失敗或使用者取消
	unreachable                // 網路不通，操作尚未送出
	interrupted                // 操作送出後連線中斷，無法確認是否已執行
)

func (c *reconnectingClient) try(operation func(transport.Client) error) (failure, error) {
	client, err := c.live()
	if err != nil {
		var network *net.OpError
		if errors.As(err, &network) || errors.Is(err, io.EOF) {
			return unreachable, err
		}
		return rejected, err
	}
	if err = operation(client); err == nil || errors.Is(err, transport.ErrTransferCancelled) {
		return rejected, err
	}
	if state, ok := client.(connectionState); ok && state.ConnectionLost(err) {
		c.discard(client)
		if !c.isClosed() {
			return interrupted, err
		}
	}
	return rejected, err
}

// once 用於不能重送的操作。
func (c *reconnectingClient) once(operation func(transport.Client) error) error {
	_, err := c.try(operation)
	return err
}

// query 用於唯讀操作，途中斷線時換上新連線再執行一次。
// 重連本身失敗則直接回報，避免畫面多等待一次連線逾時。
func (c *reconnectingClient) query(operation func(transport.Client) error) error {
	reason, err := c.try(operation)
	if reason == interrupted {
		_, err = c.try(operation)
	}
	return err
}

// transfer 從頭重送被中斷的檔案。restart 在重試前還原目的地，無法還原時傳回 false。
func (c *reconnectingClient) transfer(progress func(int64, int64, int64) bool, restart func() bool, operation func(transport.Client) error) error {
	delay := firstRetryDelay
	for attempt := 1; ; attempt++ {
		reason, err := c.try(operation)
		if err == nil || reason == rejected || attempt == transferAttempts || !restart() {
			return err
		}
		c.log(fmt.Sprintf("%s 傳輸中斷，%v 後重試（%d/%d）: %v", c.site.Name, delay, attempt, transferAttempts-1, err), "running")
		if waitErr := c.waitRetry(delay, progress); waitErr != nil {
			return waitErr
		}
		delay *= 2
	}
}

// waitRetry 等待期間仍會處理取消、暫停與關閉分頁。
func (c *reconnectingClient) waitRetry(delay time.Duration, progress func(int64, int64, int64) bool) error {
	deadline := time.Now().Add(delay)
	for {
		if progress != nil && !progress(0, 0, 0) {
			return transport.ErrTransferCancelled
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil
		}
		select {
		case <-c.closed:
			return net.ErrClosed
		case <-time.After(min(remaining, 200*time.Millisecond)):
		}
	}
}

func (c *reconnectingClient) Connect(model.Site) error {
	return c.query(func(transport.Client) error { return nil })
}

func (c *reconnectingClient) CurrentDir() (dir string, err error) {
	err = c.query(func(client transport.Client) (err error) { dir, err = client.CurrentDir(); return err })
	return dir, err
}

// HomeDir 傳回登入起始目錄；傳輸協定不提供時為空字串。
func (c *reconnectingClient) HomeDir() string {
	if client, ok := c.current().(interface{ HomeDir() string }); ok {
		return client.HomeDir()
	}
	return ""
}

// ParallelFiles 沿用底層傳輸可同時處理的檔案數；未提供時依序處理。
func (c *reconnectingClient) ParallelFiles() int {
	if client, ok := c.current().(interface{ ParallelFiles() int }); ok {
		return client.ParallelFiles()
	}
	return 1
}

func (c *reconnectingClient) List(path string) (entries []model.FileEntry, err error) {
	err = c.query(func(client transport.Client) (err error) { entries, err = client.List(path); return err })
	return entries, err
}

func (c *reconnectingClient) Stat(path string) (entry model.FileEntry, err error) {
	err = c.query(func(client transport.Client) (err error) { entry, err = client.Stat(path); return err })
	return entry, err
}

func (c *reconnectingClient) ValidateRootPath(root, target string, allowMissingLeaf bool) error {
	return c.query(func(client transport.Client) error {
		validator, ok := client.(interface {
			ValidateRootPath(string, string, bool) error
		})
		if !ok {
			return errors.New("remote transport cannot validate the site root")
		}
		return validator.ValidateRootPath(root, target, allowMissingLeaf)
	})
}

func (c *reconnectingClient) Upload(localPath, remotePath string, progress func(int64, int64, int64) bool) error {
	return c.transfer(progress, func() bool { return true }, func(client transport.Client) error {
		return client.Upload(localPath, remotePath, progress)
	})
}

func (c *reconnectingClient) Download(remotePath string, destination io.Writer, progress func(int64, int64, int64) bool) error {
	counter := &countingWriter{Writer: destination}
	return c.transfer(progress, counter.rewind, func(client transport.Client) error {
		return client.Download(remotePath, counter, progress)
	})
}

// UploadArchive 與 DownloadArchive 中斷後從頭重送整個資料夾；重做只會以相同內容覆寫。
func (c *reconnectingClient) UploadArchive(remotePath string, compress bool, active func() bool, write func(*tar.Writer, transport.ArchiveModes) error) error {
	return c.archive(active, func(client transport.FolderArchiver) error {
		return client.UploadArchive(remotePath, compress, active, write)
	})
}

func (c *reconnectingClient) DownloadArchive(remotePath string, active func() bool, read func(*tar.Reader, func() int64) error) error {
	return c.archive(active, func(client transport.FolderArchiver) error {
		return client.DownloadArchive(remotePath, active, read)
	})
}

func (c *reconnectingClient) archive(active func() bool, operation func(transport.FolderArchiver) error) error {
	progress := func(int64, int64, int64) bool { return active() }
	return c.transfer(progress, func() bool { return true }, func(client transport.Client) error {
		archiver, ok := client.(transport.FolderArchiver)
		if !ok {
			return transport.ErrArchiveUnsupported
		}
		return operation(archiver)
	})
}

type countingWriter struct {
	io.Writer
	written int64
}

func (w *countingWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	w.written += int64(n)
	return n, err
}

// rewind 清除已收到的部分內容。目的地不可倒回時，只有尚未寫入才能重試。
func (w *countingWriter) rewind() bool {
	if w.written == 0 {
		return true
	}
	file, ok := w.Writer.(interface {
		io.Seeker
		Truncate(int64) error
	})
	if !ok || file.Truncate(0) != nil {
		return false
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return false
	}
	w.written = 0
	return true
}

func (c *reconnectingClient) Mkdir(path string) error {
	return c.once(func(client transport.Client) error { return client.Mkdir(path) })
}

func (c *reconnectingClient) Remove(path string) error {
	return c.once(func(client transport.Client) error { return client.Remove(path) })
}

func (c *reconnectingClient) RemoveDir(path string) error {
	return c.once(func(client transport.Client) error {
		if remover, ok := client.(interface{ RemoveDir(string) error }); ok {
			return remover.RemoveDir(path)
		}
		return client.Remove(path)
	})
}

func (c *reconnectingClient) Rename(oldPath, newPath string) error {
	return c.once(func(client transport.Client) error { return client.Rename(oldPath, newPath) })
}

func (c *reconnectingClient) CommitFile(stagedPath, targetPath string, overwrite bool) error {
	return c.once(func(client transport.Client) error {
		committer, ok := client.(interface {
			CommitFile(string, string, bool) error
		})
		if !ok {
			return errors.New("remote transport does not support safe file commits")
		}
		return committer.CommitFile(stagedPath, targetPath, overwrite)
	})
}

// Close 永久關閉連線並中斷進行中的操作與重試，不等待正在進行的重連。
func (c *reconnectingClient) Close() error {
	c.mu.Lock()
	if c.isClosed() {
		c.mu.Unlock()
		return nil
	}
	close(c.closed)
	client := c.client
	c.client = nil
	c.mu.Unlock()
	if client == nil {
		return nil
	}
	// 連線已因中斷而關閉時，結果與使用者要求一致，不視為錯誤。
	if err := client.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		return err
	}
	return nil
}
