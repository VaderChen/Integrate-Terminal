package session

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"IntegTERM/internal/model"
	"IntegTERM/internal/transport"
)

func (m *Manager) UploadPaths(tabID string, localPaths []string, remoteBase string) error {
	m.mu.RLock()
	client, ok := m.clients[tabID]
	m.mu.RUnlock()
	if !ok {
		return fmt.Errorf("tab not connected")
	}

	return m.uploadSelection(client, localPaths, func(localPath string, slots chan struct{}) error {
		displayPath := filepath.Base(localPath)
		if err := m.uploadPathWithQueue(client, localPath, path.Join(remoteBase, displayPath), displayPath, slots); err != nil {
			if errors.Is(err, transport.ErrTransferCancelled) {
				return nil
			}
			m.addLog(fmt.Sprintf("拖曳上傳失敗: %s", displayPath), "failed")
			return err
		}
		m.addLog(fmt.Sprintf("拖曳上傳完成: %s", displayPath), "done")
		return nil
	})
}

// uploadSelection 依序處理選取的目錄，並行處理選取的檔案；第一個錯誤會停止後續項目。
func (m *Manager) uploadSelection(client transport.Client, localPaths []string, upload func(string, chan struct{}) error) (err error) {
	slots := transferSlots(client)
	batch := fileBatch{slots: slots}
	for _, localPath := range localPaths {
		if isLocalDirectory(localPath) {
			err = upload(localPath, slots)
		} else {
			err = batch.add(filepath.Base(localPath), func() error { return upload(localPath, nil) })
		}
		if err != nil {
			break
		}
	}
	return batch.wait(err)
}

func (m *Manager) UploadPathsWithSite(site model.Site, localPaths []string, remoteBase string) error {
	client, err := m.openClient(site)
	if err != nil {
		m.addLog(fmt.Sprintf("%s 臨時連線失敗: %v", site.Name, err), "failed")
		return err
	}
	defer func() {
		_ = client.Close()
	}()

	resolvedRemoteBase := remoteBase
	currentDir, _ := client.CurrentDir()
	homeDir := currentDir
	if homeClient, ok := client.(interface{ HomeDir() string }); ok {
		if resolvedHome := homeClient.HomeDir(); strings.TrimSpace(resolvedHome) != "" {
			homeDir = resolvedHome
		}
	}
	if homeDir != "" {
		resolvedRemoteBase = resolveRemoteBasePath(homeDir, remoteBase)
	} else if currentDir != "" {
		resolvedRemoteBase = resolveRemoteBasePath(currentDir, remoteBase)
	}
	m.addLog(fmt.Sprintf("SSH 拖曳上傳目標目錄: %s", resolvedRemoteBase), "running")

	return m.uploadSelection(client, localPaths, func(localPath string, slots chan struct{}) error {
		displayPath := filepath.Base(localPath)
		targetPath := path.Join(resolvedRemoteBase, displayPath)
		m.addLog(fmt.Sprintf("SSH 拖曳上傳目標檔案: %s", targetPath), "running")
		if err := m.uploadPathWithQueue(client, localPath, targetPath, displayPath, slots); err != nil {
			if errors.Is(err, transport.ErrTransferCancelled) {
				return nil
			}
			m.addLog(fmt.Sprintf("拖曳上傳失敗: %s -> %s (%v)", displayPath, targetPath, err), "failed")
			return fmt.Errorf("upload to %s failed: %w", targetPath, err)
		}
		m.addLog(fmt.Sprintf("拖曳上傳完成: %s", displayPath), "done")
		return nil
	})
}

func resolveRemoteBasePath(currentDir string, remoteBase string) string {
	trimmed := remoteBase
	if strings.TrimSpace(trimmed) == "" {
		return currentDir
	}
	if trimmed == "~" {
		return currentDir
	}
	if strings.HasPrefix(trimmed, "~/") {
		return path.Join(currentDir, strings.TrimPrefix(trimmed, "~/"))
	}
	if strings.HasPrefix(trimmed, "/") {
		return trimmed
	}
	return path.Join(currentDir, trimmed)
}

func (m *Manager) DownloadPaths(tabID string, remotePaths []string, localBase string) error {
	m.mu.RLock()
	client, ok := m.clients[tabID]
	m.mu.RUnlock()
	if !ok {
		return fmt.Errorf("tab not connected")
	}

	slots := transferSlots(client)
	batch := fileBatch{slots: slots}
	var err error
	for _, remotePath := range remotePaths {
		displayPath := path.Base(remotePath)
		if err = transport.ValidateEntryName(displayPath); err != nil {
			break
		}
		download := func(entry *model.FileEntry, slots chan struct{}) error {
			if err := m.downloadPathWithQueue(client, remotePath, filepath.Join(localBase, displayPath), displayPath, entry, slots); err != nil {
				if errors.Is(err, transport.ErrTransferCancelled) {
					return nil
				}
				m.addLog(fmt.Sprintf("拖曳下載失敗: %s", displayPath), "failed")
				return err
			}
			m.addLog(fmt.Sprintf("拖曳下載完成: %s", displayPath), "done")
			return nil
		}
		if slots == nil {
			err = download(nil, nil)
		} else if entry, statErr := client.Stat(remotePath); statErr != nil {
			// 交由傳輸流程重新查詢，讓失敗項目照常列入傳輸佇列。
			err = download(nil, slots)
		} else if entry.IsDir {
			err = download(&entry, slots)
		} else {
			err = batch.add(displayPath, func() error { return download(&entry, nil) })
		}
		if err != nil {
			break
		}
	}
	return batch.wait(err)
}
