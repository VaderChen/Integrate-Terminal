# Integrate Terminal（IntegTERM）

IntegTERM 是 macOS 的站台連線工具，整合 SSH／Telnet 終端與 SFTP／FTP 檔案傳輸。

## 下載與安裝

- 系統需求：macOS 13 或更新版本、Apple Silicon（arm64）。
- 從 [GitHub Releases](https://github.com/VaderChen/Integrate-Terminal/releases/latest) 下載最新正式版 DMG，開啟後將 IntegTERM 拖入「應用程式」。Release 附有 `SHA256SUMS.txt` 供下載校驗。
- 已安裝的使用者可在 IntegTERM 的「關於」頁面檢查更新。

## 最新版本：1.26.1230（Build 0913）

本版包含下列更新，詳見[發行說明](doc/release_1.26.1230.0913.md)。

- AI 工具透過 MCP 或 REST API 連線時，只需提供站台識別碼，由 IntegTERM 套用已儲存的登入，不必先取得密碼。
- MCP 與 REST API 的分頁回應不再包含密碼與 PPK 密語。

## 文件

- [版本發布與下載](https://github.com/VaderChen/Integrate-Terminal/releases)
- [開發與維護指南](doc/developer.md)
