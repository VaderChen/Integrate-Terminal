package app

import (
	"fmt"
	"strings"

	"IntegTERM/internal/model"
)

// storedSites 重新讀取站台檔案，讓背景服務與 MCP 使用介面剛儲存的內容。
func (a *App) storedSites() ([]model.Site, error) {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	if a.storageInitErr != nil {
		if a.store == nil {
			return nil, a.storageInitErr
		}
		if err := a.retryInitialStorageLocked(); err != nil {
			return nil, err
		}
	}
	if a.store != nil {
		if err := a.reloadSitesFromStoreLocked(); err != nil {
			return nil, fmt.Errorf("reload sites: %w", err)
		}
	}
	return append([]model.Site(nil), a.sites...), nil
}

// withSavedLogin 讓呼叫端只憑站台識別碼使用已存的登入，不必先取得密碼。
// 已附上密碼或金鑰的請求維持原樣。已存的登入只送往原本儲存的主機、連接埠與帳號。
func (a *App) withSavedLogin(site model.Site) (model.Site, error) {
	if strings.TrimSpace(site.ID) == "" || site.Password != "" || site.PPKPath != "" {
		return site, nil
	}
	sites, err := a.storedSites()
	if err != nil {
		return model.Site{}, err
	}
	for _, saved := range sites {
		if saved.ID != site.ID {
			continue
		}
		if (site.Host != "" && site.Host != saved.Host) || (site.Port != 0 && site.Port != saved.Port) ||
			(site.Username != "" && site.Username != saved.Username) {
			return model.Site{}, fmt.Errorf("saved login for site %s can only be used with its saved host, port, and username", site.ID)
		}
		if site.LocalPath != "" {
			saved.LocalPath = site.LocalPath
		}
		if site.RemotePath != "" {
			saved.RemotePath = site.RemotePath
		}
		return saved, nil
	}
	if strings.TrimSpace(site.Host) == "" {
		return model.Site{}, fmt.Errorf("saved site not found: %s", site.ID)
	}
	return site, nil
}
