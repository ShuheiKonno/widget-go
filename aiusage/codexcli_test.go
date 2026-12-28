package aiusage

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

const (
	codexNormal = `{"id":2,"result":{"ordinaryUsageAllowed":true,"rateLimits":{"limitId":"codex",` +
		`"primary":{"usedPercent":21,"windowDurationMins":300,"resetsAt":4102444800},` +
		`"secondary":{"usedPercent":42,"windowDurationMins":10080,"resetsAt":4102531200},` +
		`"credits":{"hasCredits":true,"unlimited":false,"balance":"423.90"},"planType":"plus"}}}`
	codexNoLogin = `{"id":2,"error":{"code":-32600,"message":"codex account authentication required to read rate limits"}}`
	codexOffline = `{"id":2,"error":{"code":-32603,"message":"failed to fetch codex rate limits: error sending request for url (https://chatgpt.com/backend-api/wham/usage)"}}`
)

func codexResult(rateLimits string) string {
	return `{"id":2,"result":{"rateLimits":` + rateLimits + `}}`
}

// fakeCodex は codex の代わり。
type fakeCodex struct {
	mu             sync.Mutex
	version, reply string
	err            error
	calls          []string
	onUsage        func()
}

func (f *fakeCodex) run(_ string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, strings.Join(args, " "))
	if args[0] == "--version" {
		return []byte(f.version), nil
	}
	if f.onUsage != nil {
		f.onUsage()
	}
	return []byte(f.reply), f.err
}

func (f *fakeCodex) set(change func()) { f.mu.Lock(); change(); f.mu.Unlock() }

