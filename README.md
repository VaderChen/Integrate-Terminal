# Integrate Terminal（IntegTERM）

IntegTERM 是 macOS 的站台連線工具，整合 SSH／Telnet 終端與 SFTP／FTP 檔案傳輸。

## 下載與安裝

- 系統需求：macOS 13 或更新版本、Apple Silicon（arm64）。
- 從 [GitHub Releases](https://github.com/VaderChen/Integrate-Terminal/releases/latest) 下載最新正式版 DMG，開啟後將 IntegTERM 拖入「應用程式」。Release 附有 `SHA256SUMS.txt` 供下載校驗。
- 已安裝的使用者可在 IntegTERM 的「關於」頁面檢查更新。

## 最新版本：1.26.1224（Build 2310）

本版包含下列更新，詳見[發行說明](doc/release_1.26.1224.2310.md)。

- 透過 SFTP 傳輸資料夾時先壓縮，抵達後自動解開，大量小檔的傳輸時間大幅縮短。伺服器不支援時自動改為逐檔傳輸，也可在設定關閉。
- 檔案分頁斷線後會自動重新連線，上傳與下載中斷時自動重試。
- 修正已信任的站台被誤報指紋不符、Telnet 大量貼上時停住等問題。

## 文件

- [版本發布與下載](https://github.com/VaderChen/Integrate-Terminal/releases)
- [開發與維護指南](doc/developer.md)
