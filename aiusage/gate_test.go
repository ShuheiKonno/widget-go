package aiusage

import (
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jchv/go-webview2"
)

// scriptedView は、照会（Eval）のたびに用意した応答を返す偽の補助ページ。実際の通信はしない。
type scriptedView struct {
	webview2.WebView
	mu        sync.Mutex
	evals     int
	navigated int
	respond   func()
}

func (s *scriptedView) Eval(string) {
	s.mu.Lock()
	s.evals++
	respond := s.respond
	s.mu.Unlock()
	if respond != nil {
		respond()
	}
}

func (s *scriptedView) Navigate(string) { s.mu.Lock(); s.navigated++; s.mu.Unlock() }

func (s *scriptedView) count() int { s.mu.Lock(); defer s.mu.Unlock(); return s.evals }

// newScripted は、認証状態を持つ偽のプロバイダーと、その補助ページを作る。
func newScripted(t *testing.T) (*authView, *scriptedView, *string) {
	t.Helper()
	withConfig(t, func(c *Settings) {
		*c = DefaultSettings()
		c.Enabled = true
		c.ClaudeSource, c.CodexSource = sourceWeb, sourceWeb
	})
	state := "init"
	page := &scriptedView{}
	v := &authView{inst: page, p: &provider{
		id:          "test",
		enabled:     func(Settings) bool { return true },
		authState:   func() string { return state },
		reportError: func(s, _ string) { state = s },
		reset:       func() { state = "init" },
	}}
	return v, page, &state
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		in   string
		want time.Duration
		ok   bool
	}{
		{"120", 2 * time.Minute, true},
		{" 0 ", 0, true},
		{now.Add(90 * time.Second).Format(http.TimeFormat), 90 * time.Second, true},
		{now.Add(-time.Minute).Format(http.TimeFormat), 0, false},
		{"", 0, false},
		{"-5", 0, false},
		{"soon", 0, false},
		{"99999999999999999999999", maxRetryAfter, true},
		{"9999999999", maxRetryAfter, true},
	} {
		if got, ok := parseRetryAfter(c.in, now); got != c.want || ok != c.ok {
			t.Errorf("parseRetryAfter(%q) = %v, %v; want %v, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestBackoffWait(t *testing.T) {
	const m = time.Minute
	for _, c := range []struct {
		interval time.Duration
		failures int
		want     time.Duration // 間隔の 1 割を引く前の値
	}{
		{5 * m, 1, 10 * m}, {5 * m, 2, 20 * m}, {5 * m, 3, 40 * m}, {5 * m, 4, 60 * m}, {5 * m, 1000, 60 * m},
		{m, 1, 2 * m}, {m, 1000, 60 * m},
		// 最長の間隔でも、間隔より長く待つ
		{60 * m, 1, 120 * m}, {60 * m, 1000, 120 * m},
	} {
		if got := backoffWait(c.interval, c.failures); got != c.want-c.interval/10 {
			t.Errorf("backoffWait(%v, %d) = %v, want %v", c.interval, c.failures, got, c.want-c.interval/10)
		}
	}
}

func TestAllowRefresh(t *testing.T) {
	for _, c := range []struct {
		name           string
		reason         refreshReason
		state          string
		visible, grace bool
		want           bool
	}{
		{"定期: 通常", reasonTick, "ok", false, false, true},
		{"定期: 通信エラーの後も続ける", reasonTick, "network_error", false, false, true},
		{"定期: ログイン切れで止める", reasonTick, "needs_login", false, true, false},
		{"定期: ログイン画面の表示中は続ける", reasonTick, "needs_login", true, false, true},
		{"手動: ログイン切れでも通す", reasonManual, "needs_login", false, false, true},
		{"ログイン: 検知のために通す", reasonLogin, "needs_login", true, false, true},
		{"ページ: 初回", reasonPage, "init", false, false, true},
		{"ページ: 取得済みなら定期に任せる", reasonPage, "ok", false, true, false},
		{"ページ: 開き直した直後の復旧", reasonPage, "network_error", false, true, true},
		{"ページ: 期限を過ぎた再読み込み", reasonPage, "network_error", false, false, false},
		{"ページ: ログイン後の画面遷移", reasonPage, "needs_login", true, false, true},
		{"ページ: 隠れた未ログインページの再読み込み", reasonPage, "needs_login", false, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := allowRefresh(c.reason, c.state, c.visible, c.grace); got != c.want {
				t.Errorf("allowRefresh = %v, want %v", got, c.want)
			}
		})
	}
}

// 429 の待機中は、どのきっかけでも照会せず、ページも開き直さない。期限を過ぎて成功したら通常に戻る。
func TestRateLimitBlocksEveryPathUntilExpiry(t *testing.T) {
	v, page, state := newScripted(t)
	page.respond = func() { v.onRateLimited("600") }
	v.refresh(reasonTick)
	if page.count() != 1 || *state != "network_error" {
		t.Fatalf("1 回だけ照会するはず: evals=%d state=%s", page.count(), *state)
	}
	until, _ := v.waiting(time.Now())
	if d := time.Until(until); d < 9*time.Minute || d > 10*time.Minute {
		t.Errorf("Retry-After に従っていない: %v", d)
	}
	for _, r := range []refreshReason{reasonTick, reasonManual, reasonLogin, reasonPage} {
		v.refresh(r)
	}
	v.visible.Store(true)
	v.refresh(reasonLogin)
	v.visible.Store(false)
	if v.reloadUsagePage() || page.navigated != 0 {
		t.Error("待機中にページを開き直した")
	}
	if page.count() != 1 {
		t.Errorf("待機中に照会した: %d 回", page.count())
	}

	// 期限切れにして成功させる
	v.gateMu.Lock()
	v.waitUntil = time.Now().Add(-time.Second)
	v.gateMu.Unlock()
	page.respond = func() { v.onUsageOK(nil); *state = "ok"; v.signalDone() }
	v.refresh(reasonTick)
	v.refresh(reasonTick)
	if page.count() != 3 || v.rateLimits != 0 || !v.waitUntil.IsZero() {
		t.Errorf("通常の間隔に戻っていない: evals=%d failures=%d until=%v", page.count(), v.rateLimits, v.waitUntil)
	}
}

// Retry-After の無い 429 が続くと待機が延び、成功で最初の長さに戻る。
func TestRateLimitBackoffGrowsAndResets(t *testing.T) {
	v, _, _ := newScripted(t)
	now := time.Now()
	wait := func() time.Duration { return v.noteRateLimited("", now).Sub(now) }
	first, second := wait(), wait()
	if first <= 5*time.Minute || second <= first {
		t.Errorf("延びていない: %v → %v", first, second)
	}
	v.onUsageOK(nil)
	if got := wait(); got != first {
		t.Errorf("成功の後 = %v, want %v", got, first)
	}
}

// 補助情報だけが 429 のときは、使用量の状態を変えずに待機に入る。
func TestAuxiliaryRateLimitWaitsWithoutError(t *testing.T) {
	v, page, state := newScripted(t)
	page.respond = func() { v.onUsageOK(&rawRateLimit{RetryAfter: "60"}); *state = "ok"; v.signalDone() }
	v.refresh(reasonTick)
	v.refresh(reasonManual)
	if page.count() != 1 || *state != "ok" {
		t.Errorf("evals=%d state=%s", page.count(), *state)
	}
}

// 待機中に補助ページを作り直しても（OFF → ON、ログアウト）、待機は残り、理由を表示する。
func TestRateLimitSurvivesRecreate(t *testing.T) {
	v, page, state := newScripted(t)
	v.onRateLimited("600")
	v.p.reset()
	v.refresh(reasonPage)
	if page.count() != 0 || *state != "network_error" {
		t.Errorf("evals=%d state=%s", page.count(), *state)
	}
}

// ログイン切れで定期照会が止まり、ログイン画面での取得に成功すると自動で再開する。
func TestLoginExpiryPausesTicksAndResumes(t *testing.T) {
	v, page, state := newScripted(t)
	page.respond = func() { v.p.reportError("needs_login", ""); v.signalDone() }
	v.refresh(reasonTick)
	v.refresh(reasonTick)
	v.refresh(reasonTick)
	if page.count() != 1 {
		t.Fatalf("ログイン切れの後も定期照会した: %d 回", page.count())
	}

	// ログイン画面を出している間は検知を続ける。3 回目でログイン済みになる。
	v.visible.Store(true)
	n := 0
	page.respond = func() {
		if n++; n == 3 {
			v.onUsageOK(nil)
			*state = "ok"
			v.hideLogin()
		}
		v.signalDone()
	}
	watchLoop(time.Millisecond, 5*time.Second, v.visible.Load, func() { v.refresh(reasonLogin) })
	if n != 3 || v.visible.Load() {
		t.Fatalf("ログインを検知できていない: %d 回", n)
	}
	v.refresh(reasonTick)
	if page.count() != 5 {
		t.Errorf("定期照会が再開していない: %d 回", page.count())
	}
}

// 順番待ちの間に 429 になったら、待っていた照会は送らない。
func TestQueuedRefreshRechecksGate(t *testing.T) {
	v, page, _ := newScripted(t)
	entered, release := make(chan struct{}), make(chan struct{})
	page.respond = func() { close(entered); <-release; v.onRateLimited("600") }
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); v.refresh(reasonTick) }()
	<-entered
	wg.Add(1)
	go func() { defer wg.Done(); v.refresh(reasonManual) }()
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()
	if page.count() != 1 {
		t.Errorf("待っていた照会が 429 の後に送られた: %d 回", page.count())
	}
}

