package reminder

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"gorm.io/gorm"
)

// 网页版「呼叫小秘」的动作数据层：查询未完成待办/计划/提醒、记事本，
// 以及确认后标记完成 / 创建待办、计划、记事。
//
// 放在 reminder 包是为了直接复用列表视图、时间段口径与完成/创建逻辑；
// assistant 包不直接 import reminder（会与 reminder 的测试形成 import cycle），
// 由 server/main.go 注入适配函数（见 assistant.RegisterActionProvider）。

// AssistantQueryOptions 描述一次给小秘看的数据查询。
type AssistantQueryOptions struct {
	// Kind：todos（待办页未完成）/ plans（计划页未完成）/ reminders（全部未完成提醒）/ notes（记事本）。
	Kind    string
	Option  string // 时间段：today/yesterday/week/lastweek/month/lastmonth/year/custom；空则从 Text 里识别
	From    string
	To      string
	Keyword string
	// Text 是用户原话：用于识别时间段、单日日期（如 12月20日）与 @清单名。
	Text   string
	ListID uint
	Limit  int
}

// AssistantQueryItem 是一条给小秘展示的记录。
type AssistantQueryItem struct {
	ID         uint
	Kind       string // task / note
	Title      string
	Notes      string // 记事正文摘要（仅记事）
	Day        string // YYYY-MM-DD
	Clock      string // HH:MM
	EndDay     string // 时间段任务的结束日期（跨天时）
	EndClock   string // 时间段任务的结束时刻
	ListName   string
	RepeatRule string
	Overdue    bool
	OverdueDay int
}

// AssistantQueryResult 是查询结果与展示口径。
type AssistantQueryResult struct {
	Kind       string
	Label      string
	Total      int
	Items      []AssistantQueryItem
	Truncated  bool
	NeedsRange bool // 记事查询：用户说「指定时间」但没给出具体时间
}

// AssistantCompleteInfo 是标记完成后的结果。
type AssistantCompleteInfo struct {
	ID          uint
	Title       string
	Repeating   bool
	NextDue     *time.Time
	CompletedAt time.Time
}

// AssistantCreateInput 是小秘整理出来的待创建记录（只允许待办/计划/记事）。
type AssistantCreateInput struct {
	Type       string // todo / plan / note
	Title      string
	Notes      string
	RepeatRule string
	StartAt    *time.Time
	EndAt      *time.Time
}

type AssistantCreateInfo struct {
	ID       uint
	Type     string
	Title    string
	ListName string
	StartAt  *time.Time
	EndAt    *time.Time
}

// AssistantUpdateInput 是小秘改期/跳过本次的输入。
type AssistantUpdateInput struct {
	ID       uint
	TargetAt *time.Time
	Skip     bool
}

type AssistantUpdateInfo struct {
	ID         uint
	Title      string
	StartAt    *time.Time
	EndAt      *time.Time
	DueAt      *time.Time
	RepeatRule string
	Skipped    bool
}

const (
	assistantQueryKindTodos     = "todos"
	assistantQueryKindPlans     = "plans"
	assistantQueryKindReminders = "reminders"
	assistantQueryKindNotes     = "notes"

	assistantTaskListLimit = 40
	assistantNoteListLimit = 20
)

// QueryForAssistant 按小秘请求的类别取真实数据。
func QueryForAssistant(db *gorm.DB, userID uint, opts AssistantQueryOptions, now time.Time) (AssistantQueryResult, error) {
	loc := shanghai()
	now = now.In(loc)
	if opts.ListID == 0 && strings.TrimSpace(opts.Text) != "" {
		if id, _, ok := FindMentionedList(db, userID, opts.Text); ok {
			opts.ListID = id
		}
	}
	switch strings.TrimSpace(opts.Kind) {
	case assistantQueryKindTodos, assistantQueryKindPlans, assistantQueryKindReminders:
		return queryAssistantTasks(db, userID, opts, now)
	case assistantQueryKindNotes:
		return queryAssistantNotes(db, userID, opts, now, loc)
	default:
		return AssistantQueryResult{}, fmt.Errorf("不支持的查询类型：%s", opts.Kind)
	}
}

