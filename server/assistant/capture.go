package assistant

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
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
	// Unavailable 表示模型调用本身失败（网络/超时/鉴权等），区别于「模型返回了但解析不了」。
	// 调用方据此给出更准确的提示，避免把服务异常说成「没理解」。
	Unavailable bool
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
	// 抓取必须关思考：开思考会先生成几百上千 token，首次响应容易超时。
	api.thinkingEffort = ThinkingEffortOff
	low := 0.1
	api.temperature = &low

	var parsed []captureJSON
	parseOK := false
	var lastErr error
	// 最多两次：本地小模型/云模型偶尔会没收住输出解释文字，解析失败时提醒一次「只输出 JSON」
	// 再试一次；整体仍受同一个 timeout context 约束，不会无限拖长。
	for attempt := 1; attempt <= 2; attempt++ {
		userText := "用户的话：\n" + original
		if hint != nil && len(hint.Items) > 0 {
			userText = "用户最新一句话：\n" + original
		}
		if attempt > 1 {
			userText += "\n\n上次输出不是合法 JSON。请严格只输出一个 {\"items\":[...]} JSON 对象，不要任何解释或 Markdown。"
		}
		res, err := api.Chat(ctx, []Message{
			{Role: "system", Content: prompt},
			{Role: "user", Content: userText},
		})
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				break // 已超时，再试也没有时间了
			}
			continue
		}
		parsed, parseOK = parseCaptureBatchJSON(res.Reply)
		if !parseOK && strings.TrimSpace(res.Reasoning) != "" {
			parsed, parseOK = parseCaptureBatchJSON(res.Reasoning)
		}
		if parseOK && len(parsed) > 0 {
			break
		}
		parseOK = false
	}
	if !parseOK || len(parsed) == 0 {
		fb := captureFallbackBatch(original)
		if lastErr != nil {
			fb.Unavailable = true
			logger.Warn("assistant: 抓取分类调用失败，按原文存记事（provider=%s model=%s）：%v", settings.Provider, settings.Model, lastErr)
		} else {
			logger.Warn("assistant: 抓取分类输出无法解析为 JSON，按原文存记事（耗时 %dms）", time.Since(started).Milliseconds())
		}
		return fb, nil
	}
	clauses := splitCaptureClauses(original)
	titleCounts := map[string]int{}
	for _, rawItem := range parsed {
		titleCounts[cleanCaptureTitle(rawItem.Title)]++
	}
	items := make([]CaptureResult, 0, len(parsed))
	seen := map[string]bool{}
	for i, rawItem := range parsed {
		source := captureSourceForItem(original, clauses, rawItem, i, len(parsed), titleCounts)
		out := normalizeCaptureDraftForSource(rawItem, original, source, now)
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
	b.WriteString(captureCapabilityScope)
	fmt.Fprintf(&b, "当前北京时间：%s %s\n\n", now.Format("2006-01-02 15:04"), captureWeekday(now))
	b.WriteString(`把「用户的话」整理成若干条记录，输出 {"items":[...]}（数组里每个元素是一条记录）。type 只能是：
- "todo"：要去做的某件事、提醒；需要提醒时间
- "plan"：用户明确说「计划/安排/日程」，从某个时间开始做某事；需要开始时间
- "note"：随手记、信息、想法；不需要时间

没有的信息填 ""，不要猜。只输出 JSON，例如：
{"items":[{"type":"todo","title":"交电费","notes":"明天上午十点提醒我交电费","date":"2026-12-24","time":"10:00","end_date":"","end_time":"","repeat":"none"}]}

规则：
1. date/end_date 用 YYYY-MM-DD，time/end_time 用 24 小时制 HH:MM，按当前日期换算「今天/明天/后天/下周几」。
2. 中文时间读法：九点五分 / 九点零五 = "09:05"（不是 09:50）；九点五十 = "09:50"；晚上七点 = "19:00"；下午三点半 = "15:30"；早上九点 = "09:00"。
3. 重复规则（重点，repeat 只能填 none/daily/weekly/monthly/yearly）：
   - 「每天/每日/天天」→ repeat 填 "daily"，date 可以填今天，也可留空，服务端会按 time 找下一次；
   - 「每周/每星期/每周X」→ repeat 填 "weekly"；说了周X 时，date 必须填下一个周X 的日期（今天就是周X 且时间未过可填今天，否则填下一个周X）；没说周几时 date 留空；
   - 「每月X号」→ repeat 填 "monthly"，date 填下一个 X 号；「每年」→ repeat 填 "yearly"，date 填下一个对应日期；
   - 用户没说重复才填 "none"；说了「每天/每周」就绝不能填 "none"，也不能因为今天的时间已过就当成一次性任务。
4. 只说日期没说几点：time 填 ""；用户明确说「今天/全天/都行」且没有具体时刻时，todo 的 time 填 "23:59"。
5. title 不超过 20 字，去掉「提醒我/记一下/帮我建个计划」等口头词。
6. 每条 notes 只保留这一条对应的原句片段，不要复制整段话、不要包含其他条目的内容。
7. 只有明确说「计划/安排」才用 plan，其他要做的事用 todo，其余用 note。
8. 一句话里包含多件独立的事（例如「1.每天九点吃药 2.每周一提醒我联系授课人 3.每晚七点吃药」），要拆成多条、最多 10 条；每件一条，每条的 date/time/repeat 必须按它自己那一句填，不能共用别条的时间或重复规则。
9. 如果下面给了「上一版草稿」：用户最新一句话是在补充或修改草稿（可能说「第N条」「吃药那条」或直接说缺的时间）。输出合并后的完整 items 列表：没提到的条目原样保留，提到的条目按用户新说法修改（包括 repeat/date/time），新增的追加；不要只输出改动的那一条。仍然只输出 JSON。
`)
	if hint != nil && len(hint.Items) > 0 {
		fmt.Fprintf(&b, "\n上一版草稿（共 %d 条，按编号引用）：\n%s\n", len(hint.Items), captureHintText(hint.Items, now.Location()))
	}
	return b.String()
}

