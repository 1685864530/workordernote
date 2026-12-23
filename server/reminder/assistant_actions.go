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
	view := "all"
	label := "未完成提醒"
	switch kind {
	case assistantQueryKindTodos:
		view = "today"
		label = "待办（未完成）"
	case assistantQueryKindPlans:
		view = "planned"
		label = "计划（未完成）"
	}
	var listIDs []uint
	if opts.ListID > 0 {
		listIDs = []uint{opts.ListID}
	}
	rows, err := listReminders(db, userID, view, strings.TrimSpace(opts.Keyword), listIDs, false, "", "", "")
	if err != nil {
		return AssistantQueryResult{}, err
	}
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
	loc := now.Location()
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
		item, err := createReminder(db, userID, SaveReminderInput{
			Title: title, Notes: notes, Kind: KindTask,
			DueAt: &due, RepeatRule: repeat, Channels: []string{ChannelInApp},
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
		input := SaveReminderInput{
			Title: title, Notes: notes, Kind: KindTask,
			StartAt: &start, RepeatRule: repeat, Channels: []string{ChannelInApp},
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
