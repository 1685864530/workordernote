package assistant

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"smallgo/server/logger"
	"smallgo/server/response"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// 网页版小秘的动作层：
//
//   - 查询类请求（未完成待办/计划/提醒、记事本、指定时间的记事）直接查真实数据，
//     由服务端按固定口径排版回答，不经过模型，速度快也不会编造；
//   - 写操作（标记完成、创建待办/计划/记事）绝不直接落库：先把要做什么复述给用户，
//     用户回复「确认」才执行，回复「取消」就放弃；草稿保存在内存里（按用户一份，TTL 10 分钟）；
//   - 识别普通闲聊/周报/月报后返回 handled=false，继续走原来的数据+模型对话链路。

const (
	webPendingTTL        = 10 * time.Minute
	webCreateMaxRounds   = 4   // 初始追问算第 1 轮，之后最多再追问 3 轮
	webCompleteMaxLookup = 500 // 匹配完成目标时最多看多少条未完成任务
	webNotePreviewRunes  = 90  // 记事回复里正文摘要的最大字数
	webBriefListLimit    = 10  // 让用户挑哪一条时最多列多少条
)

type pendingAction struct {
	Kind       string // complete / create / update / delete / skip
	ReminderID uint
	Title      string
	TargetAt   *time.Time // update 专用：改到的新时间
	// create 专用（一句话可整理出多条，Drafts 至少 1 条）
	Stage     string // confirming / need_time
	Drafts    []CaptureResult
	Text      string
	Rounds    int
	ExpiresAt time.Time
}

var pendingActionState = struct {
	sync.Mutex
	byUser map[uint]*pendingAction
}{byUser: map[uint]*pendingAction{}}

func takePendingAction(userID uint, now time.Time) *pendingAction {
	pendingActionState.Lock()
	defer pendingActionState.Unlock()
	p := pendingActionState.byUser[userID]
	if p == nil {
		return nil
	}
	delete(pendingActionState.byUser, userID)
	if now.Sub(p.ExpiresAt) > 0 {
		return nil
	}
	copyP := *p
	return &copyP
}

func peekPendingAction(userID uint, now time.Time) *pendingAction {
	pendingActionState.Lock()
	defer pendingActionState.Unlock()
	p := pendingActionState.byUser[userID]
	if p == nil {
		return nil
	}
	if now.Sub(p.ExpiresAt) > 0 {
		delete(pendingActionState.byUser, userID)
		return nil
	}
	copyP := *p
	return &copyP
}

func savePendingAction(userID uint, p *pendingAction) {
	pendingActionState.Lock()
	defer pendingActionState.Unlock()
	if pendingActionState.byUser == nil {
		pendingActionState.byUser = map[uint]*pendingAction{}
	}
	// 防止长期运行内存涨不停：超过 256 个用户时顺手清掉已过期的。
	if len(pendingActionState.byUser) >= 256 {
		now := time.Now()
		for id, item := range pendingActionState.byUser {
			if now.After(item.ExpiresAt) {
				delete(pendingActionState.byUser, id)
			}
		}
	}
	pendingActionState.byUser[userID] = p
}

func clearPendingAction(userID uint) {
	pendingActionState.Lock()
	if pendingActionState.byUser != nil {
		delete(pendingActionState.byUser, userID)
	}
	pendingActionState.Unlock()
}

// resetPendingActionsForTest 只给单测清理全局状态用。
func resetPendingActionsForTest() {
	pendingActionState.Lock()
	pendingActionState.byUser = map[uint]*pendingAction{}
	pendingActionState.Unlock()
	resetQueryContextsForTest()
}

type actionIntent struct {
	Kind      string // query / create / complete / update / delete / skip
	QueryKind string
	Target    string
	TimeExpr  string // update 专用：命令里「改到/推迟」之后的时间表达
}

var (
	actionQueryWords = []string{
		"哪些", "有没有", "查看", "看看", "看下", "看一下", "列出", "列一下", "列出来",
		"查询", "查一下", "查查", "有多少", "多少", "显示", "获取", "找一下", "找找",
		"还有什么", "有啥", "有几条", "几个", "吗", "？", "?",
	}
	actionCreateWords = []string{
		"创建", "新建", "建一个", "建个", "建一条", "添加一个", "添加一条",
		"加一个", "加一条", "记一下", "记一笔", "记录一下", "提醒我",
		"帮我记", "帮我建", "帮我加",
	}
	actionIncompleteWords = []string{"没做完", "未做完", "没完成", "未完成", "还没做", "没做", "没处理", "待处理", "没勾", "没点完成"}
	actionCompleteWords   = []string{
		"标记为已完成", "标记为完成", "标记已完成", "标记完成", "设置为已完成", "设置为完成",
		"设为已完成", "设为完成", "改为已完成", "改为完成", "改成已完成", "改成完成",
		"确认完成", "点完成", "点击完成", "勾选完成", "勾选", "勾掉", "划掉",
		"完成一下", "完成", "做完", "做完了", "已经做完", "已完成", "已经完成",
	}
	actionCompleteReBa    = regexp.MustCompile(`(?:把|将)\s*(.+?)\s*(?:标记为已完成|标记为完成|标记已完成|标记完成|设置为已完成|设置为完成|设为已完成|设为完成|改为已完成|改为完成|改成已完成|改成完成|确认完成|确认一下|点完成|点击完成|勾选完成|勾选|勾掉|划掉|完成)`)
	actionCompleteReAfter = regexp.MustCompile(`(?:确认完成|标记为完成|标记已完成|标记完成|设为已完成|设为完成|改为已完成|改成完成|点完成|完成一下)\s*[:：]?\s*(.+)$`)
	actionCompleteReDone  = regexp.MustCompile(`(?:做完了|完成了|已经做完|已做完|已经完成|已完成|做完)\s*[:：]?\s*(.+)$`)
	actionOrdinalRe       = regexp.MustCompile(`第\s*([一二两三四五六七八九十\d]+)\s*(?:个|条|项)`)
	actionSpacesRe        = regexp.MustCompile(`[\s，。！？、,.!?：:；;\"'“”‘’（）()《》【】\[\]·\-—_]+`)
)

