# 多平台 AI 聊天 · 桌面版

![圓桌房間：主號指揮](screenshots/01-main-chief.png)

![設定：平台與賬號](screenshots/02-settings-main.png)


本機運行的多平台 AI 聊天軟件（開源，MIT）。雙擊對應系統的程序即可打開
**原生桌面窗口**（Windows 系統 WebView2／macOS WKWebView／Linux WebKitGTK，
由開源 Wails v3 提供），關閉窗口即退出。無需安裝、無後端服務器；
API 請求由本機程序直連各平台。加 `-browser` 參數可改用系統瀏覽器打開，
`-no-open` 只啟動本機服務。

## 下載運行
- Windows：`dist/ai-chat-windows-amd64.exe`
- macOS（Apple 芯片）：`dist/ai-chat-macos-arm64`；Intel：`dist/ai-chat-macos-amd64`
  首次運行若被 Gatekeeper 攔截：右鍵 → 打開（程序未做 Apple 簽名）。
- Linux：`dist/ai-chat-linux-amd64`
- Windows 首次運行 SmartScreen 提示：更多資訊 → 仍要執行（程序未做代碼簽名）。

## 功能
- **多賬號**：每個平台可添加多個賬號，各自保存 Key／模型／備註名。
- **分組與組長**：同平台賬號自動成一組，每組一位組長（★，可更換，刪組長自動遞補）；
  各平台組長自動組成「組長組」。
- **API 與登錄並行**：ChatGPT 訂閱登錄賬號與各平台 API Key 賬號可同時存在、同時使用；
  OpenAI API Key 賬號與 ChatGPT 登錄賬號也是兩個獨立賬號位，互不影響。
- **主號指揮（領導角色）**：選一個已登錄／已填 Key 的賬號設為主號，操作人只需要跟主號溝通。
  主號拆解任務後自動派工給組長組／平台組／指定賬號並行執行，再彙總回報；
  簡單問題主號直接回答不派工。每次派工賬號數可設上限（3／6／9／12）控制額度，
  派工過程和記錄在對話裡可見。主號可以是登錄的 ChatGPT 賬號或任一 API 賬號。
- **主號 Agent 化（只讀工具＋驗證迴圈）**：主號規劃時可先用只讀工具查證再派工
  （每輪最多 3 個、最多 3 輪）：`fetch_url` 抓 https 公網頁面文字；
  設定工作目錄後可 `list_files`／`read_file` 讀該目錄內檔案。成員回報後主號先驗收，
  不合格派一輪返工（最多 1 輪，受派工上限與去重約束）再彙總，彙總會註明返工過；
  驗收失敗不阻塞彙總。設定可關「主號工具」或「主號驗收返工」；工作目錄留空則禁用文件工具。
  派工卡逐步顯示工具調用與驗收結果，預估調用數為上限估算（含工具輪次、驗收與返工）。
- **圓桌房間（v0.3）**：主號指揮模式時對話區上方顯示三張桌——Agent 桌（主號主位＋
  Claude Code／Codex／Gemini CLI 未接入空椅）、LLM 組長桌（各平台 ★ 組長）、
  API 成員桌（其餘賬號，訂閱/API 徽章區分）。座位鏈接燈：綠就緒、灰未就緒、
  黃限流冷卻（429 後按 Retry-After 或 60 秒計時）、紅最近失敗；工作動畫由真實狀態驅動
  （思考脈衝、流式輸出波紋＋字數、調工具、驗收、返工紅標、完成綠勾、失敗紅叉），
  五段進度（規劃→查證→派工→驗收→彙總）與派工卡同步。點座位看賬號卡
  （就緒原因、最近延遲/錯誤、設主號/組長）；圓桌可收起，狀態會記住。
  賬號健康（最近成功/失敗/延遲/冷卻）持久化在本機資料檔，錯誤摘要不含 Key。
  主號模式頂欄只顯示主號與派工上限，不再顯示無關的平台/賬號下拉。
- **用量落賬與成本計數器（v0.3.1）**：每賬號累計調用次數與 tokens（解析 OpenAI 兼容
  `stream_options.include_usage`、Claude `message_start/message_delta`、ChatGPT Responses
  `response.completed` 三種 usage 格式），持久化在本機資料檔；上游未回報 tokens 時
  只計次數並標「tokens 未回報」，不估算。圓桌區顯示本任務已用調用數／上限估算
  （數字滾動，接近上限變黃、達到變紅），任務結束顯示本任務總 tokens；
  座位卡與設定賬號卡顯示累計用量。設定抽屜平台改手風琴（默認只展開有就緒賬號的平台，
  展開狀態會記住），保存成功有 toast；空狀態三步引導（填 Key→設主號→發任務）；
  座位/模式控件 button 化、任務階段 aria-live 播報、表單 label 關聯。