func queryAssistantTasks(db *gorm.DB, userID uint, opts AssistantQueryOptions, now time.Time) (AssistantQueryResult, error) {
	kind := strings.TrimSpace(opts.Kind)
	loc := now.Location()
	from, to, all, overdueOnly, anyFilter := assistantTaskQueryFilter(opts, now, loc)
	view := "all"
	label := "未完成提醒"
	switch kind {
	case assistantQueryKindTodos:
		view = "today"
		label = "待办（未完成）"
		if all || anyFilter {
			view = "all"
		}
	case assistantQueryKindPlans:
		view = "planned"
		label = "计划（未完成）"
		if all || anyFilter {
			view = "all"
		}
	}
	var listIDs []uint
	if opts.ListID > 0 {
		listIDs = []uint{opts.ListID}
	}
	rows, err := listReminders(db, userID, view, strings.TrimSpace(opts.Keyword), listIDs, false, "", "", "")
	if err != nil {
		return AssistantQueryResult{}, err
	}
	// 在服务端统一做类别与时间窗口过滤，保证「今天/明天/本周/逾期/所有」口径一致。
	filtered := make([]ReminderDTO, 0, len(rows))
	for _, row := range rows {
		switch kind {
		case assistantQueryKindTodos:
			if row.StartAt != nil {
				continue
			}
		case assistantQueryKindPlans:
			if row.StartAt == nil && (row.RepeatRule == "" || row.RepeatRule == "none") {
				continue
			}
		}
		effective := assistantTaskEffectiveTime(row)
		if overdueOnly && (effective == nil || !effective.Before(now)) {
			continue
		}
		if from != nil || to != nil {
			if effective == nil {
				continue
			}
			if from != nil && effective.Before(*from) {
				continue
			}
			if to != nil && !effective.Before(*to) {
				continue
			}
		}
		filtered = append(filtered, row)
	}
	rows = filtered
	total := len(rows)
	limit := opts.Limit
	if limit <= 0 {
		limit = assistantTaskListLimit
	}
	truncated := false
	if len(rows) > limit {
		rows = rows[:limit]
		truncated = true
	}
	items := make([]AssistantQueryItem, 0, len(rows))
	for _, row := range rows {
		item := AssistantQueryItem{
			ID: row.ID, Kind: KindTask, Title: row.Title, Notes: row.Notes,
			ListName: row.ListName, RepeatRule: row.RepeatRule,
		}
		switch {
		case row.StartAt != nil:
			start := row.StartAt.In(loc)
			item.Day = start.Format("2006-01-02")
			item.Clock = start.Format("15:04")
			if row.EndAt != nil {
				end := row.EndAt.In(loc)
				item.EndDay = end.Format("2006-01-02")
				item.EndClock = end.Format("15:04")
			}
		case row.DueAt != nil:
			due := row.DueAt.In(loc)
			item.Day = due.Format("2006-01-02")
			item.Clock = due.Format("15:04")
		}
		// 逾期按实际结束时间（时间段看结束，其余看到期/开始）。
		var effective *time.Time
		switch {
		case row.EndAt != nil:
			effective = row.EndAt
		case row.StartAt != nil:
			effective = row.StartAt
		default:
			effective = row.DueAt
		}
		if effective != nil && effective.Before(now) {
			item.Overdue = true
			item.OverdueDay = overdueDays(effective.In(loc), now)
		}
		items = append(items, item)
	}
	return AssistantQueryResult{Kind: kind, Label: label, Total: total, Items: items, Truncated: truncated}, nil
}

func assistantTaskEffectiveTime(row ReminderDTO) *time.Time {
	switch {
	case row.EndAt != nil:
		return row.EndAt
	case row.StartAt != nil:
		return row.StartAt
	default:
		return row.DueAt
	}
}

