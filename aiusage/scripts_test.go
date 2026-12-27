package aiusage

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

// scriptHarness は、取得スクリプトを Node.js の中で動かす最小の偽ブラウザ。通信はせず、
// fetch には routes の模擬応答を返す。タイマーは時刻を進めずに記録し、1.5 秒の遅延だけを実行する。
const scriptHarness = `
const input = JSON.parse(require('fs').readFileSync(0, 'utf8'));
const out = {fetched: [], posts: [], intervals: 0};
global.window = global;
global.top = input.framed ? {} : global;
global.location = {hostname: input.host};
global.document = {cookie: input.cookie || ''};
const realSetTimeout = global.setTimeout;
global.setInterval = () => { out.intervals++; return 1; };
global.setTimeout = (f, ms) => { if (ms === 1500) realSetTimeout(f, 0); return 1; };
global.clearTimeout = () => {};
global.fetch = async (url) => {
  const path = url.split('?')[0];
  out.fetched.push(path);
  const r = input.routes[path];
  if (!r) throw new Error('unexpected ' + path);
  return new Response(JSON.stringify(r.body || {}), {status: r.status, headers: r.headers || {}});
};
for (const n of input.binds) global[n] = (...a) => { out.posts.push([n, ...a.map(String)]); };
(0, eval)(input.script);
realSetTimeout(async () => {
  out.fetchedOnLoad = out.fetched.length;
  if (input.call) await global[input.call]();
  console.log(JSON.stringify(out));
}, 30);
`

type mockResponse struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    any               `json:"body,omitempty"`
}

type scriptInput struct {
	Script string                  `json:"script"`
	Host   string                  `json:"host"`
	Cookie string                  `json:"cookie"`
	Framed bool                    `json:"framed"`
	Call   string                  `json:"call"`
	Binds  []string                `json:"binds"`
	Routes map[string]mockResponse `json:"routes"`
}

type scriptOutput struct {
	Fetched       []string   `json:"fetched"`
	FetchedOnLoad int        `json:"fetchedOnLoad"`
	Posts         [][]string `json:"posts"`
	Intervals     int        `json:"intervals"`
}

func runScript(t *testing.T, in scriptInput) scriptOutput {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js が無いため、取得スクリプトのテストを省略します")
	}
	in.Binds = []string{
		"__postUsageData", "__postLoginRequired", "__postFetchError", "__postRateLimited", "__postPageReady",
		"__postCodexUsageData", "__postCodexLoginRequired", "__postCodexFetchError", "__postCodexRateLimited", "__postCodexPageReady",
	}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, "-e", scriptHarness)
	cmd.Stdin = strings.NewReader(string(b))
	var stderr strings.Builder
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, stderr.String())
	}
	var out scriptOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	return out
}

func claudeInput(call string, routes map[string]mockResponse) scriptInput {
	return scriptInput{Script: authFetcherScript, Host: "claude.ai", Cookie: "lastActiveOrg=org-test", Call: call, Routes: routes}
}

func codexInput(call string, routes map[string]mockResponse) scriptInput {
	return scriptInput{Script: codexAuthFetcherScript, Host: "chatgpt.com", Call: call, Routes: routes}
}

// ページは読み込みの完了を知らせるだけで、自分からは照会せず、定期タイマーも持たない。
func TestScriptsOnlyAnnounceOnLoad(t *testing.T) {
	for _, c := range []struct {
		in    scriptInput
		ready string
	}{
		{claudeInput("", nil), "__postPageReady"},
		{codexInput("", nil), "__postCodexPageReady"},
	} {
		out := runScript(t, c.in)
		if out.Intervals != 0 || out.FetchedOnLoad != 0 {
			t.Errorf("%s: ページが自分で照会する: %+v", c.ready, out)
		}
		if len(out.Posts) != 1 || len(out.Posts[0]) != 2 || out.Posts[0][0] != c.ready || strings.Trim(out.Posts[0][1], "0123456789") != "" {
			t.Errorf("%s: 読み込み完了の通知 = %v", c.ready, out.Posts)
		}
		framed := c.in
		framed.Framed = true
		other := c.in
		other.Host = "accounts.example"
		for _, in := range []scriptInput{framed, other} {
			if out := runScript(t, in); len(out.Posts) != 0 {
				t.Errorf("iframe・対象外のページから通知した: %v", out.Posts)
			}
		}
	}
}

