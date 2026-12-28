package aiusage

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// インストール済みの Codex CLI から Codex の使用量を受け取る方式（docs/plan-ai-usage-cli.md）。
//
// `codex app-server` を起動し、標準入出力の JSON-RPC（1 行に 1 つ）で account/rateLimits/read を聞く。
// 会話（thread）は作らないので、モデルに何も送らず、使用枠も減らない。account/read はメールアドレスや
// ID を返すので使わない。

// codexCLIMinVersion は、応答の項目名が今の形（usedPercent / windowDurationMins）だと確かめた最初の版。
var codexCLIMinVersion = [3]int{0, 56, 0}

// codexClientInfo は app-server に名乗る名前。initialize で必須。OpenAI に送られることがある。
var codexClientInfo = map[string]string{
	"name": "desktop-usage-widget", "title": "Desktop usage widget", "version": "1",
}

// テストで差し替える。
var (
	findCodexCLI = defaultFindCodexCLI
	runCodexCLI  = cliRun(defaultRunCodexCLI)
)

var codexCLIVersion cliVersionCheck

// defaultFindCodexCLI は codex の実行ファイルを探す。PATH に無いときは、公式インストーラーの置き場所も見る。
func defaultFindCodexCLI() string {
	if p, err := exec.LookPath("codex"); err == nil && filepath.IsAbs(p) {
		return p
	}
	if dir := os.Getenv("LOCALAPPDATA"); dir != "" {
		p := filepath.Join(dir, "Programs", "OpenAI", "Codex", "bin", "codex.exe")
		if isRegularFile(p) {
			return p
		}
	}
	return ""
}

func defaultRunCodexCLI(exe string, args ...string) ([]byte, error) {
	if len(args) == 1 && args[0] == "app-server" {
		return runCLI(exe, args, askCodexRateLimits)
	}
	return runCLI(exe, args, nil)
}

type codexMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// askCodexRateLimits は app-server とやり取りし、最後の応答の行（エラーの応答も含む）を返す。
func askCodexRateLimits(stdin io.Writer, stdout io.Reader) ([]byte, error) {
	r := bufio.NewReader(io.LimitReader(stdout, cliMaxOutput))
	send := func(m map[string]any) error {
		b, err := json.Marshal(m)
		if err != nil {
			return err
		}
		_, err = stdin.Write(append(b, '\n'))
		return err
	}
	call := func(id int, method string, params any) (line []byte, failed bool, err error) {
		req := map[string]any{"id": id, "method": method}
		if params != nil {
			req["params"] = params
		}
		if err := send(req); err != nil {
			return nil, false, err
		}
		for {
			line, err := r.ReadBytes('\n')
			var m codexMessage
			// 通知は id が無く、サーバーからの要求は（同じ番号の）id と method を持つ。
			if json.Unmarshal(line, &m) == nil && m.Method == "" && string(m.ID) == fmt.Sprint(id) {
				return line, m.Error != nil, nil
			}
			if err != nil {
				return nil, false, fmt.Errorf("%s の応答がありません: %w", method, err)
			}
		}
	}
	line, failed, err := call(1, "initialize", map[string]any{"clientInfo": codexClientInfo})
	if err != nil || failed {
		return line, err
	}
	if err := send(map[string]any{"method": "initialized"}); err != nil {
		return nil, err
	}
	line, _, err = call(2, "account/rateLimits/read", nil)
	return line, err
}

type codexCLIWindow struct {
	UsedPercent        float64 `json:"usedPercent"`
	WindowDurationMins int64   `json:"windowDurationMins"`
	ResetsAt           int64   `json:"resetsAt"`
}

func (w *codexCLIWindow) raw() *codexRateWindow {
	if w == nil {
		return nil
	}
	return &codexRateWindow{UsedPercent: w.UsedPercent, LimitWindowSeconds: w.WindowDurationMins * 60, ResetAt: w.ResetsAt}
}

