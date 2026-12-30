package app

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strconv"
	"strings"
	"testing"

	"IntegTERM/internal/model"
	"IntegTERM/internal/sshtest"
	"IntegTERM/internal/sshutil"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func savedLoginTool(t *testing.T, name string) endpointDoc {
	t.Helper()
	endpoints := buildRESTEndpointDocs("")
	for _, operation := range buildRESTOperationDocs() {
		if operation.LogicalOperation != name {
			continue
		}
		if endpoint, ok := findMCPEndpoint(endpoints, operation); ok {
			return endpoint
		}
	}
	t.Fatalf("找不到工具 %s", name)
	return endpointDoc{}
}

func TestSavedSiteRunsCommandWithoutPassword(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	site, _ := startCommandTestServer(t, func(channel ssh.Channel, _ <-chan struct{}) {
		_, _ = channel.Write([]byte("ready"))
		_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
	})
	site.ID, site.Name, site.Protocol, site.LocalPath, site.RemotePath = "site-1", "station", "sftp", "/tmp", "/"
	shared := newAppTestStore(t.TempDir())
	if err := shared.SaveSites([]model.Site{site}); err != nil {
		t.Fatal(err)
	}
	a := regressionApp(t, shared)
	tool := savedLoginTool(t, "execute_single_ssh_command")
	run := func(target map[string]any) (string, error) {
		output, err := a.callMCPRESTTool(context.Background(), tool,
			map[string]any{"site": target, "command": "status", "timeoutSeconds": 5})
		encoded, _ := json.Marshal(output)
		if strings.Contains(string(encoded), site.Password) || (err != nil && strings.Contains(err.Error(), site.Password)) {
			t.Fatal("回應不得包含已存的密碼")
		}
		return string(encoded), err
	}

	// 已存的登入不會略過主機指紋確認。
	_, err := run(map[string]any{"id": "site-1"})
	if err == nil {
		t.Fatal("未信任的主機應先要求確認指紋")
	}
	_, details, found := strings.Cut(err.Error(), "HOST_TRUST_REQUIRED:")
	if !found {
		t.Fatalf("未信任的主機應先要求確認指紋：%v", err)
	}
	var trust sshutil.HostTrustRequiredError
	if err := json.Unmarshal([]byte(details), &trust); err != nil {
		t.Fatal(err)
	}
	if err := sshutil.ApproveHost(trust.HostPattern, trust.AuthorizedKey); err != nil {
		t.Fatal(err)
	}
	for _, target := range []map[string]any{
		{"id": "site-1"},
		{"id": "site-1", "host": site.Host, "port": site.Port, "username": site.Username},
		{"id": "site-1", "host": site.Host, "port": site.Port, "username": site.Username, "password": site.Password},
	} {
		output, err := run(target)
		if err != nil || !strings.Contains(output, `"stdout":"ready"`) || !strings.Contains(output, `"ok":true`) {
			t.Fatalf("%v：%s %v", target, output, err)
		}
	}
}

// 開啟、列出與關閉分頁都會回傳分頁清單，不得把 App 代為套用的登入交給呼叫端。
func TestSavedSiteTabsDoNotReturnLogin(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	server := sshtest.NewServer(t, false)
	host, portText, err := net.SplitHostPort(server.Addr())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	authorizedKey := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(server.HostKey)))
	if err := sshutil.ApproveHost(knownhosts.Normalize(server.Addr()), authorizedKey); err != nil {
		t.Fatal(err)
	}
	site := model.Site{ID: "site-1", Name: "station", Protocol: "sftp", Host: host, Port: port, Username: sshtest.User,
		Password: sshtest.Password, PPKPassphrase: "saved-passphrase", LocalPath: t.TempDir(), RemotePath: server.Dir}
	shared := newAppTestStore(t.TempDir())
	if err := shared.SaveSites([]model.Site{site}); err != nil {
		t.Fatal(err)
	}
	a := regressionApp(t, shared)
	call := func(name string, arguments map[string]any) string {
		t.Helper()
		output, err := a.callMCPRESTTool(context.Background(), savedLoginTool(t, name), arguments)
		if err != nil {
			t.Fatalf("%s：%v", name, err)
		}
		encoded, err := json.Marshal(output)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), site.Password) || strings.Contains(string(encoded), site.PPKPassphrase) {
			t.Fatalf("%s 的回應不得包含已存的登入", name)
		}
		return string(encoded)
	}
	target := map[string]any{"site": map[string]any{"id": "site-1"}}
	call("open_file_tab", target)
	call("open_ssh_session", target)
	if output := call("list_tabs", nil); strings.Count(output, `"siteId":"site-1"`) != 2 {
		t.Fatalf("應列出兩個分頁：%s", output)
	}
	// 只有回應移除登入；分頁本身仍須保留，才能在斷線後重新登入。
	tabs, err := a.GetTabs()
	if err != nil || len(tabs) != 2 {
		t.Fatalf("應有兩個分頁：%d %v", len(tabs), err)
	}
	for _, tab := range tabs {
		if tab.Password != site.Password || tab.PPKPassphrase != site.PPKPassphrase {
			t.Fatal("分頁應保留重新連線所需的登入")
		}
	}
	for _, tab := range tabs {
		call("close_tab", map[string]any{"id": tab.ID})
	}
}

func TestSavedLoginStaysWithItsSite(t *testing.T) {
	shared := newAppTestStore(t.TempDir())
	saved := regressionSite("site-1")
	if err := shared.SaveSites([]model.Site{saved}); err != nil {
		t.Fatal(err)
	}
	a := regressionApp(t, shared)
	for name, target := range map[string]model.Site{
		"其他主機":  {ID: "site-1", Host: "attacker.invalid"},
		"其他連接埠": {ID: "site-1", Host: saved.Host, Port: 2222},
		"其他帳號":  {ID: "site-1", Username: "root"},
		"不存在":   {ID: "site-2"},
	} {
		site, err := a.withSavedLogin(target)
		if err == nil || site.Password != "" || strings.Contains(err.Error(), saved.Password) {
			t.Fatalf("%s 不得取得已存的登入：%+v %v", name, site, err)
		}
	}
	// 未儲存的站台與自行附上登入資訊的請求維持原樣。
	for _, target := range []model.Site{
		{Host: "example.invalid", Port: 22, Username: "test"},
		{ID: "site-1", Host: "other.invalid", Port: 22, Username: "me", Password: "own"},
		{ID: "site-1", Host: "other.invalid", Port: 22, Username: "me", PPKPath: "/own.ppk"},
		{ID: "unsaved", Host: "example.invalid", Port: 22, Username: "test"},
	} {
		site, err := a.withSavedLogin(target)
		if err != nil || site.Host != target.Host || site.Password != target.Password || site.PPKPath != target.PPKPath {
			t.Fatalf("請求不應改變：%+v %v", site, err)
		}
	}
	site, err := a.withSavedLogin(model.Site{ID: "site-1", RemotePath: "/srv"})
	if err != nil || site.Password != saved.Password || site.RemotePath != "/srv" || site.LocalPath != saved.LocalPath {
		t.Fatalf("應套用已存的登入並保留指定路徑：%+v %v", site, err)
	}
}

func TestSavedLoginReportsStorageFailure(t *testing.T) {
	a := &App{storageInitErr: errors.New("saved state unavailable")}
	if _, err := a.withSavedLogin(model.Site{ID: "site-1"}); err == nil {
		t.Fatal("站台檔案無法讀取時應回報錯誤")
	}
}
