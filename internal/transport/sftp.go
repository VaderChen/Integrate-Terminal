package transport

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"

	"IntegTERM/internal/model"
	"IntegTERM/internal/sshutil"
)

const homeDirTimeout = 10 * time.Second

type SFTPClient struct {
	sshClient  *sshutil.Client
	sftpClient *sftp.Client
	// done 在 SFTP 工作階段結束時關閉，涵蓋 SSH 斷線與伺服器只結束子系統的情況。
	done     chan struct{}
	homeOnce sync.Once
	homeDir  string
	// archiveUnavailable 記錄此連線無法執行壓縮指令，避免每個資料夾都重試。
	archiveUnavailable atomic.Bool
}

func (c *SFTPClient) Connect(site model.Site) error {
	sshClient, err := sshutil.DialSite(site)
	if err != nil {
		return err
	}

	var sftpClient *sftp.Client
	if err := sshClient.Within(sshutil.SetupTimeout, func() (err error) {
		// 並行寫入讓上傳不必逐包等待往返；資料仍依序送出，失敗時由 Upload 截去不連續的尾端。
		sftpClient, err = sftp.NewClient(sshClient.Client, sftp.UseConcurrentWrites(true))
		return err
	}); err != nil {
		_ = sshClient.Close()
		return err
	}

	done := make(chan struct{})
	go func() {
		_ = sftpClient.Wait()
		close(done)
	}()
	c.sshClient = sshClient
	c.sftpClient = sftpClient
	c.done = done
	return nil
}

// Alive 回報連線能否繼續使用，閒置後會先向伺服器確認。
func (c *SFTPClient) Alive() bool {
	return !c.ended() && (c.sshClient == nil || c.sshClient.Alive())
}

// ConnectionLost 判斷操作失敗是否因為連線中斷，而不是伺服器拒絕該操作。
func (c *SFTPClient) ConnectionLost(err error) bool {
	return c.ended() || errors.Is(err, sftp.ErrSSHFxConnectionLost) || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed)
}

func (c *SFTPClient) ended() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// ParallelFiles 回報同一連線可同時傳輸的檔案數。SFTP 以要求編號區分回應，
// 小檔案的時間多半花在等待往返，少量並行即可縮短，也不會占用過多伺服器檔案控制代碼。
func (c *SFTPClient) ParallelFiles() int { return 4 }

func (c *SFTPClient) List(remotePath string) ([]model.FileEntry, error) {
	if c.sftpClient == nil {
		return nil, fmt.Errorf("sftp client not connected")
	}
	if remotePath == "" {
		remotePath = "."
	}

	entries, err := c.sftpClient.ReadDir(remotePath)
	if err != nil {
		return nil, err
	}

	items := make([]model.FileEntry, 0, len(entries))
	for _, entry := range entries {
		if err := ValidateEntryName(entry.Name()); err != nil {
			return nil, err
		}
		items = append(items, model.FileEntry{
			Name:     entry.Name(),
			Path:     path.Join(remotePath, entry.Name()),
			Size:     entry.Size(),
			Modified: entry.ModTime().Format("2006-01-02 15:04"),
			IsDir:    entry.IsDir(),
			Side:     "remote",
		})
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].IsDir != items[j].IsDir {
			return items[i].IsDir
		}
		return items[i].Name < items[j].Name
	})

	return items, nil
}

func (c *SFTPClient) Stat(remotePath string) (model.FileEntry, error) {
	if c.sftpClient == nil {
		return model.FileEntry{}, fmt.Errorf("sftp client not connected")
	}
	// Directory symlinks must not turn a delete into a traversal of the target.
	// A regular-file symlink can still be opened for downloading its contents.
	info, err := c.sftpClient.Lstat(remotePath)
	if err != nil {
		return model.FileEntry{}, err
	}
	return model.FileEntry{Name: info.Name(), Path: remotePath, Size: info.Size(), Modified: info.ModTime().Format("2006-01-02 15:04"), IsDir: info.IsDir(), Side: "remote"}, nil
}

