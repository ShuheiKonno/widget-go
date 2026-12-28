package aiusage

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// 取得の間に設定を往復させても、前の取得の結果・エラー・待機を残さず、新しく取得し直す。
func TestToggleDuringCLIFetch(t *testing.T) {
	off := func(c *Settings) { c.Enabled = false }
	on := func(c *Settings) { c.Enabled = true }
	web := func(c *Settings) { c.CodexSource = sourceWeb }
	cli := func(c *Settings) { c.CodexSource = sourceCLI }
	for _, c := range []struct {
		name     string
		away     func(*Settings)
		back     func(*Settings)
		oldError bool
	}{
		{"OFF → ON、前の取得は成功", off, on, false},
		{"OFF → ON、前の取得は失敗", off, on, true},
		{"WEB → CLI、前の取得は成功", web, cli, false},
		{"WEB → CLI、前の取得は失敗", web, cli, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			stubWebView(t)
			f := withCodexCLI(t)
			started, release := make(chan struct{}), make(chan struct{})
			first := true
			run := runCodexCLI
			runCodexCLI = func(exe string, args ...string) ([]byte, error) {
				if args[0] == "app-server" && first {
					first = false
					close(started)
					<-release
					if c.oldError {
						return nil, context.DeadlineExceeded
					}
					return []byte(codexNormal), nil
				}
				return run(exe, args...)
			}
			f.reply = strings.Replace(codexNormal, `"usedPercent":21`, `"usedPercent":63`, 1)

			Apply()
			<-started
			change := func(m func(*Settings)) {
				before := snapshotConfig().CodexSource
				mutateConfig(m)
				if snapshotConfig().CodexSource != before {
					resetCodexSnapshot() // handleSetOption と同じ
				}
				Apply() // 取得の終わりを待たずに戻る
			}
			change(c.away)
			change(c.back)
			close(release)
			codexCLI.starts.Wait()
			if s := getCodexUsageSnapshot(); s.AuthState != "ok" || s.FiveHour.Utilization != 63 {
				t.Errorf("新しい取得の値になっていない: %q %v", s.AuthState, s.FiveHour.Utilization)
			}
			if codexCLI.failures != 0 || !codexCLI.wait.IsZero() {
				t.Errorf("前の取得の待機が残っている: %d %v", codexCLI.failures, codexCLI.wait)
			}
		})
	}
}

// 取得の間に OFF にしたら、続きのコマンドを起動せず、エラーも残さない。
func TestOffStopsNextCLICommand(t *testing.T) {
	stubWebView(t)
	off := func() { mutateConfig(func(c *Settings) { c.Enabled = false }); Apply() }
	t.Run("claude", func(t *testing.T) {
		f := withCLI(t)
		cliConfig(t)
		claudeCLIVersion = cliVersionCheck{}
		run := runClaudeCLI
		runClaudeCLI = func(exe string, args ...string) ([]byte, error) {
			if args[0] == "auth" {
				off()
			}
			return run(exe, args...)
		}
		refreshUsage(reasonManual)
		if want := []string{"--version", "auth"}; !reflect.DeepEqual(f.calls, want) || getUsageSnapshot().AuthState != "init" {
			t.Errorf("呼び出し = %q、状態 = %q", f.calls, getUsageSnapshot().AuthState)
		}
	})
	t.Run("codex", func(t *testing.T) {
		f := withCodexCLI(t)
		codexCLIVersion = cliVersionCheck{}
		run := runCodexCLI
		runCodexCLI = func(exe string, args ...string) ([]byte, error) {
			off()
			return run(exe, args...)
		}
		refreshCodexUsage(reasonManual)
		if want := []string{"--version"}; !reflect.DeepEqual(f.calls, want) || getCodexUsageSnapshot().AuthState != "init" {
			t.Errorf("呼び出し = %q、状態 = %q", f.calls, getCodexUsageSnapshot().AuthState)
		}
	})
}

// 出力が上限を超えても、プロセスを詰まらせずに、上限までで打ち切る。
func TestRunCLIOutputLimit(t *testing.T) {
	dir := t.TempDir()
	big, bat := filepath.Join(dir, "big.txt"), filepath.Join(dir, "big.cmd")
	if err := os.WriteFile(big, []byte(strings.Repeat("a", cliMaxOutput+1<<20)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bat, []byte("@type \""+big+"\"\r\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := runCLI(bat, nil, nil); err != nil || len(out) != cliMaxOutput {
		t.Errorf("出力 = %d バイト（%v）, want %d", len(out), err, cliMaxOutput)
	}
}

// Claude の片方の枠しか返らないとき、無い枠を 0% と出さない。
func TestClaudeCLISingleWindow(t *testing.T) {
	for kind, want := range map[string]string{
		"weekly_all": "Claude モニター\n7日: 75%",
		"session":    "Claude モニター\n短期: 75%",
	} {
		snap, err := parseCLIUsage([]byte(cliOutput(`{"limits":[{"kind":"`+kind+`","percent":75,"resets_at":"2099-12-29T13:00:00+00:00"}]}`)), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if got := buildTrayInfo(DefaultSettings(), snap, UsageSnapshot{}, time.Now()); got.Pct5h != 75 || got.Tooltip != want {
			t.Errorf("%s: %d、%q", kind, got.Pct5h, got.Tooltip)
		}
	}
}

func TestCodexErrorLogHasNoBody(t *testing.T) {
	got := codexErrorLog(-32603, "GET https://chatgpt.com/x failed: 401 Unauthorized; body=secret")
	if got != "codex cli: エラー -32603（HTTP 401）" {
		t.Errorf("ログ = %q", got)
	}
	if got := codexErrorLog(-32600, "Invalid request: secret"); got != "codex cli: エラー -32600" {
		t.Errorf("ログ = %q", got)
	}
}

// 値があるときの 1 回だけの失敗では、表示をエラーにしない。続けて失敗したら、エラーにする。
func TestCLISingleFailureKeepsOK(t *testing.T) {
	fail := false
	usage := &usageCache{provider: "claude"}
	s := &cliSource{usage: usage, publish: usage.publish, fetch: func(context.Context) (UsageSnapshot, *cliError) {
		if fail {
			return UsageSnapshot{}, cliTemporary("失敗")
		}
		return UsageSnapshot{Provider: "claude", Source: sourceCLI, AuthState: "ok", FiveHour: UsageWindow{Utilization: 13}}, nil
	}}
	withCLI(t)
	cliConfig(t)
	usage.reset()
	step := func(name string, reason refreshReason, failed bool, state, msg string) {
		t.Helper()
		fail, s.lastRun, s.wait = failed, time.Time{}, time.Time{}
		s.refresh(reason)
		if got := usage.get(); got.AuthState != state || got.LastError != msg {
			t.Errorf("%s: 状態 = %q、LastError = %q", name, got.AuthState, got.LastError)
		}
	}
	step("値が無いときの失敗", reasonPage, true, "network_error", "失敗")
	step("成功", reasonTick, false, "ok", "")
	step("1 回目", reasonTick, true, "ok", "失敗")
	step("1 回で回復", reasonTick, false, "ok", "")
	step("回復の後の 1 回目", reasonManual, true, "ok", "失敗")
	step("2 回続けて", reasonTick, true, "network_error", "失敗")
	if v := usage.get().FiveHour.Utilization; v != 13 {
		t.Errorf("前の値が消えた: %v", v)
	}
}
