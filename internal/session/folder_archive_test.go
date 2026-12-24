package session

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"IntegTERM/internal/sshtest"
)

const awkwardName = "名稱 '單' \"雙\" $HOME `id` ; & 換\n行"

func archiveServer(t *testing.T) *sshtest.Server {
	t.Helper()
	server := sshtest.NewServer(t, false)
	server.RunCommands.Store(true)
	return server
}

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		target := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(name, "/") {
			if err := os.MkdirAll(target, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// readTree 以相對路徑列出內容，目錄以斜線結尾。
func readTree(t *testing.T, root string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	if err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == root {
			return err
		}
		relative, _ := filepath.Rel(root, name)
		if entry.IsDir() {
			tree[relative+"/"] = ""
			return nil
		}
		content, err := os.ReadFile(name)
		tree[relative] = string(content)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return tree
}

func hasLog(m *Manager, text string) bool {
	for _, item := range m.SampleLogs() {
		if strings.Contains(item.Message, text) {
			return true
		}
	}
	return false
}

func sampleTree() map[string]string {
	return map[string]string{
		"a.txt":                         "內容",
		"empty":                         "",
		"空目錄/":                          "",
		awkwardName + "/" + awkwardName: "特殊名稱",
		"-rf":                           "dash",
		strings.Repeat("長", 60) + "/檔案": "超過 100 位元組的名稱",
		"deep/a/b/c/d":                  strings.Repeat("x", 300_000),
	}
}

func withDirectories(files map[string]string) map[string]string {
	tree := map[string]string{}
	for name, content := range files {
		tree[name] = content
		for parent := filepath.Dir(strings.TrimSuffix(name, "/")); parent != "."; parent = filepath.Dir(parent) {
			tree[parent+"/"] = ""
		}
	}
	return tree
}

func TestFolderIsCompressedInBothDirections(t *testing.T) {
	server := archiveServer(t)
	manager, _ := connectTestTab(t, server, 0)
	// 頂層名稱含換行時不使用壓縮，其餘字元都不得影響遠端指令。
	folder := strings.ReplaceAll(awkwardName, "\n", "")
	source := filepath.Join(t.TempDir(), folder)
	writeTree(t, source, sampleTree())
	writeTree(t, source, map[string]string{".hidden": "不上傳", "deep/.git/config": "不上傳"})
	want := withDirectories(sampleTree())

	if err := manager.UploadPaths(testTabID, []string{source}, server.Dir); err != nil {
		t.Fatal(err)
	}
	uploaded := filepath.Join(server.Dir, folder)
	if got := readTree(t, uploaded); !reflect.DeepEqual(got, want) {
		t.Fatalf("上傳結果不符：%q", got)
	}
	if !hasLog(manager, "已壓縮上傳資料夾") {
		t.Fatal("沒有使用壓縮上傳")
	}
	// 遠端的隱藏檔與逐檔下載時一樣會一併取得。
	writeTree(t, uploaded, map[string]string{".remote-hidden": "h"})
	want[".remote-hidden"] = "h"

	destination := t.TempDir()
	if err := manager.DownloadPaths(testTabID, []string{uploaded}, destination); err != nil {
		t.Fatal(err)
	}
	if got := readTree(t, filepath.Join(destination, folder)); !reflect.DeepEqual(got, want) {
		t.Fatalf("下載結果不符：%q", got)
	}
	if !hasLog(manager, "已壓縮下載資料夾") {
		t.Fatal("沒有使用壓縮下載")
	}
	entries, err := os.ReadDir(server.Dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("遠端留下暫存內容：%v %v", entries, err)
	}
	if got := server.Execs.Load(); got != 2 {
		t.Fatalf("遠端命令執行 %d 次，預期 2 次", got)
	}
}

func TestFolderArchiveMergesLikeFileByFile(t *testing.T) {
	for _, compressed := range []bool{true, false} {
		t.Run(fmt.Sprint("compressed=", compressed), func(t *testing.T) {
			server := archiveServer(t)
			manager, _ := connectTestTab(t, server, 0)
			manager.SetFolderCompression(func() bool { return compressed })
			source := filepath.Join(t.TempDir(), "project")
			writeTree(t, source, map[string]string{"same": "new", "sub/added": "added"})
			remote := filepath.Join(server.Dir, "project")
			writeTree(t, remote, map[string]string{"same": "old", "sub/kept": "kept"})
			if err := os.Chmod(filepath.Join(remote, "same"), 0o640); err != nil {
				t.Fatal(err)
			}
			want := map[string]string{"same": "new", "sub/": "", "sub/added": "added", "sub/kept": "kept"}
			if err := manager.UploadPaths(testTabID, []string{source}, server.Dir); err != nil {
				t.Fatal(err)
			}
			if got := readTree(t, remote); !reflect.DeepEqual(got, want) {
				t.Fatalf("合併結果 = %q", got)
			}
			for name, mode := range map[string]os.FileMode{"same": 0o640, "sub/added": 0o644} {
				if info, err := os.Stat(filepath.Join(remote, name)); err != nil || info.Mode().Perm() != mode {
					t.Fatalf("%s 權限 = %v，預期 %v（%v）", name, info.Mode().Perm(), mode, err)
				}
			}

			local := t.TempDir()
			writeTree(t, local, map[string]string{"project/same": "local", "project/mine": "mine"})
			if err := os.Chmod(filepath.Join(local, "project/same"), 0o640); err != nil {
				t.Fatal(err)
			}
			want["mine"] = "mine"
			if err := manager.DownloadPaths(testTabID, []string{remote}, local); err != nil {
				t.Fatal(err)
			}
			if got := readTree(t, filepath.Join(local, "project")); !reflect.DeepEqual(got, want) {
				t.Fatalf("下載合併結果 = %q", got)
			}
			for name, mode := range map[string]os.FileMode{"same": 0o640, "sub/added": 0o600} {
				if info, err := os.Stat(filepath.Join(local, "project", name)); err != nil || info.Mode().Perm() != mode {
					t.Fatalf("本機 %s 權限 = %v，預期 %v（%v）", name, info.Mode().Perm(), mode, err)
				}
			}
			if got := hasLog(manager, "已壓縮"); got != compressed {
				t.Fatalf("使用壓縮 = %v，預期 %v", got, compressed)
			}
		})
	}
}

// 只開放 SFTP 的伺服器仍須完成傳輸，而且同一連線只嘗試一次。
func TestFolderFallsBackWithoutRemoteShell(t *testing.T) {
	server := sshtest.NewServer(t, false)
	manager, _ := connectTestTab(t, server, 0)
	source := t.TempDir()
	for _, name := range []string{"one", "two"} {
		writeTree(t, filepath.Join(source, name), map[string]string{"sub/file": name})
	}
	if err := manager.UploadPaths(testTabID, []string{filepath.Join(source, "one"), filepath.Join(source, "two")}, server.Dir); err != nil {
		t.Fatal(err)
	}
	local := t.TempDir()
	if err := manager.DownloadPaths(testTabID, []string{filepath.Join(server.Dir, "one"), filepath.Join(server.Dir, "two")}, local); err != nil {
		t.Fatal(err)
	}
	if got, want := readTree(t, local), readTree(t, source); !reflect.DeepEqual(got, want) {
		t.Fatalf("結果 = %q", got)
	}
	if got := server.Execs.Load(); got != 1 {
		t.Fatalf("嘗試壓縮 %d 次，預期 1 次", got)
	}
}

// SFTP 與 shell 的根目錄不同時，不能把 shell 看到的另一個資料夾當成使用者選取的內容。
func TestFolderFallsBackWhenShellSeesAnotherDirectory(t *testing.T) {
	server := archiveServer(t)
	manager, _ := connectTestTab(t, server, 0)
	writeTree(t, server.Dir, map[string]string{"real/file": "real", "other/file": "other"})
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(server.Dir, "other"), old, old); err != nil {
		t.Fatal(err)
	}
	server.Rewrite = func(command string) string {
		return "cd() { command cd " + filepath.Join(server.Dir, "other") + "; }; mktemp() { command mktemp -d " + t.TempDir() + "/stage-XXXXXX | sed s/stage/hidden/; }; " + strings.TrimSuffix(strings.TrimPrefix(command, "sh -c '"), "'")
	}
	local := t.TempDir()
	if err := manager.DownloadPaths(testTabID, []string{filepath.Join(server.Dir, "real")}, local); err != nil {
		t.Fatal(err)
	}
	if got := readTree(t, local)["real/file"]; got != "real" {
		t.Fatalf("下載到錯誤的資料夾：%q", got)
	}
	if err := manager.UploadPaths(testTabID, []string{filepath.Join(local, "real")}, filepath.Join(server.Dir, "other")); err != nil {
		t.Fatal(err)
	}
	if got := readTree(t, filepath.Join(server.Dir, "other"))["real/file"]; got != "real" {
		t.Fatalf("上傳結果 = %q", got)
	}
	if hasLog(manager, "已壓縮") {
		t.Fatal("路徑不一致時仍使用壓縮傳輸")
	}
}

func TestFolderArchiveRestartsAfterDrop(t *testing.T) {
	shortenRetryDelay(t, 10*time.Millisecond)
	server := archiveServer(t)
	manager, link := connectTestTab(t, server, 20*time.Millisecond)
	source := filepath.Join(t.TempDir(), "big")
	noise := make([]byte, 6<<20)
	state := uint32(1)
	for i := range noise {
		state = state*1664525 + 1013904223
		noise[i] = byte(state >> 24)
	}
	writeTree(t, source, map[string]string{"first": "1", "noise": string(noise), "z/last": "2"})
	before := link.Sent()
	go func() {
		for link.Sent()-before < 1<<20 {
			time.Sleep(time.Millisecond)
		}
		link.Drop()
	}()
	if err := manager.UploadPaths(testTabID, []string{source}, server.Dir); err != nil {
		t.Fatal(err)
	}
	want := readTree(t, source)
	if got := readTree(t, filepath.Join(server.Dir, "big")); !reflect.DeepEqual(got, want) {
		t.Fatal("重試後的上傳內容不符")
	}
	if server.Connections.Load() != 2 || !hasLog(manager, "已壓縮上傳資料夾") {
		t.Fatalf("連線 %d 次，沒有以壓縮方式重試", server.Connections.Load())
	}

	local := t.TempDir()
	go func() {
		for {
			if info, err := os.Stat(filepath.Join(local, "big", "first")); err == nil && info.Size() == 1 {
				link.Drop()
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	if err := manager.DownloadPaths(testTabID, []string{filepath.Join(server.Dir, "big")}, local); err != nil {
		t.Fatal(err)
	}
	if got := readTree(t, filepath.Join(local, "big")); !reflect.DeepEqual(got, want) {
		t.Fatal("重試後的下載內容不符")
	}
	if server.Connections.Load() != 3 {
		t.Fatalf("連線 %d 次，預期 3 次", server.Connections.Load())
	}
}

func TestCancelledFolderArchiveLeavesDestinationUntouched(t *testing.T) {
	server := archiveServer(t)
	manager, link := connectTestTab(t, server, 40*time.Millisecond)
	source := filepath.Join(t.TempDir(), "big")
	writeTree(t, source, map[string]string{"file": "new", "z": string(bytes.Repeat(testPayload(1<<20), 40))})
	writeTree(t, server.Dir, map[string]string{"big/file": "old"})
	before := link.Sent()
	go func() {
		for link.Sent()-before < 100_000 {
			time.Sleep(time.Millisecond)
		}
		for _, item := range manager.SampleTransfers() {
			manager.CancelTransfer(item.ID)
		}
	}()
	if err := manager.UploadPaths(testTabID, []string{source}, server.Dir); err != nil {
		t.Fatal(err)
	}
	// 遠端指令在輸入結束後自行清除暫存目錄。
	deadline := time.Now().Add(10 * time.Second)
	for {
		got := readTree(t, filepath.Join(server.Dir, "big"))
		if reflect.DeepEqual(got, map[string]string{"file": "old"}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("取消後的目的地有 %d 個項目", len(got))
		}
		time.Sleep(20 * time.Millisecond)
	}
	if hasLog(manager, "改用逐檔") || hasLog(manager, "已壓縮") {
		t.Fatal("取消後仍繼續傳輸")
	}
}

// 遠端沒有回應時，取消也必須立即生效。
func TestCancelWhileRemoteIsFinishing(t *testing.T) {
	server := archiveServer(t)
	manager, _ := connectTestTab(t, server, 0)
	server.Rewrite = func(command string) string {
		return strings.Replace(command, "$unpack |", "sleep 30; $unpack |", 1)
	}
	source := filepath.Join(t.TempDir(), "small")
	writeTree(t, source, map[string]string{"file": "x"})
	time.AfterFunc(500*time.Millisecond, func() {
		for _, item := range manager.SampleTransfers() {
			manager.CancelTransfer(item.ID)
		}
	})
	start := time.Now()
	if err := manager.UploadPaths(testTabID, []string{source}, server.Dir); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("取消花了 %v", elapsed)
	}
}

func TestFailedRemoteExtractionFallsBackToFiles(t *testing.T) {
	server := archiveServer(t)
	manager, _ := connectTestTab(t, server, 0)
	server.Rewrite = func(command string) string {
		command = strings.Replace(command, "$unpack |", "echo no space left >&2; exit 1; $unpack |", 1)
		return strings.Replace(command, "tar -cf - .;", "tar -cf - .; (exit 2);", 1)
	}
	source := filepath.Join(t.TempDir(), "folder")
	writeTree(t, source, map[string]string{"a.txt": "a", "b/c.txt": "c"})
	if err := manager.UploadPaths(testTabID, []string{source}, server.Dir); err != nil {
		t.Fatal(err)
	}
	local := t.TempDir()
	if err := manager.DownloadPaths(testTabID, []string{filepath.Join(server.Dir, "folder")}, local); err != nil {
		t.Fatal(err)
	}
	if got, want := readTree(t, filepath.Join(local, "folder")), readTree(t, source); !reflect.DeepEqual(got, want) {
		t.Fatalf("回退後結果 = %q", got)
	}
	if !hasLog(manager, "folder 改用逐檔上傳: 遠端未完成資料夾壓縮傳輸: no space left") {
		t.Fatalf("沒有記錄失敗原因：%+v", manager.SampleLogs())
	}
}

func TestFolderArchiveResolvesLinksLikeFileByFile(t *testing.T) {
	server := archiveServer(t)
	manager, _ := connectTestTab(t, server, 0)
	writeTree(t, server.Dir, map[string]string{"outside": "outside", "folder/target": "target"})
	folder := filepath.Join(server.Dir, "folder")
	if err := errors.Join(
		os.Symlink("target", filepath.Join(folder, "link")),
		os.Symlink("../outside", filepath.Join(folder, "escape")),
		os.Link(filepath.Join(folder, "target"), filepath.Join(folder, "hard")),
		syscall.Mkfifo(filepath.Join(folder, "pipe"), 0o600),
	); err != nil {
		t.Fatal(err)
	}
	local := t.TempDir()
	if err := manager.DownloadPaths(testTabID, []string{folder}, local); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"target": "target", "hard": "target", "link": "target", "escape": "outside"}
	if got := readTree(t, filepath.Join(local, "folder")); !reflect.DeepEqual(got, want) {
		t.Fatalf("結果 = %q", got)
	}
	if info, err := os.Lstat(filepath.Join(local, "folder", "link")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("本機留下符號連結：%v %v", info, err)
	}
	if !hasLog(manager, "已略過特殊檔案: folder/pipe") {
		t.Fatal("沒有回報略過的特殊檔案")
	}
}

func TestMaliciousArchiveCannotEscapeDestination(t *testing.T) {
	server := archiveServer(t)
	manager, _ := connectTestTab(t, server, 0)
	writeTree(t, server.Dir, map[string]string{"folder/ok": "ok"})
	server.Rewrite = func(command string) string {
		return strings.Replace(command, "tar -cf - .;", "tar -cf - -P -s ,ok,../../escaped, .;", 1)
	}
	parent := t.TempDir()
	local := filepath.Join(parent, "a", "b")
	if err := manager.DownloadPaths(testTabID, []string{filepath.Join(server.Dir, "folder")}, local); err == nil || !strings.Contains(err.Error(), "invalid remote entry name") {
		t.Fatalf("接受了離開目的地的路徑：%v", err)
	}
	for name := range readTree(t, parent) {
		if strings.Contains(name, "escaped") {
			t.Fatalf("寫入目的地之外：%s", name)
		}
	}
}

func TestDeleteRemoteFolderRunsInParallel(t *testing.T) {
	server := sshtest.NewServer(t, false)
	manager, _ := connectTestTab(t, server, 20*time.Millisecond)
	files := map[string]string{"keep": "keep"}
	for i := range 200 {
		files[fmt.Sprintf("folder/%d/%d/file", i%5, i)] = "x"
	}
	writeTree(t, server.Dir, files)
	if err := os.Symlink("..", filepath.Join(server.Dir, "folder", "parent")); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := manager.DeleteRemotePath(testTabID, filepath.Join(server.Dir, "folder")); err != nil {
		t.Fatal(err)
	}
	// 200 個檔案與 206 個目錄逐一等待往返至少需要 8 秒。
	if elapsed := time.Since(start); elapsed > 6*time.Second {
		t.Fatalf("刪除花了 %v", elapsed)
	}
	if got := readTree(t, server.Dir); !reflect.DeepEqual(got, map[string]string{"keep": "keep"}) {
		t.Fatalf("刪除後剩下 %q", got)
	}
}

// 無法再縮小的內容直接傳送 tar，避免兩端的壓縮比網路更慢；內容仍須完整。
func TestIncompressibleFolderSkipsCompression(t *testing.T) {
	server := archiveServer(t)
	manager, _ := connectTestTab(t, server, 0)
	var commands atomic.Int64
	server.Rewrite = func(command string) string {
		// 以失敗的 gzip 證明沒有經過它；開頭的試壓仍需取得真實結果。
		commands.Add(1)
		return `gzip() { if [ "$1" = -1 ] && [ -z "$ready" ]; then command gzip "$@"; else echo unexpected gzip >&2; return 1; fi; }; ` +
			strings.Replace(strings.TrimSuffix(strings.TrimPrefix(command, "sh -c '"), "'"), `printf "INTEGTERM-READY`, `ready=1; printf "INTEGTERM-READY`, 1)
	}
	noise := make([]byte, 3<<20)
	if _, err := rand.Read(noise); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "media")
	writeTree(t, source, map[string]string{"a.jpg": string(noise), "readme.txt": "text"})
	if err := manager.UploadPaths(testTabID, []string{source}, server.Dir); err != nil {
		t.Fatal(err)
	}
	local := t.TempDir()
	if err := manager.DownloadPaths(testTabID, []string{filepath.Join(server.Dir, "media")}, local); err != nil {
		t.Fatal(err)
	}
	if got, want := readTree(t, filepath.Join(local, "media")), readTree(t, source); !reflect.DeepEqual(got, want) {
		t.Fatal("內容不符")
	}
	if hasLog(manager, "改用逐檔") || commands.Load() != 2 {
		t.Fatalf("沒有以 tar 串流傳輸：%+v", manager.SampleLogs())
	}
}
