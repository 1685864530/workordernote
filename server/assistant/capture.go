package assistant

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"smallgo/server/logger"

	"gorm.io/gorm"
)

// QQ 机器人「随手记」的分类抽取：把一句自然语言整理成 待办 / 计划 / 记事。
//
// 这是给小模型（本地 qwen3:0.6b 之类）用的功能，不是聊天：只要一个短 JSON、
// 强制关思考、低温、短超时；任何失败都退回「按原文存成记事」，由 提醒 包的
// 会话状态机负责追问与确认，模型本身不直接落库。
const (
	CaptureTypeTodo = "todo"
	CaptureTypePlan = "plan"
	CaptureTypeNote = "note"

	CaptureMissingTime = "time"

	captureTimeoutCapSeconds = 30
	captureTitleMaxRunes     = 200
	captureNoteMaxRunes      = 5000

	// CaptureMaxItems 是一次抓取最多允许拆分出的记录数：防止模型一口气生成太多。
	CaptureMaxItems = 10
)

// CaptureResult 是小秘整理后返回给调用方的单条结构。
// StartAt：todo 是提醒时间（due_at），plan 是开始时间（start_at）。
// Missing 非空表示信息还不全（目前只会是 "time"），调用方应追问而不是落库。
// Fallback=true 表示模型不可用/输出不可解析，按原文存成记事兜底。
type CaptureResult struct {
	Type       string
	Title      string
	Notes      string
	StartAt    *time.Time
	EndAt      *time.Time
	RepeatRule string
	Missing    string
	Fallback   bool
}

// CaptureBatchResult 是一句话整理出来的多条记录（1～CaptureMaxItems 条）。
// 用户一次交代多件事时模型会拆成多条；只交代一件事时 Items 长度为 1。
type CaptureBatchResult struct {
	Items    []CaptureResult
	Fallback bool
}

// captureJSON 是模型必须输出的扁平 JSON。字段全用字符串，缺失就给空串——
// 小模型对嵌套结构、null、数组都不稳。
type captureJSON struct {
	Type    string `json:"type"`
	Title   string `json:"title"`
	Notes   string `json:"notes"`
	Date    string `json:"date"`
	Time    string `json:"time"`
	EndDate string `json:"end_date"`
	EndTime string `json:"end_time"`
	Repeat  string `json:"repeat"`
}

// ClassifyCaptureBatch 调一次模型做分类抽取，支持一句话拆成多条记录。
// hint 是上一版草稿（追问/修改时传入，整批合并）。返回值永远可用：模型不可用、
// 超时、输出乱码都会返回按原文存记事的兜底结果（单条 Fallback 记事）。
func ClassifyCaptureBatch(db *gorm.DB, userID uint, text string, hint *CaptureBatchResult) (CaptureBatchResult, error) {
	_ = userID // 预留给以后按用户定制提示词，目前全站共用一份
	original := strings.TrimSpace(text)
	if original == "" {
		return CaptureBatchResult{}, fmt.Errorf("内容为空")
	}
	started := time.Now()
	settings := loadSettings(db)
	if !settings.active() {
		return captureFallbackBatch(original), nil
	}

	now := time.Now().In(noteLocation())
	prompt := buildCapturePrompt(now, hint)
	timeout := settings.TimeoutSeconds
	if timeout <= 0 || timeout > captureTimeoutCapSeconds {
		timeout = captureTimeoutCapSeconds
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout)*time.Second)
	defer cancel()

	api := newClient(settings)
	// 抓取必须关思考：qwen3 开思考会先生成几百上千 token，2 核机器上直接拖到超时。
	api.thinkingEffort = ThinkingEffortOff
	low := 0.1
	api.temperature = &low

	res, err := api.Chat(ctx, []Message{
		{Role: "system", Content: prompt},
		{Role: "user", Content: "用户的话：\n" + original},
	})
	if err != nil {
		logger.Warn("assistant: 抓取分类调用失败，按原文存记事（provider=%s model=%s）：%v", settings.Provider, settings.Model, err)
		return captureFallbackBatch(original), nil
	}
	parsed, ok := parseCaptureBatchJSON(res.Reply)
	if !ok && strings.TrimSpace(res.Reasoning) != "" {
		parsed, ok = parseCaptureBatchJSON(res.Reasoning)
	}
	if !ok || len(parsed) == 0 {
		logger.Warn("assistant: 抓取分类输出无法解析为 JSON，按原文存记事（耗时 %dms）", time.Since(started).Milliseconds())
		return captureFallbackBatch(original), nil
	}
	items := make([]CaptureResult, 0, len(parsed))
	seen := map[string]bool{}
	for _, rawItem := range parsed {
		out := normalizeCaptureDraft(rawItem, original, now)
		key := captureItemKey(out)
		if seen[key] {
			continue
		}
		seen[key] = true
		items = append(items, out)
		if len(items) >= CaptureMaxItems {
			break
		}
	}
	if len(items) == 0 {
		return captureFallbackBatch(original), nil
	}
	logger.Info("assistant: 抓取分类完成（items=%d fallback=false 耗时 %dms）", len(items), time.Since(started).Milliseconds())
	return CaptureBatchResult{Items: items}, nil
}