// parseCodexCLIUsage は account/rateLimits/read の応答の行から使用量を取り出す。
func parseCodexCLIUsage(line []byte, now time.Time) (UsageSnapshot, *cliError) {
	var m codexMessage
	if err := json.Unmarshal(line, &m); err != nil {
		return UsageSnapshot{}, cliRunError("Codex CLI", err)
	}
	if m.Error != nil {
		return UsageSnapshot{}, codexCLIError(m.Error.Code, m.Error.Message)
	}
	var res struct {
		RateLimits struct {
			Primary   *codexCLIWindow `json:"primary"`
			Secondary *codexCLIWindow `json:"secondary"`
			Credits   struct {
				HasCredits bool   `json:"hasCredits"`
				Balance    string `json:"balance"`
			} `json:"credits"`
			PlanType string `json:"planType"`
		} `json:"rateLimits"`
	}
	if err := json.Unmarshal(m.Result, &res); err != nil {
		notifyLog("codex cli: 応答を読めません: %v", err)
		return UsageSnapshot{}, &cliError{Reason: cliUnsupported}
	}
	var raw codexUsageResponse
	raw.PlanType = res.RateLimits.PlanType
	raw.RateLimit.PrimaryWindow = res.RateLimits.Primary.raw()
	raw.RateLimit.SecondaryWindow = res.RateLimits.Secondary.raw()
	raw.Credits.HasCredits = res.RateLimits.Credits.HasCredits
	raw.Credits.Balance = res.RateLimits.Credits.Balance
	snap := codexSnapshot(raw, sourceCLI, now)
	if snap.FiveHour.Label == "" && snap.SevenDay.Label == "" {
		return UsageSnapshot{}, &cliError{Reason: cliUnsupported}
	}
	return snap, nil
}

var codexHTTPStatusRe = regexp.MustCompile(`failed: (\d{3})\b`)

// codexErrorLog は notify.log に書く内容。msg は URL や応答の本文を含みうるので、番号だけにする。
func codexErrorLog(code int, msg string) string {
	s := fmt.Sprintf("codex cli: エラー %d", code)
	if m := codexHTTPStatusRe.FindStringSubmatch(msg); m != nil {
		s += "（HTTP " + m[1] + "）"
	}
	return s
}

// codexCLIError は JSON-RPC のエラーを分類する。msg は画面にもログにも出さない（codexErrorLog）。
func codexCLIError(code int, msg string) *cliError {
	const invalidRequest, methodNotFound = -32600, -32601
	switch {
	case code == invalidRequest && strings.Contains(msg, "chatgpt authentication required"):
		return &cliError{Reason: cliNoPlan}
	case code == invalidRequest && strings.Contains(msg, "authentication required"):
		return &cliError{Reason: cliNotLoggedIn}
	}
	notifyLog("%s", codexErrorLog(code, msg))
	switch {
	case code == invalidRequest || code == methodNotFound:
		return &cliError{Reason: cliUnsupported}
	case strings.Contains(msg, "failed: 401"):
		return cliTemporary("認証に失敗しました。続くときは codex login でログインし直してください")
	}
	return cliTemporary("Codex CLI が使用量を取得できませんでした")
}

// fetchCodexCLI は、版 → 使用量の順に聞く。版を先に見るのは、app-server を知らない古い CLI が、
// それを質問の文として受け取るのを防ぐため。
func fetchCodexCLI(ctx context.Context) (UsageSnapshot, *cliError) {
	run := runCodexCLI.until(ctx)
	exe := findCodexCLI()
	if exe == "" {
		return UsageSnapshot{}, &cliError{Reason: cliNotInstalled}
	}
	if cerr := codexCLIVersion.ok(exe, "Codex CLI", codexCLIMinVersion, run); cerr != nil {
		return UsageSnapshot{}, cerr
	}
	line, err := run(exe, "app-server")
	if err != nil {
		return UsageSnapshot{}, cliRunError("Codex CLI", err)
	}
	return parseCodexCLIUsage(line, time.Now())
}