func (c *SFTPClient) CurrentDir() (string, error) {
	if c.sftpClient == nil {
		return "", fmt.Errorf("sftp client not connected")
	}
	return c.sftpClient.Getwd()
}

// HomeDir 傳回登入 shell 的起始目錄。只有解析 ~ 的上傳需要，首次使用時才查詢，
// 避免每次連線都多等待一次遠端 shell 啟動。
func (c *SFTPClient) HomeDir() string {
	c.homeOnce.Do(func() { c.homeDir = c.resolveHomeDir() })
	return c.homeDir
}

func (c *SFTPClient) Upload(localPath, remotePath string, progress func(transferred int64, total int64, speedBps int64) bool) error {
	if c.sftpClient == nil {
		return fmt.Errorf("sftp client not connected")
	}

	src, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer src.Close()

	info, err := src.Stat()
	if err != nil {
		return err
	}

	dst, err := c.sftpClient.Create(remotePath)
	if err != nil {
		return err
	}
	transferred, copyErr := io.Copy(dst, newProgressReader(src, info.Size(), progress))
	if copyErr != nil {
		// 並行寫入失敗時，較後面的區塊可能已寫入而留下空洞，只保留確定連續的內容。
		if offset, err := dst.Seek(0, io.SeekCurrent); err == nil {
			_ = dst.Truncate(offset)
		}
	}
	closeErr := dst.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if transferred != info.Size() {
		return fmt.Errorf("SFTP upload size mismatch: got %d, expected %d", transferred, info.Size())
	}
	return nil
}

func (c *SFTPClient) Download(remotePath string, destination io.Writer, progress func(transferred int64, total int64, speedBps int64) bool) error {
	if c.sftpClient == nil {
		return fmt.Errorf("sftp client not connected")
	}

	src, err := c.sftpClient.Open(remotePath)
	if err != nil {
		return err
	}

	info, err := src.Stat()
	if err != nil {
		_ = src.Close()
		return err
	}
	transferred, copyErr := io.Copy(newProgressWriter(destination, info.Size(), progress), src)
	closeErr := src.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if transferred != info.Size() {
		return fmt.Errorf("SFTP download size mismatch: got %d, expected %d", transferred, info.Size())
	}
	return nil
}

func (c *SFTPClient) Mkdir(remotePath string) error {
	if c.sftpClient == nil {
		return fmt.Errorf("sftp client not connected")
	}
	return c.sftpClient.Mkdir(remotePath)
}

func (c *SFTPClient) Remove(remotePath string) error {
	if c.sftpClient == nil {
		return fmt.Errorf("sftp client not connected")
	}
	return c.sftpClient.Remove(remotePath)
}

func (c *SFTPClient) Rename(oldPath, newPath string) error {
	if c.sftpClient == nil {
		return fmt.Errorf("sftp client not connected")
	}
	return c.sftpClient.Rename(oldPath, newPath)
}

func (c *SFTPClient) RemoveDir(remotePath string) error {
	if c.sftpClient == nil {
		return fmt.Errorf("sftp client not connected")
	}
	return c.sftpClient.RemoveDirectory(remotePath)
}

func (c *SFTPClient) Close() error {
	// 先關閉 SSH。SFTP 的關閉會等待伺服器結束工作階段，線路失效時將無法返回。
	var err error
	if c.sshClient != nil {
		err = c.sshClient.Close()
	}
	if c.sftpClient != nil {
		_ = c.sftpClient.Close()
	}
	return err
}

func (c *SFTPClient) resolveHomeDir() string {
	if c.sshClient == nil {
		return ""
	}
	result := make(chan string, 1)
	go func() {
		session, err := c.sshClient.NewSession()
		if err != nil {
			result <- ""
			return
		}
		defer session.Close()
		output, err := session.Output("pwd")
		if err != nil {
			output = nil
		}
		result <- strings.TrimSpace(string(output))
	}()
	// 只開放 SFTP 的伺服器可能不回應命令；逾時只放棄查詢，等待中的工作在連線關閉時結束。
	select {
	case home := <-result:
		return home
	case <-time.After(homeDirTimeout):
		return ""
	}
}
