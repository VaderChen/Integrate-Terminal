package transport

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

var (
	// ErrArchiveUnsupported 表示伺服器無法以壓縮串流傳送這個資料夾，目的地沒有變更。
	ErrArchiveUnsupported = errors.New("伺服器不支援資料夾壓縮傳輸")
	// ErrArchiveFailed 表示遠端指令未能完成，例如空間不足或沒有權限。
	// 兩者都可以改用逐檔傳輸；連線中斷與使用者取消不屬於這兩種錯誤。
	ErrArchiveFailed = errors.New("遠端未完成資料夾壓縮傳輸")
)

// FolderArchiver 由能在遠端壓縮與解壓縮資料夾的傳輸實作提供。active 在使用者取消時傳回 false，
// 暫停時可以不返回；等待遠端回應的期間也會查詢。compress 為 false 時直接傳送 tar，適合無法再縮小的內容。
type FolderArchiver interface {
	UploadArchive(remotePath string, compress bool, active func() bool, write func(archive *tar.Writer, modes ArchiveModes) error) error
	DownloadArchive(remotePath string, active func() bool, read func(archive *tar.Reader, estimate func() int64) error) error
}

// ArchiveModes 是新目錄與新檔案在 tar 中的權限，與逐檔上傳時伺服器套用的結果相同。
type ArchiveModes struct {
	Directory, File int64
}

const (
	// 上傳的 tar 將內容放在 ArchivePayload 之下，最後寫入 archiveComplete。
	// 遠端看到後者才會更新目的地，因此中斷的串流不會留下不完整的資料夾。
	ArchivePayload  = "payload"
	archiveComplete = "complete"

	archiveReady   = "INTEGTERM-READY "
	archiveRefused = "INTEGTERM-REFUSED"
	archiveDone    = "INTEGTERM-DONE"
	archiveSize    = "INTEGTERM-SIZE "
	archiveExit    = "INTEGTERM-EXIT "

	archiveStartTimeout = 15 * time.Second
	archiveNoiseLimit   = 64 * 1024
	archiveWatchDelay   = 200 * time.Millisecond
)

// 指令內容固定，路徑與選項一律由標準輸入的前幾行傳入，不參與 shell 解析。
// 登入 shell 可能是 bash、zsh、fish 或 csh，因此腳本以單引號整段交給 sh，
// 內容不得含有單引號、驚嘆號或換行。
const (
	archiveTools = `for tool in tar gzip mktemp; do command -v $tool >/dev/null 2>&1 || exit 1; done; `

	uploadArchiveCommand = `sh -c '` + archiveTools +
		`IFS= read -r dest && IFS= read -r pack || exit 1; ` +
		`if [ "$pack" = tar ]; then unpack=cat; else unpack="gzip -dc"; fi; ` +
		`if [ -L "$dest" ]; then stage=; ` +
		`elif [ -d "$dest" ]; then stage=$(mktemp -d "$dest/.integterm-XXXXXXXX" 2>/dev/null); ` +
		`else stage=$(mktemp -d "${dest%/*}/.integterm-XXXXXXXX" 2>/dev/null); fi; ` +
		`[ -n "$stage" ] || { echo ` + archiveRefused + `; exit 1; }; ` +
		`clean() { rm -rf "$stage"; }; trap clean EXIT; trap "exit 1" HUP INT TERM; ` +
		`printf "` + archiveReady + `%s\n%s\n" "$(umask)" "$stage"; ` +
		`$unpack | tar -xmof - -C "$stage" || exit 1; ` +
		`[ -f "$stage/` + archiveComplete + `" ] || { echo "incomplete archive" >&2; exit 1; }; ` +
		`if [ -d "$dest" ]; then cp -R "$stage/` + ArchivePayload + `/." "$dest/"; ` +
		`else mv "$stage/` + ArchivePayload + `" "$dest"; fi || exit 1; ` +
		// 先清除再回報，畫面重新整理時才不會看到暫存目錄。
		`clean; echo ` + archiveDone + `'`

	// 照片、影片等內容無法再縮小，此時遠端的 gzip 會比網路更慢。先試壓開頭約 1 MB，
	// 節省不到一成就直接傳送 tar。大小由背景工作估算，只用於顯示進度，不延後資料傳送。
	downloadArchiveCommand = `sh -c '` + archiveTools +
		`IFS= read -r dir || exit 1; ` +
		`cd "$dir" 2>/dev/null || { echo ` + archiveRefused + `; exit 1; }; ` +
		`COPYFILE_DISABLE=1; export COPYFILE_DISABLE; ` +
		`pack="gzip -1 -c"; packed=$(tar -cf - . 2>/dev/null | head -c 1000000 2>/dev/null | gzip -1 -c | wc -c); ` +
		`[ "$packed" -gt 900000 ] && pack=cat; ` +
		`printf "` + archiveReady + `%s %s\n" "$(umask)" "$pack"; ` +
		`( printf "` + archiveSize + `%s\n" "$(du -sk . 2>/dev/null | cut -f1)" >&2 ) >/dev/null </dev/null & ` +
		`{ tar -cf - .; printf "` + archiveExit + `%s\n" $? >&2; } | $pack'`
)

