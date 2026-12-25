package assistant

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
)

// 本文件补齐网页小秘的「查询之后接着操作」与日常维护能力：
//   - 保存最近一次查询结果，支持「把第 2 条完成 / 改到明天 / 删掉第 3 条」；
//   - 改期 / 推迟 / 跳过重复任务本次 / 删除记录（全部先复述，确认后才执行）；
//   - 从口语里提取记事关键词，配合记事查询使用。

const webQueryContextTTL = 10 * time.Minute

type assistantQueryContext struct {
	QueryKind string
	Items     []ActionQueryItem
	ExpiresAt time.Time
}

var queryContextState = struct {
	sync.Mutex
	byUser map[uint]*assistantQueryContext
}{byUser: map[uint]*assistantQueryContext{}}

func saveQueryContext(userID uint, queryKind string, items []ActionQueryItem, now time.Time) {
	if len(items) == 0 {
		return
	}
	copied := append([]ActionQueryItem(nil), items...)
	queryContextState.Lock()
	defer queryContextState.Unlock()
	if queryContextState.byUser == nil {
		queryContextState.byUser = map[uint]*assistantQueryContext{}
	}
	if len(queryContextState.byUser) >= 256 {
		for id, item := range queryContextState.byUser {
			if now.After(item.ExpiresAt) {
				delete(queryContextState.byUser, id)
			}
		}
	}
	queryContextState.byUser[userID] = &assistantQueryContext{
		QueryKind: queryKind, Items: copied, ExpiresAt: now.Add(webQueryContextTTL),
	}
}

func loadQueryContext(userID uint, now time.Time) *assistantQueryContext {
	queryContextState.Lock()
	defer queryContextState.Unlock()
	ctx := queryContextState.byUser[userID]
	if ctx == nil {
		return nil
	}
	if now.After(ctx.ExpiresAt) {
		delete(queryContextState.byUser, userID)
		return nil
	}
	copied := *ctx
	copied.Items = append([]ActionQueryItem(nil), ctx.Items...)
	return &copied
}

func resetQueryContextsForTest() {
	queryContextState.Lock()
	queryContextState.byUser = map[uint]*assistantQueryContext{}
	queryContextState.Unlock()
}

var (
	actionDeleteAfterRe  = regexp.MustCompile(`(?:把|将)\s*(.+?)\s*(?:删掉|删除|移除|去掉)`)
	actionDeletePrefixRe = regexp.MustCompile(`(?:删掉|删除|移除|去掉)\s*[:：]?\s*(.+)$`)
	actionSkipAfterRe    = regexp.MustCompile(`(?:把|将)\s*(.+?)\s*(?:跳过本次|跳过这次|跳过)`)
	actionSkipPrefixRe   = regexp.MustCompile(`(?:跳过本次|跳过这次|跳过)\s*[:：]?\s*(.+)$`)
	actionUpdateBaRe     = regexp.MustCompile(`(?:把|将)\s*(.+?)\s*(?:改到|改成|改为|改至|推迟到|推迟至|推迟|延后到|延后|调整到|调整成|挪到|移到|提前到|提前)\s*(.+)$`)
	actionUpdateModRe    = regexp.MustCompile(`(?:修改|更改|更新)\s*(.+?)\s*(?:的时间|时间)?\s*(?:到|为|成)\s*(.+)$`)
	actionUpdateNoBaRe   = regexp.MustCompile(`^(.+?)\s*(?:改到|改成|改为|改至|推迟到|推迟至|推迟|延后到|延后|调整到|调整成|挪到|移到|提前到|提前)\s*(.+)$`)
	actionWeekdayRe      = regexp.MustCompile(`(下周|本周|这周|下星期|本星期|这星期|下礼拜|本礼拜|这礼拜)?\s*(?:周|星期|礼拜)\s*([一二三四五六日天])`)
	actionDurationRe     = regexp.MustCompile(`(推迟|延后|顺延|提前)\s*([0-9]+|[一二两三四五六七八九十半]+)\s*(分钟|小时|个小时|天|周|星期)`)
	actionNoteAboutRe    = regexp.MustCompile(`(?:关于|有关|包含|提到|搜索|查找|找一下|查一下)\s*([^，。！？?\s]{1,30}?)(?:的)?(?:记事|记录|内容)?$`)
	actionNoteInRe       = regexp.MustCompile(`记事(?:本)?(?:里|中)(?:的)?(.+)$`)
	assistantFullDateRe  = regexp.MustCompile(`(\d{4})\s*[-/.年]\s*(\d{1,2})\s*[-/.月]\s*(\d{1,2})\s*[日号]?`)
	assistantMonthDayRe  = regexp.MustCompile(`(\d{1,2})\s*月\s*(\d{1,2})\s*[日号]`)
)

