package aiusage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

type codexUsageResponse struct {
	PlanType  string `json:"plan_type"`
	RateLimit struct {
		PrimaryWindow   *codexRateWindow `json:"primary_window"`
		SecondaryWindow *codexRateWindow `json:"secondary_window"`
	} `json:"rate_limit"`
	Credits struct {
		HasCredits bool   `json:"has_credits"`
		Balance    string `json:"balance"`
		Unlimited  bool   `json:"unlimited"`
	} `json:"credits"`
}

type codexRateWindow struct {
	UsedPercent        float64 `json:"used_percent"`
	LimitWindowSeconds int64   `json:"limit_window_seconds"`
	ResetAt            int64   `json:"reset_at"`
}

func applyCodexUsageIdentity(raw codexUsageResponse, email, name string) {
	snap := codexSnapshot(raw, sourceWeb, time.Now())
	snap.Email, snap.DisplayName = email, name
	publishCodexSnapshot(context.Background(), snap)
}

// codexSnapshot は、どちらの方式でも同じ規則で、枠・プラン・クレジットを変換する。
func codexSnapshot(raw codexUsageResponse, source string, now time.Time) UsageSnapshot {
	five, seven := classifyCodexWindows(raw.RateLimit.PrimaryWindow, raw.RateLimit.SecondaryWindow)
	snap := UsageSnapshot{
		Provider: "codex", Source: source, FiveHour: five, SevenDay: seven,
		SubscriptionType: codexPlanLabel(raw.PlanType), AuthState: "ok", UpdatedAt: now,
	}
	if raw.Credits.HasCredits || raw.Credits.Balance != "" {
		if balance, err := strconv.ParseFloat(raw.Credits.Balance, 64); err == nil {
			snap.CreditBalance = &balance
		}
	}
	return snap
}

// formatCredits は Codex のクレジット残高を整数に丸めて返す。
// クレジットはドルではなく OpenAI 独自の単位なので、通貨記号は付けない。
func formatCredits(balance float64) string {
	return strconv.FormatInt(int64(math.Round(balance)), 10)
}

func classifyCodexWindows(primary, secondary *codexRateWindow) (UsageWindow, UsageWindow) {
	var five, seven UsageWindow
	for _, w := range []*codexRateWindow{primary, secondary} {
		if w == nil {
			continue
		}
		mapped := mapCodexWindow(w)
		if w.LimitWindowSeconds >= 24*60*60 {
			if seven.Label == "" || w.LimitWindowSeconds > windowSeconds(seven.Label) {
				seven = mapped
			}
		} else if five.Label == "" {
			five = mapped
		}
	}
	return five, seven
}

func mapCodexWindow(w *codexRateWindow) UsageWindow {
	label := formatWindowLabel(w.LimitWindowSeconds)
	out := UsageWindow{Utilization: w.UsedPercent, Label: label}
	if w.ResetAt > 0 {
		t := time.Unix(w.ResetAt, 0)
		out.ResetsAt = &t
	}
	return out
}

func formatWindowLabel(sec int64) string {
	switch sec {
	case 5 * 60 * 60:
		return "5時間"
	case 7 * 24 * 60 * 60:
		return "7日"
	}
	if sec >= 24*60*60 && sec%(24*60*60) == 0 {
		return fmt.Sprintf("%d日", sec/(24*60*60))
	}
	if sec >= 60*60 && sec%(60*60) == 0 {
		return fmt.Sprintf("%d時間", sec/(60*60))
	}
	return "利用枠"
}

func windowSeconds(label string) int64 {
	if strings.HasSuffix(label, "日") {
		n, _ := strconv.ParseInt(strings.TrimSuffix(label, "日"), 10, 64)
		return n * 86400
	}
	return 0
}

func codexIdentity(token string) (string, string) {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return "", ""
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", ""
	}
	var claims map[string]any
	if json.Unmarshal(b, &claims) != nil {
		return "", ""
	}
	email, _ := claims["email"].(string)
	name, _ := claims["name"].(string)
	if profile, ok := claims["https://api.openai.com/profile"].(map[string]any); ok {
		if name == "" {
			name, _ = profile["name"].(string)
		}
	}
	return email, name
}

func codexPlanLabel(plan string) string {
	switch strings.ToLower(plan) {
	case "plus":
		return "ChatGPT Plus"
	case "pro", "prolite":
		return "ChatGPT Pro"
	case "team":
		return "ChatGPT Team"
	case "business":
		return "ChatGPT Business"
	case "enterprise":
		return "ChatGPT Enterprise"
	case "edu", "education":
		return "ChatGPT Edu"
	case "free", "guest":
		return "ChatGPT Free"
	}
	// 契約の形ごとに細かい名前が付く（self_serve_business_usage_based など）。
	switch p := strings.ToLower(plan); {
	case p == "" || p == "unknown":
		return "Codex"
	case strings.HasPrefix(p, "self_serve_business"):
		return "ChatGPT Business"
	case strings.HasPrefix(p, "enterprise_"):
		return "ChatGPT Enterprise"
	case strings.HasPrefix(p, "edu_"):
		return "ChatGPT Edu"
	}
	return "ChatGPT " + strings.ToUpper(plan[:1]) + plan[1:]
}