// UploadArchive 將 write 產生的 tar 內容送出，由伺服器解開並放到 remotePath。
// 目的地已存在時合併內容，既有檔案以新內容覆寫並保留原本的權限。
func (c *SFTPClient) UploadArchive(remotePath string, compress bool, active func() bool, write func(archive *tar.Writer, modes ArchiveModes) error) error {
	pack := "tar"
	if compress {
		pack = "gzip"
	}
	run, umask, err := c.startArchive(uploadArchiveCommand, remotePath, pack)
	if err != nil {
		return err
	}
	defer run.watch(active)()
	return run.result(c.sendArchive(run, umask, compress, write))
}

func (c *SFTPClient) sendArchive(run *archiveRun, umask fs.FileMode, compress bool, write func(*tar.Writer, ArchiveModes) error) error {
	stage, err := run.stdout.ReadString('\n')
	if err != nil {
		return c.archiveFailure(run, err)
	}
	// 部分 NAS 的 SFTP 與 shell 使用不同的根目錄。隨機名稱的暫存目錄在兩邊都看得到，
	// 才能確定寫入的是使用者在畫面上看到的位置。
	info, err := c.sftpClient.Lstat(strings.TrimSuffix(stage, "\n"))
	if err != nil {
		if c.ConnectionLost(err) {
			return err
		}
		return ErrArchiveUnsupported
	}
	modes := ArchiveModes{Directory: int64(0o777 &^ umask), File: int64(0o666 &^ umask)}
	if info.Mode()&fs.ModeSetgid != 0 {
		// 以 root 解壓縮時 tar 會直接套用記錄的權限；共用資料夾的群組繼承必須一併寫入。
		modes.Directory |= 0o2000
	}

	// 壓縮器每次只輸出數百位元組，先合併成完整的 SSH 封包。
	output := &failureWriter{writer: run.stdin}
	buffered := bufio.NewWriterSize(output, 32*1024)
	destination, finishCompression := io.Writer(buffered), func() error { return nil }
	if compress {
		compressed, err := gzip.NewWriterLevel(buffered, gzip.BestSpeed)
		if err != nil {
			return err
		}
		destination, finishCompression = compressed, compressed.Close
	}
	archive := tar.NewWriter(destination)
	finish := func() error {
		if err := write(archive, modes); err != nil {
			return err
		}
		if err := archive.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: archiveComplete, Mode: 0o600, ModTime: time.Now(), Format: tar.FormatGNU}); err != nil {
			return err
		}
		return errors.Join(archive.Close(), finishCompression(), buffered.Flush())
	}
	if err := finish(); err != nil {
		if output.failed {
			// 伺服器提早結束，例如磁碟已滿；原因在遠端的錯誤輸出。
			return c.archiveFailure(run, err)
		}
		return err
	}
	if err := run.stdin.Close(); err != nil {
		return c.archiveFailure(run, err)
	}
	for {
		line, err := run.stdout.ReadString('\n')
		if strings.TrimSpace(line) == archiveDone {
			return nil
		}
		if err != nil {
			return c.archiveFailure(run, err)
		}
	}
}

