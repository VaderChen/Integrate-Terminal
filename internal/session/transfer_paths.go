package session

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"IntegTERM/internal/model"
	"IntegTERM/internal/transport"
)

func (m *Manager) uploadPathWithQueue(client transport.Client, localPath, remotePath, displayPath string, slots chan struct{}) error {
	return m.uploadPathWithAncestors(client, localPath, remotePath, displayPath, "", nil, slots)
}

func (m *Manager) uploadPathWithAncestors(client transport.Client, localPath, remotePath, displayPath, parentID string, ancestors []os.FileInfo, slots chan struct{}) (err error) {
	itemID := m.addChildTransfer(displayPath, "upload", parentID)
	defer func() { m.finishPathTransfer(itemID, err) }()
	if !m.awaitTransferActive(itemID, 0) {
		return transport.ErrTransferCancelled
	}
	info, err := os.Stat(localPath)
	if err != nil {
		return err
	}
	if info.IsDir() {
		for _, ancestor := range ancestors {
			if os.SameFile(info, ancestor) {
				return fmt.Errorf("upload directory cycle: %s", localPath)
			}
		}
		if parentID == "" {
			if handled, err := m.uploadFolderArchive(client, itemID, localPath, remotePath, displayPath); handled {
				return err
			}
		}
		// 子項可能並行處理，不能共用可再擴充的底層陣列。
		ancestors = append(slices.Clip(ancestors), info)
		if err := client.Mkdir(remotePath); err != nil && !remoteDirectoryExists(client, remotePath) {
			return err
		}
		entries, err := os.ReadDir(localPath)
		if err != nil {
			return err
		}
		batch := fileBatch{slots: slots}
		for _, entry := range entries {
			if !m.awaitTransferActive(itemID, m.transferProgress(itemID)) {
				err = transport.ErrTransferCancelled
				break
			}
			if isHiddenName(entry.Name()) {
				continue
			}
			childPath := filepath.Join(localPath, entry.Name())
			upload := func(slots chan struct{}) error {
				return m.uploadPathWithAncestors(client, childPath, path.Join(remotePath, entry.Name()), filepath.ToSlash(filepath.Join(displayPath, entry.Name())), itemID, ancestors, slots)
			}
			if isLocalDirectory(childPath) {
				err = upload(slots)
			} else {
				err = batch.add(entry.Name(), func() error { return upload(nil) })
			}
			if err != nil {
				break
			}
		}
		if err := batch.wait(err); err != nil {
			return err
		}
	} else {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("upload source is not a regular file: %s", localPath)
		}
		if err := client.Upload(localPath, remotePath, m.pathTransferProgress(itemID)); err != nil {
			return err
		}
	}
	if !m.awaitTransferActive(itemID, m.transferProgress(itemID)) {
		return transport.ErrTransferCancelled
	}
	m.addLog(fmt.Sprintf("已上傳: %s", displayPath), "done")
	return nil
}

func isLocalDirectory(name string) bool {
	info, err := os.Stat(name)
	return err == nil && info.IsDir()
}

func (m *Manager) downloadPathWithQueue(client transport.Client, remotePath, localPath, displayPath string, knownEntry *model.FileEntry, slots chan struct{}) error {
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(filepath.Dir(localPath))
	if err != nil {
		return err
	}
	defer root.Close()
	return m.downloadPathWithParent(client, remotePath, root, filepath.Base(localPath), displayPath, "", knownEntry, slots)
}