func withCodexCLI(t *testing.T) *fakeCodex {
	t.Helper()
	f := &fakeCodex{version: "codex-cli 0.180.0\n", reply: codexNormal}
	exe := filepath.Join(t.TempDir(), "codex.exe")
	if err := os.WriteFile(exe, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	codexCLI.starts.Wait()
	codexCLI.mu.Lock()
	prevFind, prevRun := findCodexCLI, runCodexCLI
	findCodexCLI, runCodexCLI = func() string { return exe }, f.run
	codexCLI.lastRun, codexCLI.wait, codexCLI.failures = time.Time{}, time.Time{}, 0
	codexCLI.mu.Unlock()
	t.Cleanup(func() {
		codexCLI.starts.Wait()
		codexCLI.mu.Lock()
		findCodexCLI, runCodexCLI = prevFind, prevRun
		codexCLI.lastRun, codexCLI.wait, codexCLI.failures = time.Time{}, time.Time{}, 0
		codexCLI.mu.Unlock()
		resetCodexSnapshot()
	})
	withConfig(t, func(c *Settings) {
		*c = DefaultSettings()
		c.Enabled, c.ClaudeEnabled, c.TrayProvider, c.NotifyUsage = true, false, "codex", false
	})
	resetCodexSnapshot()
	return f
}

func TestParseCodexCLIUsage(t *testing.T) {
	now := time.Now()
	s, err := parseCodexCLIUsage([]byte(codexNormal), now)
	if err != nil || s.FiveHour.Utilization != 21 || s.FiveHour.Label != "5時間" || s.SevenDay.Utilization != 42 || s.SevenDay.Label != "7日" ||
		s.FiveHour.ResetsAt.Unix() != 4102444800 || s.SubscriptionType != "ChatGPT Plus" || s.CreditBalance == nil || *s.CreditBalance != 423.9 ||
		s.Source != sourceCLI || s.Provider != "codex" || s.Email != "" {
		t.Fatalf("%+v (%v)", s, err)
	}
	// 週枠だけのアカウントでは、primary に週枠が入る。
	s, err = parseCodexCLIUsage([]byte(codexResult(`{"primary":{"usedPercent":55.5,"windowDurationMins":10080,"resetsAt":null},"secondary":null,"credits":null,"planType":"unknown"}`)), now)
	if err != nil || s.FiveHour.Label != "" || s.SevenDay.Utilization != 55.5 || s.SevenDay.ResetsAt != nil || s.CreditBalance != nil || s.SubscriptionType != "Codex" {
		t.Errorf("週枠だけ: %+v (%v)", s, err)
	}
	for line, want := range map[string]string{
		codexNoLogin: cliNotLoggedIn,
		`{"id":2,"error":{"code":-32600,"message":"chatgpt authentication required to read rate limits"}}`: cliNoPlan,
		`{"id":2,"error":{"code":-32600,"message":"Invalid request: unknown variant"}}`:                    cliUnsupported,
		`{"id":2,"error":{"code":-32601,"message":"method not found"}}`:                                    cliUnsupported,
		codexOffline: "",
		`{"id":2,"error":{"code":-1,"message":"?"}}`:      "",
		codexResult(`{"primary":null,"secondary":null}`):  cliUnsupported,
		codexResult(`null`):                               cliUnsupported,
		codexResult(`{"primary":{"usedPercent":"たくさん"}}`): cliUnsupported,
		`{"id":2,"error":{"code":-32603,"message":"GET https://chatgpt.com/x failed: 401 Unauthorized; body=secret"}}`: "",
	} {
		_, err := parseCodexCLIUsage([]byte(line), now)
		if err == nil || err.Reason != want {
			t.Errorf("%s: %v, want %q", line, err, want)
			continue
		}
		if strings.Contains(err.Msg, "http") || strings.Contains(err.Msg, "secret") {
			t.Errorf("CLI の生の文が画面に出る: %q", err.Msg)
		}
	}
}

func TestCodexPlanLabelVariants(t *testing.T) {
	for in, want := range map[string]string{"": "Codex", "unknown": "Codex", "go": "ChatGPT Go", "self_serve_business_usage_based": "ChatGPT Business",
		"enterprise_cbp_usage_based": "ChatGPT Enterprise", "edu_plus": "ChatGPT Edu"} {
		if got := codexPlanLabel(in); got != want {
			t.Errorf("%q = %q, want %q", in, got, want)
		}
	}
}

// app-server とのやり取り。initialize の応答を待ってから次を送り、通知やサーバーからの要求を応答と取り違えない。
func TestAskCodexRateLimits(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var got []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		r := bufio.NewReader(inR)
		read := func() {
			line, _ := r.ReadBytes('\n')
			var m struct {
				Method string
				Params struct{ ClientInfo map[string]string }
			}
			_ = json.Unmarshal(line, &m)
			got = append(got, m.Method)
			if m.Method == "initialize" && (m.Params.ClientInfo["name"] == "" || m.Params.ClientInfo["version"] == "") {
				got = append(got, "名乗っていない")
			}
		}
		read()
		fmt.Fprintln(outW, `{"id":1,"result":{}}`)
		read()
		read()
		fmt.Fprintln(outW, "JSON ではない行")
		fmt.Fprintln(outW, `{"method":"remoteControl/status/changed","params":{"x":"`+strings.Repeat("a", 200_000)+`"}}`)
		fmt.Fprintln(outW, `{"id":2,"method":"item/requestApproval","params":{}}`)
		fmt.Fprintln(outW, `{"id":"2","result":{}}`)
		fmt.Fprintln(outW, codexNormal)
	}()
	line, err := askCodexRateLimits(inW, outR)
	<-done
	if err != nil || strings.TrimSpace(string(line)) != codexNormal {
		t.Errorf("応答 = %.200q (%v)", line, err)
	}
	if want := []string{"initialize", "initialized", "account/rateLimits/read"}; !reflect.DeepEqual(got, want) {
		t.Errorf("送った順 = %q", got)
	}
	if _, err := askCodexRateLimits(io.Discard, strings.NewReader(`{"id":1,"result":{}}`+"\n")); !errors.Is(err, io.EOF) {
		t.Errorf("途中で終わったとき: %v", err)
	}
	line, err = askCodexRateLimits(io.Discard, strings.NewReader(`{"id":1,"error":{"code":-32600,"message":"bad"}}`+"\n"))
	if err != nil || !strings.Contains(string(line), "bad") {
		t.Errorf("initialize のエラー = %q (%v)", line, err)
	}
}

