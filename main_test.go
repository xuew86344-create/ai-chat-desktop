package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testApp(t *testing.T) *App {
	t.Helper()
	app := &App{dataFile: filepath.Join(t.TempDir(), "data.json"), port: 17890, sessionToken: "test-token"}
	if err := app.load(); err != nil {
		t.Fatal(err)
	}
	return app
}

func post(t *testing.T, app *App, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	req.Host = "127.0.0.1:17890"
	req.Header.Set("X-AIChat", "1")
	req.Header.Set("X-AIChat-Token", "test-token")
	rec := httptest.NewRecorder()
	app.routes().ServeHTTP(rec, req)
	return rec
}

func TestLeaderGroupRules(t *testing.T) {
	app := testApp(t)
	// 添加第二個 Gemini 賬號並設為組長
	rec := post(t, app, "/api/account",
		`{"provider":"gemini","label":"備用","base":"https://example.com/v1","model":"m","leader":true}`)
	if rec.Code != 200 {
		t.Fatalf("upsert: %d %s", rec.Code, rec.Body)
	}
	var created map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	leaders := 0
	for _, a := range app.store.Accounts {
		if a.Provider == "gemini" && a.Leader {
			leaders++
			if a.ID != created["id"] {
				t.Fatalf("leader should be new account, got %s", a.ID)
			}
		}
	}
	if leaders != 1 {
		t.Fatalf("want exactly 1 leader, got %d", leaders)
	}
	// 刪掉組長，組內第一個自動遞補
	rec = post(t, app, "/api/account/delete", fmt.Sprintf(`{"id":%q}`, created["id"]))
	if rec.Code != 200 {
		t.Fatalf("delete: %d", rec.Code)
	}
	found := false
	for _, a := range app.store.Accounts {
		if a.Provider == "gemini" && a.Leader {
			found = true
		}
	}
	if !found {
		t.Fatal("leader should be promoted after deletion")
	}
	// state 不得洩漏 key
	post(t, app, "/api/account",
		`{"id":"gemini-1","provider":"gemini","label":"賬號 1","base":"https://x/v1","model":"m","key":"SECRET-KEY"}`)
	req := httptest.NewRequest("GET", "/api/state", nil)
	req.Host = "127.0.0.1:17890"
	req.Header.Set("X-AIChat-Token", "test-token")
	rec2 := httptest.NewRecorder()
	app.routes().ServeHTTP(rec2, req)
	if strings.Contains(rec2.Body.String(), "SECRET-KEY") {
		t.Fatal("state leaked api key")
	}
}

func TestGuardBlocksCrossSite(t *testing.T) {
	app := testApp(t)
	req := httptest.NewRequest("POST", "/api/clear-keys", strings.NewReader("{}"))
	req.Host = "evil.example.com"
	rec := httptest.NewRecorder()
	app.routes().ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("want 403, got %d", rec.Code)
	}
}

func TestChatProxyOpenAICompat(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer k1" {
			t.Errorf("missing key header")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"想\",\"content\":\"你\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"好\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	app := testApp(t)
	post(t, app, "/api/account", fmt.Sprintf(
		`{"id":"custom-1","provider":"custom","label":"本機","base":%q,"model":"m1","key":"k1"}`,
		upstream.URL+"/v1"))
	rec := post(t, app, "/api/chat",
		`{"accountId":"custom-1","model":"m1","messages":[{"role":"user","content":"hi"}],"temperature":0.7}`)
	body := rec.Body.String()
	if !strings.Contains(body, `"t":"你"`) || !strings.Contains(body, `"t":"好"`) ||
		!strings.Contains(body, `"r":"想"`) || !strings.Contains(body, "[DONE]") {
		t.Fatalf("unexpected stream: %s", body)
	}
}

func TestParseStreamResponses(t *testing.T) {
	sse := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Hel\"}\n\n" +
		"data: {\"type\":\"response.output_text.delta\",\"delta\":\"lo\"}\n\n" +
		"data: {\"type\":\"response.completed\"}\n\n"
	var out string
	_, err := parseStream("chatgpt", strings.NewReader(sse), func(t, r string) { out += t })
	if err != nil || out != "Hello" {
		t.Fatalf("out=%q err=%v", out, err)
	}
	// 未收到 completed 應報錯
	_, err = parseStream("chatgpt", strings.NewReader(
		"data: {\"type\":\"response.output_text.delta\",\"delta\":\"x\"}\n\n"),
		func(t, r string) {})
	if err == nil {
		t.Fatal("want error when stream incomplete")
	}
}