func looksLikeQueryText(text string) bool {
	if containsAny(text, actionQueryWords) {
		return true
	}
	return strings.HasPrefix(text, "看") || strings.HasPrefix(text, "查")
}

// looksLikeOwnRecordsQuestion 识别「我还有那些待办」「我的提醒呢」这类口语问法。
// 这些句子不一定带「哪些/查看/吗」等标准问句词，但点名了数据栏目并带有
// 「还有/剩下/我的/那些」等归属或剩余含义，应走真实数据查询而不是交给模型猜。
// 明确的创建/完成命令优先：像「提醒我明天还有开会」仍创建待办，
// 「把那些待办标记完成」仍走完成流程。
func looksLikeOwnRecordsQuestion(text string) bool {
	if containsAny(text, actionCreateWords) {
		return false
	}
	if containsAny(text, actionCompleteWords) && hasCompleteImperative(text) {
		return false
	}
	return containsAny(text, []string{"还有", "还剩", "剩下", "剩余", "我的", "那些"})
}

// detectQueryKind 返回用户想查哪类数据；空串表示不像数据查询。
func detectQueryKind(text string) (kind string, explicit bool) {
	if strings.Contains(text, "记事本") ||
		(strings.Contains(text, "记事") && !containsAny(text, []string{"周报", "月报", "年报", "总结", "汇报"})) {
		return ActionQueryNotes, true
	}
	if strings.Contains(text, "计划") {
		return ActionQueryPlans, true
	}
	if strings.Contains(text, "待办") {
		return ActionQueryTodos, true
	}
	if containsAny(text, []string{"安排", "日程", "要做的事", "要做啥", "要做什么"}) {
		return ActionQueryReminders, true
	}
	if strings.Contains(text, "提醒") {
		return ActionQueryReminders, true
	}
	if containsAny(text, actionIncompleteWords) {
		return ActionQueryReminders, false
	}
	return "", false
}

func hasCompleteImperative(text string) bool {
	for _, p := range []string{"帮我", "帮忙", "请", "麻烦", "把", "将", "给我", "确认", "标记", "勾", "划掉", "我做", "我已经"} {
		if strings.HasPrefix(text, p) {
			return true
		}
	}
	return containsAny(text, []string{"标记为", "标记成", "设为", "改成", "勾掉", "划掉", "确认完成"})
}

// cleanCompleteTarget 去掉目标里的客套话和量词尾巴，方便与任务标题匹配。
func cleanCompleteTarget(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, " \"'“”‘’「」『』：:，,。.！!？?")
	for _, p := range []string{"帮我把", "帮我将", "帮忙把", "帮我把", "把我的", "我的", "帮我把", "请把", "把", "将", "帮我", "请", "给我", "这个", "那个", "这条", "那条"} {
		if strings.HasPrefix(s, p) {
			s = strings.TrimSpace(strings.TrimPrefix(s, p))
		}
	}
	for _, suf := range []string{"这个提醒", "那个提醒", "这个待办", "那个待办", "这个任务", "那个任务", "这条提醒", "这条待办", "这条任务", "的提醒", "的待办", "的任务", "提醒", "待办", "任务", "事项", "一下", "了", "吧", "的"} {
		if strings.HasSuffix(s, suf) && len([]rune(s)) > len([]rune(suf)) {
			s = strings.TrimSpace(strings.TrimSuffix(s, suf))
		}
	}
	s = strings.Trim(s, " \"'“”‘’「」『』：:，,。.！!？?")
	return s
}

func detectCompleteTarget(text string) (string, bool) {
	if !containsAny(text, actionCompleteWords) {
		return "", false
	}
	// 问句（「有哪些提醒我没点完成」）是查询，不是命令。
	if looksLikeQueryText(text) && !hasCompleteImperative(text) {
		return "", false
	}
	if !hasCompleteImperative(text) && !containsAny(text, []string{"标记为", "标记成", "设为", "改成", "勾掉", "划掉", "确认完成", "点完成"}) {
		return "", false
	}
	for _, re := range []*regexp.Regexp{actionCompleteReBa, actionCompleteReAfter, actionCompleteReDone} {
		if m := re.FindStringSubmatch(text); m != nil {
			target := cleanCompleteTarget(m[1])
			// 「完成」「确认完成」这类没有目标的命令留给调用方提示用户挑一条。
			if target == "" || target == "一下" || target == "了" || target == "吧" || target == "吗" {
				return "", true
			}
			return target, true
		}
	}
	return "", true
}

// detectActionIntent 是纯本地的意图识别：只认明确的动作/数据查询，其它一律交回普通对话。
func detectActionIntent(text string, digest *digestInput) actionIntent {
	text = strings.TrimSpace(text)
	if text == "" {
		return actionIntent{}
	}
	queryish := looksLikeQueryText(text)
	kind, explicit := detectQueryKind(text)
	maintenanceish := containsAny(text, []string{"删掉", "删除", "移除", "改到", "改成", "改为", "改至", "推迟", "延后", "提前", "跳过", "调整到", "挪到", "移到"})
	completeish := containsAny(text, actionCompleteWords) && hasCompleteImperative(text)
	timeQuery := containsAny(text, []string{"今天", "明天", "后天", "本周", "这周", "下周", "有什么", "有啥", "所有", "全部", "逾期", "过期"}) &&
		!containsAny(text, actionCreateWords) && !maintenanceish && !completeish
	if queryish || (kind != "" && (containsAny(text, actionIncompleteWords) || looksLikeOwnRecordsQuestion(text) || timeQuery)) {
		if kind == "" {
			return actionIntent{}
		}
		// 「手上还有哪些没做完」这类泛问法没点名栏目时，如果用户明确选了「当前未完成」口径，
		// 继续走原来的数据周报链路（保持旧行为）。
		if !explicit && digest != nil && strings.TrimSpace(digest.Option) != "" {
			return actionIntent{}
		}
		return actionIntent{Kind: "query", QueryKind: kind}
	}
	if containsAny(text, actionCreateWords) {
		return actionIntent{Kind: "create"}
	}
	if target, ok := detectCompleteTarget(text); ok {
		return actionIntent{Kind: "complete", Target: target}
	}
	if intent, ok := detectMaintenanceIntent(text); ok {
		return intent
	}
	// 没有问句词、也没说要创建/完成，但直接点名「记事本/未完成的待办」也别让模型硬猜。
	if kind != "" && (kind == ActionQueryNotes || containsAny(text, actionIncompleteWords)) {
		return actionIntent{Kind: "query", QueryKind: kind}
	}
	return actionIntent{}
}