func TestRefreshCodexCLIStates(t *testing.T) {
	calls := stubWebView(t)
	ask := []string{"--version", "app-server"}
	for _, c := range []struct {
		name          string
		change        func(*fakeCodex)
		state, reason string
		calls         []string
	}{
		{"正常", func(*fakeCodex) {}, "ok", "", ask},
		{"古い", func(f *fakeCodex) { f.version = "codex-cli 0.55.0" }, "unavailable", cliOutdated, ask[:1]},
		{"版が不明", func(f *fakeCodex) { f.version = "?" }, "network_error", "", ask[:1]},
		{"未ログイン", func(f *fakeCodex) { f.reply = codexNoLogin }, "unavailable", cliNotLoggedIn, ask},
		{"オフライン", func(f *fakeCodex) { f.reply = codexOffline }, "network_error", "", ask},
		{"時間切れ", func(f *fakeCodex) { f.err = context.DeadlineExceeded }, "network_error", "", ask},
		{"見つからない", func(*fakeCodex) { findCodexCLI = func() string { return "" } }, "unavailable", cliNotInstalled, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := withCodexCLI(t)
			codexCLIVersion = cliVersionCheck{}
			c.change(f)
			refreshCodexUsage(reasonManual)
			if s := getCodexUsageSnapshot(); s.AuthState != c.state || s.Reason != c.reason || !reflect.DeepEqual(f.calls, c.calls) {
				t.Errorf("状態 = %q / %q、呼び出し = %q", s.AuthState, s.Reason, f.calls)
			}
		})
	}
	if calls.Load() != 0 {
		t.Errorf("CLI 方式では WebView を作らないはず: %d 回", calls.Load())
	}
}

func TestSwitchCodexSource(t *testing.T) {
	calls := stubWebView(t)
	f := withCodexCLI(t)
	// Claude は WEB 方式。片方の方式が、もう片方の取得を止めない。
	mutateConfig(func(c *Settings) { c.ClaudeEnabled, c.ClaudeSource, c.CodexSource = true, sourceWeb, sourceWeb })
	resetClaudeSnapshot()
	resetCodexSnapshot()
	mux := newTestMux()

	var web codexUsageResponse
	web.RateLimit.PrimaryWindow = &codexRateWindow{UsedPercent: 77, LimitWindowSeconds: 5 * 3600}
	applyCodexUsageIdentity(web, "a@example.com", "")
	if s := getCodexUsageSnapshot(); s.FiveHour.Utilization != 77 || s.Source != sourceWeb {
		t.Fatalf("WEB の値が入っていない: %+v", s)
	}
	do(mux, http.MethodPost, "/api/ai/setoption", `{"codexSource":"cli"}`)
	waitFor(t, "切り替えたらすぐ取得するはず", func() bool { return getCodexUsageSnapshot().FiveHour.Utilization == 21 })
	if n := calls.Load(); n != 1 {
		t.Errorf("Claude の WebView だけを作るはず: %d 回", n)
	}
	applyCodexUsageIdentity(web, "a@example.com", "")
	updateCodexUsageError("needs_login", "遅れて届いたログイン切れ")
	if s := getCodexUsageSnapshot(); s.AuthState != "ok" || s.FiveHour.Utilization != 21 || s.Email != "" {
		t.Errorf("遅れて届いた WEB の結果を受け付けた: %+v", s)
	}
	if rec := do(mux, http.MethodPost, "/api/ai/relogin?provider=codex", ""); rec.Code != http.StatusConflict {
		t.Errorf("relogin = %d, want 409", rec.Code)
	}

	codexCLI.starts.Wait()
	codexCLI.mu.Lock()
	codexCLI.lastRun = time.Time{}
	codexCLI.mu.Unlock()
	f.set(func() {
		f.onUsage = func() { mutateConfig(func(c *Settings) { c.CodexSource = sourceWeb }); resetCodexSnapshot() }
	})
	refreshCodexUsage(reasonManual)
	if s := getCodexUsageSnapshot(); s.Source != sourceWeb || s.AuthState != "init" {
		t.Errorf("切り替えた後に、CLI の結果を受け付けた: %+v", s)
	}
}