// assistantTaskQueryFilter 从用户口语里解析任务查询的时间范围：
// 今天/明天/后天/本周/下周/逾期/所有，也兼容前端传下来的 digest 时间范围。
func assistantTaskQueryFilter(opts AssistantQueryOptions, now time.Time, loc *time.Location) (from, to *time.Time, all, overdue, any bool) {
	text := strings.TrimSpace(opts.Text)
	if opt := strings.TrimSpace(opts.Option); opt != "" && opt != "open" {
		if rng, err := parseCompletedRangeAt(opt, opts.From, opts.To, now); err == nil && (rng.Start != nil || rng.End != nil) {
			return rng.Start, rng.End, false, false, true
		}
	}
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	setDay := func(offset int) {
		start := dayStart.AddDate(0, 0, offset)
		end := start.AddDate(0, 0, 1)
		from, to, any = &start, &end, true
	}
	switch {
	case strings.Contains(text, "大后天"):
		setDay(3)
	case strings.Contains(text, "后天"):
		setDay(2)
	case strings.Contains(text, "明天"):
		setDay(1)
	case strings.Contains(text, "今天"):
		setDay(0)
	}
	if from == nil {
		monday := dayStart.AddDate(0, 0, -((int(now.Weekday()) + 6) % 7))
		switch {
		case strings.Contains(text, "下周"):
			start := monday.AddDate(0, 0, 7)
			end := start.AddDate(0, 0, 7)
			from, to, any = &start, &end, true
		case strings.Contains(text, "本周") || strings.Contains(text, "这周") || strings.Contains(text, "这星期"):
			start := monday
			end := start.AddDate(0, 0, 7)
			from, to, any = &start, &end, true
		}
	}
	if containsAnyText(text, []string{"所有", "全部", "统统", "全都"}) {
		all = true
	}
	if containsAnyText(text, []string{"逾期", "过期", "超期"}) {
		overdue, any = true, true
	}
	return from, to, all, overdue, any
}