// captureHintText 把上一版草稿渲染成模型容易对照的编号文本，而不是一坨 JSON。
func captureHintText(items []CaptureResult, loc *time.Location) string {
	var b strings.Builder
	for i, h := range items {
		kind := "待办"
		switch h.Type {
		case CaptureTypePlan:
			kind = "计划"
		case CaptureTypeNote:
			kind = "记事"
		}
		fmt.Fprintf(&b, "[%d] %s 标题：%s", i+1, kind, h.Title)
		if h.Type != CaptureTypeNote {
			if h.StartAt != nil {
				fmt.Fprintf(&b, "；首次时间：%s", h.StartAt.In(loc).Format("2006-01-02 15:04"))
			} else {
				b.WriteString("；时间：缺失")
			}
			rule := h.RepeatRule
			if rule == "" {
				rule = "none"
			}
			fmt.Fprintf(&b, "；repeat=%s", rule)
			if h.EndAt != nil {
				fmt.Fprintf(&b, "；结束：%s", h.EndAt.In(loc).Format("2006-01-02 15:04"))
			}
			if h.Missing != "" {
				b.WriteString("；缺时间")
			}
		}
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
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
	return normalizeCaptureDraftForSource(raw, original, original, now)
}

// normalizeCaptureDraftForSource 在 normalizeCaptureDraft 基础上加了一层「按条目原句兜底」：
// source 是这一条对应的原句片段（多条目时尽量只传当前条那句），用于：
//   - 模型漏填 repeat 时，从原句里的「每天/每周一/每月X号」确定性补齐；
//   - 中文口语时间（九点五分、晚上七点）直接纠正模型可能读错的 HH:MM；
//   - 重复任务自动找下一个有效时间点，而不是把今天已过的时刻判成「缺时间」。
func normalizeCaptureDraftForSource(raw captureJSON, original, source string, now time.Time) CaptureResult {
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
	if inferred := inferCaptureRepeat(source); inferred != "" {
		res.RepeatRule = inferred
	}

	dateStr := strings.TrimSpace(raw.Date)
	timeStr := strings.TrimSpace(raw.Time)
	// 中文口语时间（九点五分=09:05、晚上七点=19:00）由服务端确定性解析并覆盖模型结果：
	// 小模型很容易把「九点五分」写成 09:50；只有原句里确实有几点几分、且解析合法时才覆盖。
	if clock, ok := parseCaptureClockFromText(source); ok {
		timeStr = clock
	}
	// 待办：用户明确说「今天/全天/都行」且没给具体时刻 → 按当天 23:59。
	if res.Type == CaptureTypeTodo && timeStr == "" && hasAllDayHint(original) {
		timeStr = "23:59"
		if dateStr == "" && strings.Contains(original, "今天") {
			dateStr = now.Format("2006-01-02")
		}
	}
	if res.RepeatRule != "none" {
		dateStr = anchorCaptureRepeatDate(dateStr, res.RepeatRule, source, original, now)
	}
	if dateStr != "" && timeStr != "" {
		if t, ok := parseCaptureDateTime(dateStr, timeStr, loc); ok {
			if res.RepeatRule != "none" {
				t = rollCaptureRepeatForward(t, res.RepeatRule, now)
			}
			res.StartAt = &t
		}
	}

	if res.Type == CaptureTypeTodo {
		res.EndAt = nil
		// 一次性待办：解析出的时间已经过去（超过 5 分钟容差）→ 不落库，交给调用方追问。
		// 重复待办已在上面顺延到下一个有效时间点，只有真的缺时间才标记 Missing。
		if res.StartAt == nil || (res.RepeatRule == "none" && res.StartAt.Before(now.Add(-5*time.Minute))) {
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
	if res.StartAt == nil || (res.RepeatRule == "none" && res.StartAt.Before(now.Add(-5*time.Minute))) {
		res.Missing = CaptureMissingTime
	}
	return res
}

// splitCaptureClauses 尝试把「1. xxx，2. xxx，3. xxx」或按行分隔的多条请求拆成子句，
// 用来给每一条记录配对原句；拆不出来时返回整段原文。
func splitCaptureClauses(text string) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	locs := captureNumberedMarkerRe.FindAllStringIndex(text, -1)
	if len(locs) >= 2 {
		clauses := make([]string, 0, len(locs))
		for i, loc := range locs {
			end := len(text)
			if i+1 < len(locs) {
				end = locs[i+1][0]
			}
			part := strings.TrimSpace(text[loc[1]:end])
			part = strings.Trim(part, "，,；;。 \t\r\n")
			if part != "" {
				clauses = append(clauses, part)
			}
		}
		if len(clauses) >= 2 {
			return clauses
		}
	}
	lines := make([]string, 0)
	for _, line := range strings.Split(text, "\n") {
		line = strings.Trim(strings.TrimSpace(line), "，,；;。 ")
		if line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) >= 2 {
		return lines
	}
	parts := captureClauseSeparatorRe.Split(text, -1)
	clauses := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.Trim(strings.TrimSpace(part), "，,；;。 ")
		if part != "" {
			clauses = append(clauses, part)
		}
	}
	if len(clauses) >= 2 {
		return clauses
	}
	return []string{text}
}

// captureSourceForItem 选出第 i 条记录对应的原句：编号子句数与模型条目数一致时按序号配对；
// 否则按标题在子句中找唯一匹配；都不行返回空串（调用方只信任模型字段，不做可能张冠李戴的原句推断）。
func captureSourceForItem(original string, clauses []string, raw captureJSON, idx, total int, titleCounts map[string]int) string {
	if total == 1 {
		return original
	}
	if len(clauses) == total && idx < len(clauses) {
		return clauses[idx]
	}
	title := cleanCaptureTitle(raw.Title)
	if title != "" && titleCounts[title] == 1 && len(clauses) > 1 {
		var matched []string
		for _, clause := range clauses {
			if strings.Contains(clause, title) {
				matched = append(matched, clause)
			}
		}
		if len(matched) == 1 {
			return matched[0]
		}
	}
	return ""
}

// inferCaptureRepeat 从一条原句里确定性识别重复规则。原句同时出现多种重复说法
// （比如整段多件事都塞在同一条 source 里）时返回空，不用猜测覆盖模型。
func inferCaptureRepeat(source string) string {
	s := strings.TrimSpace(source)
	if s == "" {
		return ""
	}
	found := map[string]bool{}
	if strings.Contains(s, "每天") || strings.Contains(s, "每日") || strings.Contains(s, "天天") {
		found["daily"] = true
	}
	if strings.Contains(s, "每周") || strings.Contains(s, "每星期") || strings.Contains(s, "每礼拜") || captureWeeklyDayRe.MatchString(s) {
		found["weekly"] = true
	}
	if strings.Contains(s, "每月") || strings.Contains(s, "每个月") {
		found["monthly"] = true
	}
	if strings.Contains(s, "每年") {
		found["yearly"] = true
	}
	if len(found) != 1 {
		return ""
	}
	for rule := range found {
		return rule
	}
	return ""
}

// anchorCaptureRepeatDate 决定重复任务的首次日期锚点：
//   - 每周X：直接算出下一个周X，避免模型把日期算错；
//   - 每月X号：按本月/下月的 X 号作锚点（之后 rollCaptureRepeatForward 会顺延）；
//   - 其余（每天/每周未说周几/每年）：模型没给日期时用今天，再靠 roll 顺延。
func anchorCaptureRepeatDate(dateStr, rule, source, original string, now time.Time) string {
	switch rule {
	case "weekly":
		if wd, ok := parseCaptureWeeklyWeekday(source); ok {
			day := nextCaptureWeekday(now, wd)
			return day.Format("2006-01-02")
		}
		// 补充/修改时用户一句里可能提到多件事（模型按条拆分），当前条目拿不到独立子句；
		// 只要整段里明确提到的「周X」只有一个，就可以安全地用来锚定这一条。
		if wd, ok := parseUniqueCaptureWeeklyWeekday(original); ok {
			day := nextCaptureWeekday(now, wd)
			return day.Format("2006-01-02")
		}
	case "monthly":
		if day, ok := parseCaptureMonthlyDay(source); ok {
			return captureClampedMonthDate(now.Year(), now.Month(), day).Format("2006-01-02")
		}
	}
	if strings.TrimSpace(dateStr) == "" {
		return now.Format("2006-01-02")
	}
	return dateStr
}

// rollCaptureRepeatForward 把重复任务的首次时间顺延到下一个不早于当前时间的有效点。
// 对每天 09:05：今天已过就自动变明天 09:05；每周一：今天周一但时间已过就下周一。
func rollCaptureRepeatForward(t time.Time, rule string, now time.Time) time.Time {
	cutoff := now.Add(-1 * time.Minute)
	for i := 0; i < 500 && t.Before(cutoff); i++ {
		switch rule {
		case "daily":
			t = t.AddDate(0, 0, 1)
		case "weekly":
			t = t.AddDate(0, 0, 7)
		case "monthly":
			t = captureAddMonths(t, 1)
		case "yearly":
			t = captureAddMonths(t, 12)
		default:
			return t
		}
	}
	return t
}

func captureAddMonths(t time.Time, months int) time.Time {
	day := t.Day()
	firstNext := time.Date(t.Year(), t.Month()+time.Month(months), 1, t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), t.Location())
	lastDay := time.Date(firstNext.Year(), firstNext.Month()+1, 0, t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), t.Location()).Day()
	if day > lastDay {
		day = lastDay
	}
	return time.Date(firstNext.Year(), firstNext.Month(), day, t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), t.Location())
}

