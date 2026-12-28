package aiusage

import (
	"context"
	"sync"
	"time"
)

// UsageWindow は 1 つの使用率ウィンドウ（%）と次回リセット時刻。
type UsageWindow struct {
	Utilization float64    `json:"utilization"`
	ResetsAt    *time.Time `json:"resetsAt"`
	Label       string     `json:"label,omitempty"`
}

// OverageInfo は追加使用量（従量課金）の情報を保持する。
type OverageInfo struct {
	AmountUsed    float64    `json:"amountUsed"`
	SpendingLimit *float64   `json:"spendingLimit"` // nil = 無制限
	ResetsAt      *time.Time `json:"resetsAt"`
}

// UsageSnapshot はウィジェット/トレイが参照する統合ビュー。
// AuthState により UI がエラーバナーを出すか判断する。
type UsageSnapshot struct {
	FiveHour UsageWindow  `json:"fiveHour"`
	SevenDay UsageWindow  `json:"sevenDay"`
	Overage  *OverageInfo `json:"overage,omitempty"`

	Email            string   `json:"email"`
	DisplayName      string   `json:"displayName"`
	SubscriptionType string   `json:"subscriptionType"`
	Provider         string   `json:"provider,omitempty"`
	Source           string   `json:"source,omitempty"` // 取得方式（sourceCLI / sourceWeb）
	CreditBalance    *float64 `json:"creditBalance,omitempty"`

	// AuthState: "ok" | "needs_login" | "network_error" | "init" | "unavailable"
	// "needs_login" は Cookie が無い／失効で、補助 WebView を可視化して利用者に
	// ログインさせる必要がある状態。
	// "unavailable" は CLI 方式で、利用者が何かしないと取得できない状態（理由は Reason）。
	AuthState string    `json:"authState"`
	LastError string    `json:"lastError,omitempty"`
	UpdatedAt time.Time `json:"updatedAt"`

	Reason string `json:"reason,omitempty"` // cli.go の cliNotInstalled など
}

var (
	// usageIntervalReset は設定変更時に収集ループの ticker を張り直す合図。
	// バッファ 1 のためノンブロッキング送信でよい（連続変更は最新値で 1 回 Reset されれば十分）。
	usageIntervalReset = make(chan struct{}, 1)

	startOnce sync.Once
)

// usagePollInterval は設定された使用量取得間隔を返す。
// clampPollSeconds により 0/範囲外でも [60,3600] 秒に収まるため、
// time.NewTicker / Ticker.Reset の「間隔 <= 0 で panic」を確実に回避する。
func usagePollInterval() time.Duration {
	return time.Duration(clampPollSeconds(snapshotConfig().UsagePollSeconds)) * time.Second
}

// applyUsagePollInterval は使用量取得間隔の変更を、収集ループの ticker へ即時反映する。
func applyUsagePollInterval() {
	select {
	case usageIntervalReset <- struct{}{}:
	default:
	}
}

// refreshUsage は Claude の使用量を更新する。WEB 方式では補助 WebView に取得を依頼し、
// CLI 方式では公式の CLI に聞く。どちらも完了まで待つ。
// UI スレッドから同期で呼ばないこと（authView.refresh を参照）。
func refreshUsage(reason refreshReason) { refreshVia(claudeCLI, claudeView, reason) }

// refreshCodexUsage は Codex 用。
func refreshCodexUsage(reason refreshReason) { refreshVia(codexCLI, codexView, reason) }

func refreshVia(cli *cliSource, web *authView, reason refreshReason) {
	if viaCLI(snapshotConfig(), cli.usage.provider) {
		cli.refresh(reason)
		return
	}
	web.refresh(reason)
}

// publishClaudeSnapshot は Claude の使用量を反映し、通知する。捨てたときは false（usageCache.publish）。
func publishClaudeSnapshot(ctx context.Context, snap UsageSnapshot) bool {
	if !claudeUsage.publish(ctx, snap) {
		return false
	}
	// 5 時間枠が欠けているときに渡すと、0% に戻ったとみなして通知済みの記録が消える。
	if snap.Source == sourceWeb || snap.FiveHour.ResetsAt != nil {
		handleUsageNotification(snap)
	}
	handleOverageNotification(snap)
	return true
}

func publishCodexSnapshot(ctx context.Context, snap UsageSnapshot) bool {
	if !codexUsage.publish(ctx, snap) {
		return false
	}
	handleCodexUsageNotification(snap)
	return true
}

// updateUsageError / updateCodexUsageError は WEB 方式のエラー。
func updateUsageError(state, msg string) {
	claudeUsage.setError(context.Background(), sourceWeb, state, msg)
}
func updateCodexUsageError(state, msg string) {
	codexUsage.setError(context.Background(), sourceWeb, state, msg)
}

func resetClaudeSnapshot() { claudeUsage.reset() }
func resetCodexSnapshot()  { codexUsage.reset() }

// startCollector はバックグラウンドの定期取得ループを開始する。
// 定期照会のタイマーはここだけにある（ページ内には置かない。二重に照会しないため）。
// プロセス寿命 = アプリ寿命なので明示的な停止は行わない。無効のときは何も取得しない。
func startCollector() {
	resetClaudeSnapshot()
	resetCodexSnapshot()
	go func() {
		ticker := time.NewTicker(usagePollInterval())
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				refreshAllUsage(reasonTick)
			case <-usageIntervalReset:
				// 設定保存で間隔が変わったら新しい値で張り直す。
				ticker.Reset(usagePollInterval())
			}
		}
	}()
}

// refreshAllUsage は有効なプロバイダーの取得を並行実行する。
func refreshAllUsage(reason refreshReason) {
	var wg sync.WaitGroup
	cfg := snapshotConfig()
	if !cfg.Enabled {
		return
	}
	if cfg.ClaudeEnabled {
		wg.Add(1)
		go func() { defer wg.Done(); refreshUsage(reason) }()
	}
	if cfg.CodexEnabled {
		wg.Add(1)
		go func() { defer wg.Done(); refreshCodexUsage(reason) }()
	}
	wg.Wait()
}

type AllUsageSnapshots struct {
	Claude UsageSnapshot `json:"claude"`
	Codex  UsageSnapshot `json:"codex"`
}

func getAllUsageSnapshots() AllUsageSnapshots {
	return AllUsageSnapshots{Claude: getUsageSnapshot(), Codex: getCodexUsageSnapshot()}
}

func getUsageSnapshot() UsageSnapshot      { return claudeUsage.get() }
func getCodexUsageSnapshot() UsageSnapshot { return codexUsage.get() }

// Start は AI 使用量の機能を始める。メインの goroutine（runtime.LockOSThread 済み）から、
// メイン WebView の生成後・w.Run() の前に呼ぶ。設定が OFF（既定）のうちは、認証 WebView2 を
// 作らず、取得もしない。
func Start(h Host) {
	host = h
	startOnce.Do(func() {
		initNotifyLog()
		loadNotifyState()
		startCollector()
	})
	Apply()
}

// Apply は設定の変更を反映する: ON になったプロバイダーの補助 WebView を生成し、
// OFF になったものを破棄する。どの goroutine からでも呼べる。
func Apply() {
	hostDispatch(func() {
		cfg := snapshotConfig()
		for _, v := range allViews {
			v.sync(cfg)
		}
		claudeCLI.sync(cfg)
		codexCLI.sync(cfg)
	})
}