func normalizeActionText(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if strings.ContainsRune(" \t\r\n，,。.!！?？~～…:：;；\"'“”‘’", r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

var actionConfirmWords = map[string]bool{
	"确认": true, "确定": true, "是": true, "对": true, "好": true, "好的": true,
	"可以": true, "没问题": true, "没错": true, "执行": true, "保存": true,
	"创建": true, "行": true, "嗯": true, "ok": true, "okay": true, "yes": true,
	"y": true, "没有问题": true, "确认创建": true, "确认保存": true, "确认完成": true,
	"是的": true, "对的": true, "好啊": true,
}

func isActionConfirm(text string) bool {
	n := normalizeActionText(text)
	if actionConfirmWords[n] {
		return true
	}
	if strings.Contains(n, "确认") || strings.Contains(n, "确定") {
		if utf8.RuneCountInString(n) <= 8 && !strings.ContainsAny(n, "不别改换取消否错") {
			return true
		}
	}
	return false
}

var actionCancelWords = map[string]bool{
	"取消": true, "算了": true, "不要": true, "不用": true, "不建": true,
	"不保存": true, "别建": true, "放弃": true, "不": true, "no": true, "n": true,
	"取消吧": true, "不用了": true, "不要了": true, "不创建": true, "取消创建": true,
	"不了": true, "先不": true,
}

func isActionCancel(text string) bool {
	n := normalizeActionText(text)
	if actionCancelWords[n] {
		return true
	}
	if strings.HasPrefix(n, "取消") && utf8.RuneCountInString(n) <= 6 && !strings.Contains(n, "不") {
		return true
	}
	if (strings.Contains(n, "取消") || strings.Contains(n, "放弃")) &&
		utf8.RuneCountInString(n) <= 8 && !strings.Contains(n, "不") {
		return true
	}
	if strings.HasPrefix(n, "算了") && utf8.RuneCountInString(n) <= 6 {
		return true
	}
	return false
}

func looksLikeCreateRevision(text string, now time.Time) bool {
	if containsAny(text, []string{"改", "换", "补充", "备注", "不对", "应该", "提前", "推迟", "延后"}) {
		return true
	}
	if containsAny(text, []string{"点", "今天", "明天", "后天", "大后天", "号", "日", "周", "星期", "上午", "下午", "晚上", "早上", "中午", "凌晨", "每天", "每周", "每月", "每年"}) {
		return true
	}
	if strings.ContainsAny(text, "0123456789０１２３４５６７８９") {
		return true
	}
	_ = now
	return false
}

// tryWebAction 是小秘对话前的动作总入口。handled=false 时调用方继续原来的链路。
func tryWebAction(db *gorm.DB, userID uint, text string, digest *digestInput, settings Settings, originClientID string, now time.Time) (reply string, handled bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", false
	}
	now = now.In(noteLocation())

	// 1) 先看有没有待确认/待补充的草稿。
	if p := takePendingAction(userID, now); p != nil {
		if isActionConfirm(text) {
			return executePendingAction(db, userID, p, originClientID, now), true
		}
		if isActionCancel(text) {
			switch p.Kind {
			case "complete":
				return "好的，已取消，不会把这条标记为完成。", true
			case "update", "skip":
				return "好的，已取消，不会修改这条记录。", true
			case "delete":
				return "好的，已取消，不会删除这条记录。", true
			default:
				return "好的，已取消，不会创建这条记录。", true
			}
		}
		if p.Kind == "create" && !looksLikeQueryText(text) &&
			(p.Stage == "need_time" || looksLikeCreateRevision(text, now)) {
			return continueCreateAction(db, userID, p, text, settings, now), true
		}
		// 其他话当作放弃旧草稿，继续按新消息处理（下面会重新识别）。
	}

	// 2) 没有待确认草稿时，识别这条新消息。
	intent := detectActionIntent(text, digest)
	if intent.Kind == "" {
		if isActionConfirm(text) {
			// 常见情况：草稿已过期或服务重启了。
			if actionProvider != nil {
				return "现在没有待确认的操作。如果要查待办或记事，直接说「还有哪些待办没完成」「查看记事本」；要标记完成，说「把 <标题> 标记为完成」。", true
			}
		}
		return "", false
	}

	switch intent.Kind {
	case "query":
		if actionProvider == nil || actionProvider.Query == nil {
			return "", false
		}
		return handleQueryAction(db, userID, intent, text, digest, now), true
	case "complete":
		if actionProvider == nil || actionProvider.Query == nil || actionProvider.Complete == nil {
			return "", false
		}
		return handleCompleteRequest(db, userID, intent.Target, text, now), true
	case "update":
		if actionProvider == nil || actionProvider.Update == nil {
			return "", false
		}
		return handleUpdateRequest(db, userID, intent, text, now), true
	case "delete":
		if actionProvider == nil || actionProvider.Delete == nil {
			return "", false
		}
		return handleDeleteRequest(db, userID, intent, text, now), true
	case "skip":
		if actionProvider == nil || actionProvider.Update == nil {
			return "", false
		}
		return handleSkipRequest(db, userID, intent, text, now), true
	case "create":
		if actionProvider == nil || actionProvider.Create == nil {
			return "", false
		}
		if !settings.active() {
			return "现在还没有接入模型，没法把这句话整理成待办/计划/记事。请先到「系统配置 → AI 助手」配置好模型，或在对应页面手动新建。", true
		}
		return startCreateAction(db, userID, text, nil, now), true
	}
	return "", false
}

func handleQueryAction(db *gorm.DB, userID uint, intent actionIntent, text string, digest *digestInput, now time.Time) string {
	req := ActionQueryRequest{Kind: intent.QueryKind, Text: text}
	if digest != nil {
		if opt := strings.TrimSpace(digest.Option); opt != "" && opt != "open" {
			req.Option, req.From, req.To = opt, digest.From, digest.To
		}
		req.Keyword = strings.TrimSpace(digest.Keyword)
	}
	if intent.QueryKind == ActionQueryNotes && req.Keyword == "" {
		req.Keyword = extractAssistantNoteKeyword(text)
	}
	if intent.QueryKind == ActionQueryTodos || intent.QueryKind == ActionQueryPlans || intent.QueryKind == ActionQueryReminders {
		req.Limit = 40
	} else {
		req.Limit = 20
	}
	res, err := actionProvider.Query(db, userID, req)
	if err != nil {
		logger.Warn("assistant-action: 查询失败（user=%d kind=%s）：%v", userID, intent.QueryKind, err)
		return fmt.Sprintf("查询时出了点问题：%v。可以稍后再试，或直接到对应页面查看。", err)
	}
	if res.NeedsRange {
		return "你想查看哪段时间的记事？可以告诉我具体日期（例如「2026-12-20」或「12月20日」），也可以说「今天 / 昨天 / 上周 / 本月 / 近 7 天」。"
	}
	// 记住这次给用户看到的顺序，后续「把第 2 条完成/改到明天/删掉第 2 条」按同一份列表解析。
	saveQueryContext(userID, intent.QueryKind, res.Items, now)
	return formatQueryReply(res, now)
}

func formatQueryReply(res ActionQueryResult, now time.Time) string {
	loc := noteLocation()
	now = now.In(loc)
	if res.Kind == ActionQueryNotes {
		if res.Total == 0 {
			if res.Label == "最近" {
				return "记事本里还没有记事记录。"
			}
			return fmt.Sprintf("「%s」没有记事记录。", res.Label)
		}
		var b strings.Builder
		if res.Label == "最近" {
			fmt.Fprintf(&b, "记事本里最近的记事有 %d 条（最新的在前）：\n\n", res.Total)
		} else {
			fmt.Fprintf(&b, "%s 的记事有 %d 条：\n\n", res.Label, res.Total)
		}
		for i, item := range res.Items {
			fmt.Fprintf(&b, "%d. **%s** — %s %s", i+1, item.Title, item.Day, item.Clock)
			if item.ListName != "" {
				fmt.Fprintf(&b, " · %s", item.ListName)
			}
			b.WriteString("\n")
			if preview := notePreview(item.Notes); preview != "" {
				fmt.Fprintf(&b, "   %s\n", preview)
			}
		}
		if res.Truncated {
			fmt.Fprintf(&b, "\n（共 %d 条，只列出前 %d 条；可以说「今天/昨天/某天/上周的记事」缩小范围。）", res.Total, len(res.Items))
		}
		return strings.TrimSpace(b.String())
	}

	noun := "未完成的提醒"
	switch res.Kind {
	case ActionQueryTodos:
		noun = "没完成的待办"
	case ActionQueryPlans:
		noun = "没完成的计划"
	}
	if res.Total == 0 {
		switch res.Kind {
		case ActionQueryTodos:
			return "目前没有没完成的待办。（待办页只列今天起近 7 天和已逾期的任务；想看全部未完成，可以问「有哪些提醒我还没点完成」。）"
		case ActionQueryPlans:
			return "目前没有没完成的计划。"
		default:
			return "目前没有未完成的提醒，全都处理完了。"
		}
	}
	overdue := 0
	for _, item := range res.Items {
		if item.Overdue {
			overdue++
		}
	}
	var b strings.Builder
	if res.Kind == ActionQueryReminders && overdue > 0 {
		fmt.Fprintf(&b, "你还有 %d 条未完成的提醒，其中 %d 条已逾期：\n\n", res.Total, overdue)
	} else if overdue > 0 {
		fmt.Fprintf(&b, "你还有 %d 条%s，其中 %d 条已逾期：\n\n", res.Total, noun, overdue)
	} else {
		fmt.Fprintf(&b, "你还有 %d 条%s：\n\n", res.Total, noun)
	}
	for i, item := range res.Items {
		fmt.Fprintf(&b, "%d. %s\n", i+1, formatActionTaskLine(item))
	}
	if res.Truncated {
		fmt.Fprintf(&b, "\n（共 %d 条，只列出前 %d 条。）", res.Total, len(res.Items))
	}
	b.WriteString("\n想操作其中一条，可以直接说：「把第 2 条完成」或「把 <标题> 标记为完成」；也可以「把第 2 条改到明天下午三点」「删掉第 2 条」「跳过第 2 条本次」。")
	return strings.TrimSpace(b.String())
}

func notePreview(notes string) string {
	s := strings.Join(strings.Fields(strings.TrimSpace(notes)), " ")
	if s == "" {
		return ""
	}
	return clipRunesText(s, webNotePreviewRunes)
}

func formatActionTaskLine(item ActionQueryItem) string {
	parts := []string{"**" + item.Title + "**"}
	var meta []string
	if item.Day != "" {
		when := item.Day
		if item.Clock != "" {
			when += " " + item.Clock
		}
		if item.EndDay != "" && (item.EndDay != item.Day || (item.EndClock != "" && item.EndClock != item.Clock)) {
			if item.EndDay != item.Day {
				when += " → " + item.EndDay
				if item.EndClock != "" {
					when += " " + item.EndClock
				}
			} else {
				when += "–" + item.EndClock
			}
		}
		meta = append(meta, when)
	}
	if label := repeatRuleLabel(item.RepeatRule); label != "" {
		meta = append(meta, "重复："+label)
	}
	if item.ListName != "" {
		meta = append(meta, item.ListName)
	}
	if item.Overdue {
		if item.OverdueDay > 0 {
			meta = append(meta, fmt.Sprintf("已逾期 %d 天", item.OverdueDay))
		} else {
			meta = append(meta, "已逾期")
		}
	}
	if len(meta) > 0 {
		return parts[0] + " — " + strings.Join(meta, " · ")
	}
	return parts[0]
}

func repeatRuleLabel(rule string) string {
	switch strings.TrimSpace(rule) {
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

// webDraftRepeatLabel 把重复规则写成确认页能核对的具体说法：每周一 / 每月 15 号。
func webDraftRepeatLabel(draft CaptureResult) string {
	rule := strings.TrimSpace(draft.RepeatRule)
	if rule == "" || rule == "none" {
		return ""
	}
	if draft.StartAt != nil {
		loc := noteLocation()
		t := draft.StartAt.In(loc)
		switch rule {
		case "weekly":
			return "每周" + weekdayCNVerbose(t.Weekday())
		case "monthly":
			return fmt.Sprintf("每月 %d 号", t.Day())
		}
	}
	if rule == "weekly" {
		// 还缺具体几点时 StartAt 为空，仍尽量从这一条的原句/标题里认出「每周一」。
		if wd, ok := parseUniqueCaptureWeeklyWeekday(draft.Notes + " " + draft.Title); ok {
			return "每周" + weekdayCNVerbose(wd)
		}
	}
	return repeatRuleLabel(rule)
}

func weekdayCNVerbose(w time.Weekday) string {
	names := [...]string{"日", "一", "二", "三", "四", "五", "六"}
	return names[int(w)%7]
}

func formatActionTime(t time.Time) string {
	return t.In(noteLocation()).Format("2006-01-02 15:04")
}

// ---- 标记完成 ----

func handleCompleteRequest(db *gorm.DB, userID uint, target, text string, now time.Time) string {
	// 有最近查询结果时优先按那份列表解析，避免「第 2 条」在完成时对应到另一条任务。
	if target != "" || hasOrdinalText(text) {
		matches, _, err := resolveActionCandidates(db, userID, target, text, now, false)
		if err != nil {
			return fmt.Sprintf("查询未完成提醒时出了点问题：%v", err)
		}
		if len(matches) == 1 {
			chosen := matches[0]
			savePendingAction(userID, &pendingAction{
				Kind: "complete", ReminderID: chosen.ID, Title: chosen.Title, ExpiresAt: now.Add(webPendingTTL),
			})
			return fmt.Sprintf("找到未完成的提醒：%s\n\n确认把它标记为完成吗？回复「确认」执行，回复「取消」放弃（10 分钟内有效）。", formatActionTaskLine(chosen))
		}
		if len(matches) > 1 {
			var b strings.Builder
			fmt.Fprintf(&b, "找到多条和「%s」有关的未完成提醒，你是指哪一条？\n\n", target)
			b.WriteString(formatActionCandidates(matches, webBriefListLimit))
			b.WriteString("\n请回复「把 <完整标题> 标记为完成」。")
			return b.String()
		}
		// 没匹配到：下面拉一次完整未完成列表，给用户看有哪些可选。
	}
	res, err := actionProvider.Query(db, userID, ActionQueryRequest{Kind: ActionQueryReminders, Limit: webCompleteMaxLookup})
	if err != nil {
		return fmt.Sprintf("查询未完成提醒时出了点问题：%v", err)
	}
	items := res.Items
	if len(items) == 0 {
		return "现在没有未完成的提醒，也没有可以标记完成的任务。"
	}
	if target == "" {
		ctx := loadQueryContext(userID, now)
		shown := items
		if ctx != nil && len(ctx.Items) > 0 {
			shown = ctx.Items
		}
		return "你想把哪一条标记完成？现在未完成的有：\n\n" + formatActionCandidates(shown, webBriefListLimit) + "\n\n回复「把 <标题> 标记为完成」或「把第 N 条完成」，我会再和你确认一次。"
	}
	return fmt.Sprintf("没找到和「%s」匹配的未完成提醒。\n\n现在未完成的有：\n\n%s\n\n回复「把 <标题> 标记为完成」即可。", target, briefTaskList(items))
}

func briefTaskList(items []ActionQueryItem) string {
	var b strings.Builder
	for i, item := range items {
		if i >= webBriefListLimit {
			fmt.Fprintf(&b, "…其余 %d 条未列出", len(items)-webBriefListLimit)
			break
		}
		fmt.Fprintf(&b, "- %s\n", formatActionTaskLine(item))
	}
	return strings.TrimRight(b.String(), "\n")
}

// matchActionTasks 按标题匹配未完成任务：支持「第一条」序号与模糊相似度。
func matchActionTasks(items []ActionQueryItem, target, rawText string) []ActionQueryItem {
	// 序号：「把第一个标记完成」「第一条完成」。
	if m := actionOrdinalRe.FindStringSubmatch(rawText); m != nil {
		if n := parseActionOrdinal(m[1]); n >= 1 && n <= len(items) {
			return []ActionQueryItem{items[n-1]}
		}
	}
	normTarget := normalizeTaskTitle(target)
	if normTarget == "" {
		return nil
	}
	type scored struct {
		item  ActionQueryItem
		score float64
		exact bool
		idx   int
	}
	var candidates []scored
	for i, item := range items {
		nt := normalizeTaskTitle(item.Title)
		if nt == "" {
			continue
		}
		score, exact := scoreTaskTitle(nt, normTarget)
		if score >= 0.5 {
			candidates = append(candidates, scored{item: item, score: score, exact: exact, idx: i})
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		return candidates[i].idx < candidates[j].idx
	})
	top := candidates[0]
	// 完全相等且唯一 → 就是它。
	exactCount := 0
	for _, c := range candidates {
		if c.exact {
			exactCount++
		}
	}
	if top.exact && exactCount == 1 {
		return []ActionQueryItem{top.item}
	}
	// 最高分严格领先（差距明显）就选它；同分则视为歧义，交给用户挑。
	if len(candidates) == 1 || top.score-candidates[1].score >= 0.15 {
		return []ActionQueryItem{top.item}
	}
	var out []ActionQueryItem
	for _, c := range candidates {
		if top.score-c.score < 0.05 {
			out = append(out, c.item)
		}
	}
	return out
}

func normalizeTaskTitle(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	return actionSpacesRe.ReplaceAllString(s, "")
}

func scoreTaskTitle(title, target string) (score float64, exact bool) {
	if title == target {
		return 1.0, true
	}
	if strings.Contains(title, target) {
		// 标题包含目标：越接近（多出来的字越少）得分越高。
		ratio := float64(utf8.RuneCountInString(target)) / float64(utf8.RuneCountInString(title))
		return 0.80 + 0.15*ratio, false
	}
	if strings.Contains(target, title) {
		ratio := float64(utf8.RuneCountInString(title)) / float64(utf8.RuneCountInString(target))
		return 0.78 + 0.15*ratio, false
	}
	return diceRuneSimilarity(title, target), false
}

// diceRuneSimilarity 用二元组 Dice 系数估中文标题相似度（够用且无需分词）。
func diceRuneSimilarity(a, b string) float64 {
	ar, br := []rune(a), []rune(b)
	if len(ar) < 2 || len(br) < 2 {
		return 0
	}
	counts := map[string]int{}
	for i := 0; i < len(ar)-1; i++ {
		counts[string(ar[i:i+2])]++
	}
	hit := 0
	for i := 0; i < len(br)-1; i++ {
		gram := string(br[i : i+2])
		if counts[gram] > 0 {
			counts[gram]--
			hit++
		}
	}
	return 2 * float64(hit) / float64(len(ar)-1+len(br)-1)
}

func parseActionOrdinal(s string) int {
	switch s {
	case "一":
		return 1
	case "二", "两":
		return 2
	case "三":
		return 3
	case "四":
		return 4
	case "五":
		return 5
	case "六":
		return 6
	case "七":
		return 7
	case "八":
		return 8
	case "九":
		return 9
	case "十":
		return 10
	}
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int(r-'0')
	}
	return n
}

// ---- 创建待办 / 计划 / 记事（先复述、确认后落库） ----

func normalizeWebCaptureResult(in CaptureResult, text string) CaptureResult {
	out := in
	switch out.Type {
	case CaptureTypeTodo, CaptureTypePlan, CaptureTypeNote:
	default:
		out.Type = CaptureTypeNote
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
		out.Notes = clipRunesText(text, 5000)
	}
	if out.Title == "" {
		cleaned := strings.TrimSpace(text)
		for _, p := range []string{"帮我", "请", "提醒我", "记一下", "记一笔"} {
			cleaned = strings.TrimPrefix(cleaned, p)
		}
		cleaned = strings.TrimSpace(cleaned)
		if cleaned == "" {
			cleaned = "未命名"
		}
		out.Title = clipRunesText(cleaned, 30)
	}
	if out.Type == CaptureTypeNote {
		out.StartAt, out.EndAt = nil, nil
		out.RepeatRule = "none"
		out.Missing = ""
		return out
	}
	if out.Type == CaptureTypeTodo {
		out.EndAt = nil
	}
	return out
}

func clipRunesText(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max])
}