func captureClampedMonthDate(year int, month time.Month, day int) time.Time {
	lastDay := time.Date(year, month+1, 0, 0, 0, 0, 0, noteLocation()).Day()
	if day < 1 {
		day = 1
	}
	if day > lastDay {
		day = lastDay
	}
	return time.Date(year, month, day, 0, 0, 0, 0, noteLocation())
}

var (
	captureNumberedMarkerRe  = regexp.MustCompile(`(?:^|[\s，,；;。])\d{1,2}[.、)）]\s*`)
	captureClauseSeparatorRe = regexp.MustCompile(`[，,；;]`)
	captureWeeklyDayRe       = regexp.MustCompile(`每(?:周|星期|礼拜)(?:的)?(?:周|星期|礼拜)?\s*[一二三四五六日天]`)
	captureWeeklyDayCapture  = regexp.MustCompile(`每(?:周|星期|礼拜)(?:的)?(?:周|星期|礼拜)?\s*([一二三四五六日天])`)
	captureMonthlyDayRe      = regexp.MustCompile(`每(?:个)?月\s*([0-9]{1,2}|[零〇一二三四五六七八九十]{1,3})\s*[号日]`)
	captureClockRe           = regexp.MustCompile(`(凌晨|早上|早晨|上午|中午|下午|傍晚|晚上|夜里|晚间)?\s*([0-9]{1,2}|[零〇一二两三四五六七八九十]{1,3})\s*[点:：]\s*([0-9]{1,2}|[零〇一二两三四五六七八九十]{1,3}|半)?\s*分?`)
)