func parseAssistantDate(yearRaw, monthRaw, dayRaw string, loc *time.Location) (time.Time, bool) {
	y, errY := strconv.Atoi(strings.TrimSpace(yearRaw))
	mo, errM := strconv.Atoi(strings.TrimSpace(monthRaw))
	d, errD := strconv.Atoi(strings.TrimSpace(dayRaw))
	if errY != nil || errM != nil || errD != nil || y < 2000 || y > 2100 || mo < 1 || mo > 12 || d < 1 || d > 31 {
		return time.Time{}, false
	}
	t := time.Date(y, time.Month(mo), d, 0, 0, 0, 0, loc)
	if t.Year() != y || int(t.Month()) != mo || t.Day() != d {
		return time.Time{}, false
	}
	return t, true
}

func cleanMaintenanceTarget(raw string) string {
	target := cleanCompleteTarget(raw)
	target = strings.TrimSpace(target)
	for _, suf := range []string{"本次", "这次", "这一回", "吧"} {
		if strings.HasSuffix(target, suf) && len([]rune(target)) > len([]rune(suf)) {
			target = strings.TrimSpace(strings.TrimSuffix(target, suf))
		}
	}
	return target
}

func detectDeleteIntent(text string) (actionIntent, bool) {
	if !containsAny(text, []string{"删掉", "删除", "移除", "去掉"}) {
		return actionIntent{}, false
	}
	var target string
	if m := actionDeleteAfterRe.FindStringSubmatch(text); len(m) >= 2 {
		target = cleanMaintenanceTarget(m[1])
	} else if m := actionDeletePrefixRe.FindStringSubmatch(text); len(m) >= 2 {
		target = cleanMaintenanceTarget(m[1])
	}
	return actionIntent{Kind: "delete", Target: target}, true
}

func detectSkipIntent(text string) (actionIntent, bool) {
	if !strings.Contains(text, "跳过") {
		return actionIntent{}, false
	}
	var target string
	if m := actionSkipAfterRe.FindStringSubmatch(text); len(m) >= 2 {
		target = cleanMaintenanceTarget(m[1])
	} else if m := actionSkipPrefixRe.FindStringSubmatch(text); len(m) >= 2 {
		target = cleanMaintenanceTarget(m[1])
	}
	return actionIntent{Kind: "skip", Target: target}, true
}

func detectUpdateIntent(text string) (actionIntent, bool) {
	for _, re := range []*regexp.Regexp{actionUpdateBaRe, actionUpdateModRe, actionUpdateNoBaRe} {
		if m := re.FindStringSubmatch(text); len(m) >= 3 {
			target := cleanMaintenanceTarget(m[1])
			if target != "" {
				return actionIntent{Kind: "update", Target: target, TimeExpr: strings.TrimSpace(m[2])}, true
			}
		}
	}
	return actionIntent{}, false
}

// detectMaintenanceIntent 识别改期/跳过/删除命令；在创建、完成识别之后调用，
// 避免把「把 X 改成已完成」误当成改期。
func detectMaintenanceIntent(text string) (actionIntent, bool) {
	if intent, ok := detectDeleteIntent(text); ok {
		return intent, true
	}
	if intent, ok := detectSkipIntent(text); ok {
		return intent, true
	}
	if intent, ok := detectUpdateIntent(text); ok {
		return intent, true
	}
	return actionIntent{}, false
}

