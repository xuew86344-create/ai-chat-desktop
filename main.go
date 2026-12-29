// 多平台 AI 聊天 · 桌面版（本機運行，開源 MIT）
//
//   - 本機服務只綁 127.0.0.1，瀏覽器打開即是介面；API 請求由本機程序直連各平台（解決瀏覽器跨域）。
//   - 多賬號：每個平台可加多個賬號，各自保存 Key / 模型；ChatGPT 每個賬號各自走官方
//     Sign in with ChatGPT（開源／本機應用流程：dynamic registration + loopback 回跳 + PKCE），
//     套餐額度僅 Plus/Pro。
//   - API Key 與 OAuth 憑證只存在本機資料目錄的 0600 檔案，介面永遠拿不到原文。
package main

import (
	"bufio"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web/index.html
var indexHTML []byte

const appName = "多平台 AI 聊天"

// 上游地址（變數形式方便測試替換）
var (
	openAIAuthBase  = "https://auth.openai.com"
	openAIAPIBase   = "https://api.openai.com/v1"
	openAIJWKSURL   = "https://auth.openai.com/.well-known/jwks.json"
	openAIDiscovery = "https://auth.openai.com/.well-known/openid-configuration"
	httpClient      = &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("重定向次數過多")
		}
		if len(via) > 0 && req.URL.Host != via[0].URL.Host {
			// 跨主機重定向不帶憑證，防止 Key 被轉送到第三方
			req.Header.Del("Authorization")
			req.Header.Del("x-api-key")
		}
		return nil
	}}
)

/* ---------------- 資料模型 ---------------- */

type ChatGPTCred struct {
	ClientID     string   `json:"client_id,omitempty"`
	Subject      string   `json:"subject,omitempty"`
	Email        string   `json:"email,omitempty"`
	Name         string   `json:"name,omitempty"`
	IDToken      string   `json:"id_token,omitempty"`
	AccessToken  string   `json:"access_token,omitempty"`
	RefreshToken string   `json:"refresh_token,omitempty"`
	Scopes       []string `json:"scopes,omitempty"`
	ExpiresAt    int64    `json:"expires_at,omitempty"`
}

func (c *ChatGPTCred) planUsage() bool {
	if c == nil {
		return false
	}
	for _, s := range c.Scopes {
		if s == "chatgpt.tokens.use.direct" {
			return true
		}
	}
	return false
}

// Health 賬號健康：最近成功/失敗/延遲/429 冷卻，供圓桌狀態燈。
type Health struct {
	LastOkAt      int64  `json:"last_ok_at,omitempty"`
	LastErrorAt   int64  `json:"last_error_at,omitempty"`
	LastError     string `json:"last_error,omitempty"`
	LastLatencyMs int64  `json:"last_latency_ms,omitempty"`
	CooldownUntil int64  `json:"cooldown_until,omitempty"`
}

// Usage 賬號累計用量：上游回報 tokens 才累計 tokens，否則只計 calls（不編數字）。
type Usage struct {
	Calls            int64 `json:"calls,omitempty"`
	PromptTokens     int64 `json:"prompt_tokens,omitempty"`
	CompletionTokens int64 `json:"completion_tokens,omitempty"`
	TokenCalls       int64 `json:"token_calls,omitempty"` // 有回報 tokens 的調用數
	LastAt           int64 `json:"last_at,omitempty"`
}

type Account struct {
	ID       string       `json:"id"`
	Provider string       `json:"provider"`
	Label    string       `json:"label"`
	Base     string       `json:"base"`
	Model    string       `json:"model"`
	Key      string       `json:"key,omitempty"`
	Leader   bool         `json:"leader,omitempty"` // 本平台組的組長（每組一位）
	ChatGPT  *ChatGPTCred `json:"chatgpt,omitempty"`
	Health   Health       `json:"health,omitempty"`
	Usage    Usage        `json:"usage,omitempty"`
}

type Store struct {
	Accounts      []Account `json:"accounts"`
	System        string    `json:"system"`
	Temp          float64   `json:"temperature"`
	HostID        string    `json:"host_id"`
	MainAccountID string    `json:"main_account_id,omitempty"` // 主號：領導角色，負責拆任務、派工、彙總
}

var providerDefaults = map[string][2]string{ // base, model
	"chatgpt":    {"", ""},
	"gemini":     {"https://generativelanguage.googleapis.com/v1beta/openai", ""},
	"glm":        {"https://open.bigmodel.cn/api/paas/v4", "glm-4.5-flash"},
	"groq":       {"https://api.groq.com/openai/v1", "openai/gpt-oss-120b"},
	"amd":        {"https://developer.amd.com.cn/radeon/api/v1", "DeepSeek-V4-Flash"},
	"openrouter": {"https://openrouter.ai/api/v1", ""},
	"deepseek":   {"https://api.deepseek.com", ""},
	"kimi":       {"https://api.moonshot.ai/v1", ""},
	"qwen":       {"https://dashscope.aliyuncs.com/compatible-mode/v1", ""},
	"openai":     {"https://api.openai.com/v1", ""},
	"claude":     {"https://api.anthropic.com", ""},
	"custom":     {"", ""},
}
var providerOrder = []string{"chatgpt", "gemini", "glm", "groq", "amd", "openrouter",
	"deepseek", "kimi", "qwen", "openai", "claude", "custom"}

type pendingAuth struct {
	AccountID   string
	State       string
	Nonce       string
	Verifier    string
	RedirectURI string
	ClientID    string
	Created     time.Time
}

type App struct {
	mu           sync.Mutex
	store        Store
	dataFile     string
	port         int
	pending      *pendingAuth
	native       bool   // 是否在原生桌面窗口中運行
	sessionToken string // 本次啟動的會話 token，本機 API 必須帶上
}

func newSessionToken() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func dataDir() string {
	if d := os.Getenv("AI_CHAT_DATA_DIR"); d != "" {
		return d
	}
	base, err := os.UserConfigDir()
	if err != nil || base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "ai-chat-desktop")
}

func (a *App) seedLocked() {
	if len(a.store.Accounts) == 0 {
		for _, p := range providerOrder {
			d := providerDefaults[p]
			a.store.Accounts = append(a.store.Accounts, Account{
				ID: p + "-1", Provider: p, Label: "賬號 1", Base: d[0], Model: d[1], Leader: true})
		}
	}
	for _, p := range providerOrder {
		leaderIdx, firstIdx := -1, -1
		for i, acc := range a.store.Accounts {
			if acc.Provider != p {
				continue
			}
			if firstIdx < 0 {
				firstIdx = i
			}
			if acc.Leader {
				if leaderIdx < 0 {
					leaderIdx = i
				} else {
					a.store.Accounts[i].Leader = false
				}
			}
		}
		if leaderIdx < 0 && firstIdx >= 0 {
			a.store.Accounts[firstIdx].Leader = true
		}
	}
	if a.store.HostID == "" {
		a.store.HostID = "urn:uuid:" + uuid4()
	}
	if a.store.MainAccountID != "" {
		found := false
		for _, acc := range a.store.Accounts {
			if acc.ID == a.store.MainAccountID {
				found = true
			}
		}
		if !found {
			a.store.MainAccountID = ""
		}
	}
}

