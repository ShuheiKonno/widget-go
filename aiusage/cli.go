package aiusage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// CLI 方式の共通部分（docs/plan-ai-usage-cli.md）。サービスごとの聞き方は claudecli.go / codexcli.go。
//
// 通信と認証は、それぞれの公式 CLI が行う。認証ファイルやトークンを、このアプリが読むことはない。

const (
	cliExitWait  = 3 * time.Second // 応答を受け取った後、終了を待つ長さ
	cliMaxOutput = 4 << 20

	// 「今すぐ更新」の連打で、プロセスを続けて起動しない。
	cliManualGap = 10 * time.Second

	// 使用率を返さない CLI やアカウントに、毎回の定期取得で聞き直さない。
	cliUnsupportedWait = time.Hour
)

// cliTimeout は 1 回の実行の上限。通常は 1〜2 秒で終わる（テストで短くする）。
var cliTimeout = 45 * time.Second

// 使用量を出せない理由（UsageSnapshot.Reason）。利用者がすることが違うので区別する。
const (
	cliNotInstalled = "not_installed"
	cliOutdated     = "outdated"
	cliNotLoggedIn  = "not_logged_in"
	cliNoPlan       = "no_plan"     // API キーなど、プランの使用枠が無い認証
	cliUnsupported  = "unsupported" // 応答に使用率が無い
)

// cliError は取得できなかった理由。Reason が空なら一時的な失敗。
// Msg は画面に出るので、CLI の生の出力（URL や応答の本文を含みうる）を入れない。
type cliError struct{ Reason, Msg string }

func (e *cliError) Error() string { return e.Reason + " " + e.Msg }

func cliTemporary(msg string) *cliError { return &cliError{Msg: msg} }

// cliRunError は実行の失敗。name は "Claude Code" / "Codex CLI"。
func cliRunError(name string, err error) *cliError {
	if errors.Is(err, context.Canceled) {
		return cliTemporary(name + " への問い合わせを取り消しました")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return cliTemporary(name + " の応答がありません")
	}
	notifyLog("%s: 実行できません: %v", name, err)
	return cliTemporary(name + " を実行できませんでした")
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// limitedBuffer は、上限を超えた分を捨てる。bytes.Buffer を埋め込まないこと（io.Copy が Write ではなく
// ReadFrom を使い、上限が効かなくなる）。
type limitedBuffer struct{ buf bytes.Buffer }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := cliMaxOutput - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

// cliRun は CLI を 1 回実行する（runClaudeCLI / runCodexCLI）。
type cliRun func(exe string, args ...string) ([]byte, error)

// until は、ctx が取り消された後は新しく起動しない cliRun を返す。実行中のものは止めない
// （CLI が認証情報を書き換えている途中で止めると、利用者が CLI からログアウトされるおそれがある）。
func (run cliRun) until(ctx context.Context) cliRun {
	return func(exe string, args ...string) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return run(exe, args...)
	}
}

// cliTalk は、起動したプロセスとのやり取り。返した内容が runCLI の結果になる。
type cliTalk func(stdin io.Writer, stdout io.Reader) ([]byte, error)

// runCLI は CLI を実行する。talk が nil なら終わるまで待って標準出力を返す。終了コードが 0 以外でも、
// 出力は返す（claude auth status は未ログインのとき 1 で終わる）。talk があれば、その結果を返し、
// 標準入力を閉じて終わらせる。標準エラーは、何が書かれるか分からないので読まない。
func runCLI(exe string, args []string, talk cliTalk) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), cliTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Dir, _ = os.UserHomeDir()
	cmd.Env = append(os.Environ(), "DISABLE_AUTOUPDATER=1") // Claude Code の自動更新を、この実行では動かさない
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	cmd.WaitDelay = 2 * time.Second

	// npm 版は .cmd の下で動く。時間切れやアプリの終了で、子プロセスまで終わらせる。
	// 終わらせられない状態では動かさない。
	job, err := newKillOnCloseJob()
	if err != nil {
		return nil, fmt.Errorf("ジョブを作れません: %w", err)
	}
	defer windows.CloseHandle(job)
	cmd.Cancel = func() error {
		_ = windows.TerminateJobObject(job, 1)
		return cmd.Process.Kill()
	}

	var out limitedBuffer
	var stdin io.WriteCloser
	var stdout io.ReadCloser
	if talk == nil {
		cmd.Stdout = &out
	} else {
		if stdin, err = cmd.StdinPipe(); err != nil {
			return nil, err
		}
		if stdout, err = cmd.StdoutPipe(); err != nil {
			return nil, err
		}
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	if err := assignToJob(job, cmd.Process.Pid); err != nil {
		cancel()
		_ = cmd.Wait()
		return nil, fmt.Errorf("ジョブに登録できません: %w", err)
	}

	var reply []byte
	var talkErr error
	if talk != nil {
		type result struct {
			b   []byte
			err error
		}
		done := make(chan result, 1)
		go func() { b, err := talk(stdin, stdout); done <- result{b, err} }()
		select {
		case r := <-done:
			reply, talkErr = r.b, r.err
		case <-ctx.Done():
			talkErr = ctx.Err()
		}
		stdin.Close()
		defer time.AfterFunc(cliExitWait, cancel).Stop()
	}
	timedOut := ctx.Err()
	err = cmd.Wait()
	if talk == nil {
		reply, timedOut = out.buf.Bytes(), ctx.Err()
	} else if talkErr == nil {
		return reply, nil // 応答は受け取った。終わり方は問わない
	} else {
		err = talkErr
	}
	if timedOut != nil {
		return nil, timedOut
	}
	return reply, err
}

