package session

import (
	"archive/tar"
	"cmp"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"IntegTERM/internal/model"
	"IntegTERM/internal/transport"
)

const (
	archiveCopySize       = 64 * 1024
	archiveReportInterval = 200 * time.Millisecond
)

// SetFolderCompression 設定是否先壓縮再傳輸資料夾；每次傳輸開始時查詢，未設定時啟用。
func (m *Manager) SetFolderCompression(enabled func() bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.folderCompression = enabled
}

// folderArchiver 傳回可用的壓縮傳輸；已停用或傳輸協定不支援時為 nil。
func (m *Manager) folderArchiver(client transport.Client) transport.FolderArchiver {
	m.mu.RLock()
	enabled := m.folderCompression
	m.mu.RUnlock()
	if enabled != nil && !enabled() {
		return nil
	}
	archiver, _ := client.(transport.FolderArchiver)
	return archiver
}

// uploadFolderArchive 將整個資料夾壓縮成單一串流上傳，由遠端解壓縮。
// handled 為 false 時表示遠端無法使用，呼叫端應改為逐檔傳輸。
func (m *Manager) uploadFolderArchive(client transport.Client, itemID, localPath, remotePath, displayPath string) (handled bool, err error) {
	archiver := m.folderArchiver(client)
	if archiver == nil {
		return false, nil
	}
	active := m.transferActive(itemID)
	entries, total, err := collectFolderEntries(localPath, active)
	if err != nil {
		return true, err
	}
	err = archiver.UploadArchive(remotePath, compressible(entries), active, func(archive *tar.Writer, modes transport.ArchiveModes) error {
		progress := m.newArchiveProgress(itemID, func() int64 { return total })
		return writeFolderArchive(archive, modes, entries, progress)
	})
	return m.finishFolderArchive(itemID, displayPath, "上傳", len(entries), err)
}

// downloadFolderArchive 由遠端壓縮整個資料夾，在本機解壓縮。連結不包含在內容中，
// 解壓縮後以逐檔方式取得，與未壓縮時的結果相同。
func (m *Manager) downloadFolderArchive(client transport.Client, itemID, remotePath string, root *os.Root, relativePath, displayPath string, slots chan struct{}) (handled bool, err error) {
	archiver := m.folderArchiver(client)
	if archiver == nil {
		return false, nil
	}
	active := m.transferActive(itemID)
	var received receivedFolder
	err = archiver.DownloadArchive(remotePath, active, func(archive *tar.Reader, estimate func() int64) (err error) {
		progress := m.newArchiveProgress(itemID, estimate)
		received, err = readFolderArchive(archive, root, relativePath, progress)
		return err
	})
	if err == nil {
		for _, name := range received.skipped {
			m.addLog(fmt.Sprintf("已略過特殊檔案: %s", path.Join(displayPath, name)), "failed")
		}
		err = m.downloadLinkedFiles(client, itemID, remotePath, root, relativePath, displayPath, received.links, slots)
	}
	return m.finishFolderArchive(itemID, displayPath, "下載", received.entries, err)
}

