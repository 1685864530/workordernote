package reminder

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"smallgo/server/logger"

	"gorm.io/gorm"
)

// QQ 机器人「随手记」：已绑定用户私聊发一句话 → 小秘整理成 待办/计划/记事
//
//	→ 信息不全追问 → 复述确认 → 用户回复确认才落库。
//
// 只做这三类创建，不碰编辑/删除/完成等其它操作。模型调用通过 main.go 注入
// 的 quickCaptureHandler 回调完成（assistant 不能直接 import reminder），
// 模型不可用/输出不可解析时退回「按原文存记事」。
const (
	qqCaptureMaxRunes           = 1000
	qqCaptureSessionTTL         = 15 * time.Minute
	qqCaptureMaxSessions        = 500
	qqCaptureMaxClarifyRounds   = 3
	qqCaptureMaxItems           = 10
	qqCaptureRateWindow         = 10 * time.Second
	qqCaptureRateBurstLimit     = 3
	qqCaptureRateMinuteLimit    = 15
	qqCaptureDedupeSize         = 256
	qqCaptureOriginClientID     = "qq-bot"
	qqCaptureHelpText           = "直接发一句话就能记，一句话里说多件也可以（最多 10 条）：\n· 待办/提醒：明天上午十点提醒我交电费\n· 计划：明天早上八点去买菜，给我建个计划\n· 记事：记一下：客户尾款两万\n· 多条：明天九点提醒我吃药，后天十点提醒我交电费，另外记一下采购清单\n小秘会先复述，回复「确认」才会保存；回复「取消」放弃；缺时间会先追问。"
	qqCaptureBindPrompt         = "还没有绑定账号：请先到网页端「通知方式 → QQ 机器人」获取绑定码，私聊发送「/绑定 验证码」。"
	qqCaptureFallbackConfirm    = "小秘没太看懂，先按原文存成记事可以吗？"
	qqCaptureCancelledText      = "已取消，没有保存。"
	qqCaptureSaveFailedText     = "保存失败了，请稍后在网页端重试。"
	qqCaptureIncompleteText     = "信息还不完整，请重新发一句完整的话，比如：明天上午十点提醒我交电费。"
	qqCaptureTooFastText        = "发送太快了，请稍后再试。"
	qqCaptureTooLongNote        = "（消息太长，只取了前 1000 字）"
	qqCaptureClarifyStage       = "clarifying"
	qqCaptureConfirmingStage    = "confirming"
	qqCaptureMissingTimeMessage = "time"
)

// QuickCaptureResult 是小秘回调（以及会话草稿）的统一结构。
type QuickCaptureResult struct {
	Type       string // todo | plan | note
	Title      string
	Notes      string
	StartAt    *time.Time // todo: 到期时间；plan: 开始时间
	EndAt      *time.Time // 仅 plan，可空
	RepeatRule string     // none | daily | weekly | monthly | yearly
	Missing    string     // "" | "time"
	Fallback   bool
}

// QuickCaptureBatch 是一句话整理出的多条记录（1～qqCaptureMaxItems 条）。
type QuickCaptureBatch struct {
	Items    []QuickCaptureResult
	Fallback bool
}

// QuickCaptureHandler 由 main.go 注入，实际调用 assistant.ClassifyCapture（旧单条口径，保留兼容与测试）。
type QuickCaptureHandler func(db *gorm.DB, userID uint, text string, hint *QuickCaptureResult) (QuickCaptureResult, error)

// QuickCaptureBatchHandler 是新版批量抓取回调，实际调用 assistant.ClassifyCaptureBatch。
type QuickCaptureBatchHandler func(db *gorm.DB, userID uint, text string, hint *QuickCaptureBatch) (QuickCaptureBatch, error)

var (
	quickCaptureMu           sync.RWMutex
	quickCaptureHandler      QuickCaptureHandler
	quickCaptureBatchHandler QuickCaptureBatchHandler
)

// SetQuickCaptureHandler 注入旧的单条分类抽取实现（传 nil 则全部走「原文存记事」兜底）。
func SetQuickCaptureHandler(fn QuickCaptureHandler) {
	quickCaptureMu.Lock()
	quickCaptureHandler = fn
	quickCaptureMu.Unlock()
}

