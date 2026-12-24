package app

import (
	"os"
	"path/filepath"
	"testing"

	"IntegTERM/internal/store"
)

// 舊設定檔沒有這個欄位，升級後應啟用；關閉後重新載入也要維持關閉。
func TestFolderCompressionDefaultsOnAndPersists(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"theme":"dark"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	load := func() *App {
		app := newMCPWithStore(store.New(dir))
		app.ReloadConfig()
		return app
	}
	app := load()
	if !app.folderCompressionEnabled() {
		t.Fatal("舊設定檔停用了壓縮傳輸")
	}
	config := app.GetConfig()
	config.DisableFolderCompression = true
	if _, err := app.SaveConfig(config); err != nil {
		t.Fatal(err)
	}
	if app.folderCompressionEnabled() || load().folderCompressionEnabled() {
		t.Fatal("關閉設定沒有生效或沒有儲存")
	}
}