func signJWT(t *testing.T, key *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	unsigned := enc(map[string]string{"alg": "RS256", "kid": kid}) + "." + enc(claims)
	sum := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestChatGPTCallbackFlow(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var authSrv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/jwks.json", func(w http.ResponseWriter, r *http.Request) {
		n := base64.RawURLEncoding.EncodeToString(key.PublicKey.N.Bytes())
		e := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.PublicKey.E)).Bytes())
		fmt.Fprintf(w, `{"keys":[{"kid":"k1","kty":"RSA","n":%q,"e":%q}]}`, n, e)
	})
	mux.HandleFunc("/api/accounts/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("grant_type") != "authorization_code" ||
			r.Form.Get("client_id") != "oaiapp_test" ||
			r.Form.Get("code_verifier") == "" {
			t.Errorf("bad token form: %v", r.Form)
		}
		idTok := signJWT(t, key, "k1", map[string]any{
			"iss": authSrv.URL, "aud": "oaiapp_test", "sub": "user-1",
			"email": "a@example.com", "name": "A", "nonce": "nonce-1",
			"exp": time.Now().Add(time.Hour).Unix(),
		})
		fmt.Fprintf(w, `{"access_token":"at-1","refresh_token":"rt-1","id_token":%q,`+
			`"scope":"openid profile email offline_access resource.invoke chatgpt.tokens.use.direct","expires_in":3600}`, idTok)
	})
	authSrv = httptest.NewServer(mux)
	defer authSrv.Close()

	oldAuth, oldJWKS := openAIAuthBase, openAIJWKSURL
	openAIAuthBase, openAIJWKSURL = authSrv.URL, authSrv.URL+"/.well-known/jwks.json"
	defer func() { openAIAuthBase, openAIJWKSURL = oldAuth, oldJWKS }()

	app := testApp(t)
	app.pending = &pendingAuth{
		AccountID: "chatgpt-1", State: "state-1", Nonce: "nonce-1",
		Verifier: "verifier-1", RedirectURI: "http://127.0.0.1:17890/auth/callback",
		ClientID: "dynamic_agent_client", Created: time.Now(),
	}
	req := httptest.NewRequest("GET",
		"/auth/callback?code=code-1&state=state-1&client_id=oaiapp_test", nil)
	req.Host = "127.0.0.1:17890"
	rec := httptest.NewRecorder()
	app.routes().ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), "登錄成功") {
		t.Fatalf("callback failed: %s", rec.Body)
	}
	acc, ok := app.account("chatgpt-1")
	if !ok || acc.ChatGPT == nil || !acc.ChatGPT.planUsage() ||
		acc.ChatGPT.Email != "a@example.com" || acc.Label != "a@example.com" {
		t.Fatalf("credential not saved correctly: %+v", acc.ChatGPT)
	}
	// state 不得洩漏 token
	req2 := httptest.NewRequest("GET", "/api/state", nil)
	req2.Host = "127.0.0.1:17890"
	req2.Header.Set("X-AIChat-Token", "test-token")
	rec2 := httptest.NewRecorder()
	app.routes().ServeHTTP(rec2, req2)
	if strings.Contains(rec2.Body.String(), "at-1") || strings.Contains(rec2.Body.String(), "rt-1") {
		t.Fatal("state leaked oauth token")
	}
}