func startCreateAction(db *gorm.DB, userID uint, text string, hint *CaptureBatchResult, now time.Time) string {
	batch, err := ClassifyCaptureBatch(db, userID, text, hint)
	if err != nil || batch.Fallback || len(batch.Items) == 0 {
		if err != nil {
			logger.Warn("assistant-action: 整理失败（user=%d）：%v", userID, err)
		}
		if batch.Unavailable {
			return "模型暂时没有响应（调用失败或超时），这次没有创建任何记录。请稍后再发一次，或先到对应页面手动新建。"
		}
		return "这次没能把这句话整理成待办/计划/记事（模型没有返回可用结果）。可以换个说法再发一次；也可以到对应页面手动新建。"
	}
	return applyCreateBatch(db, userID, batch.Items, text, nil, now)
}

func continueCreateAction(db *gorm.DB, userID uint, p *pendingAction, text string, settings Settings, now time.Time) string {
	if !settings.active() {
		savePendingAction(userID, p)
		return "模型现在不可用，没法更新这些草稿；稍后再试，或回复「取消」放弃。"
	}
	// 只把用户最新这一句交给模型，上一版完整草稿通过 hint 提供：之前把 p.Text（含
	// 第一次整段原话）再拼上「补充：/修改：」会让模型看到重复且带冲突的上下文，容易
	// 输出非 JSON 后落入「没太理解」兜底。原文仍保留在 p.Text 里供后续轮次/提示使用。
	hint := &CaptureBatchResult{Items: p.Drafts}
	res, err := ClassifyCaptureBatch(db, userID, text, hint)
	if err != nil || res.Fallback || len(res.Items) == 0 {
		// 保留原草稿，让用户重新说清楚，不丢已经识别好的信息。
		savePendingAction(userID, p)
		if res.Unavailable {
			return "模型暂时没有响应（调用失败或超时），草稿我已经保留；请稍后把刚才那句再发一次，或回复「取消」放弃。"
		}
		return "这次没太理解要改什么，可以再说具体一点（例如「第1条改成每天早上九点五分」）；或者回复「取消」放弃。"
	}
	return applyCreateBatch(db, userID, res.Items, p.Text, p, now)
}