func parseCaptureWeeklyWeekday(source string) (time.Weekday, bool) {
	m := captureWeeklyDayCapture.FindStringSubmatch(source)
	if len(m) < 2 {
		return 0, false
	}
	switch strings.TrimSpace(m[1]) {
	case "一":
		return time.Monday, true
	case "二":
		return time.Tuesday, true
	case "三":
		return time.Wednesday, true
	case "四":
		return time.Thursday, true
	case "五":
		return time.Friday, true
	case "六":
		return time.Saturday, true
	case "日", "天":
		return time.Sunday, true
	}
	return 0, false
}

func parseUniqueCaptureWeeklyWeekday(source string) (time.Weekday, bool) {
	matches := captureWeeklyDayCapture.FindAllStringSubmatch(source, -1)
	seen := map[time.Weekday]bool{}
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		var wd time.Weekday
		switch strings.TrimSpace(m[1]) {
		case "一":
			wd = time.Monday
		case "二":
			wd = time.Tuesday
		case "三":
			wd = time.Wednesday
		case "四":
			wd = time.Thursday
		case "五":
			wd = time.Friday
		case "六":
			wd = time.Saturday
		case "日", "天":
			wd = time.Sunday
		default:
			continue
		}
		seen[wd] = true
	}
	if len(seen) != 1 {
		return 0, false
	}
	for wd := range seen {
		return wd, true
	}
	return 0, false
}