func actionOrdinalFromText(text string) (int, bool) {
	m := actionOrdinalRe.FindStringSubmatch(text)
	if len(m) < 2 {
		return 0, false
	}
	n := parseActionOrdinal(m[1])
	if n <= 0 {
		return 0, false
	}
	return n, true
}

// resolveActionCandidates 按「最近查询结果」优先、实时未完成列表兜底，解析用户指的是哪一条。
// 这样查询列表展示的第 N 条和随后「把第 N 条完成/删除/改期」严格对应。
func resolveActionCandidates(db *gorm.DB, userID uint, target, text string, now time.Time, allowNotes bool) ([]ActionQueryItem, bool, error) {
	ordinal, hasOrdinal := actionOrdinalFromText(text)
	ctx := loadQueryContext(userID, now)
	if ctx != nil && len(ctx.Items) > 0 {
		pool := make([]ActionQueryItem, 0, len(ctx.Items))
		for _, item := range ctx.Items {
			if !allowNotes && item.Kind == KindNoteQueryItem {
				continue
			}
			pool = append(pool, item)
		}
		if hasOrdinal {
			idx := ordinal - 1
			if idx >= 0 && idx < len(ctx.Items) {
				item := ctx.Items[idx]
				if !allowNotes && item.Kind == KindNoteQueryItem {
					return nil, true, nil
				}
				return []ActionQueryItem{item}, true, nil
			}
			return nil, true, nil
		}
		if target != "" {
			if matches := matchActionTasks(pool, target, ""); len(matches) > 0 {
				return matches, true, nil
			}
		}
	}
	if actionProvider == nil || actionProvider.Query == nil {
		return nil, false, nil
	}
	taskRes, err := actionProvider.Query(db, userID, ActionQueryRequest{Kind: ActionQueryReminders, Limit: webCompleteMaxLookup})
	if err != nil {
		return nil, false, err
	}
	if hasOrdinal {
		if matches := matchActionTasks(taskRes.Items, target, text); len(matches) > 0 {
			return matches, false, nil
		}
		return nil, false, nil
	}
	if target != "" {
		if matches := matchActionTasks(taskRes.Items, target, ""); len(matches) > 0 {
			return matches, false, nil
		}
	}
	if allowNotes && (strings.Contains(text, "记事") || (ctx != nil && ctx.QueryKind == ActionQueryNotes)) {
		noteRes, err := actionProvider.Query(db, userID, ActionQueryRequest{Kind: ActionQueryNotes, Limit: 100})
		if err != nil {
			return nil, false, err
		}
		if target != "" {
			if matches := matchActionTasks(noteRes.Items, target, ""); len(matches) > 0 {
				return matches, false, nil
			}
		}
	}
	return nil, false, nil
}

const KindNoteQueryItem = "note"

func actionItemOldTime(item ActionQueryItem) *time.Time {
	if item.Day == "" || item.Clock == "" {
		return nil
	}
	t, err := time.ParseInLocation("2006-01-02 15:04", item.Day+" "+item.Clock, noteLocation())
	if err != nil {
		return nil
	}
	return &t
}

func formatActionCandidates(items []ActionQueryItem, limit int) string {
	var b strings.Builder
	for i, item := range items {
		if limit > 0 && i >= limit {
			fmt.Fprintf(&b, "…其余 %d 条未列出\n", len(items)-limit)
			break
		}
		fmt.Fprintf(&b, "%d. %s\n", i+1, formatActionTaskLine(item))
	}
	return strings.TrimRight(b.String(), "\n")
}

