package session

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"IntegTERM/internal/model"
	"IntegTERM/internal/sshtest"
	"IntegTERM/internal/transport"
)

// parallelClient 記錄同時進行的上傳數。
type parallelClient struct {
	transport.Client
	limit   int
	active  atomic.Int64
	peak    atomic.Int64
	uploads atomic.Int64
	upload  func(string) error
}

func (c *parallelClient) ParallelFiles() int { return c.limit }
func (c *parallelClient) Mkdir(string) error { return nil }
func (c *parallelClient) Stat(string) (model.FileEntry, error) {
	return model.FileEntry{}, os.ErrNotExist
}

func (c *parallelClient) Upload(localPath, _ string, _ func(int64, int64, int64) bool) error {
	active := c.active.Add(1)
	defer c.active.Add(-1)
	for peak := c.peak.Load(); active > peak && !c.peak.CompareAndSwap(peak, active); peak = c.peak.Load() {
	}
	c.uploads.Add(1)
	time.Sleep(5 * time.Millisecond)
	if c.upload != nil {
		return c.upload(localPath)
	}
	return nil
}

func nestedFolder(t *testing.T, directories, files int) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "資料夾")
	for d := range directories {
		dir := filepath.Join(root, fmt.Sprint(d), "內層")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for f := range files {
			for _, parent := range []string{dir, filepath.Dir(dir)} {
				if err := os.WriteFile(filepath.Join(parent, fmt.Sprintf("%d.txt", f)), fmt.Append(nil, d, "/", f), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	return root
}

func TestFolderTransferRespectsParallelLimit(t *testing.T) {
	root := nestedFolder(t, 3, 6)
	for _, tc := range []struct{ limit, peak int }{{0, 1}, {1, 1}, {4, 4}} {
		client := &parallelClient{limit: tc.limit}
		manager := NewManager()
		if err := manager.uploadPathWithQueue(client, root, "/remote", "資料夾", transferSlots(client)); err != nil {
			t.Fatal(err)
		}
		if client.uploads.Load() != 36 || int(client.peak.Load()) != tc.peak {
			t.Fatalf("上限 %d：上傳 %d 個、同時最多 %d 個", tc.limit, client.uploads.Load(), client.peak.Load())
		}
	}
}

func TestFolderTransferStopsAfterFirstFailure(t *testing.T) {
	root := nestedFolder(t, 3, 20)
	failure := errors.New("磁碟已滿")
	var once sync.Once
	client := &parallelClient{limit: 4, upload: func(string) (err error) {
		once.Do(func() { err = failure })
		return err
	}}
	manager := NewManager()
	if err := manager.uploadPathWithQueue(client, root, "/remote", "資料夾", transferSlots(client)); !errors.Is(err, failure) {
		t.Fatalf("錯誤 = %v", err)
	}
	if client.active.Load() != 0 {
		t.Fatal("返回時仍有工作在執行")
	}
	if got := client.uploads.Load(); got > 8 {
		t.Fatalf("失敗後仍開始新的檔案：共 %d 個", got)
	}
}

func TestCancellingFolderStopsParallelFiles(t *testing.T) {
	root := nestedFolder(t, 2, 20)
	manager := NewManager()
	client := &parallelClient{limit: 4}
	var once sync.Once
	client.upload = func(string) error {
		if client.uploads.Load() >= 6 {
			once.Do(func() {
				// 最舊的一筆是最上層資料夾。
				items := manager.SampleTransfers()
				manager.CancelTransfer(items[len(items)-1].ID)
			})
		}
		return nil
	}
	if err := manager.uploadPathWithQueue(client, root, "/remote", "資料夾", transferSlots(client)); !errors.Is(err, transport.ErrTransferCancelled) {
		t.Fatalf("取消結果 = %v", err)
	}
	if got := client.uploads.Load(); got > 16 {
		t.Fatalf("取消後仍上傳：共 %d 個", got)
	}
}

func TestSFTPFolderAndSelectionRoundTrip(t *testing.T) {
	server := sshtest.NewServer(t, false)
	manager, _ := connectTestTab(t, server, 0)
	root := nestedFolder(t, 3, 10)
	single := filepath.Join(t.TempDir(), "單檔.txt")
	if err := os.WriteFile(single, []byte("單檔"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := manager.UploadPaths(testTabID, []string{single, root}, server.Dir); err != nil {
		t.Fatal(err)
	}
	destination := t.TempDir()
	if err := manager.DownloadPaths(testTabID, []string{server.Dir + "/資料夾", server.Dir + "/單檔.txt"}, destination); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(destination, "單檔.txt")); err != nil || string(got) != "單檔" {
		t.Fatalf("單檔內容不正確：%q %v", got, err)
	}
	count := 0
	err := filepath.WalkDir(root, func(name string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		relative, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		want, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		got, err := os.ReadFile(filepath.Join(destination, "資料夾", relative))
		if err != nil || string(got) != string(want) {
			return fmt.Errorf("%s 內容不正確：%q %v", relative, got, err)
		}
		count++
		return nil
	})
	if err != nil || count != 60 {
		t.Fatalf("驗證 %d 個檔案：%v", count, err)
	}
	for _, item := range manager.SampleTransfers() {
		if item.Status != "done" {
			t.Fatalf("傳輸狀態不正確：%+v", item)
		}
	}
	if err := manager.DownloadPaths(testTabID, []string{server.Dir + "/不存在"}, destination); err == nil {
		t.Fatal("不存在的檔案應回報錯誤")
	}
	if items := manager.SampleTransfers(); items[0].Status != "failed" {
		t.Fatalf("失敗項目沒有列入佇列：%+v", items[0])
	}
}

func TestSameNamedFilesAreNotTransferredTogether(t *testing.T) {
	var paths []string
	for i := range 6 {
		name := filepath.Join(t.TempDir(), []string{"同名.txt", "Same.txt", "same.TXT"}[i%3])
		if err := os.WriteFile(name, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, name)
	}
	client := &parallelClient{limit: 4}
	var mu sync.Mutex
	writing := make(map[string]bool)
	var order []string
	client.upload = func(localPath string) error {
		// 遠端可能不區分大小寫，視為同一個目標。
		target := strings.ToLower(filepath.Base(localPath))
		mu.Lock()
		conflict := writing[target]
		writing[target] = true
		order = append(order, localPath)
		mu.Unlock()
		if conflict {
			return errors.New("同時寫入同一個檔案")
		}
		time.Sleep(10 * time.Millisecond)
		mu.Lock()
		delete(writing, target)
		mu.Unlock()
		return nil
	}
	manager := NewManager()
	manager.clients[testTabID] = client
	if err := manager.UploadPaths(testTabID, paths, "/remote"); err != nil {
		t.Fatal(err)
	}
	if len(order) != len(paths) {
		t.Fatalf("上傳 %d 個，預期 %d 個", len(order), len(paths))
	}
}
