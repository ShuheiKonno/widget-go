package aiusage

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeCLI は claude の代わり。呼ばれた引数を記録し、決めた応答を返す。
type fakeCLI struct {
	mu                   sync.Mutex
	version, auth, usage string
	err                  error
	calls                []string
	onUsage              func()
}

func (f *fakeCLI) run(_ string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, args[0])
	switch args[0] {
	case "--version":
		return []byte(f.version), nil
	case "auth":
		return []byte(f.auth), nil
	}
	if f.onUsage != nil {
		f.onUsage()
	}
	return []byte(f.usage), f.err
}

func (f *fakeCLI) set(change func()) { f.mu.Lock(); change(); f.mu.Unlock() }

func (f *fakeCLI) usageCalls() (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c == "-p" {
			n++
		}
	}
	return n
}

const (
	cliAuthPro = `{"loggedIn":true,"authMethod":"claude.ai","subscriptionType":"pro","email":"a@example.com"}`
	cliInit    = `{"type":"system","subtype":"init","claude_code_version":"2.1.358"}` + "\n"
	cliNoUsage = cliInit + `{"type":"assistant","message":{"content":[{"type":"text","text":"Estimated cost: $0.0000"}]}}` + "\n"
)

func cliOutput(rateLimits string) string {
	return cliInit + "壊れた行\n" + `{"type":"assistant","message":{"content":[]},"usage_report":{"session":{},"rate_limits":` + rateLimits + `}}` +
		"\n" + `{"type":"result","num_turns":0}` + "\n"
}

func cliLimits(five string) string {
	return cliOutput(`{"limits":[{"kind":"session","percent":` + five + `,"resets_at":"2099-12-28T16:00:00+00:00"},` +
		`{"kind":"weekly_all","percent":33,"resets_at":"2099-12-29T13:00:00+00:00"},` +
		`{"kind":"weekly_scoped","percent":99,"resets_at":null}],` +
		`"extra_usage":{"is_enabled":true,"monthly_limit":10000,"used_credits":250,"currency":"USD"}}`)
}