func handleUpdateRequest(db *gorm.DB, userID uint, intent actionIntent, text string, now time.Time) string {
	if actionProvider == nil || actionProvider.Update == nil {
		return "修改功能还没准备好，请稍后再试或到对应页面修改。"
	}
	target := cleanMaintenanceTarget(intent.Target)
	if target == "" && !hasOrdinalText(text) {
		return "你想把哪一条改到什么时候？可以说「把 <标题> 改到明天下午三点」，或先问「还有哪些待办」再按序号操作。"
	}
	cands, _, err := resolveActionCandidates(db, userID, target, text, now, false)
	if err != nil {
		return fmt.Sprintf("查询时出了点问题：%v", err)
	}
	if len(cands) == 0 {
		return fmt.Sprintf("没找到和「%s」匹配的未完成待办/计划。可以先问「还有哪些待办」确认标题。", target)
	}
	if len(cands) > 1 {
		var b strings.Builder
		fmt.Fprintf(&b, "找到多条和「%s」有关的记录，你是指哪一条？\n\n", target)
		b.WriteString(formatActionCandidates(cands, webBriefListLimit))
		b.WriteString("\n请回复「把 <完整标题> 改到 <时间>」。")
		return b.String()
	}
	chosen := cands[0]
	if chosen.Kind == KindNoteQueryItem {
		return "记事不支持改提醒时间。"
	}
	old := actionItemOldTime(chosen)
	at, ok := parseAssistantTargetTime(intent.TimeExpr, old, now, noteLocation())
	if !ok {
		at, ok = parseAssistantTargetTime(text, old, now, noteLocation())
	}
	if !ok {
		return fmt.Sprintf("没听出要把「%s」改到什么时候。可以这样说：「把%s改到明天下午三点」或「把%s推迟一小时」。", chosen.Title, chosen.Title, chosen.Title)
	}
	savePendingAction(userID, &pendingAction{
		Kind: "update", ReminderID: chosen.ID, Title: chosen.Title, TargetAt: &at,
		ExpiresAt: now.Add(webPendingTTL),
	})
	return fmt.Sprintf("找到未完成的提醒：%s\n\n将把它的时间改为 %s，确认吗？回复「确认」执行，回复「取消」放弃（10 分钟内有效）。",
		formatActionTaskLine(chosen), formatActionTime(at))
}

func hasOrdinalText(text string) bool {
	_, ok := actionOrdinalFromText(text)
	return ok
}

func handleDeleteRequest(db *gorm.DB, userID uint, intent actionIntent, text string, now time.Time) string {
	if actionProvider == nil || actionProvider.Delete == nil {
		return "删除功能还没准备好，请稍后再试或到对应页面删除。"
	}
	allowNotes := strings.Contains(text, "记事")
	if ctx := loadQueryContext(userID, now); ctx != nil && ctx.QueryKind == ActionQueryNotes {
		allowNotes = true
	}
	target := cleanMaintenanceTarget(intent.Target)
	if target == "" && !hasOrdinalText(text) {
		ctx := loadQueryContext(userID, now)
		if ctx != nil && len(ctx.Items) > 0 {
			return "你想删除哪一条？最近查到的是：\n\n" + formatActionCandidates(ctx.Items, webBriefListLimit) + "\n回复「删掉第 N 条」或「删掉 <标题>」。"
		}
		return "你想删除哪一条？可以先问「还有哪些待办」列出清单，再说「删掉第 N 条」或「删掉 <标题>」。"
	}
	cands, _, err := resolveActionCandidates(db, userID, target, text, now, allowNotes)
	if err != nil {
		return fmt.Sprintf("查询时出了点问题：%v", err)
	}
	if len(cands) == 0 {
		return fmt.Sprintf("没找到和「%s」匹配的记录。可以先问「还有哪些待办」确认标题。", target)
	}
	if len(cands) > 1 {
		var b strings.Builder
		fmt.Fprintf(&b, "找到多条和「%s」有关的记录，你是指哪一条？\n\n", target)
		b.WriteString(formatActionCandidates(cands, webBriefListLimit))
		b.WriteString("\n请回复「删掉 <完整标题>」或「删掉第 N 条」。")
		return b.String()
	}
	chosen := cands[0]
	savePendingAction(userID, &pendingAction{
		Kind: "delete", ReminderID: chosen.ID, Title: chosen.Title,
		ExpiresAt: now.Add(webPendingTTL),
	})
	return fmt.Sprintf("找到记录：%s\n\n确认删除吗？回复「确认」执行，回复「取消」放弃（10 分钟内有效）。", formatActionTaskLine(chosen))
}