func getQuickCaptureHandler() QuickCaptureHandler {
	quickCaptureMu.RLock()
	defer quickCaptureMu.RUnlock()
	return quickCaptureHandler
}

// SetQuickCaptureBatchHandler 注入批量分类抽取实现；未注入时退回旧的单条 handler。
func SetQuickCaptureBatchHandler(fn QuickCaptureBatchHandler) {
	quickCaptureMu.Lock()
	quickCaptureBatchHandler = fn
	quickCaptureMu.Unlock()
}

func getQuickCaptureBatchHandler() QuickCaptureBatchHandler {
	quickCaptureMu.RLock()
	defer quickCaptureMu.RUnlock()
	return quickCaptureBatchHandler
}

type qqCaptureSession struct {
	Stage     string
	Draft     QuickCaptureBatch
	Text      string // 原消息 + 后续补充/修改，追问时整体交给小秘重抽
	Rounds    int
	UpdatedAt time.Time
}

var qqCaptureState struct {
	sync.Mutex
	sessions map[uint]*qqCaptureSession
}

var qqCaptureLimiter struct {
	sync.Mutex
	hits map[uint][]time.Time
}

var qqCaptureDedupe struct {
	sync.Mutex
	order []string
	seen  map[string]bool
}

// handleQQCaptureMessage 是一条非 /绑定 私聊消息的入口：找账号、限流、
// 处理命令或走状态机，最后把回复发回 QQ。单独起 goroutine 由网关调用。
func handleQQCaptureMessage(db *gorm.DB, token string, settings map[string]string, openID, content string) {
	defer func() {
		if r := recover(); r != nil {
			logger.Warn("qq-capture: panic recovered: %v", r)
		}
	}()
	content = strings.TrimSpace(content)
	if content == "" {
		return
	}
	userID, ok := findUserByQQOpenID(db, openID)
	if !ok {
		replyQQCapture(token, settings, openID, qqCaptureBindPrompt)
		return
	}
	now := time.Now()
	if strings.HasPrefix(content, "/帮助") || content == "帮助" {
		replyQQCapture(token, settings, openID, qqCaptureHelpText)
		return
	}
	if strings.HasPrefix(content, "/取消") {
		qqClearSession(userID)
		replyQQCapture(token, settings, openID, qqCaptureCancelledText)
		return
	}
	if !qqAllowCapture(userID, now) {
		replyQQCapture(token, settings, openID, qqCaptureTooFastText)
		return
	}

	// 抓取串行：2 核机器上同一时刻只让一个请求占模型；后来的消息排队等一小会。
	qqCaptureSem <- struct{}{}
	defer func() { <-qqCaptureSem }()

	reply := processQQCapture(db, userID, content, now)
	if reply != "" {
		replyQQCapture(token, settings, openID, reply)
	}
}

// qqCaptureSem 保证同一时刻只有一个抓取请求打到模型。
var qqCaptureSem = make(chan struct{}, 1)

func replyQQCapture(token string, settings map[string]string, openID, content string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := sendQQText(ctx, token, settings, openID, content); err != nil {
		logger.Warn("qq-capture: 回复 QQ 失败：%v", err)
	}
}

// findUserByQQOpenID 遍历有效的 QQ 绑定，解密 target 后比对 openid。
// 绑定表里存的是随机 nonce 的 AES-GCM 密文，不能按密文反查；用户量很小，
// 遍历几条记录的开销可以忽略。同一个 openid 只认最早的那条有效绑定。
func findUserByQQOpenID(db *gorm.DB, openID string) (uint, bool) {
	var bindings []ChannelBinding
	if err := db.Where("channel = ? AND status = ?", ChannelQQ, "active").Order("id ASC").Find(&bindings).Error; err != nil {
		logger.Warn("qq-capture: 查询 QQ 绑定失败：%v", err)
		return 0, false
	}
	for _, b := range bindings {
		plain, err := decryptTarget(db, b.Target)
		if err != nil {
			continue
		}
		if plain == openID {
			return b.UserID, true
		}
	}
	return 0, false
}