func (m *Manager) downloadPathWithParent(client transport.Client, remotePath string, root *os.Root, relativePath, displayPath, parentID string, knownEntry *model.FileEntry, slots chan struct{}) (err error) {
	itemID := m.addChildTransfer(displayPath, "download", parentID)
	defer func() { m.finishPathTransfer(itemID, err) }()
	if !m.awaitTransferActive(itemID, 0) {
		return transport.ErrTransferCancelled
	}
	var entry model.FileEntry
	if knownEntry != nil {
		entry = *knownEntry
	} else {
		entry, err = client.Stat(remotePath)
		if err != nil {
			return err
		}
	}
	if entry.IsDir {
		if parentID == "" {
			if handled, err := m.downloadFolderArchive(client, itemID, remotePath, root, relativePath, displayPath, slots); handled {
				return err
			}
		}
		entries, err := client.List(remotePath)
		if err != nil {
			return err
		}
		// Validate the complete listing before creating anything from that response.
		for _, child := range entries {
			if err := transport.ValidateEntryName(child.Name); err != nil {
				return err
			}
		}
		if err := root.MkdirAll(relativePath, 0o755); err != nil {
			return err
		}
		batch := fileBatch{slots: slots}
		for _, child := range entries {
			if !m.awaitTransferActive(itemID, m.transferProgress(itemID)) {
				err = transport.ErrTransferCancelled
				break
			}
			download := func(slots chan struct{}) error {
				return m.downloadPathWithParent(client, path.Join(remotePath, child.Name), root, filepath.Join(relativePath, child.Name), filepath.ToSlash(filepath.Join(displayPath, child.Name)), itemID, &child, slots)
			}
			if child.IsDir {
				err = download(slots)
			} else {
				err = batch.add(child.Name, func() error { return download(nil) })
			}
			if err != nil {
				break
			}
		}
		if err := batch.wait(err); err != nil {
			return err
		}
	} else {
		if err := downloadFile(root, relativePath, parentID != "", func(destination io.Writer) error {
			if !m.awaitTransferActive(itemID, 0) {
				return transport.ErrTransferCancelled
			}
			if err := client.Download(remotePath, destination, m.pathTransferProgress(itemID)); err != nil {
				return err
			}
			// Cancellation or pause arriving with the final bytes must be observed before
			// replacing the user's existing file.
			if !m.awaitTransferActive(itemID, m.transferProgress(itemID)) {
				return transport.ErrTransferCancelled
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if !m.awaitTransferActive(itemID, m.transferProgress(itemID)) {
		return transport.ErrTransferCancelled
	}
	m.addLog(fmt.Sprintf("已下載: %s", displayPath), "done")
	return nil
}

func (m *Manager) pathTransferProgress(itemID string) func(int64, int64, int64) bool {
	return func(transferred, total, speedBps int64) bool {
		progress := 0
		if total > 0 {
			progress = int((transferred * 100) / total)
		}
		if !m.awaitTransferActive(itemID, progress) {
			return false
		}
		m.updateTransfer(itemID, progress, speedBps, "running")
		return !m.isTransferCancelled(itemID)
	}
}

func (m *Manager) finishPathTransfer(itemID string, err error) {
	if errors.Is(err, transport.ErrTransferCancelled) || m.isTransferCancelled(itemID) {
		m.updateTransfer(itemID, m.transferProgress(itemID), 0, "cancelled")
	} else if err != nil {
		m.updateTransfer(itemID, m.transferProgress(itemID), 0, "failed")
		m.addLog(fmt.Sprintf("傳輸失敗: %v", err), "failed")
	} else {
		m.updateTransfer(itemID, 100, 0, "done")
	}
}

func remoteDirectoryExists(client transport.Client, remotePath string) bool {
	if strings.TrimSpace(remotePath) == "" {
		return false
	}
	entry, err := client.Stat(remotePath)
	return err == nil && entry.IsDir
}

// deleteRequests 是刪除時同時等待回應的要求數。刪除不占用檔案控制代碼，可以多於傳輸的檔案數。
const deleteRequests = 16

// deleteRemotePathRecursive 先列出整個目錄樹，再刪除檔案，最後由深至淺刪除目錄。
// 任何目錄無法列出或含有不合法名稱時，不會刪除任何內容。
func (m *Manager) deleteRemotePathRecursive(client transport.Client, remotePath string) error {
	entry, err := client.Stat(remotePath)
	if err != nil {
		return err
	}
	if !entry.IsDir {
		if err := client.Remove(remotePath); err != nil {
			return fmt.Errorf("delete remote path failed: %s: %w", remotePath, err)
		}
		return nil
	}

	slots := transferSlots(client)
	if slots != nil {
		slots = make(chan struct{}, deleteRequests)
	}
	var files []string
	levels := [][]string{{remotePath}}
	for {
		var mu sync.Mutex
		var next []string
		err := forEachRemotePath(slots, levels[len(levels)-1], func(directory string) error {
			entries, err := client.List(directory)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				if err := transport.ValidateEntryName(entry.Name); err != nil {
					return err
				}
			}
			mu.Lock()
			defer mu.Unlock()
			for _, entry := range entries {
				if entry.IsDir {
					next = append(next, path.Join(directory, entry.Name))
				} else {
					files = append(files, path.Join(directory, entry.Name))
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		if len(next) == 0 {
			break
		}
		levels = append(levels, next)
	}

	if err := forEachRemotePath(slots, files, client.Remove); err != nil {
		return err
	}
	removeDirectory := client.Remove
	if remover, ok := client.(interface{ RemoveDir(string) error }); ok {
		removeDirectory = remover.RemoveDir
	}
	for _, directories := range slices.Backward(levels) {
		if err := forEachRemotePath(slots, directories, func(directory string) error {
			if err := removeDirectory(directory); err != nil {
				return fmt.Errorf("delete remote path failed: %s: %w", directory, err)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// forEachRemotePath 以 slots 限制的數量並行處理互不相依的遠端路徑，並傳回第一個錯誤。
func forEachRemotePath(slots chan struct{}, paths []string, work func(string) error) error {
	batch := fileBatch{slots: slots}
	for _, remotePath := range paths {
		if err := batch.start(func() error { return work(remotePath) }); err != nil {
			break
		}
	}
	return batch.wait(nil)
}