func applyCreateBatch(db *gorm.DB, userID uint, rawItems []CaptureResult, text string, prev *pendingAction, now time.Time) string {
	_ = db
	if len(rawItems) > CaptureMaxItems {
		rawItems = rawItems[:CaptureMaxItems]
	}
	drafts := make([]CaptureResult, 0, len(rawItems))
	var missing []int
	seen := map[string]bool{}
	for _, raw := range rawItems {
		draft := normalizeWebCaptureResult(raw, text)
		if draft.Missing == "" && (draft.Type == CaptureTypeTodo || draft.Type == CaptureTypePlan) && draft.StartAt == nil {
			draft.Missing = CaptureMissingTime
		}
		key := captureItemKey(draft)
		if seen[key] {
			continue
		}
		seen[key] = true
		if draft.Missing != "" {
			missing = append(missing, len(drafts))
		}
		drafts = append(drafts, draft)
	}
	if len(drafts) == 0 {
		return "这次没能把这句话整理成待办/计划/记事，可以换个说法再发一次。"
	}
	if len(missing) > 0 {
		rounds := 1
		if prev != nil && prev.Stage == "need_time" {
			rounds = prev.Rounds + 1
		}
		if rounds > webCreateMaxRounds {
			return "信息还是不够明确（主要缺时间），这次先不创建了。可以整理好时间后再说一次，例如「明天早上九点提醒我吃药」。"
		}
		savePendingAction(userID, &pendingAction{
			Kind: "create", Stage: "need_time", Drafts: drafts, Text: text, Rounds: rounds, ExpiresAt: now.Add(webPendingTTL),
		})
		return webClarifyQuestionBatch(drafts, missing, now)
	}
	savePendingAction(userID, &pendingAction{
		Kind: "create", Stage: "confirming", Drafts: drafts, Text: text, Rounds: 0, ExpiresAt: now.Add(webPendingTTL),
	})
	return webConfirmSummaryBatch(drafts)
}