// processQQCapture 是不碰网络的会话状态机（便于单测）：返回要回给用户的文本。
func processQQCapture(db *gorm.DB, userID uint, content string, now time.Time) string {
	content = strings.TrimSpace(content)
	if content == "" {
		return ""
	}
	truncated := false
	if utf8.RuneCountInString(content) > qqCaptureMaxRunes {
		content = string([]rune(content)[:qqCaptureMaxRunes])
		truncated = true
	}
	if strings.HasPrefix(content, "/取消") {
		qqClearSession(userID)
		return qqCaptureCancelledText
	}

	sess := qqTakeSession(userID, now)
	var batch QuickCaptureBatch
	var combined string
	var modelInput string

	switch {
	case sess == nil:
		combined = content
		modelInput = content
		batch = runQuickCapture(db, userID, modelInput, nil)
	case sess.Stage == qqCaptureClarifyStage:
		// 原文只用于兜底 notes/会话保存；送给模型的只有最新这一句 + 上一版草稿 hint，
		// 避免把旧原文反复拼接导致模型输出跑偏。
		combined = sess.Text
		modelInput = content
		hint := sess.Draft
		batch = runQuickCapture(db, userID, modelInput, &hint)
	case sess.Stage == qqCaptureConfirmingStage:
		if qqIsConfirmText(content) {
			qqClearSession(userID)
			reply, err := executeQQCaptureBatch(db, userID, sess.Draft.Items)
			if err != nil {
				logger.Warn("qq-capture: 落库失败（user=%d）：%v", userID, err)
				return qqCaptureSaveFailedText
			}
			if truncated {
				reply += qqCaptureTooLongNote
			}
			logger.Info("qq-capture: 已创建（user=%d count=%d）", userID, len(sess.Draft.Items))
			return reply
		}
		if qqIsCancelText(content) {
			qqClearSession(userID)
			return qqCaptureCancelledText
		}
		// 其余文本按「修改/补充」处理：合并后重抽，再次复述确认，绝不直接落库。
		combined = sess.Text
		modelInput = content
		hint := sess.Draft
		batch = runQuickCapture(db, userID, modelInput, &hint)
	default:
		qqClearSession(userID)
		combined = content
		modelInput = content
		batch = runQuickCapture(db, userID, modelInput, nil)
	}
	if batch.Fallback && len(batch.Items) == 1 && combined != modelInput {
		// 修改/补充阶段模型不可用时，兜底记事的原文仍保留最初整段话，而不是只记一句「补充」。
		batch = fallbackQuickCaptureBatch(combined)
	}

	batch = normalizeQuickCaptureBatch(batch, combined)
	if missing := qqMissingItemIndexes(batch.Items); len(missing) > 0 {
		rounds := 1
		if sess != nil && sess.Stage == qqCaptureClarifyStage {
			rounds = sess.Rounds + 1
		}
		// 初始追问算第 1 轮，之后最多再追问 3 轮；仍不明确就放弃这次草稿。
		if rounds > qqCaptureMaxClarifyRounds {
			qqClearSession(userID)
			return qqCaptureIncompleteText
		}
		qqSaveSession(userID, &qqCaptureSession{
			Stage: qqCaptureClarifyStage, Draft: batch, Text: combined, Rounds: rounds, UpdatedAt: now,
		})
		logger.Info("qq-capture: 追问（user=%d count=%d missing=%d round=%d）", userID, len(batch.Items), len(missing), rounds)
		return qqClarifyQuestionBatch(batch.Items, missing, now)
	}
	qqSaveSession(userID, &qqCaptureSession{
		Stage: qqCaptureConfirmingStage, Draft: batch, Text: combined, Rounds: 0, UpdatedAt: now,
	})
	logger.Info("qq-capture: 待确认（user=%d count=%d fallback=%t）", userID, len(batch.Items), batch.Fallback)
	return qqConfirmSummaryBatch(batch)
}