// ClassifyCapture 保留旧的单条入口：内部走批量抽取并取第一条（旧调用方兼容）。
func ClassifyCapture(db *gorm.DB, userID uint, text string, hint *CaptureResult) (CaptureResult, error) {
	var batchHint *CaptureBatchResult
	if hint != nil {
		batchHint = &CaptureBatchResult{Items: []CaptureResult{*hint}, Fallback: hint.Fallback}
	}
	batch, err := ClassifyCaptureBatch(db, userID, text, batchHint)
	if err != nil {
		return CaptureResult{}, err
	}
	if len(batch.Items) == 0 {
		return captureFallback(strings.TrimSpace(text)), nil
	}
	out := batch.Items[0]
	if batch.Fallback {
		out.Fallback = true
	}
	return out, nil
}

func captureFallbackBatch(text string) CaptureBatchResult {
	return CaptureBatchResult{Items: []CaptureResult{captureFallback(text)}, Fallback: true}
}

func captureItemKey(item CaptureResult) string {
	start := ""
	if item.StartAt != nil {
		start = item.StartAt.In(noteLocation()).Format("2006-01-02 15:04")
	}
	return item.Type + "|" + strings.TrimSpace(item.Title) + "|" + start
}

func buildCapturePrompt(now time.Time, hint *CaptureBatchResult) string {
	var b strings.Builder
	b.WriteString("你是中文信息整理器。只输出一个 JSON 对象，不要解释，不要 Markdown 代码块。\n")
	fmt.Fprintf(&b, "当前北京时间：%s %s\n\n", now.Format("2006-01-02 15:04"), captureWeekday(now))
	b.WriteString(`把「用户的话」整理成若干条记录，输出 {"items":[...]}（数组里每个元素是一条记录）。type 只能是：
- "todo"：要去做的某件事、提醒；需要日期和几点
- "plan"：用户明确说「计划/安排/日程」，从某个时间开始做某事；需要开始时间
- "note"：随手记、信息、想法；不需要时间

没有的信息填 ""，不要猜。只输出 JSON，例如：
{"items":[{"type":"todo","title":"交电费","notes":"用户原话","date":"2026-12-24","time":"10:00","end_date":"","end_time":"","repeat":"none"}]}

规则：
1. date/end_date 用 YYYY-MM-DD，time/end_time 用 24 小时制 HH:MM，按当前日期换算「今天/明天/后天/下周几」。
2. 只说日期没说几点：time 填 ""；用户明确说「今天/全天/都行」且没有具体时刻时，todo 的 time 填 "23:59"。
3. repeat 只能是 none/daily/weekly/monthly/yearly；用户没说重复填 "none"。
4. title 不超过 20 字，去掉「提醒我/记一下/帮我建个计划」等口头词；notes 保留用户原话。
5. 只有明确说「计划/安排」才用 plan，其他要做的事用 todo，其余用 note。
6. 一句话里包含多件独立的事（例如「明天提醒我买菜和交电费，后天提醒我开会」），要拆成多条，每件一条，最多 10 条；不要合并成一条。每条的 date/time 按它自己对应的时间填，不能共用别条的时间。
7. 消息里含「补充：」「修改：」或给出上一版草稿时，输出合并后的完整 items 列表：保留已确定的条目，只修改用户说到的条目/时间，不要丢条目。
`)
	if hint != nil && len(hint.Items) > 0 {
		fmt.Fprintf(&b, "\n上一版草稿：%s\n", captureHintBatchJSON(hint.Items, now.Location()))
	}
	return b.String()
}

func captureHintBatchJSON(items []CaptureResult, loc *time.Location) string {
	list := make([]captureJSON, 0, len(items))
	for i := range items {
		list = append(list, captureHintItem(&items[i], loc))
	}
	raw, err := json.Marshal(map[string]interface{}{"items": list})
	if err != nil {
		return `{"items":[]}`
	}
	return string(raw)
}

func captureHintItem(h *CaptureResult, loc *time.Location) captureJSON {
	d := captureJSON{Type: h.Type, Title: h.Title, Notes: h.Notes, Repeat: h.RepeatRule}
	if d.Repeat == "" {
		d.Repeat = "none"
	}
	if h.StartAt != nil {
		s := h.StartAt.In(loc)
		d.Date = s.Format("2006-01-02")
		d.Time = s.Format("15:04")
	}
	if h.EndAt != nil {
		e := h.EndAt.In(loc)
		d.EndDate = e.Format("2006-01-02")
		d.EndTime = e.Format("15:04")
	}
	return d
}