func webClarifyQuestionBatch(drafts []CaptureResult, missing []int, now time.Time) string {
	if len(missing) == 1 && len(drafts) == 1 {
		return webClarifyQuestion(drafts[missing[0]], now)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "有 %d 条记录还缺时间，需要你补充一下：\n\n", len(missing))
	for _, idx := range missing {
		draft := drafts[idx]
		kind := "待办"
		if draft.Type == CaptureTypePlan {
			kind = "计划"
		}
		fmt.Fprintf(&b, "%d. [%s] %s", idx+1, kind, draft.Title)
		if repeat := webDraftRepeatLabel(draft); repeat != "" {
			fmt.Fprintf(&b, "（%s，还缺具体几点）", repeat)
		} else if draft.StartAt != nil && draft.StartAt.Before(now.Add(-time.Minute)) {
			fmt.Fprintf(&b, "（原来说的 %s 已经过了）", formatActionTime(*draft.StartAt))
		}
		b.WriteString("\n")
	}
	if len(drafts) > len(missing) {
		fmt.Fprintf(&b, "\n其余 %d 条已经整理好了，这几条补齐后会一起复述给你确认。\n", len(drafts)-len(missing))
	}
	b.WriteString("\n可以一条条说（如「第 1 条明天上午十点，第 2 条后天下午三点」），补齐后我会把全部内容再复述一遍；回复「取消」放弃。")
	return b.String()
}