func uuid4() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func (a *App) load() error {
	a.store = Store{Temp: 0.7}
	b, err := os.ReadFile(a.dataFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil {
		if err := json.Unmarshal(b, &a.store); err != nil {
			return fmt.Errorf("資料檔損壞（%s）：%w", a.dataFile, err)
		}
	}
	a.mu.Lock()
	a.seedLocked()
	err = a.saveLocked()
	a.mu.Unlock()
	return err
}

// saveLocked 原子寫入，權限 0600。呼叫前需持有 a.mu。
func (a *App) saveLocked() error {
	if err := os.MkdirAll(filepath.Dir(a.dataFile), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(a.store, "", "  ")
	if err != nil {
		return err
	}
	tmp := a.dataFile + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	_ = os.Chmod(tmp, 0o600)
	return os.Rename(tmp, a.dataFile)
}

func (a *App) account(id string) (Account, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, acc := range a.store.Accounts {
		if acc.ID == id {
			return acc, true
		}
	}
	return Account{}, false
}

/* ---------------- HTTP 基礎 ---------------- */

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// guard 只允許本機介面呼叫：Host 必須是 loopback，POST 必須帶自定義頭
// （跨站表單發不出，跨站 fetch 會被 CORS 預檢擋下）；/api/* 另需本次啟動
// 的會話 token（只經窗口 URL 交給介面），擋本機其他程序借用 Key／額度。
func (a *App) guard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if host != "127.0.0.1" && host != "localhost" && host != "::1" {
			writeErr(w, 403, "只允許本機訪問")
			return
		}
		if r.Method == http.MethodPost && r.Header.Get("X-AIChat") != "1" {
			writeErr(w, 403, "缺少本機介面標頭")
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/api/health" {
			tok := r.Header.Get("X-AIChat-Token")
			if a.sessionToken == "" || subtle.ConstantTimeCompare([]byte(tok), []byte(a.sessionToken)) != 1 {
				writeErr(w, 403, "缺少會話 token，請從軟件窗口重新打開介面")
				return
			}
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			u, err := url.Parse(origin)
			if err != nil || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") {
				writeErr(w, 403, "來源不允許")
				return
			}
		}
		next(w, r)
	}
}

func decodeBody(r *http.Request, v any) error {
	defer r.Body.Close()
	return json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(v)
}

/* ---------------- 狀態與賬號管理 ---------------- */

func publicAccount(acc Account) map[string]any {
	m := map[string]any{
		"id": acc.ID, "provider": acc.Provider, "label": acc.Label,
		"base": acc.Base, "model": acc.Model, "hasKey": acc.Key != "",
		"leader": acc.Leader,
		"usage": map[string]any{
			"calls": acc.Usage.Calls, "promptTokens": acc.Usage.PromptTokens,
			"completionTokens": acc.Usage.CompletionTokens,
			"tokenCalls":       acc.Usage.TokenCalls, "lastAt": acc.Usage.LastAt,
		},
		"health": map[string]any{
			"lastOkAt": acc.Health.LastOkAt, "lastErrorAt": acc.Health.LastErrorAt,
			"lastError": acc.Health.LastError, "lastLatencyMs": acc.Health.LastLatencyMs,
			"cooldownUntil": acc.Health.CooldownUntil,
		},
	}
	if acc.Provider == "chatgpt" {
		cg := acc.ChatGPT
		signedIn := cg != nil && cg.AccessToken != ""
		email, name := "", ""
		if cg != nil {
			email, name = cg.Email, cg.Name
		}
		m["chatgpt"] = map[string]any{
			"signedIn": signedIn, "email": email, "name": name,
			"planUsage": cg.planUsage(),
		}
	}
	return m
}

func (a *App) handleState(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	accs := make([]map[string]any, 0, len(a.store.Accounts))
	for _, acc := range a.store.Accounts {
		accs = append(accs, publicAccount(acc))
	}
	writeJSON(w, 200, map[string]any{
		"accounts": accs, "system": a.store.System, "temperature": a.store.Temp,
		"mainAccountId": a.store.MainAccountID, "native": a.native})
}

type accountReq struct {
	ID       string  `json:"id"`
	Provider string  `json:"provider"`
	Label    string  `json:"label"`
	Base     string  `json:"base"`
	Model    string  `json:"model"`
	Key      *string `json:"key"` // nil=不改，""=清除
	Leader   *bool   `json:"leader"`
}

func (a *App) handleAccountUpsert(w http.ResponseWriter, r *http.Request) {
	var req accountReq
	if err := decodeBody(r, &req); err != nil {
		writeErr(w, 400, "請求格式錯誤")
		return
	}
	if _, ok := providerDefaults[req.Provider]; !ok {
		writeErr(w, 400, "未知平台")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	idx := -1
	for i, acc := range a.store.Accounts {
		if acc.ID == req.ID && req.ID != "" {
			idx = i
			break
		}
	}
	var acc Account
	oldBase, oldKey := "", ""
	if idx >= 0 {
		acc = a.store.Accounts[idx]
		if acc.Provider != req.Provider {
			writeErr(w, 400, "賬號平台不符")
			return
		}
		oldBase, oldKey = acc.Base, acc.Key
	} else {
		acc = Account{ID: req.Provider + "-" + newID(), Provider: req.Provider}
		d := providerDefaults[req.Provider]
		acc.Base, acc.Model = d[0], d[1]
		n := 1
		for _, x := range a.store.Accounts {
			if x.Provider == req.Provider {
				n++
			}
		}
		acc.Label = "賬號 " + strconv.Itoa(n)
	}
	if strings.TrimSpace(req.Label) != "" {
		acc.Label = strings.TrimSpace(req.Label)
	}
	acc.Base = strings.TrimRight(strings.TrimSpace(req.Base), "/")
	if acc.Base != "" {
		u, err := url.Parse(acc.Base)
		loop := u != nil && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost" || u.Hostname() == "::1")
		if err != nil || u.Host == "" || (u.Scheme != "https" && !(u.Scheme == "http" && loop)) {
			writeErr(w, 400, "API 地址必須是 https（本機地址可用 http）")
			return
		}
	}
	acc.Model = strings.TrimSpace(req.Model)
	keyCleared := false
	if req.Key != nil {
		acc.Key = strings.TrimSpace(*req.Key)
	} else if oldKey != "" && originOf(oldBase) != originOf(acc.Base) {
		// 地址換了主機就清舊 Key，防止保存的 Key 被送到新地址
		acc.Key = ""
		keyCleared = true
	}
	if req.Leader != nil && *req.Leader {
		acc.Leader = true
	}
	if idx >= 0 {
		a.store.Accounts[idx] = acc
	} else {
		// 組內還沒有組長時，新賬號自動當組長
		hasLeader := false
		for _, x := range a.store.Accounts {
			if x.Provider == acc.Provider && x.Leader {
				hasLeader = true
			}
		}
		if !hasLeader {
			acc.Leader = true
		}
		a.store.Accounts = append(a.store.Accounts, acc)
	}
	if acc.Leader { // 每組只留一位組長
		for i, x := range a.store.Accounts {
			if x.Provider == acc.Provider && x.ID != acc.ID && x.Leader {
				a.store.Accounts[i].Leader = false
			}
		}
	}
	if err := a.saveLocked(); err != nil {
		writeErr(w, 500, "保存失敗："+err.Error())
		return
	}
	out := publicAccount(acc)
	if keyCleared {
		out["keyCleared"] = true
	}
	writeJSON(w, 200, out)
}

func originOf(base string) string {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return base
	}
	return u.Scheme + "://" + u.Host
}