// DownloadArchive 由伺服器壓縮 remotePath 的內容，交給 read 解讀 tar，項目名稱相對於該資料夾。
// estimate 傳回估計的總位元組數，尚未得知時為 0。符號連結保留為連結項目，不會跟隨。
func (c *SFTPClient) DownloadArchive(remotePath string, active func() bool, read func(archive *tar.Reader, estimate func() int64) error) error {
	run, _, err := c.startArchive(downloadArchiveCommand, remotePath)
	if err != nil {
		return err
	}
	defer run.watch(active)()
	return run.result(c.receiveArchive(run, remotePath, read))
}

func (c *SFTPClient) receiveArchive(run *archiveRun, remotePath string, read func(*tar.Reader, func() int64) error) error {
	input := &failureReader{reader: run.stdout}
	if !run.uncompressed {
		compressed, err := gzip.NewReader(run.stdout)
		if err != nil {
			return c.archiveFailure(run, err)
		}
		// 工作階段可能還在估算大小，不等待下一段壓縮資料或串流結束。
		compressed.Multistream(false)
		input.reader = compressed
	}
	archive := tar.NewReader(input)
	root, err := archive.Next()
	if err != nil {
		return c.archiveFailure(run, err)
	}
	if err := c.confirmArchiveRoot(root, remotePath); err != nil {
		return err
	}
	if err := read(archive, run.estimate.Load); err != nil {
		// 內容在項目中間結束時，壓縮資料本身仍可能完整。
		if input.failed || errors.Is(err, tar.ErrHeader) || errors.Is(err, io.ErrUnexpectedEOF) {
			return c.archiveFailure(run, err)
		}
		return err
	}
	// tar 的結尾早於 gzip 的校驗碼與串流結尾；讀到最後才能確認內容完整。
	if _, err := io.Copy(io.Discard, input); err != nil {
		return c.archiveFailure(run, err)
	}
	select {
	case <-run.tarExited:
	case <-run.stderrDone:
	}
	if code := run.tarExitCode(); code == "" {
		return c.archiveFailure(run, io.ErrUnexpectedEOF)
	} else if code != "exit 0" {
		return run.remoteError()
	}
	return nil
}

// confirmArchiveRoot 比對 tar 的第一個項目與 SFTP 看到的資料夾。兩者使用不同的根目錄時，
// 相同路徑可能是另一個資料夾，不能把它當成使用者選取的內容。
func (c *SFTPClient) confirmArchiveRoot(root *tar.Header, remotePath string) error {
	info, err := c.sftpClient.Stat(remotePath)
	if err != nil {
		if c.ConnectionLost(err) {
			return err
		}
		return ErrArchiveUnsupported
	}
	if root.Typeflag != tar.TypeDir || path.Clean(root.Name) != "." ||
		root.ModTime.Unix() != info.ModTime().Unix() || root.FileInfo().Mode().Perm() != info.Mode().Perm() {
		return ErrArchiveUnsupported
	}
	return nil
}

// failureWriter 與 failureReader 記錄錯誤是否來自遠端串流，用來與本機檔案的錯誤區分。
type failureWriter struct {
	writer io.Writer
	failed bool
}

func (w *failureWriter) Write(p []byte) (int, error) {
	n, err := w.writer.Write(p)
	w.failed = w.failed || err != nil
	return n, err
}

type failureReader struct {
	reader io.Reader
	failed bool
}

func (r *failureReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.failed = r.failed || (err != nil && err != io.EOF)
	return n, err
}