func parseCaptureMonthlyDay(source string) (int, bool) {
	m := captureMonthlyDayRe.FindStringSubmatch(source)
	if len(m) < 2 {
		return 0, false
	}
	n, ok := parseCaptureClockNumber(m[1])
	if !ok || n < 1 || n > 31 {
		return 0, false
	}
	return n, true
}

func nextCaptureWeekday(now time.Time, wd time.Weekday) time.Time {
	delta := (int(wd) - int(now.Weekday()) + 7) % 7
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	return day.AddDate(0, 0, delta)
}

// parseCaptureClockFromText 从一句中文里解析“几点几分”（取第一个匹配）。
// 支持阿拉伯数字/中文数字、半、常见时段词；只认带「点/时/:」的表达，避免误伤日期。
func parseCaptureClockFromText(source string) (string, bool) {
	m := captureClockRe.FindStringSubmatch(source)
	if len(m) < 3 {
		return "", false
	}
	hour, ok := parseCaptureClockNumber(m[2])
	if !ok || hour < 0 || hour > 23 {
		return "", false
	}
	minute := 0
	if len(m) > 3 {
		rawMin := strings.TrimSpace(m[3])
		switch rawMin {
		case "":
		case "半":
			minute = 30
		default:
			n, ok := parseCaptureClockNumber(rawMin)
			if !ok || n < 0 || n > 59 {
				return "", false
			}
			minute = n
		}
	}
	switch strings.TrimSpace(m[1]) {
	case "下午", "傍晚", "晚上", "夜里", "晚间":
		if hour < 12 {
			hour += 12
		}
	case "中午":
		if hour < 11 {
			hour += 12
		}
	case "凌晨":
		if hour == 12 {
			hour = 0
		}
	}
	if hour < 0 || hour > 23 {
		return "", false
	}
	return fmt.Sprintf("%02d:%02d", hour, minute), true
}

// parseCaptureClockNumber 解析 0-59 的阿拉伯数字或常见中文数字（含「十」「十五」「二十五」「零五」「两」）。
func parseCaptureClockNumber(raw string) (int, bool) {
	s := strings.TrimSpace(strings.ReplaceAll(raw, "两", "二"))
	if s == "" {
		return 0, false
	}
	if n, err := strconv.Atoi(s); err == nil {
		return n, true
	}
	digits := map[rune]int{'零': 0, '〇': 0, '一': 1, '二': 2, '三': 3, '四': 4, '五': 5, '六': 6, '七': 7, '八': 8, '九': 9}
	if idx := strings.IndexRune(s, '十'); idx >= 0 {
		left := s[:idx]
		right := s[idx+len(string('十')):] // 中文「十」一个 rune 占 3 字节
		tens := 1
		if left != "" {
			d, ok := digits[[]rune(left)[0]]
			if !ok || len([]rune(left)) != 1 {
				return 0, false
			}
			tens = d
		}
		ones := 0
		if right != "" {
			rs := []rune(right)
			if len(rs) == 1 {
				d, ok := digits[rs[0]]
				if !ok {
					return 0, false
				}
				ones = d
			} else if len(rs) == 2 && (rs[0] == '零' || rs[0] == '〇') {
				d, ok := digits[rs[1]]
				if !ok {
					return 0, false
				}
				ones = d
			} else {
				return 0, false
			}
		}
		return tens*10 + ones, true
	}
	rs := []rune(s)
	if len(rs) == 1 {
		d, ok := digits[rs[0]]
		return d, ok
	}
	if len(rs) == 2 && (rs[0] == '零' || rs[0] == '〇') {
		d, ok := digits[rs[1]]
		return d, ok
	}
	return 0, false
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