func withCLI(t *testing.T) *fakeCLI {
	t.Helper()
	f := &fakeCLI{version: "2.1.358 (Claude Code)\n", auth: cliAuthPro, usage: cliLimits("13")}
	exe := filepath.Join(t.TempDir(), "claude.exe")
	if err := os.WriteFile(exe, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	claudeCLI.starts.Wait() // 前のテストが起こした取得を、このテストの回数に数えない
	claudeCLI.mu.Lock()
	prevFind, prevRun := findClaudeCLI, runClaudeCLI
	findClaudeCLI, runClaudeCLI = func() string { return exe }, f.run
	claudeCLI.lastRun, claudeCLI.wait, claudeCLI.failures = time.Time{}, time.Time{}, 0
	claudeCLI.mu.Unlock()
	t.Cleanup(func() {
		claudeCLI.starts.Wait()
		claudeCLI.mu.Lock()
		findClaudeCLI, runClaudeCLI = prevFind, prevRun
		claudeCLI.lastRun, claudeCLI.wait, claudeCLI.failures = time.Time{}, time.Time{}, 0
		claudeCLI.mu.Unlock()
	})
	return f
}

func cliWaitUntil() time.Time {
	claudeCLI.mu.Lock()
	defer claudeCLI.mu.Unlock()
	return claudeCLI.wait
}

// allowManualCLI は「今すぐ更新」の最短間隔を過ぎたことにする。
func allowManualCLI() { claudeCLI.mu.Lock(); claudeCLI.lastRun = time.Time{}; claudeCLI.mu.Unlock() }

func cliConfig(t *testing.T) {
	t.Helper()
	withConfig(t, func(c *Settings) {
		*c = DefaultSettings()
		c.Enabled, c.CodexEnabled, c.NotifyUsage, c.NotifyOverage = true, false, false, false
	})
	resetClaudeSnapshot()
}

func TestParseCLIUsage(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	s, err := parseCLIUsage([]byte(cliLimits("13")), now)
	if err != nil || s.FiveHour.Utilization != 13 || s.SevenDay.Utilization != 33 || s.FiveHour.ResetsAt == nil || s.SevenDay.ResetsAt == nil {
		t.Fatalf("使用率 = %+v (%v)", s, err)
	}
	if o := s.Overage; o == nil || o.AmountUsed != 2.5 || *o.SpendingLimit != 100 || !o.ResetsAt.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("追加利用枠 = %+v", o)
	}
	row := `"limits":[{"kind":"session","percent":0,"resets_at":null}]`
	for name, extra := range map[string]string{
		"無効":     `{"is_enabled":false,"used_credits":1}`,
		"USD 以外": `{"is_enabled":true,"used_credits":1,"currency":"JPY"}`,
		"null":   `null`,
	} {
		if s, err := parseCLIUsage([]byte(cliOutput(`{`+row+`,"extra_usage":`+extra+`}`)), now); err != nil || s.Overage != nil || s.FiveHour.ResetsAt != nil {
			t.Errorf("%s: %+v (%v)", name, s, err)
		}
	}
	if s, err := parseCLIUsage([]byte(cliOutput(`{`+row+`,"extra_usage":{"is_enabled":true,"monthly_limit":null,"used_credits":5}}`)), now); err != nil || s.Overage == nil || s.Overage.SpendingLimit != nil {
		t.Errorf("上限の値なし: %+v (%v)", s, err)
	}
	for out, want := range map[string]string{
		cliOutput(`null`):            "",
		cliOutput(`{"limits":null}`): "",
		cliOutput(`{"limits":[]}`):   cliUnsupported,
		cliNoUsage:                   cliUnsupported,
		"":                           cliUnsupported,
	} {
		if _, err := parseCLIUsage([]byte(out), now); err == nil || err.Reason != want {
			t.Errorf("%q: err = %v, want %q", out, err, want)
		}
	}
}

// 使用量を聞く引数。どれが欠けても、利用者の環境や使用枠に影響する。
func TestClaudeUsageArgs(t *testing.T) {
	want := []string{"-p", "/usage", "--safe-mode", "--tools", "", "--model", "usage-only",
		"--output-format", "stream-json", "--verbose", "--no-session-persistence"}
	if !reflect.DeepEqual(claudeUsageArgs, want) {
		t.Errorf("引数 = %q", claudeUsageArgs)
	}
}

func TestRefreshClaudeCLIStates(t *testing.T) {
	stubWebView(t)
	for _, c := range []struct {
		name          string
		change        func(*fakeCLI)
		state, reason string
		calls         []string // 版が古いときや未ログインのときは、使用量を聞かない
	}{
		{"正常", func(*fakeCLI) {}, "ok", "", []string{"--version", "auth", "-p"}},
		{"古い", func(f *fakeCLI) { f.version = "2.1.272 (Claude Code)" }, "unavailable", cliOutdated, []string{"--version"}},
		{"版が不明", func(f *fakeCLI) { f.version = "?" }, "network_error", "", []string{"--version"}},
		{"未ログイン", func(f *fakeCLI) { f.auth = `{"loggedIn":false,"authMethod":"none"}` }, "unavailable", cliNotLoggedIn, []string{"--version", "auth"}},
		{"API キー", func(f *fakeCLI) { f.auth = `{"loggedIn":true,"authMethod":"api_key"}` }, "unavailable", cliNoPlan, []string{"--version", "auth"}},
		{"使用率なし", func(f *fakeCLI) { f.usage = cliNoUsage }, "unavailable", cliUnsupported, []string{"--version", "auth", "-p"}},
		{"取得失敗", func(f *fakeCLI) { f.usage = cliOutput(`null`) }, "network_error", "", []string{"--version", "auth", "-p"}},
		{"時間切れ", func(f *fakeCLI) { f.usage, f.err = "", context.DeadlineExceeded }, "network_error", "", []string{"--version", "auth", "-p"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := withCLI(t)
			cliConfig(t)
			c.change(f)
			refreshUsage(reasonManual)
			s := getUsageSnapshot()
			if s.AuthState != c.state || s.Reason != c.reason || !reflect.DeepEqual(f.calls, c.calls) {
				t.Errorf("状態 = %q / %q、呼び出し = %q", s.AuthState, s.Reason, f.calls)
			}
			if s.Email != "" || (c.state == "ok" && s.SubscriptionType != "Claude Pro") {
				t.Errorf("プラン = %q、メール = %q", s.SubscriptionType, s.Email)
			}
		})
	}
	t.Run("見つからない", func(t *testing.T) {
		withCLI(t)
		cliConfig(t)
		findClaudeCLI = func() string { return "" }
		refreshUsage(reasonManual)
		if s := getUsageSnapshot(); s.Reason != cliNotInstalled {
			t.Errorf("理由 = %q", s.Reason)
		}
	})
}