type archiveRun struct {
	session *ssh.Session
	stdin   io.WriteCloser
	stdout  *bufio.Reader
	// uncompressed 表示遠端判斷內容無法再縮小，直接傳送 tar。
	uncompressed bool
	estimate     atomic.Int64
	exited       chan error
	// cancelled 表示工作階段是因使用者取消而關閉，後續的讀寫錯誤都由此造成。
	cancelled atomic.Bool

	tarExited  chan struct{}
	stderrDone chan struct{}
	mu         sync.Mutex
	exitCode   string
	message    string
}

// watch 在等待遠端期間持續查詢 active，取消時關閉工作階段讓讀寫立即返回。
// 傳回的函式結束監看並關閉工作階段；不等待監看工作，因為暫停時 active 不會返回。
func (r *archiveRun) watch(active func() bool) func() {
	stop := make(chan struct{})
	go func() {
		ticker := time.NewTicker(archiveWatchDelay)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if !active() {
					r.cancelled.Store(true)
					_ = r.session.Close()
					return
				}
			}
		}
	}()
	return func() {
		close(stop)
		_ = r.session.Close()
	}
}

func (r *archiveRun) result(err error) error {
	if err != nil && r.cancelled.Load() {
		return ErrTransferCancelled
	}
	return err
}

// startArchive 啟動遠端指令並等待就緒標記。登入 shell 可能先輸出歡迎訊息，因此略過標記之前的內容。
func (c *SFTPClient) startArchive(command, remotePath string, options ...string) (*archiveRun, fs.FileMode, error) {
	if c.sshClient == nil || c.archiveUnavailable.Load() || !path.IsAbs(remotePath) || strings.ContainsAny(remotePath, "\r\n\x00") {
		return nil, 0, ErrArchiveUnsupported
	}
	remotePath = path.Clean(remotePath)
	if remotePath == "/" {
		return nil, 0, ErrArchiveUnsupported
	}

	type result struct {
		run   *archiveRun
		umask fs.FileMode
		err   error
	}
	started := make(chan result, 1)
	go func() {
		run, umask, err := c.openArchive(command, strings.Join(append([]string{remotePath}, options...), "\n")+"\n")
		started <- result{run, umask, err}
	}()
	select {
	case r := <-started:
		if r.err != nil && r.run != nil {
			_ = r.run.session.Close()
		}
		return r.run, r.umask, r.err
	case <-time.After(archiveStartTimeout):
		// 不接受指令的設備可能永遠不回應。放棄後由背景工作收尾，之後同一連線不再嘗試。
		c.archiveUnavailable.Store(true)
		go func() {
			if r := <-started; r.run != nil {
				_ = r.run.session.Close()
			}
		}()
		return nil, 0, ErrArchiveUnsupported
	}
}

func (c *SFTPClient) openArchive(command, input string) (*archiveRun, fs.FileMode, error) {
	session, err := c.sshClient.NewSession()
	if err != nil {
		return nil, 0, c.archiveRejected(err)
	}
	run := &archiveRun{session: session, tarExited: make(chan struct{}), exited: make(chan error, 1), stderrDone: make(chan struct{})}
	stdin, err := session.StdinPipe()
	if err != nil {
		return run, 0, err
	}
	stdout, err := session.StdoutPipe()
	if err != nil {
		return run, 0, err
	}
	stderr, err := session.StderrPipe()
	if err != nil {
		return run, 0, err
	}
	run.stdin, run.stdout = stdin, bufio.NewReaderSize(stdout, 64*1024)
	if err := session.Start(command); err != nil {
		return run, 0, c.archiveRejected(err)
	}
	go func() { run.exited <- session.Wait() }()
	go run.collectErrors(stderr)
	// 只開放 SFTP 的伺服器可能已經結束工作階段；寫入失敗的原因由下面的讀取結果判斷。
	_, _ = io.WriteString(stdin, input)
	for read := 0; read < archiveNoiseLimit; {
		line, err := run.stdout.ReadString('\n')
		read += len(line)
		if value, ok := strings.CutPrefix(line, archiveReady); ok {
			mask, pack, _ := strings.Cut(strings.TrimSpace(value), " ")
			run.uncompressed = pack == "cat"
			umask, parseErr := strconv.ParseUint(mask, 8, 32)
			if parseErr != nil {
				umask = 0o022
			}
			return run, fs.FileMode(umask) & fs.ModePerm, nil
		}
		if strings.HasPrefix(line, archiveRefused) {
			// 只有這個路徑不適用，其他資料夾仍可嘗試。
			return run, 0, ErrArchiveUnsupported
		}
		if err != nil {
			if c.lostAfter(run) {
				return run, 0, sftp.ErrSSHFxConnectionLost
			}
			break
		}
	}
	c.archiveUnavailable.Store(true)
	return run, 0, ErrArchiveUnsupported
}