func webClarifyQuestion(draft CaptureResult, now time.Time) string {
	title := draft.Title
	if title == "" {
		title = "这条记录"
	}
	past := draft.StartAt != nil && draft.StartAt.Before(now.Add(-time.Minute))
	if repeat := webDraftRepeatLabel(draft); repeat != "" && draft.StartAt == nil {
		return fmt.Sprintf("收到：%s（%s）。具体几点提醒？比如「早上九点」或「上午十点」。", title, repeat)
	}
	switch draft.Type {
	case CaptureTypePlan:
		if past {
			return fmt.Sprintf("「%s」的开始时间 %s 已经过了，要改成什么时候？比如「明天早上八点」。", title, formatActionTime(*draft.StartAt))
		}
		return fmt.Sprintf("收到：%s。要建成计划，从什么时间开始？比如「明天早上八点」。", title)
	default:
		if past {
			return fmt.Sprintf("「%s」的时间 %s 已经过了，要改成什么时候？比如「明天上午十点」；也可以回复「今天」按今天 23:59。", title, formatActionTime(*draft.StartAt))
		}
		return fmt.Sprintf("收到：%s。要建成待办，什么时候提醒你？比如「明天上午十点」，也可以回复「今天」按今天 23:59。", title)
	}
}

func webConfirmSummaryBatch(drafts []CaptureResult) string {
	if len(drafts) == 1 {
		return webConfirmSummary(drafts[0])
	}
	var b strings.Builder
	fmt.Fprintf(&b, "将创建以下 %d 条记录：\n\n", len(drafts))
	for i, draft := range drafts {
		fmt.Fprintf(&b, "%d. %s\n", i+1, webDraftSummaryLine(draft))
	}
	b.WriteString("\n回复「确认」全部创建；回复「取消」放弃；也可以直接补充或修改。")
	return b.String()
}

func webDraftSummaryLine(draft CaptureResult) string {
	repeat := webDraftRepeatLabel(draft)
	switch draft.Type {
	case CaptureTypeNote:
		preview := notePreview(draft.Notes)
		if preview != "" {
			return fmt.Sprintf("[记事] %s — 内容：%s", draft.Title, preview)
		}
		return fmt.Sprintf("[记事] %s", draft.Title)
	case CaptureTypePlan:
		line := fmt.Sprintf("[计划] %s — 开始：%s", draft.Title, formatActionTime(*draft.StartAt))
		if draft.EndAt != nil {
			line += " · 结束：" + formatActionTime(*draft.EndAt)
		}
		if repeat != "" {
			line += " · 重复：" + repeat
		}
		return line
	default:
		line := fmt.Sprintf("[待办] %s — 提醒时间：%s", draft.Title, formatActionTime(*draft.StartAt))
		if repeat != "" {
			line += " · 重复：" + repeat
		}
		return line
	}
}

func webConfirmSummary(draft CaptureResult) string {
	repeat := webDraftRepeatLabel(draft)
	switch draft.Type {
	case CaptureTypeNote:
		return fmt.Sprintf("将创建记事：%s\n内容：%s\n\n回复「确认」保存；回复「取消」放弃（10 分钟内有效）。", draft.Title, draft.Notes)
	case CaptureTypePlan:
		var b strings.Builder
		fmt.Fprintf(&b, "将创建计划：%s\n开始：%s\n", draft.Title, formatActionTime(*draft.StartAt))
		if draft.EndAt != nil {
			fmt.Fprintf(&b, "结束：%s\n", formatActionTime(*draft.EndAt))
		}
		if repeat != "" {
			fmt.Fprintf(&b, "重复：%s\n", repeat)
		}
		b.WriteString("\n回复「确认」创建；回复「取消」放弃；也可以直接补充或修改时间。")
		return b.String()
	default:
		var b strings.Builder
		fmt.Fprintf(&b, "将创建待办：%s\n提醒时间：%s\n", draft.Title, formatActionTime(*draft.StartAt))
		if repeat != "" {
			fmt.Fprintf(&b, "重复：%s\n", repeat)
		}
		b.WriteString("\n回复「确认」创建；回复「取消」放弃；也可以直接补充或修改时间。")
		return b.String()
	}
}

// ---- 执行待确认动作 ----