func TestMainAccountAndNativeHelpers(t *testing.T) {
	app := testApp(t)
	rec := post(t, app, "/api/settings", `{"mainAccountId":"gemini-1"}`)
	if rec.Code != 200 || app.store.MainAccountID != "gemini-1" {
		t.Fatalf("set main: %d %s", rec.Code, rec.Body)
	}
	rec = post(t, app, "/api/settings", `{"mainAccountId":"nope"}`)
	if rec.Code != 404 {
		t.Fatalf("unknown main should 404, got %d", rec.Code)
	}
	// 刪主號自動清除
	rec = post(t, app, "/api/account/delete", `{"id":"gemini-1"}`)
	if rec.Code != 200 || app.store.MainAccountID != "" {
		t.Fatalf("delete main should clear, got %q", app.store.MainAccountID)
	}
	// open-url 白名單
	oldOpen := openBrowser
	opened := ""
	openBrowser = func(u string) { opened = u }
	defer func() { openBrowser = oldOpen }()
	rec = post(t, app, "/api/open-url", `{"url":"https://example.com"}`)
	if rec.Code != 403 || opened != "" {
		t.Fatalf("non-whitelisted url should be blocked: %d %q", rec.Code, opened)
	}
	rec = post(t, app, "/api/open-url", `{"url":"https://chatgpt.com/settings/usage"}`)
	if rec.Code != 200 || opened != "https://chatgpt.com/settings/usage" {
		t.Fatalf("whitelisted url should open: %d %q", rec.Code, opened)
	}
	// 原生匯出寫到下載目錄
	oldDL := downloadsDir
	dir := t.TempDir()
	downloadsDir = func() string { return dir }
	defer func() { downloadsDir = oldDL }()
	rec = post(t, app, "/api/export", `{"convs":[{"id":"1","title":"t","messages":[]}]}`)
	if rec.Code != 200 {
		t.Fatalf("export: %d %s", rec.Code, rec.Body)
	}
	var out map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["path"] == "" {
		t.Fatal("export path empty")
	}
}

func TestSessionTokenAndBaseKeySafety(t *testing.T) {
	app := testApp(t)
	// 無 token 的本機 API 呼叫被拒（擋本機其他程序借 Key）
	req := httptest.NewRequest("POST", "/api/clear-keys", strings.NewReader("{}"))
	req.Host = "127.0.0.1:17890"
	req.Header.Set("X-AIChat", "1")
	rec := httptest.NewRecorder()
	app.routes().ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("no-token want 403, got %d", rec.Code)
	}
	// health 不需 token（單實例探活）
	req = httptest.NewRequest("GET", "/api/health", nil)
	req.Host = "127.0.0.1:17890"
	rec = httptest.NewRecorder()
	app.routes().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("health want 200, got %d", rec.Code)
	}
	// 改 Base 主機不清 Key 是漏洞：應自動清並回 keyCleared
	post(t, app, "/api/account",
		`{"id":"gemini-1","provider":"gemini","label":"賬號 1","base":"https://a.example/v1","model":"m","key":"SECRET"}`)
	rec = post(t, app, "/api/account",
		`{"id":"gemini-1","provider":"gemini","label":"賬號 1","base":"https://b.example/v1","model":"m"}`)
	if !strings.Contains(rec.Body.String(), `"keyCleared":true`) {
		t.Fatalf("expected keyCleared, got %s", rec.Body)
	}
	if acc, _ := app.account("gemini-1"); acc.Key != "" {
		t.Fatal("key should be cleared after base host change")
	}
	// 非 loopback http 地址拒絕
	rec = post(t, app, "/api/account",
		`{"id":"gemini-1","provider":"gemini","label":"賬號 1","base":"http://evil.example/v1","model":"m"}`)
	if rec.Code != 400 {
		t.Fatalf("http non-loopback want 400, got %d", rec.Code)
	}
}

