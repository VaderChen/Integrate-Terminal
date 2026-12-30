package app

import (
	"net/http"
	"strings"

	"IntegTERM/internal/model"
)

func (a *App) handleRESTTabs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	tabs, err := a.GetTabs()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, newTabEnvelope(tabs, ""))
}

func (a *App) handleRESTCreateFileTab(w http.ResponseWriter, r *http.Request) {
	a.handleRESTTabCreateWithSite(w, r, func(site model.Site) ([]model.Tab, error) {
		site, err := a.withSavedLogin(site)
		if err != nil {
			return nil, err
		}
		return a.createFileTab(site, true)
	})
}

func (a *App) handleRESTCreateSSHTab(w http.ResponseWriter, r *http.Request) {
	a.handleRESTTabCreateWithSite(w, r, func(site model.Site) ([]model.Tab, error) {
		site, err := a.withSavedLogin(site)
		if err != nil {
			return nil, err
		}
		return a.createSSHTab(site, true)
	})
}

func (a *App) handleRESTCreateTelnetTab(w http.ResponseWriter, r *http.Request) {
	a.handleRESTTabCreateWithSite(w, r, func(site model.Site) ([]model.Tab, error) {
		return a.createTelnetTab(site, true)
	})
}

func (a *App) handleRESTTabCreateWithSite(w http.ResponseWriter, r *http.Request, create func(model.Site) ([]model.Tab, error)) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var payload struct {
		Site model.Site `json:"site"`
	}
	if err := decodeJSON(r, &payload); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	tabs, err := create(payload.Site)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, newTabEnvelope(tabs, latestSessionID(tabs)))
}

func (a *App) handleRESTCreateLocalTab(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var payload struct {
		Cwd string `json:"cwd"`
	}
	if err := decodeJSON(r, &payload); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	tabs, err := a.createLocalTerminalTab(payload.Cwd, true)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, newTabEnvelope(tabs, latestSessionID(tabs)))
}

// newTabEnvelope 回傳不含密碼與金鑰密語的分頁清單。登入可能由 App 代為套用，
// 呼叫端不應從回應取得；分頁本身仍保留登入，供斷線後重新連線。
func newTabEnvelope(tabs []model.Tab, sessionID string) tabEnvelope {
	visible := append([]model.Tab{}, tabs...)
	for i := range visible {
		visible[i].Password = ""
		visible[i].PPKPassphrase = ""
	}
	return tabEnvelope{Tabs: visible, SessionID: sessionID}
}

func latestSessionID(tabs []model.Tab) string {
	if len(tabs) == 0 {
		return ""
	}
	return tabs[len(tabs)-1].SessionID
}

func (a *App) handleRESTTabByID(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/tabs/")
	if strings.TrimSpace(id) == "" {
		writeError(w, http.StatusBadRequest, "tab id is required")
		return
	}
	tabs, err := a.CloseTab(id)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, newTabEnvelope(tabs, ""))
}