func TestScriptsReportResponses(t *testing.T) {
	const (
		claudeUsage = "/api/organizations/org-test/usage"
		claudeBoot  = "/edge-api/bootstrap/org-test/app_start"
		session     = "/api/auth/session"
		codexUsage  = "/backend-api/wham/usage"
		me          = "/backend-api/me"
	)
	limited := mockResponse{Status: 429, Headers: map[string]string{"Retry-After": "120"}}
	ok := mockResponse{Status: 200}
	okSession := mockResponse{Status: 200, Body: map[string]string{"accessToken": "dummy"}}
	claude := func(r map[string]mockResponse) scriptInput { return claudeInput("__fetchClaudeUsage", r) }
	codex := func(r map[string]mockResponse) scriptInput { return codexInput("__fetchCodexUsage", r) }

	for _, c := range []struct {
		name    string
		in      scriptInput
		post    string
		arg     string // 引数に含まれる文字列
		fetches int
	}{
		{"claude 429", claude(map[string]mockResponse{claudeUsage: limited}), "__postRateLimited", "120", 1},
		{"claude 429 Retry-After なし", claude(map[string]mockResponse{claudeUsage: {Status: 429}}), "__postRateLimited", "", 1},
		{"claude 401", claude(map[string]mockResponse{claudeUsage: {Status: 401}}), "__postLoginRequired", "401", 1},
		{"claude 403", claude(map[string]mockResponse{claudeUsage: {Status: 403}}), "__postLoginRequired", "403", 1},
		{"claude 500", claude(map[string]mockResponse{claudeUsage: {Status: 500}}), "__postFetchError", "500", 1},
		{"claude 成功", claude(map[string]mockResponse{claudeUsage: ok, claudeBoot: ok}), "__postUsageData", `"rateLimit":null`, 2},
		{"claude 補助だけ 429", claude(map[string]mockResponse{claudeUsage: ok, claudeBoot: limited}), "__postUsageData", `"rateLimit":{"retryAfter":"120"}`, 2},
		{"codex セッション 429", codex(map[string]mockResponse{session: limited}), "__postCodexRateLimited", "120", 1},
		{"codex セッション 401", codex(map[string]mockResponse{session: {Status: 401}}), "__postCodexLoginRequired", "", 1},
		{"codex 未ログイン", codex(map[string]mockResponse{session: ok}), "__postCodexLoginRequired", "", 1},
		{"codex 429", codex(map[string]mockResponse{session: okSession, codexUsage: limited}), "__postCodexRateLimited", "120", 2},
		{"codex 403", codex(map[string]mockResponse{session: okSession, codexUsage: {Status: 403}}), "__postCodexLoginRequired", "", 2},
		{"codex 成功", codex(map[string]mockResponse{session: okSession, codexUsage: ok, me: ok}), "__postCodexUsageData", `"rateLimit":null`, 3},
		{"codex 補助だけ 429", codex(map[string]mockResponse{session: okSession, codexUsage: ok, me: limited}), "__postCodexUsageData", `"rateLimit":{"retryAfter":"120"}`, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			out := runScript(t, c.in)
			if len(out.Fetched) != c.fetches {
				t.Errorf("照会 = %v, want %d 回", out.Fetched, c.fetches)
			}
			// 先頭は読み込み完了の通知。その後に結果がちょうど 1 つ届く。
			if len(out.Posts) != 2 || out.Posts[1][0] != c.post || !strings.Contains(out.Posts[1][1], c.arg) {
				t.Errorf("通知 = %v, want %s(%s)", out.Posts, c.post, c.arg)
			}
		})
	}
}