func TestToolEndpointSafety(t *testing.T) {
	app := testApp(t)
	// 無 token 拒絕
	req := httptest.NewRequest("POST", "/api/tool",
		strings.NewReader(`{"tool":"fetch_url","args":{"url":"https://example.com"}}`))
	req.Host = "127.0.0.1:17890"
	req.Header.Set("X-AIChat", "1")
	rec := httptest.NewRecorder()
	app.routes().ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("tool without token want 403, got %d", rec.Code)
	}
	// fetch 私網／非 https 拒絕
	for _, u := range []string{
		"http://example.com", "https://127.0.0.1/x", "https://localhost/x",
		"https://10.0.0.1/x", "https://192.168.1.1/x", "https://[::1]/x",
		"https://intranet/x", "https://foo.local/x",
	} {
		rec = post(t, app, "/api/tool",
			fmt.Sprintf(`{"tool":"fetch_url","args":{"url":%q}}`, u))
		if rec.Code != 400 {
			t.Fatalf("fetch %s want 400, got %d %s", u, rec.Code, rec.Body)
		}
	}
	// 主機名解析到私網拒絕（mock resolver）
	oldLookup := toolLookupIP
	toolLookupIP = func(ctx context.Context, host string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("93.184.216.34"), net.ParseIP("10.1.2.3")}, nil
	}
	defer func() { toolLookupIP = oldLookup }()
	rec = post(t, app, "/api/tool",
		`{"tool":"fetch_url","args":{"url":"https://rebind.example.com/x"}}`)
	if rec.Code != 400 {
		t.Fatalf("rebinding host want 400, got %d %s", rec.Code, rec.Body)
	}
	toolLookupIP = oldLookup

	// 文件工具：限 root、拒逃逸與敏感檔
	root := t.TempDir()
	outside := t.TempDir()
	write := func(dir, name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(root, "ok.txt", "hello")
	write(root, "data.json", "SECRET")
	write(root, ".env", "SECRET")
	write(outside, "outside.txt", "outside")
	if err := os.Symlink(filepath.Join(outside, "outside.txt"),
		filepath.Join(root, "link.txt")); err != nil {
		t.Fatal(err)
	}
	tool := func(name, path string) *httptest.ResponseRecorder {
		return post(t, app, "/api/tool", fmt.Sprintf(
			`{"tool":%q,"args":{"root":%q,"path":%q}}`, name, root, path))
	}
	if rec = tool("read_file", "ok.txt"); rec.Code != 200 ||
		!strings.Contains(rec.Body.String(), "hello") {
		t.Fatalf("read ok.txt: %d %s", rec.Code, rec.Body)
	}
	for _, p := range []string{"../outside.txt", "data.json", ".env", "link.txt",
		filepath.Join(outside, "outside.txt")} {
		if rec = tool("read_file", p); rec.Code != 400 {
			t.Fatalf("read %s want 400, got %d %s", p, rec.Code, rec.Body)
		}
		if strings.Contains(rec.Body.String(), outside) {
			t.Fatalf("error leaked absolute path: %s", rec.Body)
		}
	}
	if rec = tool("list_files", "."); rec.Code != 200 ||
		!strings.Contains(rec.Body.String(), "ok.txt") ||
		strings.Contains(rec.Body.String(), "data.json") ||
		strings.Contains(rec.Body.String(), ".env") {
		t.Fatalf("list should hide sensitive names: %d %s", rec.Code, rec.Body)
	}
	// 無 root 禁用文件工具
	rec = post(t, app, "/api/tool", `{"tool":"read_file","args":{"path":"ok.txt"}}`)
	if rec.Code != 400 {
		t.Fatalf("read without root want 400, got %d", rec.Code)
	}
	if got := htmlToText("<html><head><style>x{}</style></head><body>" +
		"<script>evil()</script><h1>標題</h1><p>正文 &amp; 結尾</p></body></html>"); got != "標題\n正文 & 結尾" {
		t.Fatalf("htmlToText=%q", got)
	}
}

func TestAccountHealth(t *testing.T) {
	mode := "ok"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "429":
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(429)
			fmt.Fprint(w, `{"error":"rate limited for key SECRET-KEY"}`)
		case "500":
			w.WriteHeader(500)
			fmt.Fprint(w, "boom SECRET-KEY")
		default:
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"好\"}}]}\n\ndata: [DONE]\n\n")
		}
	}))
	defer upstream.Close()
	app := testApp(t)
	post(t, app, "/api/account", fmt.Sprintf(
		`{"id":"custom-1","provider":"custom","label":"本機","base":%q,"model":"m1","key":"SECRET-KEY"}`,
		upstream.URL+"/v1"))
	chat := func() {
		post(t, app, "/api/chat",
			`{"accountId":"custom-1","model":"m1","messages":[{"role":"user","content":"hi"}],"temperature":0.7}`)
	}
	health := func() Health {
		acc, _ := app.account("custom-1")
		return acc.Health
	}
	// 429：設冷卻（Retry-After 120s），錯誤摘要不含 Key
	mode = "429"
	before := time.Now().Unix()
	chat()
	h := health()
	if h.CooldownUntil < before+100 || h.LastErrorAt == 0 ||
		strings.Contains(h.LastError, "SECRET-KEY") {
		t.Fatalf("429 health wrong: %+v", h)
	}
	// 成功：清錯誤與冷卻，記 lastOk
	mode = "ok"
	chat()
	h = health()
	if h.LastOkAt == 0 || h.LastError != "" || h.CooldownUntil != 0 {
		t.Fatalf("success should clear error/cooldown: %+v", h)
	}
	// 500：記錯誤不設冷卻
	mode = "500"
	chat()
	h = health()
	if h.LastError == "" || h.CooldownUntil != 0 || strings.Contains(h.LastError, "SECRET-KEY") {
		t.Fatalf("500 health wrong: %+v", h)
	}
	// state 暴露 health 且不洩 Key；持久化到 data.json
	req := httptest.NewRequest("GET", "/api/state", nil)
	req.Host = "127.0.0.1:17890"
	req.Header.Set("X-AIChat-Token", "test-token")
	rec := httptest.NewRecorder()
	app.routes().ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `"health"`) ||
		strings.Contains(rec.Body.String(), "SECRET-KEY") {
		t.Fatalf("state health/leak wrong: %s", rec.Body)
	}
	b, _ := os.ReadFile(app.dataFile)
	if !strings.Contains(string(b), `"last_error"`) {
		t.Fatal("health not persisted")
	}
}


