package aiusage

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// 使用量を照会してよいかの判定。照会はすべて authView.refresh を通り、ページ内のスクリプトが
// 自分の判断で照会することはない。429 の待機とログイン切れの停止は、ここだけで決める。

// refreshReason は照会のきっかけ。
type refreshReason int

const (
	reasonTick   refreshReason = iota // 定期照会
	reasonManual                      // 利用者による「今すぐ更新」
	reasonLogin                       // ログイン画面の表示中と、閉じた直後の確認
	reasonPage                        // 補助ページの読み込み完了、起動後に初回取得が来ないとき
)

const (
	// pageGrace は、こちらから補助ページを開いた後、ページの読み込み完了を照会のきっかけとして
	// 扱う時間。ログイン状態の反映やリダイレクトで、読み込みが複数回になることがあるため。
	// 期限を設けるのは、サイト側の再読み込みの繰り返しで照会が続くのを防ぐため。
	pageGrace = 45 * time.Second

	// minBackoffCap は、Retry-After の無い 429 が続いたときの待機の上限。取得間隔が長いときは、
	// 上限が間隔以下になって延びなくなるので、間隔の 2 倍を上限にする（backoffWait）。
	minBackoffCap = time.Hour

	// maxRetryAfter は Retry-After として受け入れる最長の時間。壊れた値で取得が事実上
	// 止まったままになることと、time.Duration の桁あふれを防ぐ。
	maxRetryAfter = 7 * 24 * time.Hour
)

// allowRefresh は、待機中でないときに、きっかけと認証状態から照会してよいかを返す。
//
//   - ログイン切れ（needs_login）: 定期照会は止める。ログイン画面を出している間と、利用者の操作は通す。
//     取得に成功すれば authState が変わり、定期照会も自動で再開する。
//   - 読み込み完了: まだ取得できていないときだけ使う。取得済みなら、次は定期照会に任せる。
func allowRefresh(reason refreshReason, authState string, loginVisible, inPageGrace bool) bool {
	switch reason {
	case reasonTick:
		return authState != "needs_login" || loginVisible
	case reasonPage:
		return authState == "init" || (authState != "ok" && (loginVisible || inPageGrace))
	default:
		return true
	}
}

// parseRetryAfter は Retry-After（秒数または HTTP 日付）を待ち時間にする。
// 無い・解釈できない・過去の日付のときは ok=false。
func parseRetryAfter(s string, now time.Time) (d time.Duration, ok bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	if strings.Trim(s, "0123456789") == "" {
		sec, err := strconv.ParseInt(s, 10, 64)
		if err != nil || sec > int64(maxRetryAfter/time.Second) {
			return maxRetryAfter, true // 桁あふれを含む
		}
		return time.Duration(sec) * time.Second, true
	}
	t, err := http.ParseTime(s)
	if err != nil || !t.After(now) {
		return 0, false
	}
	return min(t.Sub(now), maxRetryAfter), true
}

// backoffWait は、Retry-After の無い 429 が failures 回続いたときの待ち時間。
// 間隔の 2 倍、4 倍、8 倍…と延ばし、max(1 時間, 間隔の 2 倍) で止める。
//
// 間隔の 1 割を引くのは、定期照会の時刻とちょうど重なったときに、応答にかかった時間の分だけ
// 期限が後ろへずれて、さらに 1 回ぶん見送られるのを防ぐため（statusCacheTTL と同じ考え方）。
func backoffWait(interval time.Duration, failures int) time.Duration {
	limit := max(minBackoffCap, 2*interval)
	wait := interval
	for i := 0; i < failures && wait < limit; i++ {
		wait *= 2
	}
	return min(wait, limit) - interval/10
}

// noteRateLimited は 429 を記録し、次に照会してよい時刻を決めて返す。
func (v *authView) noteRateLimited(retryAfter string, now time.Time) time.Time {
	v.gateMu.Lock()
	defer v.gateMu.Unlock()
	v.rateLimits++
	wait, ok := parseRetryAfter(retryAfter, now)
	if !ok {
		wait = backoffWait(usagePollInterval(), v.rateLimits)
	}
	v.waitUntil = now.Add(wait)
	notifyLog("%s: 429 を受けたため、%v 待機します（連続 %d 回、Retry-After=%v）", v.p.id, wait, v.rateLimits, ok)
	return v.waitUntil
}

// noteSuccess は、取得の成功で待機を解き、通常の間隔に戻す。
func (v *authView) noteSuccess() {
	v.gateMu.Lock()
	v.rateLimits, v.waitUntil = 0, time.Time{}
	v.gateMu.Unlock()
}

func (v *authView) successCount() uint64 {
	v.gateMu.Lock()
	defer v.gateMu.Unlock()
	return v.successes
}

// waiting は 429 の待機中かと、その期限を返す。
func (v *authView) waiting(now time.Time) (time.Time, bool) {
	v.gateMu.Lock()
	defer v.gateMu.Unlock()
	return v.waitUntil, now.Before(v.waitUntil)
}

// notePageOpened は、こちらから補助ページを開いた（または利用者がログイン画面を閉じた）時刻を記録する。
func (v *authView) notePageOpened(now time.Time) {
	v.gateMu.Lock()
	v.pageOpened = now
	v.gateMu.Unlock()
}

func (v *authView) inPageGrace(now time.Time) bool {
	v.gateMu.Lock()
	defer v.gateMu.Unlock()
	return !v.pageOpened.IsZero() && now.Sub(v.pageOpened) < pageGrace
}

func (v *authView) currentAuthState() string {
	if v.p.authState == nil {
		return ""
	}
	return v.p.authState()
}

// mayRefresh は、いま照会してよいかを返す。429 の待機は、きっかけによらず守る。
func (v *authView) mayRefresh(reason refreshReason, now time.Time) bool {
	state := v.currentAuthState()
	if until, ok := v.waiting(now); ok {
		// 待機中に補助ページを作り直すと、状態が init に戻る。「取得中…」のままにせず理由を出す。
		if state == "init" {
			v.p.reportError("network_error", rateLimitMessage(until))
		}
		return false
	}
	return allowRefresh(reason, state, v.visible.Load(), v.inPageGrace(now))
}

func rateLimitMessage(until time.Time) string {
	return fmt.Sprintf("アクセス制限 (429)。%s まで待機します", until.Local().Format("1/2 15:04"))
}

// onRateLimited は使用量などの照会が 429 を返したときの処理（Bind コールバックから呼ぶ）。
func (v *authView) onRateLimited(retryAfter string) {
	until := v.noteRateLimited(retryAfter, time.Now())
	v.p.reportError("network_error", rateLimitMessage(until))
	v.signalDone()
}

// onUsageOK は使用量を取得できたときの処理。aux は、使用量の後に照会する補助情報（プラン・表示名）が
// 429 だったときだけ非 nil で、使用量は表示したまま待機に入る。
func (v *authView) onUsageOK(aux *rawRateLimit) {
	v.gateMu.Lock()
	v.successes++
	v.gateMu.Unlock()
	if aux != nil {
		v.noteRateLimited(aux.RetryAfter, time.Now())
		return
	}
	v.noteSuccess()
}

// rawRateLimit は補助情報の照会が 429 だったことを、使用量と一緒に JS から受け取るための構造体。
type rawRateLimit struct {
	RetryAfter string `json:"retryAfter"`
}