func captureWeekday(t time.Time) string {
	names := [...]string{"星期日", "星期一", "星期二", "星期三", "星期四", "星期五", "星期六"}
	return names[int(t.Weekday())]
}

// parseCaptureJSON 从模型输出里截出第一个 { 到最后一个 } 再解析：
// 0.6B 经常在 JSON 前后加解释或代码围栏，不能直接 Unmarshal 整段。
func parseCaptureJSON(raw string) (captureJSON, bool) {
	raw = strings.TrimSpace(raw)
	start := strings.Index(raw, "{")
	end := strings.LastIndex(raw, "}")
	if start < 0 || end <= start {
		return captureJSON{}, false
	}
	segment := raw[start : end+1]
	var out captureJSON
	if err := json.Unmarshal([]byte(segment), &out); err != nil {
		return captureJSON{}, false
	}
	if strings.TrimSpace(out.Type) == "" && strings.TrimSpace(out.Title) == "" &&
		strings.TrimSpace(out.Date) == "" && strings.TrimSpace(out.Notes) == "" &&
		strings.TrimSpace(out.Repeat) == "" {
		return captureJSON{}, false
	}
	return out, true
}

// parseCaptureBatchJSON 兼容三种模型输出：
//  1. 新格式 {"items":[{...},{...}]}
//  2. 顶层数组 [{...},{...}]
//  3. 旧格式单对象 {...}（按 1 条处理）
func parseCaptureBatchJSON(raw string) ([]captureJSON, bool) {
	raw = strings.TrimSpace(raw)
	if start := strings.Index(raw, "{"); start >= 0 {
		if end := strings.LastIndex(raw, "}"); end > start {
			segment := raw[start : end+1]
			var wrapper struct {
				Items []captureJSON `json:"items"`
			}
			if err := json.Unmarshal([]byte(segment), &wrapper); err == nil && len(wrapper.Items) > 0 {
				if cleaned := cleanCaptureRawItems(wrapper.Items); len(cleaned) > 0 {
					return cleaned, true
				}
			}
		}
	}
	if start := strings.Index(raw, "["); start >= 0 {
		if end := strings.LastIndex(raw, "]"); end > start {
			var arr []captureJSON
			if err := json.Unmarshal([]byte(raw[start:end+1]), &arr); err == nil && len(arr) > 0 {
				if cleaned := cleanCaptureRawItems(arr); len(cleaned) > 0 {
					return cleaned, true
				}
			}
		}
	}
	if one, ok := parseCaptureJSON(raw); ok {
		return []captureJSON{one}, true
	}
	return nil, false
}

func cleanCaptureRawItems(items []captureJSON) []captureJSON {
	out := make([]captureJSON, 0, len(items))
	for _, it := range items {
		if strings.TrimSpace(it.Type) == "" && strings.TrimSpace(it.Title) == "" &&
			strings.TrimSpace(it.Date) == "" && strings.TrimSpace(it.Notes) == "" &&
			strings.TrimSpace(it.Repeat) == "" {
			continue
		}
		out = append(out, it)
		if len(out) >= CaptureMaxItems {
			break
		}
	}
	return out
}

// normalizeCaptureDraft 把模型输出清洗成可信结果：枚举白名单、时间合法、
// 时间不能已经过去、标题兜底；不信任模型的任何字段。
func normalizeCaptureDraft(raw captureJSON, original string, now time.Time) CaptureResult {
	loc := noteLocation()
	res := CaptureResult{
		Type:       normalizeCaptureType(raw.Type),
		Notes:      truncateCaptureRunes(strings.TrimSpace(raw.Notes), captureNoteMaxRunes),
		RepeatRule: normalizeCaptureRepeat(raw.Repeat),
	}
	if res.Notes == "" {
		res.Notes = truncateCaptureRunes(original, captureNoteMaxRunes)
	}
	res.Title = cleanCaptureTitle(raw.Title)
	if res.Title == "" {
		res.Title = truncateCaptureRunes(cleanCaptureTitle(original), 30)
	}
	if res.Title == "" {
		res.Title = truncateCaptureRunes(original, 30)
	}
	if res.Type == CaptureTypeNote {
		res.RepeatRule = "none"
		return res
	}

	dateStr := strings.TrimSpace(raw.Date)
	timeStr := strings.TrimSpace(raw.Time)
	// 待办：用户明确说「今天/全天/都行」且没给具体时刻 → 按当天 23:59。
	if res.Type == CaptureTypeTodo && timeStr == "" && hasAllDayHint(original) {
		timeStr = "23:59"
		if dateStr == "" && strings.Contains(original, "今天") {
			dateStr = now.Format("2006-01-02")
		}
	}
	if dateStr != "" && timeStr != "" {
		if t, ok := parseCaptureDateTime(dateStr, timeStr, loc); ok {
			res.StartAt = &t
		}
	}

	if res.Type == CaptureTypeTodo {
		res.EndAt = nil
		// 解析出的时间已经过去（超过 5 分钟容差）→ 不落库，交给调用方追问。
		// 保留 StartAt 让调用方知道用户原本说的时间，便于生成更具体的问句。
		if res.StartAt == nil || res.StartAt.Before(now.Add(-5*time.Minute)) {
			res.Missing = CaptureMissingTime
		}
		return res
	}

	// plan：结束时间可选，必须晚于开始时间，否则丢弃。
	if res.StartAt != nil {
		endDate := strings.TrimSpace(raw.EndDate)
		endTime := strings.TrimSpace(raw.EndTime)
		if endDate != "" && endTime != "" {
			if end, ok := parseCaptureDateTime(endDate, endTime, loc); ok && end.After(*res.StartAt) {
				res.EndAt = &end
			}
		}
	}
	if res.StartAt == nil || res.StartAt.Before(now.Add(-5*time.Minute)) {
		res.Missing = CaptureMissingTime
	}
	return res
}