// newKillOnCloseJob は、ハンドルを閉じると（このアプリが終了したときも）中のプロセスが終わるジョブを作る。
func newKillOnCloseJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

// assignToJob は pid をジョブに入れる。登録する前に終わっていたら、入れるものが無いので成功とする。
func assignToJob(job windows.Handle, pid int) error {
	p, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(p)
	err = windows.AssignProcessToJobObject(job, p)
	if state, _ := windows.WaitForSingleObject(p, 0); err != nil && state == windows.WAIT_OBJECT_0 {
		return nil
	}
	return err
}

// "2.1.358 (Claude Code)" / "codex-cli 0.180.0"
var cliVersionRe = regexp.MustCompile(`(?m)^(?:codex-cli )?(\d+)\.(\d+)\.(\d+)`)

func parseCLIVersion(s string) (v [3]int, ok bool) {
	m := cliVersionRe.FindStringSubmatch(s)
	if m == nil {
		return v, false
	}
	for i := range v {
		v[i], _ = strconv.Atoi(m[i+1])
	}
	return v, true
}

func versionLess(a, b [3]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// cliVersionCheck は、使える版だと確かめた .exe を覚える。更新されるまで確かめ直さない
// （cliSource.mu の中で使う）。npm 版の .cmd は、中身の版が変わっても日時が変わらないので覚えない。
type cliVersionCheck struct {
	exe string
	mod time.Time
}

// ok は exe が min 以上の版かを確かめる。古ければ cliOutdated。
func (c *cliVersionCheck) ok(exe, name string, min [3]int, run cliRun) *cliError {
	var mod time.Time
	if info, err := os.Stat(exe); err == nil && strings.EqualFold(filepath.Ext(exe), ".exe") {
		mod = info.ModTime()
	}
	if c.exe == exe && !mod.IsZero() && c.mod.Equal(mod) {
		return nil
	}
	out, err := run(exe, "--version")
	v, ok := parseCLIVersion(string(out))
	if !ok {
		return cliRunError(name, err)
	}
	if versionLess(v, min) {
		return &cliError{Reason: cliOutdated}
	}
	c.exe, c.mod = exe, mod
	return nil
}

// cliSource は、1 つのサービスの CLI 方式の取得と、その待機。
type cliSource struct {
	usage   *usageCache
	fetch   func(context.Context) (UsageSnapshot, *cliError)
	publish func(context.Context, UsageSnapshot) bool // 取得できた値を反映し、通知する

	mu       sync.Mutex // 同時に 1 つだけ実行する。以下の変数も守る
	lastRun  time.Time
	wait     time.Time // 定期取得を控える期限
	failures int

	starts sync.WaitGroup // Apply が起こした取得（テストで終わりを待つ）
}

var (
	claudeCLI = &cliSource{usage: claudeUsage, fetch: fetchClaudeCLI, publish: publishClaudeSnapshot}
	codexCLI  = &cliSource{usage: codexUsage, fetch: fetchCodexCLI, publish: publishCodexSnapshot}
)

// sync は設定の変更を反映する。補助 WebView の破棄はスナップショットを消すので、必ずその後に呼ぶ。
func (s *cliSource) sync(cfg Settings) {
	if sourceOf(cfg, s.usage.provider) != sourceCLI {
		return
	}
	if !viaCLI(cfg, s.usage.provider) {
		s.usage.reset() // OFF の間の古い値を、次に ON にしたときに出さない
		return
	}
	s.starts.Go(func() { s.refresh(reasonPage) }) // まだ値が無いときだけ実行される
}

// refresh は取得する。完了まで待つので、UI スレッドから呼ばないこと。
func (s *cliSource) refresh(reason refreshReason) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	switch reason {
	case reasonTick:
		if now.Before(s.wait) {
			return
		}
	case reasonPage: // ON にした直後や、方式を切り替えた直後の最初の取得
		if s.usage.get().AuthState != "init" {
			return
		}
	default:
		if now.Sub(s.lastRun) < cliManualGap {
			return
		}
	}
	// 順番を待っている間に設定が変わることがあるので、ここで確かめる。
	ctx, cancel, ok := s.usage.begin()
	if !ok {
		return
	}
	defer cancel()
	snap, cerr := s.fetch(ctx)
	if ctx.Err() != nil {
		return // 取得の間に、方式や ON/OFF が変わった。値も待機も残さない
	}
	s.lastRun = time.Now()
	if cerr == nil {
		s.failures, s.wait = 0, time.Time{}
		s.publish(ctx, snap)
		return
	}
	notifyLog("%s cli: 取得できません（%s）", s.usage.provider, cerr)
	switch cerr.Reason {
	case "": // 一時的な失敗。前の値は残す
		// 1 回目は次の定期取得で聞き直す（起動直後は、まだ回線が無いことがある）。
		s.wait = s.lastRun.Add(backoffWait(usagePollInterval(), s.failures))
		s.failures++
		// 値があるときの 1 回だけの失敗は、エラー表示にしない。失敗したことは LastError に残し、
		// 設定画面にだけ出す（「確認」を押した人に、古い値を今の結果と思わせないため）。
		state := "network_error"
		if s.failures == 1 && s.usage.get().AuthState == "ok" {
			state = "ok"
		}
		s.usage.setError(ctx, sourceCLI, state, cerr.Msg)
		return
	case cliUnsupported:
		s.wait = s.lastRun.Add(cliUnsupportedWait)
	default: // 利用者が直せば次の定期取得で気づく。確かめるだけなら軽い
		s.failures, s.wait = 0, time.Time{}
	}
	s.usage.publish(ctx, UsageSnapshot{Provider: s.usage.provider, Source: sourceCLI, AuthState: "unavailable", Reason: cerr.Reason})
}