func runQuickCapture(db *gorm.DB, userID uint, text string, hint *QuickCaptureBatch) QuickCaptureBatch {
	if fn := getQuickCaptureBatchHandler(); fn != nil {
		res, err := fn(db, userID, text, hint)
		if err != nil {
			logger.Warn("qq-capture: 小秘整理失败，按原文存记事：%v", err)
			return fallbackQuickCaptureBatch(text)
		}
		return res
	}
	if fn := getQuickCaptureHandler(); fn != nil {
		var h *QuickCaptureResult
		if hint != nil && len(hint.Items) > 0 {
			first := hint.Items[0]
			h = &first
		}
		res, err := fn(db, userID, text, h)
		if err != nil {
			logger.Warn("qq-capture: 小秘整理失败，按原文存记事：%v", err)
			return fallbackQuickCaptureBatch(text)
		}
		return QuickCaptureBatch{Items: []QuickCaptureResult{res}, Fallback: res.Fallback}
	}
	return fallbackQuickCaptureBatch(text)
}

func normalizeQuickCaptureBatch(in QuickCaptureBatch, text string) QuickCaptureBatch {
	if len(in.Items) == 0 {
		return fallbackQuickCaptureBatch(text)
	}
	items := make([]QuickCaptureResult, 0, len(in.Items))
	seen := map[string]bool{}
	for _, raw := range in.Items {
		out := normalizeQuickCaptureResult(raw, text)
		if out.Missing == "" && (out.Type == "todo" || out.Type == "plan") && out.StartAt == nil {
			out.Missing = qqCaptureMissingTimeMessage
		}
		key := qqCaptureItemKey(out)
		if seen[key] {
			continue
		}
		seen[key] = true
		items = append(items, out)
		if len(items) >= qqCaptureMaxItems {
			break
		}
	}
	if len(items) == 0 {
		return fallbackQuickCaptureBatch(text)
	}
	return QuickCaptureBatch{Items: items, Fallback: in.Fallback || (len(items) == 1 && items[0].Fallback)}
}

func qqCaptureItemKey(item QuickCaptureResult) string {
	start := ""
	if item.StartAt != nil {
		start = item.StartAt.In(shanghai()).Format("2006-01-02 15:04")
	}
	return item.Type + "|" + strings.TrimSpace(item.Title) + "|" + start
}

func fallbackQuickCaptureBatch(text string) QuickCaptureBatch {
	return QuickCaptureBatch{Items: []QuickCaptureResult{fallbackQuickCaptureResult(text)}, Fallback: true}
}

func qqMissingItemIndexes(items []QuickCaptureResult) []int {
	var out []int
	for i, it := range items {
		if it.Missing != "" || ((it.Type == "todo" || it.Type == "plan") && it.StartAt == nil) {
			out = append(out, i)
		}
	}
	return out
}

func normalizeQuickCaptureResult(in QuickCaptureResult, text string) QuickCaptureResult {
	out := in
	switch out.Type {
	case "todo", "plan", "note":
	default:
		out.Type = "note"
	}
	out.Title = strings.TrimSpace(out.Title)
	out.Notes = strings.TrimSpace(out.Notes)
	out.RepeatRule = strings.TrimSpace(out.RepeatRule)
	switch out.RepeatRule {
	case "daily", "weekly", "monthly", "yearly":
	default:
		out.RepeatRule = "none"
	}
	if out.Notes == "" {
		out.Notes = clipRunes(text, 5000)
	}
	if out.Title == "" {
		out.Title = clipRunes(cleanQuickTitle(out.Notes), 30)
	}
	if out.Type == "note" {
		out.StartAt = nil
		out.EndAt = nil
		out.RepeatRule = "none"
		out.Missing = ""
		return out
	}
	if out.Type == "todo" {
		out.EndAt = nil
	}
	return out
}

func fallbackQuickCaptureResult(text string) QuickCaptureResult {
	text = strings.TrimSpace(text)
	title := clipRunes(cleanQuickTitle(text), 30)
	if title == "" {
		title = "未命名记事"
	}
	return QuickCaptureResult{
		Type:       "note",
		Title:      title,
		Notes:      clipRunes(text, 5000),
		RepeatRule: "none",
		Fallback:   true,
	}
}

func cleanQuickTitle(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "\"'“”‘’「」『』")
	prefixes := []string{"提醒我", "记一下", "记一笔", "记录一下", "帮我", "给我", "请"}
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
	return s
}

func clipRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max])
}