- **發送模式**：主號指揮／單個賬號／本平台全組（一問全組）／組長組（一問各平台組長）／自選對比（最多 6 個）。
  全組／組長組／對比為並行請求，各賬號扣各自額度。
- **自動切換**：單聊失敗且未輸出時，可自動切換同組備用賬號重試（可關）。
- 流式輸出、推理內容顯示、拉取模型列表、系統提示、溫度、本地對話歷史、匯出／匯入。
- **蘋果風格 UI**：系統字體、半透明毛玻璃側欄／工具欄、iMessage 式氣泡、浮動圓角輸入框、
  設定分組卡片，自動跟隨系統淺色／深色。圖標來自開源 Lucide（ISC，見 `THIRD_PARTY_NOTICES.md`）；
  未使用 Apple 的專有字體、SF Symbols 或其他專有素材。

## 平台與登錄方式
- ChatGPT：官方 Sign in with ChatGPT 登錄授權（開源／本機應用流程）。
  **套餐額度僅 Plus/Pro**；免費版可登錄但不能用訂閱額度聊天，介面會明說。
  用量在 ChatGPT 設定 → Usage 管理。
- Gemini、GLM、Groq、AMD Token Factory、OpenRouter、DeepSeek、Kimi、通義千問、
  OpenAI、Claude、自定義 OpenAI 兼容端點：API Key 接入。
- Claude／Gemini 訂閱帳戶不能合法接入第三方軟件，只能 API Key。

## 資料與安全
- Key 與 ChatGPT OAuth 憑證只存在本機資料目錄 `data.json`（權限 0600）：
  Windows `%AppData%\ai-chat-desktop\`，macOS `~/Library/Application Support/ai-chat-desktop/`，
  Linux `~/.config/ai-chat-desktop/`。介面永遠拿不到 Key／token 原文。
- 本機服務只綁 127.0.0.1，校驗 Host／來源／自定義頭防跨站調用；本機 API 另需每次啟動
  隨機生成的會話 token（只經窗口地址交給介面），本機其他程序不能借用 Key／額度。
  同一資料目錄只跑一個實例，第二次啟動會打開已有窗口。
- 改 API 地址主機時自動清除舊 Key；非本機地址必須 https；跨主機重定向不帶憑證。
- 匯入對話檔會嚴格清洗欄位，防惡意檔案在介面執行腳本。
- 主號規劃失敗（調用失敗／格式異常重試仍失敗／目標無效）會停下報告，不兜底群發；
  派工自動去重，設定可開「派工前先確認計劃」。
- 主號工具只讀：不能寫入、刪除或執行命令。`fetch_url` 僅 https 公網地址，
  本機／私網主機名與解析到私網的地址一律拒絕（防 SSRF／DNS rebinding），
  超時 15 秒、響應截斷 200KB。文件工具只能讀操作人設定的工作目錄內檔案，
  `../` 與 symlink 逃逸拒絕，`data.json`／`.env`／`*.key`／`*.pem`／credentials 等
  敏感檔名拒絕且不列出，單檔截斷 100KB、列表最多 200 項；主號不能自選工作目錄。
- 對話歷史存在瀏覽器 localStorage；匯出不含 Key／授權。
- 自定義端點會收到你填的 Key，只填信任的地址。

## 從源碼構建
需要 Go 1.26+。原生窗口版：
- Windows：`GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -tags native -ldflags="-s -w -H windowsgui" -o ai-chat.exe .`
- macOS：`GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -tags "native purego" -o ai-chat .`（Intel 用 amd64）
- Linux：`CGO_ENABLED=0 go build -tags "native purego" -o ai-chat .`（運行需 GTK4 + WebKitGTK 6.0）
不帶 `native` 標籤構建則是瀏覽器版。測試：`go test ./...`

## 已知限制
- 圖片輸入未做；工具僅主號只讀查證（抓公網頁面／讀工作目錄），無寫入與命令執行。
- ChatGPT 套餐路線不支持圖片生成／文件搜索等託管工具（官方限制）。
