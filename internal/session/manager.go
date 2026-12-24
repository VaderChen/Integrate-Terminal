package session

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"IntegTERM/internal/model"
	"IntegTERM/internal/transport"
)

type Manager struct {
	mu                 sync.RWMutex
	clients            map[string]transport.Client
	sshSessions        map[string]*sshTerminalSession
	telnetSessions     map[string]*telnetTerminalSession
	localSessions      map[string]*localTerminalSession
	transferItems      map[string]*transferEntry
	newestTransfer     *transferEntry
	lastItemTimestamp  int64
	cancelledTransfers map[string]bool
	pausedTransfers    map[string]bool
	transferParents    map[string]string
	pauseAllTransfers  bool
	logs               []model.LogItem
	logStart           int
	eventCtx           context.Context
	stateEvents        chan struct{}
	folderCompression  func() bool
}

func NewManager() *Manager {
	manager := &Manager{
		clients:            make(map[string]transport.Client),
		sshSessions:        make(map[string]*sshTerminalSession),
		telnetSessions:     make(map[string]*telnetTerminalSession),
		localSessions:      make(map[string]*localTerminalSession),
		cancelledTransfers: make(map[string]bool),
		pausedTransfers:    make(map[string]bool),
		transferParents:    make(map[string]string),
		logs:               make([]model.LogItem, 0),
		stateEvents:        make(chan struct{}, 1),
	}
	go manager.runStateEventLoop()
	return manager
}

func (m *Manager) SetEventContext(ctx context.Context) {
	m.mu.Lock()
	m.eventCtx = ctx
	m.mu.Unlock()
}

func (m *Manager) runStateEventLoop() {
	for range m.stateEvents {
		time.Sleep(80 * time.Millisecond)
		for {
			select {
			case <-m.stateEvents:
				continue
			default:
			}
			break
		}

		m.mu.RLock()
		ctx := m.eventCtx
		if ctx == nil {
			m.mu.RUnlock()
			continue
		}
		var transfers []model.TransferItem
		if len(m.transferItems) > 0 {
			transfers = m.sampleTransfersLocked()
		}
		var logs []model.LogItem
		if len(m.logs) > 0 {
			logs = m.sampleLogsLocked()
		}
		m.mu.RUnlock()
		if ctx != nil {
			emitSessionEvent(ctx, "transfer:state", map[string]any{
				"transfers": transfers,
				"logs":      logs,
			})
		}
	}
}

func (m *Manager) notifyStateLocked() {
	// 背景服務透過 REST 讀取快照，沒有 GUI 訂閱時不必喚醒事件迴圈。
	if m.eventCtx == nil {
		return
	}
	select {
	case m.stateEvents <- struct{}{}:
	default:
	}
}

func (m *Manager) SampleLocalFiles(basePath string) []model.FileEntry {
	entries, err := os.ReadDir(basePath)
	if err != nil {
		return []model.FileEntry{}
	}

	items := make([]model.FileEntry, 0, len(entries))
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			continue
		}
		items = append(items, model.FileEntry{
			Name:     entry.Name(),
			Path:     filepath.Join(basePath, entry.Name()),
			Size:     info.Size(),
			Modified: info.ModTime().Format("2006-01-02 15:04"),
			IsDir:    entry.IsDir(),
			Side:     "local",
		})
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].IsDir != items[j].IsDir {
			return items[i].IsDir
		}
		return items[i].Name < items[j].Name
	})

	return items
}

func (m *Manager) SampleRemoteFiles(basePath string) []model.FileEntry {
	return []model.FileEntry{}
}

func (m *Manager) SampleTransfers() []model.TransferItem {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sampleTransfersLocked()
}

func (m *Manager) sampleTransfersLocked() []model.TransferItem {
	out := make([]model.TransferItem, 0, len(m.transferItems))
	for entry := m.newestTransfer; entry != nil; entry = entry.older {
		out = append(out, entry.item)
	}
	return out
}

func (m *Manager) SampleLogs() []model.LogItem {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sampleLogsLocked()
}

func (m *Manager) sampleLogsLocked() []model.LogItem {
	out := make([]model.LogItem, len(m.logs))
	for i := range m.logs {
		out[len(out)-1-i] = m.logs[(m.logStart+i)%len(m.logs)]
	}
	return out
}

func (m *Manager) AppendLog(message string, status string) {
	m.addLog(message, status)
}