// 手動更新の HTTP ハンドラも、両方のサービスで待機を守る。
func TestManualRefreshHandlerHonorsWait(t *testing.T) {
	stubWebView(t)
	withConfig(t, func(c *Settings) {
		*c = DefaultSettings()
		c.Enabled = true
		c.ClaudeSource, c.CodexSource = sourceWeb, sourceWeb
	})
	for _, v := range []*authView{claudeView, codexView} {
		page := &scriptedView{}
		v.mu.Lock()
		v.inst = page
		v.mu.Unlock()
		t.Cleanup(func() {
			v.mu.Lock()
			v.inst = nil
			v.mu.Unlock()
			v.noteSuccess()
			if n := page.count(); n != 0 {
				t.Errorf("%s: 待機中に手動更新で照会した: %d 回", v.p.id, n)
			}
		})
		v.onRateLimited("600")
	}
	rec := do(newTestMux(), http.MethodPost, "/api/ai/refresh", "")
	if rec.Code != http.StatusOK || strings.Count(rec.Body.String(), "429") != 2 {
		t.Errorf("待機の理由が両方に出ていない: %d %s", rec.Code, rec.Body.String())
	}
}

// bindRecorder は、Bind で登録された関数を名前で呼べるようにする。
type bindRecorder struct {
	webview2.WebView
	funcs map[string]any
}

