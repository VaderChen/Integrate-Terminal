package transport

import (
	"archive/tar"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"IntegTERM/internal/sshtest"
)

// 共用資料夾以 setgid 維持群組；以 root 解開時 tar 會直接套用記錄的權限，因此必須包含它。
func TestArchiveModesFollowRemoteAccount(t *testing.T) {
	server := sshtest.NewServer(t, false)
	server.RunCommands.Store(true)
	client, _ := connectSFTPServer(t, server, 0)
	for _, test := range []struct {
		name, setup string
		want        ArchiveModes
	}{
		{"private", "umask 077; ", ArchiveModes{Directory: 0o700, File: 0o600}},
		{"shared", "umask 002; ", ArchiveModes{Directory: 0o2775, File: 0o664}},
	} {
		t.Run(test.name, func(t *testing.T) {
			server.Rewrite = func(command string) string {
				if test.name == "shared" {
					command = strings.Replace(command, `[ -n "$stage" ]`, `chmod g+s "$stage"; [ -n "$stage" ]`, 1)
				}
				return test.setup + command
			}
			var got ArchiveModes
			err := client.UploadArchive(filepath.Join(server.Dir, test.name), true, func() bool { return true }, func(archive *tar.Writer, modes ArchiveModes) error {
				got = modes
				return archive.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: ArchivePayload + "/", Mode: modes.Directory, Format: tar.FormatGNU})
			})
			if err != nil || got != test.want {
				t.Fatalf("權限 = %o，預期 %o（%v）", got, test.want, err)
			}
		})
	}
}

func TestArchiveRejectsUnsafeTargetsWithoutRunningCommands(t *testing.T) {
	server := sshtest.NewServer(t, false)
	server.RunCommands.Store(true)
	client, _ := connectSFTPServer(t, server, 0)
	write := func(*tar.Writer, ArchiveModes) error { t.Error("開始寫入"); return nil }
	for _, target := range []string{"", "/", "/a/..", "relative", "/a\nb", "/a\x00b"} {
		if err := client.UploadArchive(target, true, func() bool { return true }, write); !errors.Is(err, ErrArchiveUnsupported) {
			t.Fatalf("%q 傳回 %v", target, err)
		}
	}
	if got := server.Execs.Load(); got != 0 {
		t.Fatalf("執行了 %d 個遠端命令", got)
	}
	// 不跟隨目的地的符號連結，與逐檔上傳一致。
	if err := os.Symlink(t.TempDir(), filepath.Join(server.Dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := client.UploadArchive(filepath.Join(server.Dir, "link"), true, func() bool { return true }, write); !errors.Is(err, ErrArchiveUnsupported) {
		t.Fatalf("符號連結傳回 %v", err)
	}
}

// 本機錯誤必須原樣傳回，不能被當成遠端失敗而改用逐檔重傳。
func TestArchiveKeepsLocalErrors(t *testing.T) {
	server := sshtest.NewServer(t, false)
	server.RunCommands.Store(true)
	client, _ := connectSFTPServer(t, server, 0)
	target := filepath.Join(server.Dir, "folder")
	err := client.UploadArchive(target, true, func() bool { return true }, func(*tar.Writer, ArchiveModes) error { return fs.ErrPermission })
	if !errors.Is(err, fs.ErrPermission) || errors.Is(err, ErrArchiveFailed) {
		t.Fatalf("上傳錯誤 = %v", err)
	}
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	err = client.DownloadArchive(target, func() bool { return true }, func(*tar.Reader, func() int64) error { return fs.ErrPermission })
	if !errors.Is(err, fs.ErrPermission) || errors.Is(err, ErrArchiveFailed) {
		t.Fatalf("下載錯誤 = %v", err)
	}
}