// 失敗が続くときは定期取得を控え、手動では聞き直せる。前の値は残る。
func TestClaudeCLIBackoff(t *testing.T) {
	stubWebView(t)
	f := withCLI(t)
	cliConfig(t)
	refreshUsage(reasonTick)
	refreshUsage(reasonManual)
	if f.usageCalls() != 1 {
		t.Errorf("直後の「今すぐ更新」で、また実行した: %d 回", f.usageCalls())
	}
	f.set(func() { f.usage = cliOutput(`null`) })
	refreshUsage(reasonTick)
	if left := time.Until(cliWaitUntil()); left >= usagePollInterval() {
		t.Errorf("1 回目の失敗で、次の定期取得を見送る: %v", left)
	}
	refreshUsage(reasonTick)
	if s := getUsageSnapshot(); f.usageCalls() != 2 || s.AuthState != "ok" || s.LastError == "" || s.FiveHour.Utilization != 13 {
		t.Errorf("1 回目の失敗の後: %d 回、%+v", f.usageCalls(), s)
	}
	f.set(func() { f.usage = cliLimits("14") })
	allowManualCLI()
	refreshUsage(reasonManual)
	refreshUsage(reasonTick)
	if s := getUsageSnapshot(); f.usageCalls() != 4 || s.AuthState != "ok" || s.FiveHour.Utilization != 14 || s.LastError != "" {
		t.Errorf("回復の後: %d 回、%+v", f.usageCalls(), s)
	}
	f.set(func() { f.usage = cliNoUsage })
	refreshUsage(reasonTick)
	if left := time.Until(cliWaitUntil()); left < 50*time.Minute {
		t.Errorf("使用率を返さないときの待機 = %v", left)
	}
}