func (m *Manager) finishFolderArchive(itemID, displayPath, action string, entries int, err error) (handled bool, _ error) {
	if errors.Is(err, transport.ErrArchiveUnsupported) || errors.Is(err, transport.ErrArchiveFailed) {
		m.addLog(fmt.Sprintf("%s 改用逐檔%s: %v", displayPath, action, err), "running")
		m.updateTransfer(itemID, 0, 0, "running")
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if !m.transferActive(itemID)() {
		return true, transport.ErrTransferCancelled
	}
	m.addLog(fmt.Sprintf("已壓縮%s資料夾: %s（%d 個項目）", action, displayPath, entries), "done")
	return true, nil
}

func (m *Manager) downloadLinkedFiles(client transport.Client, itemID, remotePath string, root *os.Root, relativePath, displayPath string, links []string, slots chan struct{}) error {
	batch := fileBatch{slots: slots}
	var err error
	for _, name := range links {
		entry := model.FileEntry{Name: path.Base(name)}
		if err = batch.add(name, func() error {
			return m.downloadPathWithParent(client, path.Join(remotePath, name), root, filepath.Join(relativePath, filepath.FromSlash(name)), path.Join(displayPath, name), itemID, &entry, nil)
		}); err != nil {
			break
		}
	}
	return batch.wait(err)
}

func (m *Manager) transferActive(itemID string) func() bool {
	return func() bool { return m.awaitTransferActive(itemID, m.transferProgress(itemID)) }
}

type folderEntry struct {
	source string // 本機路徑
	name   string // 相對於資料夾的路徑，根目錄為空字串
	size   int64
	dir    bool
}

// collectFolderEntries 依逐檔上傳的規則列出內容：略過隱藏項目、跟隨連結，並拒絕循環與特殊檔案。
func collectFolderEntries(localPath string, active func() bool) (entries []folderEntry, total int64, err error) {
	var walk func(source, name string, ancestors []os.FileInfo) error
	walk = func(source, name string, ancestors []os.FileInfo) error {
		info, err := os.Stat(source)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			if !info.Mode().IsRegular() {
				return fmt.Errorf("upload source is not a regular file: %s", source)
			}
			entries = append(entries, folderEntry{source: source, name: name, size: info.Size()})
			total += info.Size()
			return nil
		}
		if !active() {
			return transport.ErrTransferCancelled
		}
		if slices.ContainsFunc(ancestors, func(ancestor os.FileInfo) bool { return os.SameFile(info, ancestor) }) {
			return fmt.Errorf("upload directory cycle: %s", source)
		}
		ancestors = append(ancestors, info)
		entries = append(entries, folderEntry{source: source, name: name, dir: true})
		children, err := os.ReadDir(source)
		if err != nil {
			return err
		}
		for _, child := range children {
			if isHiddenName(child.Name()) {
				continue
			}
			if err := walk(filepath.Join(source, child.Name()), path.Join(name, child.Name()), ancestors); err != nil {
				return err
			}
		}
		return nil
	}
	err = walk(localPath, "", nil)
	return entries, total, err
}