func qqClarifyQuestion(draft QuickCaptureResult, now time.Time) string {
	title := draft.Title
	if title == "" {
		title = "这条记录"
	}
	past := draft.StartAt != nil && draft.StartAt.Before(now.Add(-time.Minute))
	switch draft.Type {
	case "plan":
		if past {
			return fmt.Sprintf("「%s」的开始时间 %s 已经过了，要改成什么时候？比如『明天早上八点』。", title, formatQQCaptureTime(*draft.StartAt))
		}
		return fmt.Sprintf("收到：%s。要建成计划，从什么时间开始？比如『明天早上八点』。", title)
	default: // todo
		if past {
			return fmt.Sprintf("「%s」的时间 %s 已经过了，要改成什么时候？比如『明天上午十点』；也可以回复『今天』按今天 23:59。", title, formatQQCaptureTime(*draft.StartAt))
		}
		return fmt.Sprintf("收到：%s。要建成待办，什么时候提醒你？比如『明天上午十点』，也可以回复『今天』按今天 23:59。", title)
	}
}

func qqConfirmSummary(draft QuickCaptureResult) string {
	switch draft.Type {
	case "note":
		if draft.Fallback {
			return fmt.Sprintf("%s\n标题：%s\n内容：%s\n回复「确认」保存；回复「取消」放弃。", qqCaptureFallbackConfirm, draft.Title, draft.Notes)
		}
		return fmt.Sprintf("将创建记事：%s\n内容：%s\n回复「确认」保存；回复「取消」放弃。", draft.Title, draft.Notes)
	case "plan":
		var b strings.Builder
		fmt.Fprintf(&b, "将创建计划：%s\n开始：%s\n", draft.Title, formatQQCaptureTime(*draft.StartAt))
		if draft.EndAt != nil {
			fmt.Fprintf(&b, "结束：%s\n", formatQQCaptureTime(*draft.EndAt))
		} else {
			b.WriteString("（未设结束时间，可在网页里补充）\n")
		}
		if draft.RepeatRule != "none" {
			fmt.Fprintf(&b, "重复：%s\n", qqDraftRepeatLabel(draft))
		}
		b.WriteString("回复「确认」创建；回复「取消」放弃；也可以直接补充或修改时间。")
		return b.String()
	default: // todo
		var b strings.Builder
		fmt.Fprintf(&b, "将创建待办：%s\n提醒时间：%s\n", draft.Title, formatQQCaptureTime(*draft.StartAt))
		if draft.RepeatRule != "none" {
			fmt.Fprintf(&b, "重复：%s\n", qqDraftRepeatLabel(draft))
		}
		b.WriteString("回复「确认」创建；回复「取消」放弃；也可以直接补充或修改时间。")
		return b.String()
	}
}

func qqClarifyQuestionBatch(items []QuickCaptureResult, missing []int, now time.Time) string {
	if len(items) == 1 && len(missing) == 1 {
		return qqClarifyQuestion(items[0], now)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "有 %d 条记录还缺时间，需要你补充一下：\n", len(missing))
	for _, idx := range missing {
		draft := items[idx]
		kind := "待办"
		if draft.Type == "plan" {
			kind = "计划"
		}
		fmt.Fprintf(&b, "%d. [%s] %s", idx+1, kind, draft.Title)
		if repeat := qqDraftRepeatLabel(draft); repeat != "" {
			fmt.Fprintf(&b, "（%s，还缺具体几点）", repeat)
		} else if draft.StartAt != nil && draft.StartAt.Before(now.Add(-time.Minute)) {
			fmt.Fprintf(&b, "（原来说的 %s 已经过了）", formatQQCaptureTime(*draft.StartAt))
		}
		b.WriteString("\n")
	}
	if len(items) > len(missing) {
		fmt.Fprintf(&b, "其余 %d 条已经整理好了，这几条补齐后会一起复述给你确认。\n", len(items)-len(missing))
	}
	b.WriteString("可以一条条说（如「第 1 条明天上午十点，第 2 条后天下午三点」），补齐后一起确认；回复「取消」放弃。")
	return b.String()
}