func handleSkipRequest(db *gorm.DB, userID uint, intent actionIntent, text string, now time.Time) string {
	if actionProvider == nil || actionProvider.Update == nil {
		return "跳过功能还没准备好，请稍后再试。"
	}
	target := cleanMaintenanceTarget(intent.Target)
	if target == "" && !hasOrdinalText(text) {
		return "你想跳过哪一条重复任务？可以说「跳过吃药这次」或先问「还有哪些待办」再按序号操作。"
	}
	cands, _, err := resolveActionCandidates(db, userID, target, text, now, false)
	if err != nil {
		return fmt.Sprintf("查询时出了点问题：%v", err)
	}
	if len(cands) == 0 {
		return fmt.Sprintf("没找到和「%s」匹配的未完成待办/计划。", target)
	}
	if len(cands) > 1 {
		var b strings.Builder
		fmt.Fprintf(&b, "找到多条和「%s」有关的记录，你是指哪一条？\n\n", target)
		b.WriteString(formatActionCandidates(cands, webBriefListLimit))
		b.WriteString("\n请回复「跳过 <完整标题> 本次」。")
		return b.String()
	}
	chosen := cands[0]
	if chosen.Kind == KindNoteQueryItem || chosen.RepeatRule == "" || chosen.RepeatRule == "none" {
		return fmt.Sprintf("「%s」不是重复任务，不能跳过本次；可以把它改到其他时间。", chosen.Title)
	}
	savePendingAction(userID, &pendingAction{
		Kind: "skip", ReminderID: chosen.ID, Title: chosen.Title,
		ExpiresAt: now.Add(webPendingTTL),
	})
	return fmt.Sprintf("找到重复任务：%s\n\n将跳过它的本次提醒，直接排到下一次，确认吗？回复「确认」执行，回复「取消」放弃（10 分钟内有效）。", formatActionTaskLine(chosen))
}

// extractAssistantNoteKeyword 从「查一下记事里关于预算的」这类句子里提取记事关键词。
func extractAssistantNoteKeyword(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	candidates := []string{}
	if m := actionNoteAboutRe.FindStringSubmatch(text); len(m) >= 2 {
		candidates = append(candidates, m[1])
	}
	if m := actionNoteInRe.FindStringSubmatch(text); len(m) >= 2 {
		candidates = append(candidates, m[1])
	}
	for _, raw := range candidates {
		kw := strings.TrimSpace(raw)
		kw = strings.Trim(kw, " \"'“”‘’「」『』：:，,。.！!？?")
		for _, p := range []string{"记事本里", "记事本中", "记事里", "记事中", "记事本", "记事", "关于", "有关", "包含", "提到", "搜索", "查找", "找一下", "查一下", "查查", "找找", "的"} {
			kw = strings.TrimPrefix(kw, p)
		}
		kw = strings.TrimSuffix(kw, "的")
		kw = strings.TrimSpace(kw)
		if kw != "" && kw != "记事" && kw != "记事本" && kw != "内容" && kw != "记录" {
			return clipRunesText(kw, 30)
		}
	}
	return ""
}