func TestSwitchClaudeSource(t *testing.T) {
	calls := stubWebView(t)
	f := withCLI(t)
	cliConfig(t)
	mutateConfig(func(c *Settings) { c.ClaudeSource = sourceWeb })
	mux := newTestMux()

	web := rawClaudeUsagePayload{FiveHour: &rawClaudeWindow{Utilization: 77}, Email: "a@example.com"}
	applyUsagePayload(web)
	if s := getUsageSnapshot(); s.FiveHour.Utilization != 77 || s.Source != sourceWeb {
		t.Fatalf("WEB の値が入っていない: %+v", s)
	}

	do(mux, http.MethodPost, "/api/ai/setoption", `{"claudeSource":"cli"}`)
	waitFor(t, "切り替えたらすぐ取得するはず", func() bool { return getUsageSnapshot().FiveHour.Utilization == 13 })
	if calls.Load() != 0 {
		t.Errorf("CLI 方式では WebView を作らないはず: %d 回", calls.Load())
	}
	do(mux, http.MethodPost, "/api/ai/setoption", `{"resetTimeFormat":"relative"}`)
	claudeCLI.refresh(reasonPage) // 上の Apply が起こした取得と同じもの。値があるので実行しない
	if n := f.usageCalls(); n != 1 {
		t.Errorf("関係の無い設定の変更で、また実行した: %d 回", n)
	}
	applyUsagePayload(web)
	updateUsageError("needs_login", "遅れて届いたログイン切れ")
	if s := getUsageSnapshot(); s.AuthState != "ok" || s.FiveHour.Utilization != 13 || s.Email != "" {
		t.Errorf("遅れて届いた WEB の結果を受け付けた: %+v", s)
	}
	if rec := do(mux, http.MethodPost, "/api/ai/relogin?provider=claude", ""); rec.Code != http.StatusConflict {
		t.Errorf("relogin = %d, want 409", rec.Code)
	}

	// 取得の間に WEB 方式へ切り替えた・OFF にしたときは、結果を捨てる。
	allowManualCLI()
	f.set(func() {
		f.onUsage = func() { mutateConfig(func(c *Settings) { c.ClaudeSource = sourceWeb }); resetClaudeSnapshot() }
	})
	refreshUsage(reasonManual)
	if s := getUsageSnapshot(); s.Source != sourceWeb || s.AuthState != "init" {
		t.Errorf("切り替えた後に、CLI の結果を受け付けた: %+v", s)
	}
	mutateConfig(func(c *Settings) { c.ClaudeSource = sourceCLI })
	resetClaudeSnapshot()
	allowManualCLI()
	f.set(func() { f.onUsage = func() { mutateConfig(func(c *Settings) { c.Enabled = false }) } })
	refreshUsage(reasonManual)
	if s := getUsageSnapshot(); s.AuthState != "init" {
		t.Errorf("OFF にした後に、結果を受け付けた: %+v", s)
	}

	f.set(func() { f.onUsage = nil })
	mutateConfig(func(c *Settings) { c.Enabled = true })
	do(mux, http.MethodPost, "/api/ai/setoption", `{"claudeSource":"web"}`)
	if calls.Load() != 1 {
		t.Errorf("WEB 方式に戻したら WebView を作るはず: %d 回", calls.Load())
	}
}

// CLI 方式で、残っている WEB 方式のログイン情報を消しても、表示中の値は消えず、WebView も作らない。
func TestLogoutKeepsCLIUsage(t *testing.T) {
	calls := stubWebView(t)
	useDataRoot(t)
	for _, c := range []struct {
		view    *authView
		setup   func()
		refresh func(refreshReason)
		get     func() UsageSnapshot
	}{
		{claudeView, func() { withCLI(t); cliConfig(t) }, refreshUsage, getUsageSnapshot},
		{codexView, func() { withCodexCLI(t) }, refreshCodexUsage, getCodexUsageSnapshot},
	} {
		c.setup()
		c.refresh(reasonTick)
		dir := c.view.dataDir()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		do(newTestMux(), http.MethodPost, "/api/ai/logout?provider="+c.view.p.id, "")
		waitFor(t, "ログイン情報が消えるはず", func() bool { return !pathExists(dir) && !c.view.loggingOut.Load() })
		if s := c.get(); s.AuthState != "ok" || calls.Load() != 0 {
			t.Errorf("%s: 状態 = %q、WebView = %d 回", c.view.p.id, s.AuthState, calls.Load())
		}
	}
}

// OFF にすると値を消し、ON に戻すと待たずに取得する。
func TestToggleRefetchesCLI(t *testing.T) {
	stubWebView(t)
	f := withCLI(t)
	cliConfig(t)
	Apply()
	waitFor(t, "起動時に取得するはず", func() bool { return getUsageSnapshot().AuthState == "ok" })
	mutateConfig(func(c *Settings) { c.Enabled = false })
	Apply()
	if s := getUsageSnapshot(); s.AuthState != "init" {
		t.Errorf("OFF の間に古い値が残っている: %+v", s)
	}
	mutateConfig(func(c *Settings) { c.Enabled = true })
	Apply()
	waitFor(t, "ON に戻したら取得するはず", func() bool { return getUsageSnapshot().AuthState == "ok" })
	if n := f.usageCalls(); n != 2 {
		t.Errorf("実行 = %d 回, want 2", n)
	}
}