func normalizeCaptureType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "todo", "task", "待办", "提醒", "reminder":
		return CaptureTypeTodo
	case "plan", "计划", "安排", "schedule":
		return CaptureTypePlan
	case "note", "记事", "memo", "记录":
		return CaptureTypeNote
	default:
		// 拿不准一律按记事，避免乱建提醒。
		return CaptureTypeNote
	}
}

func normalizeCaptureRepeat(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "daily", "每天", "每日", "天":
		return "daily"
	case "weekly", "每周", "每星期", "周":
		return "weekly"
	case "monthly", "每月", "月":
		return "monthly"
	case "yearly", "annually", "每年", "年":
		return "yearly"
	default:
		return "none"
	}
}

func hasAllDayHint(text string) bool {
	for _, word := range []string{"全天", "都行", "随便", "一整天", "什么时候都行"} {
		if strings.Contains(text, word) {
			return true
		}
	}
	return false
}

func parseCaptureDateTime(dateStr, timeStr string, loc *time.Location) (time.Time, bool) {
	dateStr = strings.TrimSpace(dateStr)
	clock := normalizeClock(timeStr)
	if dateStr == "" || clock == "" {
		return time.Time{}, false
	}
	t, err := time.ParseInLocation("2006-01-02 15:04", dateStr+" "+clock, loc)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

func normalizeClock(raw string) string {
	s := strings.TrimSpace(strings.ReplaceAll(raw, "：", ":"))
	parts := strings.Split(s, ":")
	if len(parts) < 2 {
		return ""
	}
	var h, m int
	if _, err := fmt.Sscanf(strings.TrimSpace(parts[0]), "%d", &h); err != nil {
		return ""
	}
	if _, err := fmt.Sscanf(strings.TrimSpace(parts[1]), "%d", &m); err != nil {
		return ""
	}
	if h < 0 || h > 23 || m < 0 || m > 59 {
		return ""
	}
	return fmt.Sprintf("%02d:%02d", h, m)
}

// cleanCaptureTitle 去口头前缀与包裹符号。模型偶尔会把用户整句塞进 title，
// 这里兜底清一遍；清不动也没关系（最多 200 字）。
func cleanCaptureTitle(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, " \t\r\n\"'“”‘’「」『』")
	prefixes := []string{
		"请帮我", "帮我", "给我", "麻烦",
		"提醒我", "提醒一下", "记一下", "记一笔", "记录一下",
		"给我建一个计划", "帮我建一个计划", "建一个计划", "建个计划", "创建一个计划", "新建一个计划",
		"创建一个待办", "建一个待办", "新建一个待办", "创建一个记事", "请",
	}
	for changed := true; changed; {
		changed = false
		for _, p := range prefixes {
			if strings.HasPrefix(s, p) {
				s = strings.TrimSpace(strings.TrimPrefix(s, p))
				s = strings.TrimLeft(s, "：:，,。. ")
				changed = true
			}
		}
	}
	return truncateCaptureRunes(s, captureTitleMaxRunes)
}

func captureFallback(text string) CaptureResult {
	text = strings.TrimSpace(text)
	title := truncateCaptureRunes(text, 30)
	if title == "" {
		title = "未命名记事"
	}
	return CaptureResult{
		Type:       CaptureTypeNote,
		Title:      title,
		Notes:      truncateCaptureRunes(text, captureNoteMaxRunes),
		RepeatRule: "none",
		Fallback:   true,
	}
}

func truncateCaptureRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max])
}