func (b *bindRecorder) Bind(name string, f any) error { b.funcs[name] = f; return nil }

// ページから届く通知が、Claude / Codex それぞれの待機と状態に正しくつながっている。
func TestBindingsDriveGate(t *testing.T) {
	stubWebView(t)
	t.Cleanup(func() { resetClaudeSnapshot(); resetCodexSnapshot() })
	withConfig(t, func(c *Settings) {
		*c = DefaultSettings()
		c.Enabled = true
		c.NotifyUsage = false
		c.ClaudeSource, c.CodexSource = sourceWeb, sourceWeb
	})
	for _, c := range []struct {
		v                              *authView
		limited, data, login, pageLoad string
	}{
		{claudeView, "__postRateLimited", "__postUsageData", "__postLoginRequired", "__postPageReady"},
		{codexView, "__postCodexRateLimited", "__postCodexUsageData", "__postCodexLoginRequired", "__postCodexPageReady"},
	} {
		t.Run(c.v.p.id, func(t *testing.T) {
			t.Cleanup(c.v.noteSuccess)
			rec := &bindRecorder{funcs: map[string]any{}}
			c.v.p.bind(rec)
			call := func(name, arg string) { rec.funcs[name].(func(string))(arg) }
			waiting := func() bool { _, ok := c.v.waiting(time.Now()); return ok }

			call(c.limited, "120")
			if !waiting() || c.v.p.authState() != "network_error" {
				t.Errorf("429: waiting=%v state=%s", waiting(), c.v.p.authState())
			}
			call(c.data, `{"rateLimit":null}`)
			if waiting() || c.v.p.authState() != "ok" {
				t.Errorf("成功: waiting=%v state=%s", waiting(), c.v.p.authState())
			}
			call(c.data, `{"rateLimit":{"retryAfter":"120"}}`)
			if !waiting() || c.v.p.authState() != "ok" {
				t.Errorf("補助だけ 429: waiting=%v state=%s", waiting(), c.v.p.authState())
			}
			c.v.noteSuccess()
			call(c.login, "")
			if c.v.mayRefresh(reasonTick, time.Now()) || !c.v.mayRefresh(reasonLogin, time.Now()) {
				t.Error("ログイン切れ: 定期照会だけを止めるはず")
			}
			if _, ok := rec.funcs[c.pageLoad].(func(int64)); !ok {
				t.Errorf("%s が登録されていない", c.pageLoad)
			}
		})
	}
}

