package session

import (
	"context"
	"fmt"
	"io"
	"sync"

	"IntegTERM/internal/model"
	"IntegTERM/internal/sshutil"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
)

type sshTerminalSession struct {
	inputMu        sync.Mutex
	id             string
	client         *sshutil.Client
	session        *ssh.Session
	stdin          io.WriteCloser
	lock           sync.Mutex
	outputBuffer   []byte
	outputSequence uint64
}

const (
	sshOutputBufferLimit = 128 * 1024
	// 單次讀取涵蓋一個完整 SSH 封包，大量輸出時合併成較少的畫面更新；少量輸出仍立即送出。
	terminalReadSize = 32 * 1024
)

func (m *Manager) StartSSHSession(ctx context.Context, site model.Site) (string, error) {
	sessionID := fmt.Sprintf("ssh-%s", uuid.NewString())

	client, err := sshutil.DialSite(site)
	if err != nil {
		return "", err
	}

	var sshSession *ssh.Session
	var stdin io.WriteCloser
	var stdout, stderr io.Reader
	if err := client.Within(sshutil.SetupTimeout, func() (err error) {
		sshSession, stdin, stdout, stderr, err = openSSHShell(client.Client)
		return err
	}); err != nil {
		_ = client.Close()
		return "", err
	}

	session := &sshTerminalSession{
		id:      sessionID,
		client:  client,
		session: sshSession,
		stdin:   stdin,
	}
	m.mu.Lock()
	m.sshSessions[sessionID] = session
	m.mu.Unlock()

	go m.streamSSHOutput(ctx, session, stdout)
	go m.streamSSHOutput(ctx, session, stderr)
	go m.watchSSHExit(ctx, session)

	return sessionID, nil
}

func openSSHShell(client *ssh.Client) (session *ssh.Session, stdin io.WriteCloser, stdout, stderr io.Reader, err error) {
	if session, err = client.NewSession(); err != nil {
		return
	}
	if stdin, err = session.StdinPipe(); err != nil {
		return
	}
	if stdout, err = session.StdoutPipe(); err != nil {
		return
	}
	if stderr, err = session.StderrPipe(); err != nil {
		return
	}
	if err = session.RequestPty("xterm-256color", 32, 120, ssh.TerminalModes{
		ssh.ECHO:          1,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 14400,
	}); err != nil {
		return
	}
	_ = session.Setenv("PROMPT_COMMAND", `printf '\033]9;cwd=%s\007' "$PWD"${PROMPT_COMMAND:+;$PROMPT_COMMAND}`)
	err = session.Shell()
	return
}

func (m *Manager) streamSSHOutput(ctx context.Context, session *sshTerminalSession, reader io.Reader) {
	outputEvent := "ssh:output:" + session.id
	buffer := make([]byte, terminalReadSize)
	var pending []byte
	var pendingControl []byte
	for {
		n, err := reader.Read(buffer)
		if n > 0 {
			chunk, rest := splitUTF8SafeChunk(pending, buffer[:n])
			pending = rest
			if len(chunk) > 0 {
				visibleChunk, nextPendingControl, cwdPaths := stripTerminalSignals(pendingControl, chunk)
				pendingControl = nextPendingControl
				for _, cwdPath := range cwdPaths {
					emitSessionEvent(ctx, fmt.Sprintf("ssh:cwd:%s", session.id), cwdPath)
				}
				if len(visibleChunk) == 0 {
					goto afterChunk
				}
				session.lock.Lock()
				session.outputBuffer = appendTerminalOutput(session.outputBuffer, visibleChunk)
				session.outputSequence++
				emitSessionEvent(ctx, outputEvent, string(visibleChunk), session.outputSequence)
				session.lock.Unlock()
			}
		}
	afterChunk:
		if err != nil {
			if len(pendingControl) > 0 {
				pendingControl = nil
			}
			if len(pending) > 0 {
				session.lock.Lock()
				session.outputBuffer = appendTerminalOutput(session.outputBuffer, pending)
				session.outputSequence++
				emitSessionEvent(ctx, outputEvent, string(pending), session.outputSequence)
				session.lock.Unlock()
			}
			if err != io.EOF {
				emitSessionEvent(ctx, fmt.Sprintf("ssh:error:%s", session.id), err.Error())
			}
			return
		}
	}
}

func (m *Manager) GetSSHOutputBuffer(sessionID string) string {
	if local := m.GetLocalOutputBuffer(sessionID); local != "" {
		return local
	}
	if telnet := m.GetTelnetOutputBuffer(sessionID); telnet != "" {
		return telnet
	}

	m.mu.RLock()
	session, ok := m.sshSessions[sessionID]
	m.mu.RUnlock()
	if !ok {
		return ""
	}

	session.lock.Lock()
	defer session.lock.Unlock()
	return string(session.outputBuffer)
}

func (m *Manager) watchSSHExit(ctx context.Context, session *sshTerminalSession) {
	_ = session.session.Wait()
	_ = session.client.Close()
	if session.client.Unresponsive() {
		const reason = "伺服器沒有回應，連線已中斷"
		m.addLog("SSH 終端："+reason, "failed")
		emitSessionEvent(ctx, fmt.Sprintf("ssh:error:%s", session.id), reason)
	}
	emitSessionEvent(ctx, fmt.Sprintf("ssh:closed:%s", session.id))
	m.removeSSHSession(session.id)
}

func (m *Manager) WriteSSHInput(sessionID string, data string) error {
	m.mu.RLock()
	_, hasLocal := m.localSessions[sessionID]
	_, hasTelnet := m.telnetSessions[sessionID]
	session, ok := m.sshSessions[sessionID]
	m.mu.RUnlock()
	if hasLocal {
		return m.WriteLocalInput(sessionID, data)
	}
	if hasTelnet {
		return m.WriteTelnetInput(sessionID, data)
	}
	if !ok {
		return fmt.Errorf("ssh session not found")
	}

	session.inputMu.Lock()
	defer session.inputMu.Unlock()
	_, err := session.stdin.Write([]byte(data))
	return err
}

func (m *Manager) ResizeSSHSession(sessionID string, cols uint16, rows uint16) error {
	m.mu.RLock()
	_, hasLocal := m.localSessions[sessionID]
	_, hasTelnet := m.telnetSessions[sessionID]
	session, ok := m.sshSessions[sessionID]
	m.mu.RUnlock()
	if hasLocal {
		return m.ResizeLocalSession(sessionID, cols, rows)
	}
	if hasTelnet {
		return m.ResizeTelnetSession(sessionID, cols, rows)
	}
	if !ok {
		return fmt.Errorf("ssh session not found")
	}
	return session.session.WindowChange(int(rows), int(cols))
}

func (m *Manager) CloseSSHSession(sessionID string) error {
	m.mu.RLock()
	_, hasLocal := m.localSessions[sessionID]
	_, hasTelnet := m.telnetSessions[sessionID]
	session, ok := m.sshSessions[sessionID]
	m.mu.RUnlock()
	if hasLocal {
		return m.CloseLocalSession(sessionID)
	}
	if hasTelnet {
		return m.CloseTelnetSession(sessionID)
	}
	if !ok {
		return nil
	}

	_ = session.client.Close()
	_ = session.session.Close()
	m.removeSSHSession(sessionID)
	return nil
}

func (m *Manager) removeSSHSession(sessionID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sshSessions, sessionID)
}