func containsAnyText(s string, words []string) bool {
	for _, w := range words {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

func queryAssistantNotes(db *gorm.DB, userID uint, opts AssistantQueryOptions, now time.Time, loc *time.Location) (AssistantQueryResult, error) {
	option := strings.TrimSpace(opts.Option)
	from, to := strings.TrimSpace(opts.From), strings.TrimSpace(opts.To)
	text := strings.TrimSpace(opts.Text)
	if option == "" {
		if detected, ok := DetectWorkOptions(text, now); ok {
			option, from, to = detected.Option, detected.From, detected.To
		} else if f, t, ok := detectAssistantDateRange(text, now, loc); ok {
			option, from, to = "custom", f, t
		}
	}
	if option == "" && strings.Contains(text, "指定时间") {
		return AssistantQueryResult{Kind: assistantQueryKindNotes, Label: "指定时间", NeedsRange: true}, nil
	}
	var rng CompletedRange
	label := "最近"
	if option != "" && option != "all" {
		parsed, err := parseCompletedRangeAt(option, from, to, now)
		if err != nil {
			return AssistantQueryResult{}, err
		}
		rng = parsed
		label = workRangeLabel(option, DescribeCompletedRange(rng, loc))
	}
	q := db.Where("user_id = ? AND deleted_at IS NULL AND kind = ? AND completed_at IS NOT NULL", userID, KindNote)
	q = excludeHiddenCardReminders(q, hiddenFeatureListIDs(db, userID))
	if opts.ListID > 0 {
		q = q.Where("list_id = ?", opts.ListID)
	}
	if rng.Start != nil {
		q = q.Where(tsUTC("completed_at")+" >= datetime(?)", sqlTimeArg(*rng.Start))
	}
	if rng.End != nil {
		q = q.Where(tsUTC("completed_at")+" < datetime(?)", sqlTimeArg(*rng.End))
	}
	if keyword := strings.TrimSpace(opts.Keyword); keyword != "" {
		like := "%" + keyword + "%"
		q = q.Where("(title LIKE ? OR notes LIKE ?)", like, like)
	}
	var rows []Reminder
	if err := q.Order(tsUTC("completed_at") + " DESC, id DESC").Find(&rows).Error; err != nil {
		return AssistantQueryResult{}, err
	}
	total := len(rows)
	limit := opts.Limit
	if limit <= 0 {
		limit = assistantNoteListLimit
	}
	truncated := false
	if len(rows) > limit {
		rows = rows[:limit]
		truncated = true
	}
	names := listNamesOf(db, userID, rows)
	items := make([]AssistantQueryItem, 0, len(rows))
	for _, row := range rows {
		at := row.CompletedAt.In(loc)
		items = append(items, AssistantQueryItem{
			ID: row.ID, Kind: KindNote, Title: row.Title,
			Notes: clipRunes(strings.TrimSpace(row.Notes), 400),
			Day:   at.Format("2006-01-02"), Clock: at.Format("15:04"),
			ListName: names[row.ListID],
		})
	}
	return AssistantQueryResult{Kind: assistantQueryKindNotes, Label: label, Total: total, Items: items, Truncated: truncated}, nil
}

var (
	assistantFullDateRe = regexp.MustCompile(`(\d{4})\s*[-/.年]\s*(\d{1,2})\s*[-/.月]\s*(\d{1,2})\s*日?`)
	assistantMonthDayRe = regexp.MustCompile(`(\d{1,2})\s*月\s*(\d{1,2})\s*[日号]`)
)

// detectAssistantDateRange 认单日与「12月20日到12月22日」这种短日期范围；
// DetectWorkOptions 只认完整的 YYYY-MM-DD 双日期，这里补上更口语的写法。
func detectAssistantDateRange(text string, now time.Time, loc *time.Location) (string, string, bool) {
	if strings.Contains(text, "大前天") {
		d := now.AddDate(0, 0, -3).Format("2006-01-02")
		return d, d, true
	}
	if strings.Contains(text, "前天") {
		d := now.AddDate(0, 0, -2).Format("2006-01-02")
		return d, d, true
	}
	if m := assistantFullDateRe.FindStringSubmatch(text); m != nil {
		if t, ok := parseAssistantDate(m[1], m[2], m[3], loc); ok {
			d := t.Format("2006-01-02")
			return d, d, true
		}
	}
	matches := assistantMonthDayRe.FindAllStringSubmatch(text, -1)
	if len(matches) >= 2 {
		start, ok1 := parseAssistantDate(fmt.Sprint(now.Year()), matches[0][1], matches[0][2], loc)
		end, ok2 := parseAssistantDate(fmt.Sprint(now.Year()), matches[1][1], matches[1][2], loc)
		if ok1 && ok2 && !end.Before(start) {
			return start.Format("2006-01-02"), end.Format("2006-01-02"), true
		}
	}
	if len(matches) >= 1 {
		if t, ok := parseAssistantDate(fmt.Sprint(now.Year()), matches[0][1], matches[0][2], loc); ok {
			d := t.Format("2006-01-02")
			return d, d, true
		}
	}
	return "", "", false
}

func parseAssistantDate(y, m, d string, loc *time.Location) (time.Time, bool) {
	t, err := time.ParseInLocation("2006-1-2", fmt.Sprintf("%s-%s-%s", y, m, d), loc)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// CompleteForAssistant 把一条未完成的任务标记完成（与页面勾完成同一条服务端逻辑）。
func CompleteForAssistant(db *gorm.DB, userID, reminderID uint, originClientID string) (AssistantCompleteInfo, error) {
	var before Reminder
	if err := db.Where("id = ? AND user_id = ? AND deleted_at IS NULL", reminderID, userID).First(&before).Error; err != nil {
		return AssistantCompleteInfo{}, err
	}
	if before.Kind == KindNote {
		return AssistantCompleteInfo{}, errors.New("这是记事，不需要标记完成")
	}
	if before.CompletedAt != nil {
		return AssistantCompleteInfo{}, errors.New("这条已经完成了")
	}
	item, err := completeReminderWithNote(db, userID, reminderID, "")
	if err != nil {
		return AssistantCompleteInfo{}, err
	}
	publishDataChanged(userID, "reminder", "completed", reminderID, originClientID)
	info := AssistantCompleteInfo{ID: item.ID, Title: item.Title}
	if item.RepeatRule != "" && item.RepeatRule != "none" && item.DueAt != nil {
		info.Repeating = true
		info.NextDue = item.DueAt
	}
	if item.CompletedAt != nil {
		info.CompletedAt = *item.CompletedAt
	}
	return info, nil
}

// defaultAssistantChannels 与前端「快速新建」保持一致：站内消息 + 当前用户已绑定且启用的
// 外部渠道（邮箱、QQ、飞书、钉钉等）。AI 创建待办/计划时不能再写死只发站内，否则用户
// 明明配置了邮箱/机器人提醒，AI 建出来的任务却收不到。
func defaultAssistantChannels(db *gorm.DB, userID uint) []string {
	channels := []string{ChannelInApp}
	for _, item := range channelStatuses(db, userID) {
		if item.Channel == ChannelInApp {
			continue
		}
		if item.Bound && item.Status == "active" {
			channels = append(channels, item.Channel)
		}
	}
	return channels
}

// CreateForAssistant 创建待办/计划/记事：与页面新建走同一套校验与广播。
func CreateForAssistant(db *gorm.DB, userID uint, in AssistantCreateInput, originClientID string) (AssistantCreateInfo, error) {
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return AssistantCreateInfo{}, errors.New("标题不能为空")
	}
	notes := strings.TrimSpace(in.Notes)
	repeat := strings.TrimSpace(in.RepeatRule)
	if repeat == "" {
		repeat = "none"
	}
	switch strings.TrimSpace(in.Type) {
	case "note":
		item, err := CreateNote(db, userID, title, notes, originClientID)
		if err != nil {
			return AssistantCreateInfo{}, err
		}
		return AssistantCreateInfo{ID: item.ID, Type: "note", Title: item.Title, ListName: item.ListName}, nil
	case "todo":
		if in.StartAt == nil {
			return AssistantCreateInfo{}, errors.New("待办缺少提醒时间")
		}
		due := *in.StartAt
		channels := defaultAssistantChannels(db, userID)
		item, err := createReminder(db, userID, SaveReminderInput{
			Title: title, Notes: notes, Kind: KindTask,
			DueAt: &due, RepeatRule: repeat, Channels: channels,
		})
		if err != nil {
			return AssistantCreateInfo{}, err
		}
		publishDataChanged(userID, "reminder", "created", item.ID, originClientID)
		return AssistantCreateInfo{ID: item.ID, Type: "todo", Title: item.Title, ListName: item.ListName, StartAt: &due}, nil
	case "plan":
		if in.StartAt == nil {
			return AssistantCreateInfo{}, errors.New("计划缺少开始时间")
		}
		start := *in.StartAt
		channels := defaultAssistantChannels(db, userID)
		input := SaveReminderInput{
			Title: title, Notes: notes, Kind: KindTask,
			StartAt: &start, RepeatRule: repeat, Channels: channels,
		}
		if in.EndAt != nil {
			end := *in.EndAt
			input.EndAt = &end
		}
		item, err := createReminder(db, userID, input)
		if err != nil {
			return AssistantCreateInfo{}, err
		}
		publishDataChanged(userID, "reminder", "created", item.ID, originClientID)
		return AssistantCreateInfo{ID: item.ID, Type: "plan", Title: item.Title, ListName: item.ListName, StartAt: &start, EndAt: input.EndAt}, nil
	}
	return AssistantCreateInfo{}, fmt.Errorf("不支持的记录类型：%s", in.Type)
}

// UpdateForAssistant 在小秘确认后改一条待办/计划的时间，或跳过重复任务的本次。
// 与页面编辑走同一个 updateReminder，原有渠道、清单、重复规则和备注都会保留。
func UpdateForAssistant(db *gorm.DB, userID uint, in AssistantUpdateInput, originClientID string) (AssistantUpdateInfo, error) {
	dto, err := getReminder(db, userID, in.ID)
	if err != nil {
		return AssistantUpdateInfo{}, err
	}
	if dto.Kind == KindNote {
		return AssistantUpdateInfo{}, errors.New("记事不能改时间")
	}
	loc := shanghai()
	now := time.Now().In(loc)
	duePtr := dto.DueAt
	startPtr := dto.StartAt
	endPtr := dto.EndAt
	skipped := false
	if in.Skip {
		if dto.RepeatRule == "" || dto.RepeatRule == "none" || dto.DueAt == nil {
			return AssistantUpdateInfo{}, errors.New("这条不是重复任务，不能跳过本次")
		}
		next, err := nextOccurrenceAfter(*dto.DueAt, dto.RepeatRule, dto.Calendar, dto.LunarAnchor, now)
		if err != nil {
			return AssistantUpdateInfo{}, err
		}
		if dto.StartAt != nil {
			duration := time.Duration(0)
			if dto.EndAt != nil {
				duration = dto.EndAt.Sub(*dto.StartAt)
			}
			nextStart := next.In(loc)
			startPtr = &nextStart
			if duration > 0 {
				nextEnd := nextStart.Add(duration)
				endPtr = &nextEnd
			}
			duePtr = &nextStart
		} else {
			nextDue := next.In(loc)
			duePtr = &nextDue
		}
		skipped = true
	} else if in.TargetAt != nil {
		target := in.TargetAt.In(loc)
		if dto.StartAt != nil {
			duration := time.Duration(0)
			if dto.EndAt != nil {
				duration = dto.EndAt.Sub(*dto.StartAt)
			}
			startPtr = &target
			if duration > 0 {
				nextEnd := target.Add(duration)
				endPtr = &nextEnd
			} else {
				endPtr = nil
			}
			duePtr = &target
		} else {
			duePtr = &target
			startPtr = nil
			endPtr = nil
		}
	} else {
		return AssistantUpdateInfo{}, errors.New("没有提供新的时间")
	}
	input := SaveReminderInput{
		Title: dto.Title, Notes: dto.Notes, Kind: dto.Kind, ListID: dto.ListID,
		Priority: dto.Priority, DueAt: duePtr, AllDay: dto.AllDay,
		StartAt: startPtr, EndAt: endPtr, RepeatRule: dto.RepeatRule,
		Calendar: dto.Calendar, LunarAnchor: dto.LunarAnchor,
		RepeatNotifyMinutes: dto.RepeatNotifyMinutes,
		Channels:            dto.Channels, ChannelTargets: dto.ChannelTargets,
		Version: dto.Version,
	}
	updated, err := updateReminder(db, userID, dto.ID, input)
	if err != nil {
		return AssistantUpdateInfo{}, err
	}
	publishDataChanged(userID, "reminder", "updated", updated.ID, originClientID)
	info := AssistantUpdateInfo{
		ID: updated.ID, Title: updated.Title, StartAt: updated.StartAt, EndAt: updated.EndAt,
		DueAt: updated.DueAt, RepeatRule: updated.RepeatRule, Skipped: skipped,
	}
	return info, nil
}

// DeleteForAssistant 删除（软删）一条待办、计划或记事，与页面删除同一套逻辑。
func DeleteForAssistant(db *gorm.DB, userID, reminderID uint, originClientID string) (AssistantCompleteInfo, error) {
	var item Reminder
	if err := db.Where("id = ? AND user_id = ? AND deleted_at IS NULL", reminderID, userID).First(&item).Error; err != nil {
		return AssistantCompleteInfo{}, err
	}
	if err := deleteReminder(db, userID, reminderID); err != nil {
		return AssistantCompleteInfo{}, err
	}
	publishDataChanged(userID, "reminder", "deleted", reminderID, originClientID)
	return AssistantCompleteInfo{ID: item.ID, Title: item.Title}, nil
}
