package aiusage

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// インストール済みの Claude Code から Claude の使用量を受け取る方式（docs/plan-ai-usage-cli.md）。
//
// `claude -p "/usage"` を実行し、応答に付く構造化データ（usage_report）を読む。

// claudeCLIMinVersion は usage_report を返す最初の版（Agent SDK v0.3.273 に対応する CLI）。
var claudeCLIMinVersion = [3]int{2, 1, 273}

// claudeUsageArgs は使用量を聞くときの引数。
//
//   - モデル名は、わざと存在しないものにする。/usage はモデルを使わないので動く。/usage が
//     コマンドとして扱われず、ただの質問として送られた場合は、API に断られてトークンを使わない
//     （--max-turns 0 や --max-budget-usd では、最初の 1 回が送られてしまう）。
//   - --safe-mode で、利用者のフック・プラグイン・MCP・CLAUDE.md を動かさない。
//   - --no-session-persistence で、会話の履歴を残さない。
var claudeUsageArgs = []string{
	"-p", "/usage",
	"--safe-mode", "--tools", "", "--model", "usage-only",
	"--output-format", "stream-json", "--verbose", "--no-session-persistence",
}

// テストで差し替える。
var (
	findClaudeCLI = defaultFindClaudeCLI
	runClaudeCLI  = cliRun(func(exe string, args ...string) ([]byte, error) { return runCLI(exe, args, nil) })
)

var claudeCLIVersion cliVersionCheck

// defaultFindClaudeCLI は claude の実行ファイルを探す。インストール直後は、起動済みのアプリの PATH に
// まだ入っていないので、公式インストーラーの置き場所も見る。
func defaultFindClaudeCLI() string {
	if p, err := exec.LookPath("claude"); err == nil && filepath.IsAbs(p) {
		return p
	}
	if home, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(home, ".local", "bin", "claude.exe")
		if isRegularFile(p) {
			return p
		}
	}
	return ""
}

type cliAuthStatus struct {
	LoggedIn         bool   `json:"loggedIn"`
	AuthMethod       string `json:"authMethod"`
	SubscriptionType string `json:"subscriptionType"`
	// メールアドレスや組織名も返るが、使わないので読まない。
}

// cliPlanName は "pro" → "Claude Pro"。
func cliPlanName(s string) string {
	if s == "" {
		return ""
	}
	return "Claude " + strings.ToUpper(s[:1]) + s[1:]
}

type cliUsageLimit struct {
	Kind     string   `json:"kind"`
	Percent  *float64 `json:"percent"`
	ResetsAt *string  `json:"resets_at"`
}

type cliUsageReport struct {
	RateLimits *struct {
		Limits     []cliUsageLimit `json:"limits"`
		ExtraUsage *struct {
			IsEnabled    bool     `json:"is_enabled"`
			MonthlyLimit *float64 `json:"monthly_limit"` // 最小単位（USD ならセント）
			UsedCredits  *float64 `json:"used_credits"`
			Currency     string   `json:"currency"`
		} `json:"extra_usage"`
	} `json:"rate_limits"`
}

// parseCLIUsage は stream-json の出力から使用量を取り出す。
func parseCLIUsage(out []byte, now time.Time) (UsageSnapshot, *cliError) {
	var report *cliUsageReport
	for _, line := range bytes.Split(out, []byte("\n")) {
		if !bytes.Contains(line, []byte(`"usage_report"`)) {
			continue
		}
		var m struct {
			Type   string          `json:"type"`
			Report *cliUsageReport `json:"usage_report"`
		}
		if json.Unmarshal(line, &m) == nil && m.Type == "assistant" && m.Report != nil {
			report = m.Report
		}
	}
	if report == nil {
		return UsageSnapshot{}, &cliError{Reason: cliUnsupported}
	}
	if report.RateLimits == nil || report.RateLimits.Limits == nil {
		return UsageSnapshot{}, cliTemporary("Claude Code が使用量を取得できませんでした")
	}
	snap := UsageSnapshot{Provider: "claude", Source: sourceCLI, AuthState: "ok", UpdatedAt: now}
	found := false
	for _, l := range report.RateLimits.Limits {
		if l.Percent == nil {
			continue
		}
		w := mapClaudeWindow(&rawClaudeWindow{Utilization: *l.Percent, ResetsAt: l.ResetsAt})
		switch l.Kind {
		case "session":
			w.Label = "5時間"
			snap.FiveHour, found = w, true
		case "weekly_all":
			w.Label = "7日"
			snap.SevenDay, found = w, true
		}
	}
	if !found {
		return UsageSnapshot{}, &cliError{Reason: cliUnsupported}
	}

	// 表示も通知も USD だけに対応している（他の通貨は、最小単位も記号も違う）。
	if e := report.RateLimits.ExtraUsage; e != nil && e.IsEnabled && e.UsedCredits != nil && (e.Currency == "" || e.Currency == "USD") {
		// リセット日は返らないので、WEB 方式と同じく翌月 1 日 (UTC) を入れる。
		u := now.UTC()
		reset := time.Date(u.Year(), u.Month()+1, 1, 0, 0, 0, 0, time.UTC)
		snap.Overage = &OverageInfo{AmountUsed: *e.UsedCredits / 100, ResetsAt: &reset}
		if e.MonthlyLimit != nil && *e.MonthlyLimit > 0 {
			limit := *e.MonthlyLimit / 100
			snap.Overage.SpendingLimit = &limit
		}
	}
	return snap, nil
}

// fetchClaudeCLI は、版 → ログイン状態 → 使用量の順に聞く。版を先に見るのは、古い CLI が
// auth status などを知らず、質問として送ってしまうのを防ぐため。
func fetchClaudeCLI(ctx context.Context) (UsageSnapshot, *cliError) {
	run := runClaudeCLI.until(ctx)
	exe := findClaudeCLI()
	if exe == "" {
		return UsageSnapshot{}, &cliError{Reason: cliNotInstalled}
	}
	if cerr := claudeCLIVersion.ok(exe, "Claude Code", claudeCLIMinVersion, run); cerr != nil {
		return UsageSnapshot{}, cerr
	}
	out, err := run(exe, "auth", "status")
	var auth cliAuthStatus
	if json.Unmarshal(out, &auth) != nil {
		return UsageSnapshot{}, cliRunError("Claude Code", err)
	}
	if !auth.LoggedIn {
		return UsageSnapshot{}, &cliError{Reason: cliNotLoggedIn}
	}
	if auth.AuthMethod == "api_key" {
		return UsageSnapshot{}, &cliError{Reason: cliNoPlan}
	}
	out, err = run(exe, claudeUsageArgs...)
	if len(out) == 0 {
		return UsageSnapshot{}, cliRunError("Claude Code", err)
	}
	snap, cerr := parseCLIUsage(out, time.Now())
	if cerr == nil {
		snap.SubscriptionType = cliPlanName(auth.SubscriptionType)
	}
	return snap, cerr
}
