package aiusage

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jchv/go-webview2"
)

// stubWebView は WebView2 の生成を失敗させる（テストで本物の WebView2 を作らない）。
// 生成が呼ばれた回数を返す。
func stubWebView(t *testing.T) *atomic.Int32 {
	t.Helper()
	// ログアウトのテストでは、別の goroutine から呼ばれるので、atomic で数える（-race 対策）。
	calls := new(atomic.Int32)
	prev := newWebView
	newWebView = func(webview2.WebViewOptions) webview2.WebView { calls.Add(1); return nil }
	t.Cleanup(func() { newWebView = prev })
	resetClaudeSnapshot()
	resetCodexSnapshot()
	return calls
}

func newTestMux() *http.ServeMux {
	mux := http.NewServeMux()
	RegisterHandlers(mux)
	return mux
}

func do(mux *http.ServeMux, method, target, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestHandlersMethodGuard(t *testing.T) {
	mux := newTestMux()
	for target, wrong := range map[string]string{
		"/api/ai/usage":       http.MethodPost,
		"/api/ai/status":      http.MethodPost,
		"/api/ai/settings":    http.MethodPost,
		"/api/ai/setoption":   http.MethodGet,
		"/api/ai/provider":    http.MethodGet,
		"/api/ai/refresh":     http.MethodGet,
		"/api/ai/relogin":     http.MethodGet,
		"/api/ai/logout":      http.MethodGet,
		"/api/ai/test-notify": http.MethodGet,
		"/api/ai/open-usage":  http.MethodGet,
		"/api/ai/open-status": http.MethodGet,
	} {
		if rec := do(mux, wrong, target, ""); rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s = %d, want 405", wrong, target, rec.Code)
		}
	}
}

// OFF のうちは、外部通信や補助 WebView の操作を起こすエンドポイントを 409 で断る。
func TestHandlersRequireEnabled(t *testing.T) {
	stubWebView(t)
	withConfig(t, func(c *Settings) { c.Enabled = false })
	mux := newTestMux()
	for _, c := range []struct{ method, target string }{
		{http.MethodGet, "/api/ai/status"},
		{http.MethodPost, "/api/ai/refresh"},
		{http.MethodPost, "/api/ai/relogin?provider=claude"},
		{http.MethodPost, "/api/ai/logout?provider=claude"},
		{http.MethodPost, "/api/ai/test-notify"},
	} {
		if rec := do(mux, c.method, c.target, ""); rec.Code != http.StatusConflict {
			t.Errorf("%s %s = %d, want 409", c.method, c.target, rec.Code)
		}
	}
	// 読み取りのみのものは OFF でも応答する。
	if rec := do(mux, http.MethodGet, "/api/ai/usage", ""); rec.Code != http.StatusOK {
		t.Errorf("GET /api/ai/usage = %d, want 200", rec.Code)
	}
	if rec := do(mux, http.MethodGet, "/api/ai/settings", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"enabled":false`) {
		t.Errorf("GET /api/ai/settings = %d %s", rec.Code, rec.Body.String())
	}
}

func TestHandlersInvalidProvider(t *testing.T) {
	stubWebView(t)
	withConfig(t, func(c *Settings) { c.Enabled = true })
	mux := newTestMux()
	for _, target := range []string{
		"/api/ai/relogin", "/api/ai/relogin?provider=gemini",
		"/api/ai/logout", "/api/ai/logout?provider=",
		"/api/ai/open-usage", "/api/ai/open-usage?provider=https://evil.example/",
		"/api/ai/open-status?provider=x",
	} {
		if rec := do(mux, http.MethodPost, target, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("POST %s = %d, want 400", target, rec.Code)
		}
	}
}

// 自動で反転の間隔: 保存・矯正され、他の設定を変えても保たれ、GET /api/ai/settings で読み戻せる。
func TestSetOptionCompactRotateSeconds(t *testing.T) {
	stubWebView(t)
	withConfig(t, func(c *Settings) { *c = DefaultSettings() })
	mux := newTestMux()

	if got := snapshotConfig().CompactRotateSeconds; got != 4 {
		t.Fatalf("既定 = %d, want 4（従来の固定値）", got)
	}
	for _, c := range []struct {
		body string
		want int
	}{
		{`{"compactRotateSeconds":10}`, 10},
		{`{"compactDisplay":"rotate"}`, 10}, // 未指定のキーは変えない
		{`{"compactRotateSeconds":1}`, minRotateSeconds},
		{`{"compactRotateSeconds":9999}`, maxRotateSeconds},
		{`{"compactRotateSeconds":0}`, defaultRotateSeconds}, // 空欄の入力は既定へ
	} {
		rec := do(mux, http.MethodPost, "/api/ai/setoption", c.body)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", c.body, rec.Code, rec.Body.String())
		}
		if got := snapshotConfig().CompactRotateSeconds; got != c.want {
			t.Errorf("%s の後の CompactRotateSeconds = %d, want %d", c.body, got, c.want)
		}
	}

	do(mux, http.MethodPost, "/api/ai/setoption", `{"compactRotateSeconds":7}`)
	rec := do(mux, http.MethodGet, "/api/ai/settings", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"compactRotateSeconds":7`) {
		t.Errorf("/api/ai/settings に compactRotateSeconds が出ていない: %d %s", rec.Code, rec.Body.String())
	}
}