// parseAssistantTargetTime 解析改期/推迟命令里的目标时间：
//   - 相对时长：「推迟一小时」「延后半小时」「提前10分钟」；
//   - 日期 + 时刻：「明天下午三点」「周五上午九点」「2026-12-28 08:00」；
//   - 只给日期时保留原来的时刻，只给时刻时保留原日期（已过且原时间也过则顺延一天）。
func parseAssistantTargetTime(expr string, old *time.Time, now time.Time, loc *time.Location) (time.Time, bool) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return time.Time{}, false
	}
	now = now.In(loc)
	if old != nil {
		v := old.In(loc)
		old = &v
	}
	if m := actionDurationRe.FindStringSubmatch(expr); len(m) >= 4 {
		amount, ok := parseAssistantDurationAmount(m[2])
		if !ok {
			return time.Time{}, false
		}
		var dur time.Duration
		switch m[3] {
		case "分钟":
			dur = time.Duration(amount * float64(time.Minute))
		case "小时", "个小时":
			dur = time.Duration(amount * float64(time.Hour))
		case "天":
			dur = time.Duration(amount * 24 * float64(time.Hour))
		case "周", "星期":
			dur = time.Duration(amount * 7 * 24 * float64(time.Hour))
		default:
			return time.Time{}, false
		}
		if strings.Count(m[1], "提前") > 0 {
			dur = -dur
		}
		base := now
		if old != nil {
			base = *old
		}
		return base.Add(dur).Truncate(time.Minute), true
	}

	var date time.Time
	hasDate := false
	if m := assistantFullDateRe.FindStringSubmatch(expr); len(m) >= 4 {
		if t, ok := parseAssistantDate(m[1], m[2], m[3], loc); ok {
			date, hasDate = t, true
		}
	}
	if !hasDate {
		if m := assistantMonthDayRe.FindStringSubmatch(expr); len(m) >= 3 {
			if t, ok := parseAssistantDate(fmt.Sprint(now.Year()), m[1], m[2], loc); ok {
				date, hasDate = t, true
			}
		}
	}
	if !hasDate {
		switch {
		case strings.Contains(expr, "大后天"):
			date, hasDate = dayStart(now, 3), true
		case strings.Contains(expr, "后天"):
			date, hasDate = dayStart(now, 2), true
		case strings.Contains(expr, "明天"):
			date, hasDate = dayStart(now, 1), true
		case strings.Contains(expr, "今天"):
			date, hasDate = dayStart(now, 0), true
		}
	}
	if !hasDate {
		if m := actionWeekdayRe.FindStringSubmatch(expr); len(m) >= 3 {
			if wd, ok := parseActionWeekday(m[2]); ok {
				prefix := m[1]
				today := dayStart(now, 0)
				monday := today.AddDate(0, 0, -((int(now.Weekday()) + 6) % 7))
				delta := (int(wd) - int(time.Monday) + 7) % 7
				switch {
				case strings.HasPrefix(prefix, "下"):
					date = monday.AddDate(0, 0, 7+delta)
				case strings.HasPrefix(prefix, "本"), strings.HasPrefix(prefix, "这"):
					date = monday.AddDate(0, 0, delta)
				default:
					date = nextCaptureWeekday(now, wd)
				}
				hasDate = true
			}
		}
	}

	clockStr, hasClock := parseCaptureClockFromText(expr)
	if hasDate {
		hh, mm := 9, 0
		if hasClock && normalizeClock(clockStr) != "" {
			hh, mm = parseHHMM(normalizeClock(clockStr))
		} else if old != nil {
			hh, mm = old.Hour(), old.Minute()
		}
		return time.Date(date.Year(), date.Month(), date.Day(), hh, mm, 0, 0, loc), true
	}
	if hasClock && normalizeClock(clockStr) != "" {
		hh, mm := parseHHMM(normalizeClock(clockStr))
		baseDate := now
		if old != nil {
			baseDate = *old
		}
		t := time.Date(baseDate.Year(), baseDate.Month(), baseDate.Day(), hh, mm, 0, 0, loc)
		if !t.After(now) && (old == nil || !old.After(now)) {
			t = t.AddDate(0, 0, 1)
		}
		return t, true
	}
	return time.Time{}, false
}

func parseHHMM(clock string) (int, int) {
	parts := strings.Split(clock, ":")
	if len(parts) < 2 {
		return 0, 0
	}
	h, _ := strconv.Atoi(parts[0])
	m, _ := strconv.Atoi(parts[1])
	return h, m
}

func parseAssistantDurationAmount(raw string) (float64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "半" {
		return 0.5, true
	}
	n, ok := parseCaptureClockNumber(raw)
	if !ok || n <= 0 {
		return 0, false
	}
	return float64(n), true
}

func parseActionWeekday(raw string) (time.Weekday, bool) {
	switch strings.TrimSpace(raw) {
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

func dayStart(now time.Time, addDays int) time.Time {
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).AddDate(0, 0, addDays)
}