func qqConfirmSummaryBatch(batch QuickCaptureBatch) string {
	if len(batch.Items) == 1 {
		return qqConfirmSummary(batch.Items[0])
	}
	var b strings.Builder
	fmt.Fprintf(&b, "将创建以下 %d 条记录：\n", len(batch.Items))
	for i, item := range batch.Items {
		fmt.Fprintf(&b, "%d. %s\n", i+1, qqDraftSummaryLine(item))
	}
	b.WriteString("回复「确认」全部创建；回复「取消」放弃；也可以直接补充或修改。")
	return b.String()
}

func qqDraftSummaryLine(item QuickCaptureResult) string {
	repeat := qqDraftRepeatLabel(item)
	switch item.Type {
	case "note":
		notes := strings.Join(strings.Fields(item.Notes), " ")
		notes = clipRunes(notes, 90)
		if notes != "" {
			return fmt.Sprintf("[记事] %s — 内容：%s", item.Title, notes)
		}
		return fmt.Sprintf("[记事] %s", item.Title)
	case "plan":
		line := fmt.Sprintf("[计划] %s — 开始：%s", item.Title, formatQQCaptureTime(*item.StartAt))
		if item.EndAt != nil {
			line += " · 结束：" + formatQQCaptureTime(*item.EndAt)
		}
		if repeat != "" {
			line += " · 重复：" + repeat
		}
		return line
	default:
		line := fmt.Sprintf("[待办] %s — 提醒时间：%s", item.Title, formatQQCaptureTime(*item.StartAt))
		if repeat != "" {
			line += " · 重复：" + repeat
		}
		return line
	}
}

// executeQQCaptureBatch 批量落库：每条独立创建，一条失败不影响其它条；
// 只创建一条时保持原来的文案与错误口径。
func executeQQCaptureBatch(db *gorm.DB, userID uint, items []QuickCaptureResult) (string, error) {
	if len(items) == 0 {
		return "", errors.New("没有可创建的记录")
	}
	if len(items) == 1 {
		return executeQQCapture(db, userID, items[0])
	}
	var okLines, failLines []string
	for i, item := range items {
		reply, err := executeQQCapture(db, userID, item)
		if err != nil {
			logger.Warn("qq-capture: 批量创建第 %d 条失败（user=%d type=%s）：%v", i+1, userID, item.Type, err)
			failLines = append(failLines, fmt.Sprintf("%d. %s：%v", i+1, item.Title, err))
			continue
		}
		okLines = append(okLines, fmt.Sprintf("%d. %s", i+1, reply))
	}
	if len(okLines) == 0 {
		return "", fmt.Errorf("全部创建失败：%s", strings.Join(failLines, "；"))
	}
	if len(failLines) == 0 {
		return fmt.Sprintf("已全部创建 %d 条：\n%s", len(okLines), strings.Join(okLines, "\n")), nil
	}
	return fmt.Sprintf("已创建 %d 条：\n%s\n有 %d 条没创建成功：\n%s", len(okLines), strings.Join(okLines, "\n"), len(failLines), strings.Join(failLines, "\n")), nil
}

func executeQQCapture(db *gorm.DB, userID uint, draft QuickCaptureResult) (string, error) {
	switch draft.Type {
	case "note":
		if _, err := CreateNote(db, userID, draft.Title, draft.Notes, qqCaptureOriginClientID); err != nil {
			return "", err
		}
		return fmt.Sprintf("已保存到记事本：%s", draft.Title), nil
	case "todo":
		if draft.StartAt == nil {
			return "", errors.New("待办缺少提醒时间")
		}
		due := *draft.StartAt
		item, err := createReminder(db, userID, SaveReminderInput{
			Title:      draft.Title,
			Notes:      draft.Notes,
			Kind:       KindTask,
			DueAt:      &due,
			RepeatRule: draft.RepeatRule,
			Channels:   defaultAssistantChannels(db, userID),
		})
		if err != nil {
			return "", err
		}
		publishDataChanged(userID, "reminder", "created", item.ID, qqCaptureOriginClientID)
		reply := fmt.Sprintf("已创建待办：%s · %s", draft.Title, formatQQCaptureTime(due))
		if draft.RepeatRule != "none" {
			reply += " · " + qqRepeatLabel(draft.RepeatRule)
		}
		return reply, nil
	case "plan":
		if draft.StartAt == nil {
			return "", errors.New("计划缺少开始时间")
		}
		start := *draft.StartAt
		input := SaveReminderInput{
			Title:      draft.Title,
			Notes:      draft.Notes,
			Kind:       KindTask,
			StartAt:    &start,
			RepeatRule: draft.RepeatRule,
			Channels:   defaultAssistantChannels(db, userID),
		}
		if draft.EndAt != nil {
			end := *draft.EndAt
			input.EndAt = &end
		}
		item, err := createReminder(db, userID, input)
		if err != nil {
			return "", err
		}
		publishDataChanged(userID, "reminder", "created", item.ID, qqCaptureOriginClientID)
		reply := fmt.Sprintf("已创建计划：%s · 开始 %s", draft.Title, formatQQCaptureTime(start))
		if draft.RepeatRule != "none" {
			reply += " · " + qqRepeatLabel(draft.RepeatRule)
		}
		return reply, nil
	}
	return "", fmt.Errorf("不支持的记录类型：%s", draft.Type)
}