// 使用量と追加利用枠の通知が、WEB 方式と同じしきい値で出る。
func TestCLINotifications(t *testing.T) {
	stubWebView(t)
	f := withCLI(t)
	cliConfig(t)
	mutateConfig(func(c *Settings) { c.NotifyUsage, c.NotifyOverage = true, true })
	var titles []string
	notifyMu.Lock()
	prev, prevAt, p60, p80 := balloonFn, notify5hResetsAt, notified5h60, notified5h80
	prevO, o60, o80 := overageResetsAt, notifiedOverage60, notifiedOverage80
	balloonFn = func(title, _ string, _ uint32) { titles = append(titles, title) }
	notify5hResetsAt, notified5h60, notified5h80 = time.Time{}, false, false
	overageResetsAt, notifiedOverage60, notifiedOverage80 = time.Time{}, false, false
	notifyMu.Unlock()
	t.Cleanup(func() {
		notifyMu.Lock()
		balloonFn, notify5hResetsAt, notified5h60, notified5h80 = prev, prevAt, p60, p80
		overageResetsAt, notifiedOverage60, notifiedOverage80 = prevO, o60, o80
		notifyMu.Unlock()
	})
	f.usage = strings.Replace(cliLimits("85"), `"used_credits":250`, `"used_credits":9000`, 1)
	refreshUsage(reasonTick)
	refreshUsage(reasonTick)
	if len(titles) != 2 || !strings.Contains(strings.Join(titles, "\n"), "追加使用量 80%") {
		t.Errorf("通知 = %q", titles)
	}
}

func TestClaudeCLIVersionCache(t *testing.T) {
	f := withCLI(t)
	exe := findClaudeCLI()
	check := func() *cliError { return claudeCLIVersion.ok(exe, "Claude Code", claudeCLIMinVersion, runClaudeCLI) }
	for range 2 {
		if err := check(); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.calls) != 1 {
		t.Errorf("同じ実行ファイルの版を %d 回聞いた", len(f.calls))
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(exe, later, later); err != nil {
		t.Fatal(err)
	}
	f.version = "2.1.100"
	for range 2 { // 古い版は覚えない（更新にすぐ気づくため）
		if err := check(); err == nil || err.Reason != cliOutdated {
			t.Errorf("err = %v", err)
		}
	}
	if len(f.calls) != 3 {
		t.Errorf("更新後の呼び出し = %d 回, want 3", len(f.calls))
	}
	// npm 版の .cmd は、中身の版だけが変わることがあるので、使える版でも覚えない。
	exe = filepath.Join(t.TempDir(), "claude.cmd")
	if err := os.WriteFile(exe, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	f.version = "2.1.358"
	if err := check(); err != nil {
		t.Fatal(err)
	}
	f.version = "2.1.100"
	if err := check(); err == nil || err.Reason != cliOutdated {
		t.Errorf(".cmd の中身が古い版に変わったとき: %v", err)
	}
}

func runArgs(exe string, args ...string) ([]byte, error) { return runCLI(exe, args, nil) }

// 実行部分: 出力を受け取り、終了コードが 0 以外でも出力を返す。
func TestRunCLIProcess(t *testing.T) {
	dir := t.TempDir()
	bat := filepath.Join(dir, "claude.cmd") // npm 版と同じく .cmd から始まる場合
	if err := os.WriteFile(bat, []byte("@echo off\r\necho {\"arg\":\"%~2\"}\r\nexit /b 1\r\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := runArgs(bat, "-p", "/usage", "")
	if strings.TrimSpace(string(out)) != `{"arg":"/usage"}` || err == nil {
		t.Errorf("出力 = %q、err = %v", out, err)
	}
	if _, err := runArgs(filepath.Join(dir, "none.exe")); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("無いファイル: %v", err)
	}
}