func TestCodexCLINotification(t *testing.T) {
	stubWebView(t)
	f := withCodexCLI(t)
	mutateConfig(func(c *Settings) { c.NotifyUsage = true })
	var titles []string
	notifyMu.Lock()
	prev, at, n60, n80 := balloonFn, codexNotify5hResetsAt, codexNotified5h60, codexNotified5h80
	balloonFn = func(title, _ string, _ uint32) { titles = append(titles, title) }
	codexNotify5hResetsAt, codexNotified5h60, codexNotified5h80 = time.Time{}, false, false
	notifyMu.Unlock()
	t.Cleanup(func() {
		notifyMu.Lock()
		balloonFn, codexNotify5hResetsAt, codexNotified5h60, codexNotified5h80 = prev, at, n60, n80
		notifyMu.Unlock()
	})
	f.reply = strings.Replace(codexNormal, `"usedPercent":21`, `"usedPercent":85`, 1)
	refreshCodexUsage(reasonTick)
	refreshCodexUsage(reasonTick)
	if len(titles) != 1 || !strings.Contains(titles[0], "80%") {
		t.Errorf("通知 = %q", titles)
	}
}

// TestHelperCodexServer は、下のテストが子プロセスとして起動する偽の app-server。
func TestHelperCodexServer(t *testing.T) {
	mode := os.Getenv("WIDGET_TEST_CODEX")
	if mode == "" {
		t.Skip("子プロセスとして使う")
	}
	if mode == "hang" {
		_ = os.WriteFile(os.Getenv("WIDGET_TEST_PID"), []byte(strconv.Itoa(os.Getpid())), 0o644)
	}
	r := bufio.NewReader(os.Stdin)
	for n := 0; ; n++ {
		if _, err := r.ReadBytes('\n'); err != nil {
			if mode == "hang" {
				time.Sleep(time.Minute)
			}
			os.Exit(0)
		}
		switch {
		case n == 0 && mode == "die":
			fmt.Fprintln(os.Stderr, "config.toml が壊れています")
			os.Exit(1)
		case n == 0:
			fmt.Println(`{"id":1,"result":{}}`)
		case n == 2 && mode == "ok":
			fmt.Println(codexNormal)
		}
	}
}

// 実行部分: npm 版と同じく .cmd の下で動くプロセスとやり取りし、時間切れでは孫プロセスまで終わらせる。
func TestRunCodexCLIProcess(t *testing.T) {
	bat := filepath.Join(t.TempDir(), "codex.cmd")
	if err := os.WriteFile(bat, []byte("@echo off\r\n\""+os.Args[0]+"\" -test.run=^TestHelperCodexServer$\r\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WIDGET_TEST_CODEX", "ok")
	out, err := defaultRunCodexCLI(bat, "app-server")
	if err != nil || strings.TrimSpace(string(out)) != codexNormal {
		t.Fatalf("応答 = %q (%v)", out, err)
	}
	t.Setenv("WIDGET_TEST_CODEX", "die")
	if _, err := defaultRunCodexCLI(bat, "app-server"); err == nil || strings.Contains(err.Error(), "config.toml") {
		t.Errorf("途中で終わったとき（標準エラーの内容は入れない）: %v", err)
	}
	prev := cliTimeout
	cliTimeout = 2 * time.Second
	t.Cleanup(func() { cliTimeout = prev })
	t.Setenv("WIDGET_TEST_CODEX", "hang")
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Setenv("WIDGET_TEST_PID", pidFile)
	start := time.Now()
	_, err = defaultRunCodexCLI(bat, "app-server")
	if d := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || d > 10*time.Second {
		t.Errorf("時間切れ: %v（%v）", err, d)
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("孫プロセスが動いていない: %v", err)
	}
	pid, _ := strconv.Atoi(string(b))
	if p, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid)); err == nil { // 開けなければ、もう無い
		defer windows.CloseHandle(p)
		if state, _ := windows.WaitForSingleObject(p, 3000); state != windows.WAIT_OBJECT_0 {
			t.Errorf("孫プロセス %d が残っている", pid)
		}
	}
}