func formatQQCaptureTime(t time.Time) string {
	return t.In(shanghai()).Format("2006-01-02 15:04")
}

func qqRepeatLabel(rule string) string {
	switch rule {
	case "daily":
		return "每天"
	case "weekly":
		return "每周"
	case "monthly":
		return "每月"
	case "yearly":
		return "每年"
	}
	return ""
}

// qqDraftRepeatLabel 在确认页把重复规则写具体：每周一 / 每月 15 号。
func qqDraftRepeatLabel(item QuickCaptureResult) string {
	if item.RepeatRule == "" || item.RepeatRule == "none" {
		return ""
	}
	if item.StartAt != nil {
		t := item.StartAt.In(shanghai())
		switch item.RepeatRule {
		case "weekly":
			names := [...]string{"日", "一", "二", "三", "四", "五", "六"}
			return "每周" + names[int(t.Weekday())%7]
		case "monthly":
			return fmt.Sprintf("每月 %d 号", t.Day())
		}
	}
	return qqRepeatLabel(item.RepeatRule)
}

func normalizeQQReply(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.Trim(s, " \t\r\n，。！？、,.!?~～…:：;；\"'“”")
	return strings.ReplaceAll(s, " ", "")
}

var qqConfirmWords = map[string]bool{
	"确认": true, "确定": true, "是": true, "对": true, "好": true, "好的": true,
	"可以": true, "没问题": true, "没错": true, "建吧": true, "执行": true,
	"保存": true, "创建": true, "行": true, "嗯": true, "ok": true, "okay": true,
	"yes": true, "y": true, "没有问题": true, "确认创建": true, "确认保存": true,
}

func qqIsConfirmText(s string) bool {
	n := normalizeQQReply(s)
	if qqConfirmWords[n] {
		return true
	}
	// 「确认」「确定」开头、很短、且不含否定/修改字眼，才算确认；例如
	// 「好的，不过改成明天」不含关键字也不会命中，按修改处理。
	if strings.HasPrefix(n, "确认") || strings.HasPrefix(n, "确定") {
		if utf8.RuneCountInString(n) <= 8 && !strings.ContainsAny(n, "不别改换取消否错") {
			return true
		}
	}
	return false
}

var qqCancelWords = map[string]bool{
	"取消": true, "算了": true, "不要": true, "不用": true, "不建": true,
	"不保存": true, "别建": true, "放弃": true, "不": true, "no": true, "n": true,
	"取消吧": true, "不用了": true, "不要了": true, "不创建": true, "取消创建": true,
}

func qqIsCancelText(s string) bool {
	n := normalizeQQReply(s)
	if qqCancelWords[n] {
		return true
	}
	if strings.HasPrefix(n, "取消") && utf8.RuneCountInString(n) <= 6 && !strings.ContainsAny(n, "不") {
		return true
	}
	return false
}

// ---- 会话存储（内存态，按 userID 一份，TTL 15 分钟） ----

