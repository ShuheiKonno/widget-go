package aiusage

import (
	"context"
	"fmt"
	"os"
	"sync"
)

// 使用量の取得方式（Settings.ClaudeSource / CodexSource）。
const (
	sourceCLI = "cli" // インストール済みの公式 CLI に聞く（cli.go）
	sourceWeb = "web" // 補助 WebView でログインし、ページ内から取得する（authview.go）
)

func sourceOf(c Settings, provider string) string {
	if provider == "codex" {
		return c.CodexSource
	}
	return c.ClaudeSource
}

// viaWeb は、補助 WebView を使うか。通知などの「有効か」は providerEnabled を使うこと
// （混ぜると、CLI 方式で通知まで止まる）。
func viaWeb(c Settings, provider string) bool {
	return providerEnabled(c, provider) && sourceOf(c, provider) == sourceWeb
}

func viaCLI(c Settings, provider string) bool {
	return c.Enabled && providerEnabled(c, provider) && sourceOf(c, provider) == sourceCLI
}

// usageCache は 1 つのサービスの、最新のスナップショット。
//
// 方式の判定と書き込みは、同じロックの中で行う。設定の変更後に reset が同じロックを取るので、
// 判定の直後に方式が変わっても、書き込んだ値はそこで消える。
type usageCache struct {
	provider string
	mu       sync.RWMutex
	snap     UsageSnapshot
	cancel   context.CancelFunc // 実行中の CLI 方式の取得を取り消す（begin）
}

var (
	claudeUsage = &usageCache{provider: "claude"}
	codexUsage  = &usageCache{provider: "codex"}
)

func (c *usageCache) get() UsageSnapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.snap
}

// reset は値を消し、実行中の CLI 方式の取得を取り消す。UI スレッドからも呼ぶので、取得の終わりは待たない。
func (c *usageCache) reset() {
	c.mu.Lock()
	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}
	c.snap = UsageSnapshot{Provider: c.provider, Source: sourceOf(snapshotConfig(), c.provider), AuthState: "init"}
	c.mu.Unlock()
}

// begin は CLI 方式の取得を始める。ctx は、その後に reset されると取り消される。方式や ON/OFF を
// 切り替えて元に戻した場合も、前の取得の結果を区別して捨てられる。CLI 方式が無効なら ok は false。
func (c *usageCache) begin() (ctx context.Context, cancel context.CancelFunc, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !viaCLI(snapshotConfig(), c.provider) {
		return nil, nil, false
	}
	ctx, cancel = context.WithCancel(context.Background())
	c.cancel = cancel
	return ctx, cancel, true
}

// accepts は、source 方式の取得の結果を受け付けてよいか。c.mu の中で呼ぶ。方式を切り替えた後に遅れて
// 届いたもの、取り消されたもの、OFF にされた後の CLI 方式の結果は受け付けない。
func (c *usageCache) accepts(ctx context.Context, source string) bool {
	cfg := snapshotConfig()
	return ctx.Err() == nil && sourceOf(cfg, c.provider) == source && (source != sourceCLI || viaCLI(cfg, c.provider))
}

// publish はスナップショットを差し替える。受け付けなかったら false を返す。
// ctx は CLI 方式では begin のもの、WEB 方式では context.Background()。
func (c *usageCache) publish(ctx context.Context, snap UsageSnapshot) bool {
	c.mu.Lock()
	if !c.accepts(ctx, snap.Source) {
		c.mu.Unlock()
		return false
	}
	c.snap = snap
	c.mu.Unlock()
	notifyChanged()
	return true
}

// setError は、前の値（UpdatedAt を含む）を残したままエラーにする。state が "ok" なら、失敗の記録だけを残す。
func (c *usageCache) setError(ctx context.Context, source, state, msg string) {
	c.mu.Lock()
	if !c.accepts(ctx, source) {
		c.mu.Unlock()
		return
	}
	c.snap.AuthState = state
	c.snap.LastError = msg
	c.mu.Unlock()
	fmt.Fprintf(os.Stderr, "[%s-usage] %s %s\n", c.provider, state, msg)
	notifyChanged()
}