// 部分更新: 指定したフィールドだけが変わり、範囲外の値はサーバ側で矯正される。
func TestSetOptionPartialUpdateAndNormalize(t *testing.T) {
	stubWebView(t)
	withConfig(t, func(c *Settings) { *c = DefaultSettings() })
	mux := newTestMux()

	rec := do(mux, http.MethodPost, "/api/ai/setoption", `{"usagePollSeconds":5,"resetTimeFormat":"relative","traySplitDays":3}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("setoption = %d %s", rec.Code, rec.Body.String())
	}
	c := snapshotConfig()
	if c.UsagePollSeconds != minPollSeconds {
		t.Errorf("UsagePollSeconds = %d, want %d（下限へ矯正）", c.UsagePollSeconds, minPollSeconds)
	}
	if c.ResetTimeFormat != "relative" {
		t.Errorf("ResetTimeFormat = %q, want relative", c.ResetTimeFormat)
	}
	if c.TraySplitDays != 7 {
		t.Errorf("TraySplitDays = %d, want 7（不正値は既定へ）", c.TraySplitDays)
	}
	if c.CompactDisplay != "both" {
		t.Errorf("CompactDisplay = %q, want both（未指定は既定のまま）", c.CompactDisplay)
	}
	do(mux, http.MethodPost, "/api/ai/setoption", `{"compactDisplay":"rotate"}`)
	if got := snapshotConfig().CompactDisplay; got != "rotate" {
		t.Errorf("CompactDisplay = %q, want rotate", got)
	}
	do(mux, http.MethodPost, "/api/ai/setoption", `{"compactDisplay":"click"}`)
	if got := snapshotConfig().CompactDisplay; got != "click" {
		t.Errorf("CompactDisplay = %q, want click", got)
	}
	do(mux, http.MethodPost, "/api/ai/setoption", `{"compactDisplay":"bogus"}`)
	if got := snapshotConfig().CompactDisplay; got != "both" {
		t.Errorf("CompactDisplay = %q, want both（不正値は既定へ）", got)
	}
	if c.StatusPollSeconds != defaultPollSeconds || !c.NotifyUsage {
		t.Errorf("指定していないフィールドが変わった: %+v", c)
	}

	// 両プロバイダーを OFF にしても、最低 1 つは有効に戻る。
	do(mux, http.MethodPost, "/api/ai/setoption", `{"claudeEnabled":false,"codexEnabled":false}`)
	if c := snapshotConfig(); !c.ClaudeEnabled || c.CodexEnabled {
		t.Errorf("両方 OFF は Claude のみへ矯正されるはず: %+v", c)
	}

	if rec := do(mux, http.MethodPost, "/api/ai/setoption", `{not json`); rec.Code != http.StatusBadRequest {
		t.Errorf("壊れた JSON = %d, want 400", rec.Code)
	}
}

// ON にすると、有効なプロバイダーぶんの WebView を生成しにいく。OFF のうちは生成しない。
func TestSetOptionEnabledCreatesViews(t *testing.T) {
	calls := stubWebView(t)
	withConfig(t, func(c *Settings) { *c = DefaultSettings(); c.ClaudeSource, c.CodexSource = sourceWeb, sourceWeb })
	mux := newTestMux()

	do(mux, http.MethodPost, "/api/ai/setoption", `{"notifyUsage":false}`)
	if calls.Load() != 0 {
		t.Fatalf("OFF のうちは WebView を作らないはず: %d 回", calls.Load())
	}

	do(mux, http.MethodPost, "/api/ai/setoption", `{"enabled":true}`)
	if calls.Load() != 2 {
		t.Fatalf("ON で Claude と Codex の 2 つを作りにいくはず: %d 回", calls.Load())
	}
	if s := getUsageSnapshot(); s.AuthState != "network_error" {
		t.Errorf("生成に失敗したら network_error のはず: %+v", s)
	}

	calls.Store(0)
	do(mux, http.MethodPost, "/api/ai/setoption", `{"enabled":true,"codexEnabled":false}`)
	if calls.Load() != 1 {
		t.Fatalf("Codex を外したら Claude の 1 つだけ: %d 回", calls.Load())
	}
}

func TestSetProvider(t *testing.T) {
	stubWebView(t)
	withConfig(t, func(c *Settings) { *c = DefaultSettings() })
	mux := newTestMux()

	if rec := do(mux, http.MethodPost, "/api/ai/provider", `{"provider":"codex"}`); rec.Code != http.StatusOK {
		t.Fatalf("provider=codex = %d", rec.Code)
	}
	if c := snapshotConfig(); c.TrayProvider != "codex" {
		t.Errorf("TrayProvider = %q, want codex", c.TrayProvider)
	}
	if rec := do(mux, http.MethodPost, "/api/ai/provider", `{"provider":"gemini"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("不明なプロバイダー = %d, want 400", rec.Code)
	}
	// 無効なプロバイダーはトレイに出せない（D9）。
	withConfig(t, func(c *Settings) { c.CodexEnabled = false })
	if rec := do(mux, http.MethodPost, "/api/ai/provider", `{"provider":"codex"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("無効なプロバイダー = %d, want 400", rec.Code)
	}
}

// ログアウトは、認証データのフォルダを消し、設定が有効なら作り直す（D7。プロセスは再起動しない）。
func TestLogoutWipesDataAndRecreates(t *testing.T) {
	calls := stubWebView(t)
	root := t.TempDir()
	h := host.(*fakeHost)
	h.mu.Lock()
	prevRoot := h.root
	h.root = root
	h.mu.Unlock()
	t.Cleanup(func() { h.mu.Lock(); h.root = prevRoot; h.mu.Unlock() })
	withConfig(t, func(c *Settings) {
		*c = DefaultSettings()
		c.Enabled = true
		c.ClaudeSource, c.CodexSource = sourceWeb, sourceWeb
	})

	dir := claudeView.dataDir()
	if filepath.Dir(dir) != root {
		t.Fatalf("dataDir = %q, want under %q", dir, root)
	}
	if err := os.MkdirAll(filepath.Join(dir, "EBWebView", "Default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "EBWebView", "Default", "Cookies"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	claudeView.logout()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(dir, "EBWebView")); os.IsNotExist(err) && calls.Load() >= 1 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("ログアウトで認証データが消え、WebView を作り直すはず（生成の呼び出し %d 回）", calls.Load())
}

// ログアウトで認証データを消している間に方式を往復しても、WebView を作らない（作ると消せなくなる）。
// 消し終わったら作り直す。
func TestLogoutBlocksCreate(t *testing.T) {
	calls := stubWebView(t)
	useDataRoot(t)
	withConfig(t, func(c *Settings) {
		*c = DefaultSettings()
		c.Enabled, c.CodexEnabled, c.ClaudeSource = true, false, sourceWeb
	})
	claudeView.loggingOut.Store(true)
	Apply()
	if n := calls.Load(); n != 0 {
		t.Errorf("消している途中に WebView を作った: %d 回", n)
	}
	claudeView.loggingOut.Store(false)
	claudeView.logout()
	waitFor(t, "消し終わったら作り直すはず", func() bool { return calls.Load() == 1 && !claudeView.loggingOut.Load() })
}

// 設定画面の「確認」は、押したサービスだけを取得する。
func TestRefreshOneProvider(t *testing.T) {
	stubWebView(t)
	claude, codex := withCLI(t), withCodexCLI(t)
	mutateConfig(func(c *Settings) { c.ClaudeEnabled = true })
	resetClaudeSnapshot()
	mux := newTestMux()
	if rec := do(mux, http.MethodPost, "/api/ai/refresh?provider=codex", ""); rec.Code != http.StatusOK || len(codex.calls) == 0 || len(claude.calls) != 0 {
		t.Errorf("codex だけ: %d、codex = %q、claude = %q", rec.Code, codex.calls, claude.calls)
	}
	n := len(codex.calls)
	if rec := do(mux, http.MethodPost, "/api/ai/refresh?provider=claude", ""); rec.Code != http.StatusOK || claude.usageCalls() != 1 || len(codex.calls) != n {
		t.Errorf("claude だけ: %d、claude = %q", rec.Code, claude.calls)
	}
	if rec := do(mux, http.MethodPost, "/api/ai/refresh?provider=gemini", ""); rec.Code != http.StatusBadRequest {
		t.Errorf("不明なサービス = %d, want 400", rec.Code)
	}
	mutateConfig(func(c *Settings) { c.ClaudeEnabled = false })
	if rec := do(mux, http.MethodPost, "/api/ai/refresh?provider=claude", ""); rec.Code != http.StatusConflict {
		t.Errorf("OFF のサービス = %d, want 409", rec.Code)
	}
}