// archiveRejected 處理伺服器拒絕執行指令的情況；連線中斷時保留原因供重連判斷。
// 伺服器直接關閉通道與連線中斷會得到相同的錯誤，因此以連線本身是否結束為準。
func (c *SFTPClient) archiveRejected(err error) error {
	var refused *ssh.OpenChannelError
	if !errors.As(err, &refused) && c.endsSoon() {
		return fmt.Errorf("%w: %v", sftp.ErrSSHFxConnectionLost, err)
	}
	c.archiveUnavailable.Store(true)
	return ErrArchiveUnsupported
}

// lostAfter 判斷串流提早結束是因為遠端指令結束，還是連線中斷。
func (c *SFTPClient) lostAfter(run *archiveRun) bool {
	var missing *ssh.ExitMissingError
	select {
	case err := <-run.exited:
		run.exited <- err
		if !errors.As(err, &missing) {
			return false
		}
	case <-time.After(2 * time.Second):
	}
	return c.endsSoon()
}

// endsSoon 判斷連線是否已中斷；連線狀態可能比操作錯誤稍晚更新。
func (c *SFTPClient) endsSoon() bool {
	select {
	case <-c.done:
		return true
	case <-time.After(time.Second):
		return false
	}
}

func (c *SFTPClient) archiveFailure(run *archiveRun, err error) error {
	if c.lostAfter(run) {
		return fmt.Errorf("%w: %v", sftp.ErrSSHFxConnectionLost, err)
	}
	select {
	case <-run.stderrDone:
	case <-time.After(time.Second):
	}
	return run.remoteError()
}

func (r *archiveRun) remoteError() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.message == "" {
		return ErrArchiveFailed
	}
	return fmt.Errorf("%w: %s", ErrArchiveFailed, r.message)
}

func (r *archiveRun) tarExitCode() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.exitCode
}

// collectErrors 持續讀取錯誤輸出，避免遠端因緩衝已滿而停住；只保留最後幾行作為錯誤說明。
func (r *archiveRun) collectErrors(stderr io.Reader) {
	defer close(r.stderrDone)
	reader := bufio.NewReaderSize(stderr, 4096)
	var recent []string
	for {
		raw, err := reader.ReadSlice('\n')
		line := strings.ToValidUTF8(strings.TrimSpace(string(raw)), "�")
		if value, ok := strings.CutPrefix(line, archiveSize); ok {
			if kilobytes, parseErr := strconv.ParseInt(strings.TrimSpace(value), 10, 64); parseErr == nil && kilobytes > 0 && kilobytes < 1<<50 {
				r.estimate.Store(kilobytes * 1024)
			}
		} else if value, ok := strings.CutPrefix(line, archiveExit); ok {
			r.mu.Lock()
			// 內容由伺服器控制，重複或空白的回報不能再次關閉通道。
			if r.exitCode == "" {
				r.exitCode = "exit " + strings.TrimSpace(value)
				close(r.tarExited)
			}
			r.mu.Unlock()
		} else if line != "" {
			recent = append(recent, line)
			if len(recent) > 3 {
				recent = recent[1:]
			}
			r.mu.Lock()
			r.message = strings.Join(recent, "; ")
			r.mu.Unlock()
		}
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			return
		}
	}
}