func (a *App) handleAccountDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if err := decodeBody(r, &req); err != nil {
		writeErr(w, 400, "請求格式錯誤")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	out := a.store.Accounts[:0]
	for _, acc := range a.store.Accounts {
		if acc.ID != req.ID {
			out = append(out, acc)
		}
	}
	a.store.Accounts = out
	if a.store.MainAccountID == req.ID {
		a.store.MainAccountID = ""
	}
	a.seedLocked() // 組長被刪時自動遞補組內第一個賬號
	if err := a.saveLocked(); err != nil {
		writeErr(w, 500, "保存失敗："+err.Error())
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (a *App) handleSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		System        *string  `json:"system"`
		Temperature   *float64 `json:"temperature"`
		MainAccountID *string  `json:"mainAccountId"`
	}
	if err := decodeBody(r, &req); err != nil {
		writeErr(w, 400, "請求格式錯誤")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if req.System != nil {
		a.store.System = *req.System
	}
	if req.Temperature != nil {
		a.store.Temp = *req.Temperature
	}
	if req.MainAccountID != nil {
		if *req.MainAccountID != "" {
			found := false
			for _, acc := range a.store.Accounts {
				if acc.ID == *req.MainAccountID {
					found = true
				}
			}
			if !found {
				writeErr(w, 404, "主號賬號不存在")
				return
			}
		}
		a.store.MainAccountID = *req.MainAccountID
	}
	if err := a.saveLocked(); err != nil {
		writeErr(w, 500, "保存失敗："+err.Error())
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (a *App) handleClearKeys(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range a.store.Accounts {
		a.store.Accounts[i].Key = ""
	}
	if err := a.saveLocked(); err != nil {
		writeErr(w, 500, "保存失敗："+err.Error())
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

/* ---------------- 上游請求（模型列表 / 聊天） ---------------- */

func upstreamHeaders(acc Account) http.Header {
	h := http.Header{"Content-Type": {"application/json"}}
	switch acc.Provider {
	case "claude":
		h.Set("x-api-key", acc.Key)
		h.Set("anthropic-version", "2023-06-01")
	default:
		if acc.Key != "" {
			h.Set("Authorization", "Bearer "+acc.Key)
		}
		if acc.Provider == "openrouter" {
			h.Set("X-Title", appName+"（桌面版）")
		}
	}
	return h
}

type upstreamStatusError struct {
	status     int
	retryAfter int64 // 秒，0=無
	msg        string
}

func (e *upstreamStatusError) Error() string { return fmt.Sprintf("%d %s", e.status, e.msg) }

func upstreamErr(status int, body []byte) error {
	msg := strings.TrimSpace(string(body))
	if len(msg) > 500 {
		msg = msg[:500]
	}
	return &upstreamStatusError{status: status, msg: msg}
}

// recordHealth 更新賬號健康並持久化；錯誤摘要截斷且剝除 Key 原文。
func (a *App) recordHealth(id, key string, err error, latency time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range a.store.Accounts {
		if a.store.Accounts[i].ID != id {
			continue
		}
		h := &a.store.Accounts[i].Health
		h.LastLatencyMs = latency.Milliseconds()
		now := time.Now().Unix()
		if err == nil {
			h.LastOkAt = now
			h.LastError, h.LastErrorAt, h.CooldownUntil = "", 0, 0
		} else {
			h.LastErrorAt = now
			msg := err.Error()
			if key != "" {
				msg = strings.ReplaceAll(msg, key, "***")
			}
			if len(msg) > 200 {
				msg = msg[:200]
			}
			h.LastError = msg
			var ue *upstreamStatusError
			if errors.As(err, &ue) && ue.status == 429 {
				secs := ue.retryAfter
				if secs <= 0 {
					secs = 60
				}
				h.CooldownUntil = now + secs
			}
		}
		_ = a.saveLocked()
		return
	}
}

// callUsage 單次調用用量；reported=false 表示上游未回報 tokens。
type callUsage struct {
	prompt, completion int64
	reported           bool
	counted            bool // 已真正發往上游（本地校驗失敗不計）
}

// recordUsage 累計賬號用量並持久化。
func (a *App) recordUsage(id string, u callUsage) {
	if !u.counted {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range a.store.Accounts {
		if a.store.Accounts[i].ID != id {
			continue
		}
		us := &a.store.Accounts[i].Usage
		us.Calls++
		if u.reported {
			us.PromptTokens += u.prompt
			us.CompletionTokens += u.completion
			us.TokenCalls++
		}
		us.LastAt = time.Now().Unix()
		_ = a.saveLocked()
		return
	}
}

func (a *App) handleModels(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AccountID string `json:"accountId"`
	}
	if err := decodeBody(r, &req); err != nil {
		writeErr(w, 400, "請求格式錯誤")
		return
	}
	acc, ok := a.account(req.AccountID)
	if !ok {
		writeErr(w, 404, "賬號不存在")
		return
	}
	models, err := a.fetchModels(r.Context(), acc)
	if err != nil {
		writeErr(w, 502, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"models": models})
}

func (a *App) fetchModels(ctx context.Context, acc Account) ([]string, error) {
	var url string
	var headers http.Header
	if acc.Provider == "chatgpt" {
		token, err := a.chatGPTToken(ctx, acc.ID)
		if err != nil {
			return nil, err
		}
		url = openAIAPIBase + "/models"
		headers = http.Header{"Authorization": {"Bearer " + token}}
	} else {
		if acc.Base == "" {
			return nil, errors.New("先填 API 地址")
		}
		if acc.Provider == "claude" {
			url = acc.Base + "/v1/models"
		} else {
			url = acc.Base + "/models"
		}
		headers = upstreamHeaders(acc)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header = headers
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != 200 {
		return nil, upstreamErr(resp.StatusCode, body)
	}
	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []struct {
			Slug       string `json:"slug"`
			Display    string `json:"display_name"`
			Visibility string `json:"visibility"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("模型列表解析失敗：%w", err)
	}
	var out []string
	for _, m := range parsed.Models { // ChatGPT 套餐目錄
		if m.Visibility == "" || m.Visibility == "list" {
			out = append(out, m.Slug)
		}
	}
	for _, m := range parsed.Data {
		id := m.ID
		if acc.Provider == "gemini" {
			id = strings.TrimPrefix(id, "models/")
		}
		out = append(out, id)
	}
	sort.Strings(out)
	// ChatGPT 目錄保持服務端順序更有意義；上面 sort 對它無害，模型名仍可選。
	return out, nil
}

type chatMsg struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}
type chatReq struct {
	AccountID   string    `json:"accountId"`
	Model       string    `json:"model"`
	Messages    []chatMsg `json:"messages"`
	System      string    `json:"system"`
	Temperature float64   `json:"temperature"`
}

// handleChat 把各平台的流式回應統一成 SSE：{"t":文字增量,"r":推理增量} / {"error":...} / [DONE]
func (a *App) handleChat(w http.ResponseWriter, r *http.Request) {
	var req chatReq
	if err := decodeBody(r, &req); err != nil {
		writeErr(w, 400, "請求格式錯誤")
		return
	}
	acc, ok := a.account(req.AccountID)
	if !ok {
		writeErr(w, 404, "賬號不存在")
		return
	}
	if req.Model != "" {
		acc.Model = req.Model
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	emit := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", b)
		if flusher != nil {
			flusher.Flush()
		}
	}
	start := time.Now()
	usage, err := a.streamChat(r.Context(), acc, req, func(t, rs string) {
		emit(map[string]string{"t": t, "r": rs})
	})
	a.recordUsage(acc.ID, usage)
	if usage.counted {
		emit(map[string]any{"usage": map[string]any{
			"promptTokens": usage.prompt, "completionTokens": usage.completion,
			"reported": usage.reported}})
	}
	if err == nil || !errors.Is(r.Context().Err(), context.Canceled) {
		a.recordHealth(acc.ID, acc.Key, err, time.Since(start))
	}
	if err != nil {
		emit(map[string]string{"error": err.Error()})
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

func (a *App) streamChat(ctx context.Context, acc Account, req chatReq,
	onDelta func(t, r string)) (callUsage, error) {
	var usage callUsage
	if acc.Model == "" {
		return usage, errors.New("先選或填模型名")
	}
	var url string
	var payload map[string]any
	var headers http.Header

	switch acc.Provider {
	case "chatgpt":
		token, err := a.chatGPTToken(ctx, acc.ID)
		if err != nil {
			return usage, err
		}
		url = openAIAPIBase + "/responses"
		input := make([]map[string]string, 0, len(req.Messages))
		for _, m := range req.Messages {
			if m.Role == "user" || m.Role == "assistant" {
				input = append(input, map[string]string{"role": m.Role, "content": m.Content})
			}
		}
		payload = map[string]any{
			"model": acc.Model, "input": input, "store": false, "stream": true,
		}
		if strings.TrimSpace(req.System) != "" {
			payload["instructions"] = req.System
		}
		headers = http.Header{
			"Content-Type":  {"application/json"},
			"Authorization": {"Bearer " + token},
		}
	case "claude":
		if acc.Key == "" {
			return usage, errors.New("先填 API Key")
		}
		url = acc.Base + "/v1/messages"
		msgs := []map[string]string{}
		for _, m := range req.Messages {
			if m.Role != "user" && m.Role != "assistant" {
				continue
			}
			if n := len(msgs); n > 0 && msgs[n-1]["role"] == m.Role {
				msgs[n-1]["content"] += "\n\n" + m.Content
			} else {
				msgs = append(msgs, map[string]string{"role": m.Role, "content": m.Content})
			}
		}
		payload = map[string]any{
			"model": acc.Model, "max_tokens": 4096, "stream": true,
			"temperature": req.Temperature, "messages": msgs,
		}
		if strings.TrimSpace(req.System) != "" {
			payload["system"] = req.System
		}
		headers = upstreamHeaders(acc)
	default:
		if acc.Base == "" {
			return usage, errors.New("先填 API 地址")
		}
		if acc.Provider != "custom" && acc.Key == "" {
			return usage, errors.New("先填 API Key")
		}
		url = acc.Base + "/chat/completions"
		msgs := []map[string]string{}
		if strings.TrimSpace(req.System) != "" {
			msgs = append(msgs, map[string]string{"role": "system", "content": req.System})
		}
		for _, m := range req.Messages {
			msgs = append(msgs, map[string]string{"role": m.Role, "content": m.Content})
		}
		payload = map[string]any{
			"model": acc.Model, "stream": true,
			"stream_options": map[string]any{"include_usage": true},
			"temperature":    req.Temperature, "messages": msgs,
		}
		headers = upstreamHeaders(acc)
	}

	body, _ := json.Marshal(payload)
	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, strings.NewReader(string(body)))
	if err != nil {
		return usage, err
	}
	httpReq.Header = headers
	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return usage, err
	}
	usage.counted = true // 已發往上游並收到響應，計一次調用
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		err := upstreamErr(resp.StatusCode, b)
		if ue, ok := err.(*upstreamStatusError); ok {
			if ra := resp.Header.Get("Retry-After"); ra != "" {
				if secs, e := strconv.ParseInt(strings.TrimSpace(ra), 10, 64); e == nil && secs > 0 {
					ue.retryAfter = secs
				} else if t, e := http.ParseTime(ra); e == nil {
					ue.retryAfter = int64(time.Until(t).Seconds())
				}
			}
		}
		return usage, err
	}
	u, err := parseStream(acc.Provider, resp.Body, onDelta)
	u.counted = true
	return u, err
}

func usageNum(m map[string]any, keys ...string) (int64, bool) {
	for _, k := range keys {
		if v, ok := m[k].(float64); ok {
			return int64(v), true
		}
	}
	return 0, false
}

// parseStream 解析上游 SSE，按平台提取增量與用量（OpenAI 兼容/Claude/Responses 三格式）。
func parseStream(provider string, body io.Reader, onDelta func(t, r string)) (callUsage, error) {
	var usage callUsage
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64*1024), 4<<20)
	completed := false
	gotText := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(line[5:])
		if data == "[DONE]" {
			completed = true
			continue
		}
		var j map[string]any
		if json.Unmarshal([]byte(data), &j) != nil {
			continue
		}
		var t, rs string
		switch provider {
		case "chatgpt":
			switch j["type"] {
			case "response.output_text.delta":
				t, _ = j["delta"].(string)
			case "response.reasoning_summary_text.delta":
				rs, _ = j["delta"].(string)
			case "response.completed", "response.incomplete":
				if resp, ok := j["response"].(map[string]any); ok {
					if um, ok := resp["usage"].(map[string]any); ok {
						p, pok := usageNum(um, "input_tokens", "prompt_tokens")
						c, cok := usageNum(um, "output_tokens", "completion_tokens")
						if pok || cok {
							usage.prompt, usage.completion, usage.reported = p, c, true
						}
					}
				}
				if j["type"] == "response.completed" {
					completed = true
				} else {
					return usage, errors.New(responsesErrText(j))
				}
			case "response.failed", "error":
				return usage, errors.New(responsesErrText(j))
			}
		case "claude":
			if j["type"] == "message_start" {
				if msg, ok := j["message"].(map[string]any); ok {
					if um, ok := msg["usage"].(map[string]any); ok {
						if v, ok := usageNum(um, "input_tokens"); ok {
							usage.prompt, usage.reported = v, true
						}
						if v, ok := usageNum(um, "output_tokens"); ok && v > usage.completion {
							usage.completion, usage.reported = v, true
						}
					}
				}
			}
			if j["type"] == "message_delta" {
				if um, ok := j["usage"].(map[string]any); ok {
					if v, ok := usageNum(um, "output_tokens"); ok {
						usage.completion, usage.reported = v, true
					}
				}
			}
			if j["type"] == "content_block_delta" {
				delta, _ := j["delta"].(map[string]any)
				switch delta["type"] {
				case "text_delta":
					t, _ = delta["text"].(string)
				case "thinking_delta":
					rs, _ = delta["thinking"].(string)
				}
			}
			if j["type"] == "error" {
				e, _ := j["error"].(map[string]any)
				msg, _ := e["message"].(string)
				return usage, errors.New(msg)
			}
			if j["type"] == "message_stop" {
				completed = true
			}
		default:
			if um, ok := j["usage"].(map[string]any); ok {
				p, pok := usageNum(um, "prompt_tokens", "input_tokens")
				c, cok := usageNum(um, "completion_tokens", "output_tokens")
				if pok || cok {
					usage.prompt, usage.completion, usage.reported = p, c, true
				}
			}
			if e, ok := j["error"].(map[string]any); ok {
				msg, _ := e["message"].(string)
				if msg == "" {
					msg = fmt.Sprint(e)
				}
				return usage, errors.New(msg)
			}
			choices, _ := j["choices"].([]any)
			if len(choices) > 0 {
				c0, _ := choices[0].(map[string]any)
				delta, _ := c0["delta"].(map[string]any)
				t, _ = delta["content"].(string)
				rs, _ = delta["reasoning_content"].(string)
				if rs == "" {
					rs, _ = delta["reasoning"].(string)
				}
			}
		}
		if t != "" || rs != "" {
			gotText = gotText || t != ""
			onDelta(t, rs)
		}
	}
	if err := scanner.Err(); err != nil {
		return usage, err
	}
	if provider == "chatgpt" && !completed {
		if gotText {
			return usage, errors.New("回應未完整結束（未收到 response.completed），以上內容可能不完整")
		}
		return usage, errors.New("回應未完整結束（未收到 response.completed）")
	}
	return usage, nil
}

func responsesErrText(j map[string]any) string {
	if resp, ok := j["response"].(map[string]any); ok {
		if e, ok := resp["error"].(map[string]any); ok {
			code, _ := e["code"].(string)
			msg, _ := e["message"].(string)
			if code != "" {
				return code + "：" + msg
			}
			return msg
		}
	}
	if msg, ok := j["message"].(string); ok && msg != "" {
		return msg
	}
	return "ChatGPT 回應失敗"
}

/* ---------------- ChatGPT 登錄（Sign in with ChatGPT） ---------------- */

func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// chatGPTAuthorizeURL 生成授權地址並登記 pending（state/nonce/PKCE）。
func (a *App) chatGPTAuthorizeURL(accountID string) (string, error) {
	acc, ok := a.account(accountID)
	if !ok || acc.Provider != "chatgpt" {
		return "", errors.New("ChatGPT 賬號不存在")
	}
	a.mu.Lock()
	hostID := a.store.HostID
	clientID := "dynamic_agent_client"
	if acc.ChatGPT != nil && acc.ChatGPT.ClientID != "" {
		clientID = acc.ChatGPT.ClientID
	}
	verifier := randomToken()
	sum := sha256.Sum256([]byte(verifier))
	pending := &pendingAuth{
		AccountID:   accountID,
		State:       randomToken(),
		Nonce:       randomToken(),
		Verifier:    verifier,
		RedirectURI: fmt.Sprintf("http://127.0.0.1:%d/auth/callback", a.port),
		ClientID:    clientID,
		Created:     time.Now(),
	}
	a.pending = pending
	a.mu.Unlock()

	q := url.Values{}
	q.Set("client_id", clientID)
	if clientID == "dynamic_agent_client" {
		q.Set("agent_name_hint", appName)
	}
	q.Set("ext_agent_host_id", hostID)
	if acc.ChatGPT != nil && acc.ChatGPT.IDToken != "" && clientID != "dynamic_agent_client" {
		q.Set("id_token_hint", acc.ChatGPT.IDToken)
	}
	q.Set("response_type", "code")
	q.Set("redirect_uri", pending.RedirectURI)
	q.Set("scope", "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct")
	q.Set("resource", "https://api.openai.com/v1")
	q.Set("state", pending.State)
	q.Set("nonce", pending.Nonce)
	q.Set("code_challenge_method", "S256")
	q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(sum[:]))
	return openAIAuthBase + "/api/accounts/authorize?" + q.Encode(), nil
}

func (a *App) handleChatGPTStart(w http.ResponseWriter, r *http.Request) {
	u, err := a.chatGPTAuthorizeURL(r.URL.Query().Get("account"))
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	http.Redirect(w, r, u, http.StatusFound)
}

// handleChatGPTOpenLogin 由本機程序用系統瀏覽器打開授權頁（原生窗口必備）。
func (a *App) handleChatGPTOpenLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AccountID string `json:"accountId"`
	}
	if err := decodeBody(r, &req); err != nil {
		writeErr(w, 400, "請求格式錯誤")
		return
	}
	u, err := a.chatGPTAuthorizeURL(req.AccountID)
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	openBrowser(u)
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func callbackPage(w http.ResponseWriter, title, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, `<!doctype html><html lang="zh-Hant"><meta charset="utf-8">
<title>%s</title><body style="font-family:sans-serif;padding:40px;line-height:1.6">
<h2>%s</h2><p>%s</p><p>可關閉此頁，回到軟件窗口。</p></body></html>`,
		html.EscapeString(title), html.EscapeString(title), html.EscapeString(msg))
}

func (a *App) handleChatGPTCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	a.mu.Lock()
	pending := a.pending
	a.pending = nil
	a.mu.Unlock()
	if pending == nil || time.Since(pending.Created) > 15*time.Minute {
		callbackPage(w, "登錄已過期", "這次登錄嘗試已失效，請回到軟件重新點登錄。")
		return
	}
	if q.Get("state") != pending.State {
		callbackPage(w, "登錄失敗", "state 校驗不通過，已中止這次登錄。")
		return
	}
	if e := q.Get("error"); e != "" {
		callbackPage(w, "登錄未完成",
			"OpenAI 回傳："+e+"。若你拒絕了套餐授權，可回到軟件重新登錄並允許。")
		return
	}
	code := q.Get("code")
	issuedID := q.Get("client_id")
	if pending.ClientID == "dynamic_agent_client" {
		if issuedID == "" {
			callbackPage(w, "登錄未完成", "註冊回跳沒有 issued client_id，視為註冊未完成，請重試。")
			return
		}
	} else {
		if issuedID != "" && issuedID != pending.ClientID {
			callbackPage(w, "登錄失敗", "回跳的 client_id 與已保存賬號不一致，已中止。")
			return
		}
		issuedID = pending.ClientID
	}
	if code == "" {
		callbackPage(w, "登錄未完成", "回跳缺少授權碼，請重試。")
		return
	}
	tok, err := exchangeCode(r.Context(), issuedID, code, pending)
	if err != nil {
		callbackPage(w, "登錄失敗", "換取憑證失敗："+err.Error())
		return
	}
	claims, err := verifyIDToken(r.Context(), tok.IDToken, issuedID, pending.Nonce)
	if err != nil {
		callbackPage(w, "登錄失敗", "ID token 校驗失敗："+err.Error())
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for i, acc := range a.store.Accounts {
		if acc.ID != pending.AccountID {
			continue
		}
		// 同一賬號位重登時，身份必須一致，防止串號覆蓋
		if acc.ChatGPT != nil && acc.ChatGPT.Subject != "" &&
			acc.ChatGPT.Subject != claims.Subject {
			callbackPage(w, "登錄失敗",
				"這次登錄的 ChatGPT 賬號與該賬號位原有賬號不同。請用「添加賬號」新增一個賬號位再登錄。")
			return
		}
		cred := &ChatGPTCred{
			ClientID: issuedID, Subject: claims.Subject,
			Email: claims.Email, Name: claims.Name,
			IDToken: tok.IDToken, AccessToken: tok.AccessToken,
			RefreshToken: tok.RefreshToken,
			Scopes:       strings.Fields(tok.Scope),
			ExpiresAt:    time.Now().Unix() + tok.ExpiresIn,
		}
		a.store.Accounts[i].ChatGPT = cred
		if claims.Email != "" {
			a.store.Accounts[i].Label = claims.Email
		}
		if err := a.saveLocked(); err != nil {
			callbackPage(w, "登錄失敗", "保存憑證失敗："+err.Error())
			return
		}
		if cred.planUsage() {
			callbackPage(w, "登錄成功",
				"已登錄 "+claims.Email+"，並已授權使用 ChatGPT 套餐額度。回到軟件拉取模型即可聊天；用量可在 ChatGPT 設定 → Usage 管理。")
		} else {
			callbackPage(w, "登錄成功（未授權套餐額度）",
				"已登錄 "+claims.Email+"，但這次授權不含套餐額度（免費版或未允許）。套餐額度僅 Plus/Pro；未授權時本軟件不能用此賬號聊天。")
		}
		return
	}
	callbackPage(w, "登錄失敗", "賬號位已被刪除，請回到軟件重新添加。")
}

type tokenResp struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	Scope        string `json:"scope"`
	ExpiresIn    int64  `json:"expires_in"`
}

func postTokenForm(ctx context.Context, form url.Values) (*tokenResp, error) {
	req, err := http.NewRequestWithContext(ctx, "POST",
		openAIAuthBase+"/api/accounts/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		return nil, upstreamErr(resp.StatusCode, body)
	}
	var tok tokenResp
	if err := json.Unmarshal(body, &tok); err != nil {
		return nil, err
	}
	return &tok, nil
}

func exchangeCode(ctx context.Context, clientID, code string, p *pendingAuth) (*tokenResp, error) {
	return postTokenForm(ctx, url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {clientID},
		"code":          {code},
		"code_verifier": {p.Verifier},
		"redirect_uri":  {p.RedirectURI},
		"resource":      {"https://api.openai.com/v1"},
	})
}

// chatGPTToken 回傳可用 access token，必要時自動刷新（refresh token 輪換保存）。
func (a *App) chatGPTToken(ctx context.Context, accountID string) (string, error) {
	acc, ok := a.account(accountID)
	if !ok || acc.ChatGPT == nil || acc.ChatGPT.AccessToken == "" {
		return "", errors.New("此 ChatGPT 賬號尚未登錄，先到「平台與賬號」登錄")
	}
	cred := acc.ChatGPT
	if !cred.planUsage() {
		return "", errors.New("此 ChatGPT 賬號未授權套餐額度（免費版或登錄時未允許），不能用訂閱額度聊天")
	}
	if time.Now().Unix() < cred.ExpiresAt-60 {
		return cred.AccessToken, nil
	}
	if cred.RefreshToken == "" {
		return "", errors.New("ChatGPT 登錄已過期，請重新登錄")
	}
	tok, err := postTokenForm(ctx, url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {cred.ClientID},
		"refresh_token": {cred.RefreshToken},
		"resource":      {"https://api.openai.com/v1"},
	})
	if err != nil {
		return "", fmt.Errorf("ChatGPT 登錄刷新失敗，請重新登錄：%w", err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for i, x := range a.store.Accounts {
		if x.ID == accountID && x.ChatGPT != nil {
			x.ChatGPT.AccessToken = tok.AccessToken
			if tok.RefreshToken != "" {
				x.ChatGPT.RefreshToken = tok.RefreshToken
			}
			if tok.IDToken != "" {
				x.ChatGPT.IDToken = tok.IDToken
			}
			if tok.Scope != "" {
				x.ChatGPT.Scopes = strings.Fields(tok.Scope)
			}
			x.ChatGPT.ExpiresAt = time.Now().Unix() + tok.ExpiresIn
			a.store.Accounts[i] = x
			_ = a.saveLocked()
			break
		}
	}
	return tok.AccessToken, nil
}

func (a *App) handleChatGPTSignOut(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AccountID string `json:"accountId"`
	}
	if err := decodeBody(r, &req); err != nil {
		writeErr(w, 400, "請求格式錯誤")
		return
	}
	acc, ok := a.account(req.AccountID)
	if !ok || acc.ChatGPT == nil {
		writeErr(w, 404, "ChatGPT 賬號不存在")
		return
	}
	revoked := false
	if acc.ChatGPT.RefreshToken != "" {
		revoked = revokeRefreshToken(r.Context(), acc.ChatGPT)
	}
	a.mu.Lock()
	for i, x := range a.store.Accounts {
		if x.ID == req.AccountID && x.ChatGPT != nil {
			// 保留 client_id / 身份標識方便同賬號重登，清掉全部 token
			x.ChatGPT.AccessToken, x.ChatGPT.RefreshToken, x.ChatGPT.IDToken = "", "", ""
			x.ChatGPT.Scopes, x.ChatGPT.ExpiresAt = nil, 0
			a.store.Accounts[i] = x
		}
	}
	err := a.saveLocked()
	a.mu.Unlock()
	if err != nil {
		writeErr(w, 500, "保存失敗："+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "revoked": revoked})
}

func revokeRefreshToken(ctx context.Context, cred *ChatGPTCred) bool {
	// revocation_endpoint 從 discovery 文件取，取不到就只做本機登出
	req, err := http.NewRequestWithContext(ctx, "GET", openAIDiscovery, nil)
	if err != nil {
		return false
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var disc struct {
		RevocationEndpoint string `json:"revocation_endpoint"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&disc) != nil ||
		disc.RevocationEndpoint == "" {
		return false
	}
	form := url.Values{
		"token":           {cred.RefreshToken},
		"token_type_hint": {"refresh_token"},
		"client_id":       {cred.ClientID},
	}
	r2, err := http.NewRequestWithContext(ctx, "POST", disc.RevocationEndpoint,
		strings.NewReader(form.Encode()))
	if err != nil {
		return false
	}
	r2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp2, err := httpClient.Do(r2)
	if err != nil {
		return false
	}
	defer resp2.Body.Close()
	return resp2.StatusCode >= 200 && resp2.StatusCode < 300
}

/* ---------------- ID token 校驗（RS256 + JWKS，純標準庫） ---------------- */

type idClaims struct {
	Subject string
	Email   string
	Name    string
}

func verifyIDToken(ctx context.Context, raw, audience, nonce string) (*idClaims, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, errors.New("格式錯誤")
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || json.Unmarshal(hb, &header) != nil {
		return nil, errors.New("header 解析失敗")
	}
	if header.Alg != "RS256" || header.Kid == "" {
		return nil, errors.New("不支援的簽名算法")
	}
	key, err := fetchJWKSKey(ctx, header.Kid)
	if err != nil {
		return nil, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("簽名解析失敗")
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig); err != nil {
		return nil, errors.New("簽名校驗失敗")
	}
	pb, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("payload 解析失敗")
	}
	var claims struct {
		Iss   string `json:"iss"`
		Aud   string `json:"aud"`
		Sub   string `json:"sub"`
		Email string `json:"email"`
		Name  string `json:"name"`
		Nonce string `json:"nonce"`
		Exp   int64  `json:"exp"`
	}
	if err := json.Unmarshal(pb, &claims); err != nil {
		return nil, errors.New("claims 解析失敗")
	}
	if claims.Iss != openAIAuthBase {
		return nil, errors.New("issuer 不符")
	}
	if claims.Aud != audience {
		return nil, errors.New("audience 不符")
	}
	if claims.Exp <= time.Now().Unix() {
		return nil, errors.New("已過期")
	}
	if nonce != "" && claims.Nonce != nonce {
		return nil, errors.New("nonce 不符")
	}
	if claims.Sub == "" {
		return nil, errors.New("缺少 subject")
	}
	return &idClaims{Subject: claims.Sub, Email: claims.Email, Name: claims.Name}, nil
}

func fetchJWKSKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", openAIJWKSURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var jwks struct {
		Keys []struct {
			Kid string `json:"kid"`
			Kty string `json:"kty"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&jwks); err != nil {
		return nil, err
	}
	for _, k := range jwks.Keys {
		if k.Kid != kid || k.Kty != "RSA" {
			continue
		}
		nb, err1 := base64.RawURLEncoding.DecodeString(k.N)
		eb, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil {
			return nil, errors.New("JWKS 公鑰解析失敗")
		}
		e := 0
		for _, b := range eb {
			e = e<<8 | int(b)
		}
		return &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: e}, nil
	}
	return nil, errors.New("JWKS 裡找不到對應公鑰")
}

/* ---------------- 主程序 ---------------- */

var openBrowser = func(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}

// handleOpenURL 只允許打開白名單外部頁面（原生窗口裡避免把外部頁面困在 webview 內）。
func (a *App) handleOpenURL(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL string `json:"url"`
	}
	if err := decodeBody(r, &req); err != nil {
		writeErr(w, 400, "請求格式錯誤")
		return
	}
	if req.URL != "https://chatgpt.com/settings/usage" {
		writeErr(w, 403, "只允許打開 ChatGPT 用量管理頁")
		return
	}
	openBrowser(req.URL)
	writeJSON(w, 200, map[string]bool{"ok": true})
}

var downloadsDir = func() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, "Downloads")
}

// handleExport 原生窗口裡 blob 下載不可靠，改由本機程序寫到下載目錄。
func (a *App) handleExport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Convs json.RawMessage `json:"convs"`
	}
	if err := decodeBody(r, &req); err != nil || len(req.Convs) == 0 {
		writeErr(w, 400, "請求格式錯誤")
		return
	}
	var arr []json.RawMessage
	if json.Unmarshal(req.Convs, &arr) != nil {
		writeErr(w, 400, "對話格式錯誤")
		return
	}
	dir := downloadsDir()
	if dir == "" {
		writeErr(w, 500, "找不到下載目錄")
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		writeErr(w, 500, "建立下載目錄失敗："+err.Error())
		return
	}
	name := "ai-chat-export-" + time.Now().Format("20060102-150405") + ".json"
	path := filepath.Join(dir, name)
	body, _ := json.MarshalIndent(map[string]json.RawMessage{"convs": req.Convs}, "", "  ")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		writeErr(w, 500, "寫入失敗："+err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"path": path})
}

/* ---------------- 主號只讀工具（Agent 化） ----------------
   只讀、無寫入：fetch_url（僅 https 公網）、list_files / read_file（限工作目錄）。
   文件工具的 root 由操作人在設定填寫，前端覆寫主號給的 root，防止主號自選目錄。 */

var toolLookupIP = func(ctx context.Context, host string) ([]net.IP, error) {
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	ips := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		ips = append(ips, a.IP)
	}
	return ips, nil
}

func isPublicIP(ip net.IP) bool {
	if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		// 0.0.0.0/8、100.64.0.0/10（CGNAT）、192.0.0.0/24、198.18.0.0/15、240.0.0.0/4 非公網
		switch {
		case v4[0] == 0, v4[0] >= 240:
			return false
		case v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127:
			return false
		case v4[0] == 192 && v4[1] == 0 && v4[2] == 0:
			return false
		case v4[0] == 198 && (v4[1] == 18 || v4[1] == 19):
			return false
		}
	}
	return true
}

func isPrivateHostname(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") ||
		strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") ||
		strings.HasSuffix(h, ".intranet") || strings.HasSuffix(h, ".home") ||
		!strings.Contains(h, ".") {
		return true
	}
	return false
}

// validateFetchURL 只允許 https 公網地址；主機名解析結果必須全部是公網 IP。
func validateFetchURL(ctx context.Context, raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return nil, errors.New("只允許 https 公網地址")
	}
	if u.User != nil {
		return nil, errors.New("地址不可帶賬號密碼")
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); ip != nil {
		if !isPublicIP(ip) {
			return nil, errors.New("拒絕訪問本機／私網地址")
		}
		return u, nil
	}
	if isPrivateHostname(host) {
		return nil, errors.New("拒絕訪問本機／私網主機名")
	}
	ips, err := toolLookupIP(ctx, host)
	if err != nil || len(ips) == 0 {
		return nil, errors.New("主機名解析失敗")
	}
	for _, ip := range ips {
		if !isPublicIP(ip) {
			return nil, errors.New("主機名解析到本機／私網地址，已拒絕")
		}
	}
	return u, nil
}

// toolDialContext 解析後只連公網 IP（防 DNS rebinding 把連接導向私網）。
func toolDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else {
		if isPrivateHostname(host) {
			return nil, errors.New("拒絕訪問本機／私網主機名")
		}
		ips, err = toolLookupIP(ctx, host)
		if err != nil || len(ips) == 0 {
			return nil, errors.New("主機名解析失敗")
		}
	}
	d := &net.Dialer{Timeout: 10 * time.Second}
	var lastErr error
	for _, ip := range ips {
		if !isPublicIP(ip) {
			return nil, errors.New("主機名解析到本機／私網地址，已拒絕")
		}
		conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("連接失敗")
	}
	return nil, lastErr
}

var (
	reScriptStyle = regexp.MustCompile(`(?is)<(script|style|noscript)[^>]*>.*?</(script|style|noscript)>`)
	reTag         = regexp.MustCompile(`(?s)<[^>]+>`)
	reBlankLines  = regexp.MustCompile(`\n{3,}`)
)

func htmlToText(s string) string {
	s = reScriptStyle.ReplaceAllString(s, " ")
	s = regexp.MustCompile(`(?i)<(br|/p|/div|/li|/h[1-6]|/tr)[^>]*>`).ReplaceAllString(s, "\n")
	s = reTag.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	lines := strings.Split(s, "\n")
	for i, ln := range lines {
		lines[i] = strings.Join(strings.Fields(ln), " ")
	}
	return strings.TrimSpace(reBlankLines.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}

func sensitiveName(name string) bool {
	n := strings.ToLower(name)
	switch n {
	case "data.json", "instance.lock", ".env", ".ssh", ".aws", ".gnupg", ".netrc":
		return true
	}
	if strings.HasPrefix(n, ".env.") || strings.HasPrefix(n, "credentials") ||
		strings.HasPrefix(n, "id_rsa") || strings.HasPrefix(n, "id_ed25519") ||
		strings.Contains(n, "secret") {
		return true
	}
	for _, suf := range []string{".key", ".pem", ".p12", ".pfx", ".keystore"} {
		if strings.HasSuffix(n, suf) {
			return true
		}
	}
	return false
}

// resolveInRoot 把 path 解析到 root 內（拒 ../ 與 symlink 逃逸、敏感檔名）。
func resolveInRoot(root, path string) (string, string, error) {
	if strings.TrimSpace(root) == "" {
		return "", "", errors.New("未設定工作目錄，文件工具禁用")
	}
	if !filepath.IsAbs(root) {
		return "", "", errors.New("工作目錄必須是絕對路徑")
	}
	rootAbs, err := filepath.EvalSymlinks(filepath.Clean(root))
	if err != nil {
		return "", "", errors.New("工作目錄不存在或不可讀")
	}
	if st, err := os.Stat(rootAbs); err != nil || !st.IsDir() {
		return "", "", errors.New("工作目錄不是目錄")
	}
	p := strings.TrimSpace(path)
	if p == "" {
		p = "."
	}
	target := p
	if !filepath.IsAbs(target) {
		target = filepath.Join(rootAbs, p)
	}
	target = filepath.Clean(target)
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		return "", "", errors.New("路徑不存在或不可讀")
	}
	rel, err := filepath.Rel(rootAbs, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", errors.New("路徑不在工作目錄內，已拒絕")
	}
	if rel != "." {
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			if sensitiveName(part) {
				return "", "", errors.New("敏感檔案已拒絕讀取")
			}
		}
	}
	return resolved, rel, nil
}

type toolReq struct {
	Tool string `json:"tool"`
	Args struct {
		URL  string `json:"url"`
		Root string `json:"root"`
		Path string `json:"path"`
	} `json:"args"`
	// 兼容平鋪欄位
	URL  string `json:"url"`
	Root string `json:"root"`
	Path string `json:"path"`
}

func (a *App) handleTool(w http.ResponseWriter, r *http.Request) {
	var req toolReq
	if err := decodeBody(r, &req); err != nil {
		writeErr(w, 400, "請求格式錯誤")
		return
	}
	if req.Args.URL == "" {
		req.Args.URL = req.URL
	}
	if req.Args.Root == "" {
		req.Args.Root = req.Root
	}
	if req.Args.Path == "" {
		req.Args.Path = req.Path
	}
	switch req.Tool {
	case "fetch_url":
		a.toolFetchURL(w, r, req.Args.URL)
	case "list_files":
		a.toolListFiles(w, req.Args.Root, req.Args.Path)
	case "read_file":
		a.toolReadFile(w, req.Args.Root, req.Args.Path)
	default:
		writeErr(w, 400, "未知工具（只允許 fetch_url／list_files／read_file）")
	}
}

func (a *App) toolFetchURL(w http.ResponseWriter, r *http.Request, raw string) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	u, err := validateFetchURL(ctx, raw)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	client := &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			DialContext:         toolDialContext,
			TLSHandshakeTimeout: 10 * time.Second,
			ForceAttemptHTTP2:   true,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("重定向次數過多")
			}
			if _, err := validateFetchURL(req.Context(), req.URL.String()); err != nil {
				return err
			}
			return nil
		},
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		writeErr(w, 400, "地址格式錯誤")
		return
	}
	httpReq.Header.Set("User-Agent", "ai-chat-desktop/0.1 (local read-only tool)")
	httpReq.Header.Set("Accept", "text/html,text/plain,application/json;q=0.9,*/*;q=0.5")
	resp, err := client.Do(httpReq)
	if err != nil {
		writeErr(w, 502, "抓取失敗："+err.Error())
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 200<<10+1))
	truncated := len(body) > 200<<10
	if truncated {
		body = body[:200<<10]
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	text := ""
	switch {
	case strings.Contains(ct, "html"):
		text = htmlToText(string(body))
	case strings.HasPrefix(ct, "text/") || strings.Contains(ct, "json") || ct == "":
		text = string(body)
	default:
		writeErr(w, 400, "該地址不是文字內容（"+ct+"），已略過")
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		writeErr(w, 502, fmt.Sprintf("抓取失敗：HTTP %d", resp.StatusCode))
		return
	}
	writeJSON(w, 200, map[string]any{
		"ok": true, "tool": "fetch_url", "url": resp.Request.URL.String(),
		"status": resp.StatusCode, "text": text, "chars": len([]rune(text)),
		"truncated": truncated,
	})
}

func (a *App) toolListFiles(w http.ResponseWriter, root, path string) {
	resolved, rel, err := resolveInRoot(root, path)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	entries, err := os.ReadDir(resolved)
	if err != nil {
		writeErr(w, 400, "目錄不可讀")
		return
	}
	type ent struct {
		Name string `json:"name"`
		Dir  bool   `json:"dir"`
		Size int64  `json:"size,omitempty"`
	}
	out := []ent{}
	for _, e := range entries {
		if sensitiveName(e.Name()) {
			continue // 敏感檔名不列出
		}
		item := ent{Name: e.Name(), Dir: e.IsDir()}
		if !e.IsDir() {
			if info, err := e.Info(); err == nil {
				item.Size = info.Size()
			}
		}
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		return out[i].Name < out[j].Name
	})
	truncated := len(out) > 200
	if truncated {
		out = out[:200]
	}
	writeJSON(w, 200, map[string]any{
		"ok": true, "tool": "list_files", "path": rel,
		"entries": out, "count": len(out), "truncated": truncated,
	})
}

func (a *App) toolReadFile(w http.ResponseWriter, root, path string) {
	resolved, rel, err := resolveInRoot(root, path)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	st, err := os.Stat(resolved)
	if err != nil || !st.Mode().IsRegular() {
		writeErr(w, 400, "不是可讀的普通檔案")
		return
	}
	f, err := os.Open(resolved)
	if err != nil {
		writeErr(w, 400, "檔案不可讀")
		return
	}
	defer f.Close()
	body, _ := io.ReadAll(io.LimitReader(f, 100<<10+1))
	truncated := len(body) > 100<<10
	if truncated {
		body = body[:100<<10]
	}
	for _, b := range body {
		if b == 0 {
			writeErr(w, 400, "二進制檔案已略過")
			return
		}
	}
	text := string(body)
	writeJSON(w, 200, map[string]any{
		"ok": true, "tool": "read_file", "path": rel,
		"text": text, "chars": len([]rune(text)), "truncated": truncated,
	})
}

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", a.guard(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(indexHTML)
	}))
	mux.HandleFunc("/api/health", a.guard(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"app": "ai-chat-desktop"})
	}))
	mux.HandleFunc("/api/state", a.guard(a.handleState))
	mux.HandleFunc("/api/account", a.guard(a.handleAccountUpsert))
	mux.HandleFunc("/api/account/delete", a.guard(a.handleAccountDelete))
	mux.HandleFunc("/api/settings", a.guard(a.handleSettings))
	mux.HandleFunc("/api/clear-keys", a.guard(a.handleClearKeys))
	mux.HandleFunc("/api/models", a.guard(a.handleModels))
	mux.HandleFunc("/api/chat", a.guard(a.handleChat))
	mux.HandleFunc("/api/chatgpt/signout", a.guard(a.handleChatGPTSignOut))
	mux.HandleFunc("/api/chatgpt/open-login", a.guard(a.handleChatGPTOpenLogin))
	mux.HandleFunc("/api/open-url", a.guard(a.handleOpenURL))
	mux.HandleFunc("/api/export", a.guard(a.handleExport))
	mux.HandleFunc("/api/tool", a.guard(a.handleTool))
	mux.HandleFunc("/auth/chatgpt/start", a.guard(a.handleChatGPTStart))
	mux.HandleFunc("/auth/callback", a.guard(a.handleChatGPTCallback))
	return mux
}

type instanceLock struct {
	PID   int    `json:"pid"`
	Port  int    `json:"port"`
	Token string `json:"token"`
}

// existingInstance 檢查同資料目錄是否已有實例在跑（鎖檔 + health 探活）。
func existingInstance(dataFile string) (string, bool) {
	lockPath := filepath.Join(filepath.Dir(dataFile), "instance.lock")
	b, err := os.ReadFile(lockPath)
	if err != nil {
		return "", false
	}
	var lk instanceLock
	if json.Unmarshal(b, &lk) != nil || lk.Port == 0 {
		return "", false
	}
	client := &http.Client{Timeout: 800 * time.Millisecond}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/api/health", lk.Port))
	if err != nil {
		return "", false // 鎖是舊的，視為未運行
	}
	defer resp.Body.Close()
	var h map[string]string
	if json.NewDecoder(resp.Body).Decode(&h) != nil || h["app"] != "ai-chat-desktop" {
		return "", false
	}
	return fmt.Sprintf("http://127.0.0.1:%d/?t=%s", lk.Port, lk.Token), true
}

func writeInstanceLock(dataFile string, port int, token string) func() {
	lockPath := filepath.Join(filepath.Dir(dataFile), "instance.lock")
	b, _ := json.Marshal(instanceLock{PID: os.Getpid(), Port: port, Token: token})
	_ = os.WriteFile(lockPath, b, 0o600)
	return func() { _ = os.Remove(lockPath) }
}

func main() {
	portFlag := flag.Int("port", 17890, "本機端口（被佔用時自動往後找）")
	noOpen := flag.Bool("no-open", false, "只啟動本機服務，不打開窗口")
	browserFlag := flag.Bool("browser", false, "用系統瀏覽器打開（不用原生窗口）")
	flag.Parse()

	token := os.Getenv("AI_CHAT_SESSION_TOKEN") // 僅供本機測試固定 token
	if token == "" {
		token = newSessionToken()
	}
	app := &App{dataFile: filepath.Join(dataDir(), "data.json"), sessionToken: token}
	if !*noOpen {
		if url, running := existingInstance(app.dataFile); running {
			fmt.Println(appName + " 已在運行，打開已有窗口。")
			openBrowser(url)
			return
		}
	}
	if err := app.load(); err != nil {
		fmt.Fprintln(os.Stderr, "啟動失敗：", err)
		os.Exit(1)
	}
	var ln net.Listener
	var err error
	for p := *portFlag; p < *portFlag+20; p++ {
		ln, err = net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p))
		if err == nil {
			app.port = p
			break
		}
	}
	if ln == nil {
		fmt.Fprintln(os.Stderr, "啟動失敗：本機端口都被佔用了")
		os.Exit(1)
	}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d/", app.port)
	url := baseURL + "?t=" + app.sessionToken
	if !*noOpen {
		defer writeInstanceLock(app.dataFile, app.port, app.sessionToken)()
	}
	app.native = !*noOpen && !*browserFlag && nativeAvailable
	srv := &http.Server{Handler: app.routes()}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	fmt.Printf("%s 已啟動：%s\n資料目錄：%s\n", appName, baseURL, filepath.Dir(app.dataFile))

	if *noOpen {
		if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if app.native {
		if err := runNativeWindow(url); err != nil {
			fmt.Fprintln(os.Stderr, "原生窗口啟動失敗，改用瀏覽器：", err)
			app.native = false
			openBrowser(url)
			if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		}
		_ = srv.Shutdown(context.Background())
		return
	}
	openBrowser(url)
	if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