func qqTakeSession(userID uint, now time.Time) *qqCaptureSession {
	qqCaptureState.Lock()
	defer qqCaptureState.Unlock()
	if qqCaptureState.sessions == nil {
		return nil
	}
	sess := qqCaptureState.sessions[userID]
	if sess == nil {
		return nil
	}
	if now.Sub(sess.UpdatedAt) > qqCaptureSessionTTL {
		delete(qqCaptureState.sessions, userID)
		return nil
	}
	// 返回副本：后续处理期间不持锁，避免阻塞其他用户。
	copySess := *sess
	return &copySess
}

func qqSaveSession(userID uint, sess *qqCaptureSession) {
	qqCaptureState.Lock()
	defer qqCaptureState.Unlock()
	if qqCaptureState.sessions == nil {
		qqCaptureState.sessions = map[uint]*qqCaptureSession{}
	}
	if len(qqCaptureState.sessions) >= qqCaptureMaxSessions {
		// 淘汰最旧的一条，防止长期运行内存涨不停。
		var oldestID uint
		var oldestAt time.Time
		first := true
		for id, s := range qqCaptureState.sessions {
			if first || s.UpdatedAt.Before(oldestAt) {
				oldestID, oldestAt, first = id, s.UpdatedAt, false
			}
		}
		if !first {
			delete(qqCaptureState.sessions, oldestID)
		}
	}
	qqCaptureState.sessions[userID] = sess
}

func qqClearSession(userID uint) {
	qqCaptureState.Lock()
	if qqCaptureState.sessions != nil {
		delete(qqCaptureState.sessions, userID)
	}
	qqCaptureState.Unlock()
}

// qqAllowCapture 每用户限流：10 秒内最多 3 条、每分钟最多 15 条。
func qqAllowCapture(userID uint, now time.Time) bool {
	qqCaptureLimiter.Lock()
	defer qqCaptureLimiter.Unlock()
	if qqCaptureLimiter.hits == nil {
		qqCaptureLimiter.hits = map[uint][]time.Time{}
	}
	list := qqCaptureLimiter.hits[userID]
	cutoff := now.Add(-time.Minute)
	kept := list[:0]
	for _, t := range list {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= qqCaptureRateMinuteLimit {
		qqCaptureLimiter.hits[userID] = kept
		return false
	}
	burst := 0
	burstCutoff := now.Add(-qqCaptureRateWindow)
	for _, t := range kept {
		if t.After(burstCutoff) {
			burst++
		}
	}
	if burst >= qqCaptureRateBurstLimit {
		qqCaptureLimiter.hits[userID] = kept
		return false
	}
	qqCaptureLimiter.hits[userID] = append(kept, now)
	return true
}

// qqCaptureDedupeSeen 记录 QQ 消息 id，返回 true 表示这条已经处理过（重放）。
func qqCaptureDedupeSeen(msgID string) bool {
	msgID = strings.TrimSpace(msgID)
	if msgID == "" {
		return false
	}
	qqCaptureDedupe.Lock()
	defer qqCaptureDedupe.Unlock()
	if qqCaptureDedupe.seen == nil {
		qqCaptureDedupe.seen = map[string]bool{}
	}
	if qqCaptureDedupe.seen[msgID] {
		return true
	}
	qqCaptureDedupe.seen[msgID] = true
	qqCaptureDedupe.order = append(qqCaptureDedupe.order, msgID)
	if len(qqCaptureDedupe.order) > qqCaptureDedupeSize {
		oldest := qqCaptureDedupe.order[0]
		qqCaptureDedupe.order = qqCaptureDedupe.order[1:]
		delete(qqCaptureDedupe.seen, oldest)
	}
	return false
}

// resetQQCaptureStateForTest 只给单测清理全局状态用。
func resetQQCaptureStateForTest() {
	qqCaptureState.Lock()
	qqCaptureState.sessions = nil
	qqCaptureState.Unlock()
	qqCaptureLimiter.Lock()
	qqCaptureLimiter.hits = nil
	qqCaptureLimiter.Unlock()
	qqCaptureDedupe.Lock()
	qqCaptureDedupe.order = nil
	qqCaptureDedupe.seen = nil
	qqCaptureDedupe.Unlock()
	SetQuickCaptureHandler(nil)
	SetQuickCaptureBatchHandler(nil)
}