func TestUsageAccounting(t *testing.T) {
	// 三格式解析
	u, err := parseStream("custom", strings.NewReader(
		"data: {\"choices\":[{\"delta\":{\"content\":\"好\"}}]}\n\n"+
			"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":7}}\n\n"+
			"data: [DONE]\n\n"), func(t, r string) {})
	if err != nil || !u.reported || u.prompt != 11 || u.completion != 7 {
		t.Fatalf("openai usage wrong: %+v %v", u, err)
	}
	u, err = parseStream("claude", strings.NewReader(
		"data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":20,\"output_tokens\":1}}}\n\n"+
			"data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"好\"}}\n\n"+
			"data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":9}}\n\n"+
			"data: {\"type\":\"message_stop\"}\n\n"), func(t, r string) {})
	if err != nil || !u.reported || u.prompt != 20 || u.completion != 9 {
		t.Fatalf("claude usage wrong: %+v %v", u, err)
	}
	u, err = parseStream("chatgpt", strings.NewReader(
		"data: {\"type\":\"response.output_text.delta\",\"delta\":\"好\"}\n\n"+
			"data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":30,\"output_tokens\":5}}}\n\n"),
		func(t, r string) {})
	if err != nil || !u.reported || u.prompt != 30 || u.completion != 5 {
		t.Fatalf("responses usage wrong: %+v %v", u, err)
	}
	// 無 usage：reported=false
	u, _ = parseStream("custom", strings.NewReader(
		"data: {\"choices\":[{\"delta\":{\"content\":\"好\"}}]}\n\ndata: [DONE]\n\n"), func(t, r string) {})
	if u.reported {
		t.Fatalf("no-usage should not report tokens: %+v", u)
	}

	// 落賬累計：有 usage 一次 + 無 usage 一次，只計 calls 不編 tokens
	withUsage := true
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if so, ok := body["stream_options"].(map[string]any); !ok || so["include_usage"] != true {
			t.Errorf("stream_options.include_usage missing: %v", body["stream_options"])
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"好\"}}]}\n\n")
		if withUsage {
			fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":7}}\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()
	app := testApp(t)
	post(t, app, "/api/account", fmt.Sprintf(
		`{"id":"custom-1","provider":"custom","label":"本機","base":%q,"model":"m1","key":"SECRET-KEY"}`,
		upstream.URL+"/v1"))
	chat := func() string {
		rec := post(t, app, "/api/chat",
			`{"accountId":"custom-1","model":"m1","messages":[{"role":"user","content":"hi"}],"temperature":0.7}`)
		return rec.Body.String()
	}
	body := chat()
	if !strings.Contains(body, `"usage"`) || !strings.Contains(body, `"promptTokens":11`) {
		t.Fatalf("SSE usage event missing: %s", body)
	}
	withUsage = false
	chat()
	acc, _ := app.account("custom-1")
	us := acc.Usage
	if us.Calls != 2 || us.TokenCalls != 1 || us.PromptTokens != 11 ||
		us.CompletionTokens != 7 || us.LastAt == 0 {
		t.Fatalf("usage accumulation wrong: %+v", us)
	}
	// state 暴露 usage 且不洩 Key；持久化
	req := httptest.NewRequest("GET", "/api/state", nil)
	req.Host = "127.0.0.1:17890"
	req.Header.Set("X-AIChat-Token", "test-token")
	rec := httptest.NewRecorder()
	app.routes().ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `"usage"`) ||
		!strings.Contains(rec.Body.String(), `"promptTokens":11`) ||
		strings.Contains(rec.Body.String(), "SECRET-KEY") {
		t.Fatalf("state usage/leak wrong: %s", rec.Body)
	}
	b, _ := os.ReadFile(app.dataFile)
	if !strings.Contains(string(b), `"prompt_tokens": 11`) {
		t.Fatal("usage not persisted")
	}
}
