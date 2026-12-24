package sshutil

import (
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

// keepAlive 定義心跳間隔，以及連續幾個間隔沒有收到任何資料後判定斷線。
type keepAlive struct {
	interval  time.Duration
	maxMissed int
}

// 連線靜止約 45 至 60 秒才判定失效，保留短暫切換網路後自行恢復的機會。
var defaultKeepAlive = keepAlive{interval: 15 * time.Second, maxMissed: 2}

const (
	// 超過此時間沒有收到資料時，重用連線前先確認對方仍有回應。
	idleBeforeProbe = 20 * time.Second
	probeTimeout    = 5 * time.Second
)

// activityConn 記錄最後收到資料的時間。寫入成功只代表進入系統緩衝，不能證明對方仍在線。
type activityConn struct {
	net.Conn
	lastReceived atomic.Int64
}

func (c *activityConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.lastReceived.Store(time.Now().UnixNano())
	}
	return n, err
}

// Client 是帶有心跳與失效偵測的 SSH 連線。
type Client struct {
	*ssh.Client
	conn *activityConn
	done chan struct{}
	// answered 表示伺服器曾回覆心跳。從未回覆的舊式設備不能據此判定斷線。
	answered     atomic.Bool
	unresponsive atomic.Bool

	probeMu sync.Mutex
	probe   chan struct{}
}

func newClient(client *ssh.Client, conn *activityConn, alive keepAlive) *Client {
	c := &Client{Client: client, conn: conn, done: make(chan struct{})}
	go func() {
		_ = client.Wait()
		close(c.done)
	}()
	go c.monitor(alive)
	return c
}

// monitor 只在沒有收到資料時送出心跳。以次數而非經過時間累計，
// 系統休眠後恢復時不會因時鐘跳動立即判定斷線。
func (c *Client) monitor(alive keepAlive) {
	c.sendProbe()
	ticker := time.NewTicker(alive.interval)
	defer ticker.Stop()
	last, missed := c.conn.lastReceived.Load(), 0
	for {
		select {
		case <-c.done:
			return
		case <-ticker.C:
		}
		if received := c.conn.lastReceived.Load(); received != last {
			last, missed = received, 0
			continue
		}
		missed++
		if missed > alive.maxMissed && c.answered.Load() {
			c.abandon()
			return
		}
		c.sendProbe()
	}
}

// sendProbe 送出心跳並傳回完成通知；同時最多一個，避免失聯時累積等待中的要求。
func (c *Client) sendProbe() <-chan struct{} {
	c.probeMu.Lock()
	defer c.probeMu.Unlock()
	if c.probe != nil {
		return c.probe
	}
	probe := make(chan struct{})
	c.probe = probe
	go func() {
		// 伺服器回覆成功或不支援都代表連線正常，只有連線中斷才會傳回錯誤。
		if _, _, err := c.SendRequest("keepalive@openssh.com", true, nil); err == nil {
			c.answered.Store(true)
		}
		c.probeMu.Lock()
		c.probe = nil
		c.probeMu.Unlock()
		close(probe)
	}()
	return probe
}

// abandon 關閉失去回應的連線，讓所有等待中的操作立即返回錯誤。
func (c *Client) abandon() {
	c.unresponsive.Store(true)
	_ = c.Close()
}

// Unresponsive 回報連線是否因對方沒有回應而由本機關閉。
func (c *Client) Unresponsive() bool { return c.unresponsive.Load() }

// Alive 回報連線能否繼續使用。閒置一段時間後會先確認一次，
// 避免休眠或切換網路後，下一個操作卡在已失效的連線上。
func (c *Client) Alive() bool {
	return c.aliveAfter(idleBeforeProbe, probeTimeout)
}

func (c *Client) aliveAfter(idleLimit, timeout time.Duration) bool {
	select {
	case <-c.done:
		return false
	default:
	}
	// 使用實際時鐘，休眠時間也計入閒置；時鐘回撥則視為需要確認。
	idle := time.Now().UnixNano() - c.conn.lastReceived.Load()
	if idle >= 0 && idle < int64(idleLimit) || !c.answered.Load() {
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-c.sendProbe():
	case <-c.done:
	case <-timer.C:
		c.abandon()
		return false
	}
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

// Within 限制連線設定步驟的時間；逾時會關閉連線以中斷仍在等待的步驟。
func (c *Client) Within(limit time.Duration, setup func() error) error {
	timer := time.AfterFunc(limit, func() { _ = c.Close() })
	err := setup()
	if !timer.Stop() {
		return fmt.Errorf("SSH 伺服器在 %v 內沒有完成連線設定", limit)
	}
	return err
}