// waitFor は cond が満たされるまで待つ。refreshTimeout より十分短い時間で打ち切る。
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
	}
}

// ログイン中の画面遷移で照会の応答が失われても、次のページの読み込み完了ですぐ照会し直し、
// ログイン画面を閉じる。順番を待っていた照会は、成功の後に重ねて送らない。
func TestPageReadyReplacesLostRefresh(t *testing.T) {
	v, page, state := newScripted(t)
	v.visible.Store(true)
	var wg sync.WaitGroup
	refresh := func() { wg.Add(1); go func() { defer wg.Done(); v.refresh(reasonLogin) }() }
	refresh() // 応答しない（遷移で失われた）
	waitFor(t, "照会が送られない", func() bool { return page.count() == 1 })
	refresh() // 順番待ち
	time.Sleep(20 * time.Millisecond)
	page.mu.Lock()
	page.respond = func() { v.onUsageOK(nil); *state = "ok"; v.hideLogin(); v.signalDone() }
	page.mu.Unlock()

	v.onPageReady(0)
	waitFor(t, "ログイン画面が閉じない", func() bool { return !v.visible.Load() })
	wg.Wait()
	time.Sleep(50 * time.Millisecond)
	if page.count() != 2 {
		t.Errorf("照会 = %d 回, want 2（失われた 1 回と、成功した 1 回）", page.count())
	}
}

// いまのページへ送った照会は、読み込み完了の通知が後から来ても待ち続ける。
func TestPageReadyKeepsLiveRefresh(t *testing.T) {
	v, page, _ := newScripted(t)
	done := make(chan struct{})
	go func() { v.refresh(reasonLogin); close(done) }()
	waitFor(t, "照会が送られない", func() bool { return page.count() == 1 })
	v.onPageReady(1500) // ページは照会より前にできていた
	select {
	case <-done:
		t.Fatal("応答を待つのをやめてしまった")
	case <-time.After(50 * time.Millisecond):
	}
	v.onUsageOK(nil)
	v.signalDone()
	<-done
	time.Sleep(50 * time.Millisecond)
	if page.count() != 1 {
		t.Errorf("照会 = %d 回, want 1", page.count())
	}
}
