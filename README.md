# Integrate Terminal（IntegTERM）

IntegTERM 是 macOS 的站台連線工具，整合 SSH／Telnet 終端與 SFTP／FTP 檔案傳輸。

## 下載與安裝

- 系統需求：macOS 13 或更新版本、Apple Silicon（arm64）。
- 從 [GitHub Releases](https://github.com/VaderChen/Integrate-Terminal/releases/latest) 下載最新正式版 DMG，開啟後將 IntegTERM 拖入「應用程式」。Release 附有 `SHA256SUMS.txt` 供下載校驗。
- 已安裝的使用者可在 IntegTERM 的「關於」頁面檢查更新。

## 最新版本：1.26.1209（Build 1020）

本版包含下列修正，詳見[發行說明](doc/release_2026-12-09.md)。

- SSH／SFTP 站台指紋不符時，會顯示伺服器提供的 SHA-256 指紋。先向站台管理員核對，再選「刪除舊指紋並重連」。取消不會變更紀錄，重連也不會自動信任新指紋。
- 在站台設定欄位內拖曳選取文字，即使在對話框外放開滑鼠，也不會誤關閉。直接點背景仍可關閉。

## 文件

- [版本發布與下載](https://github.com/VaderChen/Integrate-Terminal/releases)
- [開發與維護指南](doc/developer.md)