func executePendingAction(db *gorm.DB, userID uint, p *pendingAction, originClientID string, now time.Time) string {
	if p.Kind == "complete" {
		res, err := actionProvider.Complete(db, userID, p.ReminderID, originClientID)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return "没找到这条提醒，可能已经被删除了，这次没有做任何修改。"
			}
			return fmt.Sprintf("标记完成失败：%v", err)
		}
		logger.Info("assistant-action: 已标记完成（user=%d id=%d repeating=%t）", userID, res.ID, res.Repeating)
		if res.Repeating {
			next := "下一次已自动排好"
			if res.NextDue != nil {
				next = "下一次已排到 " + formatActionTime(*res.NextDue)
			}
			return fmt.Sprintf("已把「%s」标记为完成 ✅ 这是重复任务，%s。", res.Title, next)
		}
		return fmt.Sprintf("已把「%s」标记为完成 ✅", res.Title)
	}
	if p.Kind == "update" || p.Kind == "skip" {
		if actionProvider == nil || actionProvider.Update == nil {
			return "修改失败：数据模块没有就绪。"
		}
		res, err := actionProvider.Update(db, userID, ActionUpdateRequest{
			ID: p.ReminderID, TargetAt: p.TargetAt, Skip: p.Kind == "skip",
		}, originClientID)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return "没找到这条记录，可能已经被删除了，这次没有做任何修改。"
			}
			return fmt.Sprintf("修改失败：%v", err)
		}
		when := res.DueAt
		if res.StartAt != nil {
			when = res.StartAt
		}
		if res.Skipped {
			logger.Info("assistant-action: 已跳过本次（user=%d id=%d）", userID, res.ID)
			if when != nil {
				return fmt.Sprintf("已跳过「%s」的本次提醒，下一次已排到 %s。", res.Title, formatActionTime(*when))
			}
			return fmt.Sprintf("已跳过「%s」的本次提醒。", res.Title)
		}
		logger.Info("assistant-action: 已改期（user=%d id=%d）", userID, res.ID)
		if when == nil {
			return fmt.Sprintf("已更新「%s」。", res.Title)
		}
		reply := fmt.Sprintf("已把「%s」改到 %s", res.Title, formatActionTime(*when))
		if res.EndAt != nil {
			reply += "，结束 " + formatActionTime(*res.EndAt)
		}
		return reply + "。"
	}
	if p.Kind == "delete" {
		if actionProvider == nil || actionProvider.Delete == nil {
			return "删除失败：数据模块没有就绪。"
		}
		res, err := actionProvider.Delete(db, userID, p.ReminderID, originClientID)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return "没找到这条记录，可能已经被删除了。"
			}
			return fmt.Sprintf("删除失败：%v", err)
		}
		logger.Info("assistant-action: 已删除（user=%d id=%d）", userID, res.ID)
		return fmt.Sprintf("已删除「%s」。", res.Title)
	}

	// create
	if actionProvider == nil || actionProvider.Create == nil {
		return "创建失败：数据模块没有就绪。"
	}
	if len(p.Drafts) == 1 {
		reply, err := executeOneCreate(db, userID, p.Drafts[0], originClientID)
		if err != nil {
			logger.Warn("assistant-action: 创建失败（user=%d type=%s）：%v", userID, p.Drafts[0].Type, err)
			return fmt.Sprintf("创建失败：%v", err)
		}
		return reply
	}
	var okLines, failLines []string
	for i, draft := range p.Drafts {
		reply, err := executeOneCreate(db, userID, draft, originClientID)
		if err != nil {
			logger.Warn("assistant-action: 批量创建第 %d 条失败（user=%d type=%s）：%v", i+1, userID, draft.Type, err)
			failLines = append(failLines, fmt.Sprintf("%d. %s：%v", i+1, draft.Title, err))
			continue
		}
		okLines = append(okLines, fmt.Sprintf("%d. %s", i+1, reply))
	}
	logger.Info("assistant-action: 批量创建完成（user=%d 成功=%d 失败=%d）", userID, len(okLines), len(failLines))
	if len(failLines) == 0 {
		return fmt.Sprintf("已全部创建 %d 条：\n%s", len(okLines), strings.Join(okLines, "\n"))
	}
	var b strings.Builder
	if len(okLines) > 0 {
		fmt.Fprintf(&b, "已创建 %d 条：\n%s\n\n", len(okLines), strings.Join(okLines, "\n"))
	}
	fmt.Fprintf(&b, "有 %d 条没创建成功：\n%s", len(failLines), strings.Join(failLines, "\n"))
	return b.String()
}

func executeOneCreate(db *gorm.DB, userID uint, draft CaptureResult, originClientID string) (string, error) {
	req := ActionCreateRequest{
		Type: draft.Type, Title: draft.Title, Notes: draft.Notes,
		RepeatRule: draft.RepeatRule, StartAt: draft.StartAt, EndAt: draft.EndAt,
	}
	res, err := actionProvider.Create(db, userID, req, originClientID)
	if err != nil {
		return "", err
	}
	logger.Info("assistant-action: 已创建（user=%d type=%s id=%d）", userID, res.Type, res.ID)
	switch res.Type {
	case CaptureTypeNote:
		if res.ListName != "" {
			return fmt.Sprintf("已保存到记事本：%s（%s）", res.Title, res.ListName), nil
		}
		return fmt.Sprintf("已保存到记事本：%s", res.Title), nil
	case CaptureTypePlan:
		reply := fmt.Sprintf("已创建计划：%s · 开始 %s", res.Title, formatActionTime(*res.StartAt))
		if res.EndAt != nil {
			reply += " · 结束 " + formatActionTime(*res.EndAt)
		}
		if repeat := webDraftRepeatLabel(draft); repeat != "" {
			reply += " · 重复：" + repeat
		}
		return reply, nil
	default:
		reply := fmt.Sprintf("已创建待办：%s · 提醒 %s", res.Title, formatActionTime(*res.StartAt))
		if repeat := webDraftRepeatLabel(draft); repeat != "" {
			reply += " · 重复：" + repeat
		}
		return reply, nil
	}
}

// respondAction 把动作层的结果按对话接口同款结构返回，面板无需改造即可展示。
func respondAction(c *gin.Context, reply, model, thinkingMode, thinkingEffort string, started time.Time) {
	response.Success(c, gin.H{
		"reply":              reply,
		"mode":               "action",
		"model":              model,
		"usage":              gin.H{"prompt_tokens": 0, "completion_tokens": 0},
		"duration_ms":        time.Since(started).Milliseconds(),
		"digest":             nil,
		"sources":            []WorkSource{},
		"grounding":          GroundingReport{Checked: true, OK: true},
		"thinking":           "",
		"thinking_truncated": false,
		"thinking_mode":      thinkingMode,
		"thinking_effort":    thinkingEffort,
	})
}