// compressible 抽樣最大的檔案，判斷壓縮能否節省至少一成。照片、影片與壓縮檔占多數時，
// 壓縮只會增加兩端的運算；總量很小時不值得抽樣，直接壓縮。
func compressible(entries []folderEntry) bool {
	const samples, sampleSize = 16, 64 * 1024
	largest := slices.DeleteFunc(slices.Clone(entries), func(entry folderEntry) bool { return entry.size < sampleSize })
	slices.SortFunc(largest, func(a, b folderEntry) int { return cmp.Compare(b.size, a.size) })
	largest = largest[:min(len(largest), samples)]

	var read, packed int64
	compressed, err := gzip.NewWriterLevel(writerFunc(func(p []byte) (int, error) {
		packed += int64(len(p))
		return len(p), nil
	}), gzip.BestSpeed)
	if err != nil {
		return true
	}
	for _, entry := range largest {
		file, err := os.Open(entry.source)
		if err != nil {
			continue // 傳輸時會回報無法讀取的檔案。
		}
		n, _ := io.Copy(compressed, io.NewSectionReader(file, (entry.size-sampleSize)/2, sampleSize))
		read += n
		_ = file.Close()
	}
	_ = compressed.Close()
	return packed*10 <= read*9 || read == 0
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func writeFolderArchive(archive *tar.Writer, modes transport.ArchiveModes, entries []folderEntry, progress *archiveProgress) error {
	buffer := make([]byte, archiveCopySize)
	modified := time.Now()
	for _, entry := range entries {
		// GNU 格式的長檔名與非 ASCII 檔名可由 GNU tar、bsdtar 與 BusyBox 讀取。
		header := &tar.Header{Name: path.Join(transport.ArchivePayload, entry.name), ModTime: modified, Format: tar.FormatGNU}
		if entry.dir {
			header.Typeflag, header.Name, header.Mode = tar.TypeDir, header.Name+"/", modes.Directory
			if err := archive.WriteHeader(header); err != nil {
				return err
			}
			continue
		}
		header.Typeflag, header.Size, header.Mode = tar.TypeReg, entry.size, modes.File
		if err := writeArchiveFile(archive, header, entry.source, progress, buffer); err != nil {
			return err
		}
	}
	return nil
}

func writeArchiveFile(archive *tar.Writer, header *tar.Header, source string, progress *archiveProgress, buffer []byte) error {
	file, err := os.Open(source)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := archive.WriteHeader(header); err != nil {
		return err
	}
	written, err := io.CopyBuffer(io.MultiWriter(archive, progress), io.LimitReader(file, header.Size), buffer)
	if err != nil {
		return err
	}
	if written != header.Size {
		return fmt.Errorf("upload source changed during transfer: %s", source)
	}
	return progress.check()
}

type receivedFolder struct {
	entries int
	links   []string
	skipped []string
}

func readFolderArchive(archive *tar.Reader, root *os.Root, relativePath string, progress *archiveProgress) (received receivedFolder, err error) {
	if err := root.MkdirAll(relativePath, 0o755); err != nil {
		return received, err
	}
	buffer := make([]byte, archiveCopySize)
	for {
		header, err := archive.Next()
		if err == io.EOF {
			return received, nil
		}
		if err != nil {
			return received, err
		}
		// 名稱由伺服器控制，逐段驗證後才能與本機目的地組合。
		name := path.Clean(header.Name)
		if name == "." {
			continue
		}
		for part := range strings.SplitSeq(name, "/") {
			if err := transport.ValidateEntryName(part); err != nil {
				return received, err
			}
		}
		if err := progress.check(); err != nil {
			return received, err
		}
		target := filepath.Join(relativePath, filepath.FromSlash(name))
		switch header.Typeflag {
		case tar.TypeDir:
			err = root.MkdirAll(target, 0o755)
		case tar.TypeReg, tar.TypeGNUSparse:
			err = downloadFile(root, target, true, func(destination io.Writer) error {
				if _, err := io.CopyBuffer(io.MultiWriter(destination, progress), archive, buffer); err != nil {
					return err
				}
				// 最後一段資料到達後才取消時，也不能取代使用者既有的檔案。
				return progress.check()
			})
		case tar.TypeLink, tar.TypeSymlink:
			received.links = append(received.links, name)
		default:
			received.skipped = append(received.skipped, name)
			continue
		}
		if err != nil {
			return received, err
		}
		received.entries++
	}
}

// archiveProgress 累計已處理的檔案內容並定期回報，取消時以錯誤中斷複製。
type archiveProgress struct {
	active   func() bool
	report   func(done, speedBps int64)
	done     int64
	reported int64
	at       time.Time
}

func (m *Manager) newArchiveProgress(itemID string, total func() int64) *archiveProgress {
	report := func(done, speedBps int64) {
		// 傳完之後遠端仍要完成解壓縮，而且下載的總量只是估計，因此完成前最多顯示 99%。
		percent := 0
		if size := total(); size > 0 {
			percent = int(min(done*100/size, 99))
		}
		m.updateTransfer(itemID, percent, speedBps, "running")
	}
	report(0, 0)
	return &archiveProgress{active: m.transferActive(itemID), report: report, at: time.Now()}
}

func (p *archiveProgress) Write(data []byte) (int, error) {
	p.done += int64(len(data))
	if err := p.check(); err != nil {
		return 0, err
	}
	if elapsed := time.Since(p.at); elapsed >= archiveReportInterval {
		p.report(p.done, int64(float64(p.done-p.reported)/elapsed.Seconds()))
		p.reported, p.at = p.done, time.Now()
	}
	return len(data), nil
}

func (p *archiveProgress) check() error {
	if !p.active() {
		return transport.ErrTransferCancelled
	}
	return nil
}
