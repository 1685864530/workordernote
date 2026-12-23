package reminder

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// assistantActionFixture 造一组：待办未完成（含逾期）、计划未完成、已完成的、记事。
func assistantActionFixture(t *testing.T) (uint, time.Time, List) {
	t.Helper()
	loc := shanghai()
	now := time.Now().In(loc)
	const userID = 77
	list := seedWorkList(t, userID, "生活", "blue")
	at := func(offset time.Duration) *time.Time {
		v := now.Add(offset)
		return &v
	}
	// 未完成待办：今天晚些时候到期
	seedWorkReminder(t, userID, list.ID, "买菜", KindTask, at(3*time.Hour), nil)
	// 未完成待办：逾期
	seedWorkReminder(t, userID, list.ID, "交电费", KindTask, at(-25*time.Hour), nil)
	// 计划：明天 10:00–12:00
	tomorrow := now.AddDate(0, 0, 1)
	planStart := time.Date(tomorrow.Year(), tomorrow.Month(), tomorrow.Day(), 10, 0, 0, 0, loc)
	planEnd := planStart.Add(2 * time.Hour)
	if err := appDB.Create(&Reminder{
		UserID: userID, ListID: list.ID, Title: "年度体检", Kind: KindTask,
		StartAt: &planStart, EndAt: &planEnd, RepeatRule: "none",
	}).Error; err != nil {
		t.Fatal(err)
	}
	// 已完成的待办：不应出现在未完成里
	seedWorkReminder(t, userID, list.ID, "已办完的事", KindTask, at(-2*time.Hour), at(-time.Hour))
	// 记事：刚才写的（标题里带关键词，正文也有）
	noteAt := now.Add(-1 * time.Hour)
	seedWorkReminder(t, userID, list.ID, "会议记录", KindNote, nil, &noteAt)
	var note Reminder
	if err := appDB.Where("user_id = ? AND title = ?", userID, "会议记录").First(&note).Error; err != nil {
		t.Fatal(err)
	}
	if err := appDB.Model(&note).Update("notes", "讨论了明年的计划与预算").Error; err != nil {
		t.Fatal(err)
	}
	return userID, now, list
}

func TestQueryForAssistantTasks(t *testing.T) {
	cleanup := testDB(t)
	defer cleanup()
	userID, now, _ := assistantActionFixture(t)

	todos, err := QueryForAssistant(appDB, userID, AssistantQueryOptions{Kind: "todos"}, now)
	if err != nil {
		t.Fatal(err)
	}
	titles := map[string]AssistantQueryItem{}
	for _, it := range todos.Items {
		titles[it.Title] = it
	}
	if titles["买菜"].Title == "" || titles["交电费"].Title == "" {
		t.Fatalf("待办未完成应包含 买菜/交电费，实际：%+v", todos.Items)
	}
	if _, ok := titles["已办完的事"]; ok {
		t.Fatalf("已完成的不应出现在未完成待办里：%+v", todos.Items)
	}
	if !titles["交电费"].Overdue {
		t.Fatalf("交电费应标为逾期：%+v", titles["交电费"])
	}
	if titles["交电费"].ListName != "生活" {
		t.Fatalf("应带上清单名，实际 %q", titles["交电费"].ListName)
	}

	plans, err := QueryForAssistant(appDB, userID, AssistantQueryOptions{Kind: "plans"}, now)
	if err != nil {
		t.Fatal(err)
	}
	foundPlan := false
	for _, it := range plans.Items {
		if it.Title == "年度体检" {
			foundPlan = true
			if it.Day != planDay(now) || it.Clock != "10:00" || it.EndClock != "12:00" {
				t.Fatalf("计划时间展示不对：%+v", it)
			}
		}
	}
	if !foundPlan {
		t.Fatalf("计划未完成应包含 年度体检，实际：%+v", plans.Items)
	}

	all, err := QueryForAssistant(appDB, userID, AssistantQueryOptions{Kind: "reminders"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if all.Total < 3 {
		t.Fatalf("未完成提醒应至少 3 条，实际 %d：%+v", all.Total, all.Items)
	}
	for _, it := range all.Items {
		if it.Kind == KindNote || it.Title == "已办完的事" {
			t.Fatalf("未完成提醒不应含记事/已完成：+%v", it)
		}
	}
}

func planDay(now time.Time) string {
	return now.AddDate(0, 0, 1).Format("2006-01-02")
}

func TestQueryForAssistantNotes(t *testing.T) {
	cleanup := testDB(t)
	defer cleanup()
	userID, now, _ := assistantActionFixture(t)

	res, err := QueryForAssistant(appDB, userID, AssistantQueryOptions{Kind: "notes"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if res.Total != 1 || len(res.Items) != 1 {
		t.Fatalf("应有 1 条记事，实际 %+v", res)
	}
	if res.Items[0].Title != "会议记录" || !strings.Contains(res.Items[0].Notes, "预算") {
		t.Fatalf("记事内容不对：%+v", res.Items[0])
	}
	if res.Label != "最近" {
		t.Fatalf("不指定时间应是最近记事，实际 label=%q", res.Label)
	}

	// 用自然语言指定今天
	today, err := QueryForAssistant(appDB, userID, AssistantQueryOptions{Kind: "notes", Text: "看看今天的记事"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if today.Total != 1 {
		t.Fatalf("今天的记事应有 1 条，实际 %+v", today)
	}
	// 关键词命中正文
	kw, err := QueryForAssistant(appDB, userID, AssistantQueryOptions{Kind: "notes", Keyword: "预算"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if kw.Total != 1 {
		t.Fatalf("关键词搜正文应命中 1 条，实际 %+v", kw)
	}
	// 指定「某一天」：今天能搜到，昨天搜不到
	md := fmt.Sprintf("%d月%d日的记事", int(now.Month()), now.Day())
	single, err := QueryForAssistant(appDB, userID, AssistantQueryOptions{Kind: "notes", Text: md}, now)
	if err != nil {
		t.Fatal(err)
	}
	if single.Total != 1 {
		t.Fatalf("%s 应命中今天的记事，实际 %+v", md, single)
	}
	y := now.AddDate(0, 0, -1)
	ymd := fmt.Sprintf("%d月%d日的记事", int(y.Month()), y.Day())
	singleY, err := QueryForAssistant(appDB, userID, AssistantQueryOptions{Kind: "notes", Text: ymd}, now)
	if err != nil {
		t.Fatal(err)
	}
	if singleY.Total != 0 {
		t.Fatalf("%s 不应有记事，实际 %+v", ymd, singleY)
	}
	// 「指定时间」但没给时间 → 要求先说明时间
	ask, err := QueryForAssistant(appDB, userID, AssistantQueryOptions{Kind: "notes", Text: "获取指定时间的记事本"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if !ask.NeedsRange {
		t.Fatalf("没给具体时间时应有 NeedsRange：%+v", ask)
	}
}

func TestCompleteForAssistant(t *testing.T) {
	cleanup := testDB(t)
	defer cleanup()
	userID, _, _ := assistantActionFixture(t)
	var row Reminder
	if err := appDB.Where("user_id = ? AND title = ?", userID, "买菜").First(&row).Error; err != nil {
		t.Fatal(err)
	}
	info, err := CompleteForAssistant(appDB, userID, row.ID, "test-client")
	if err != nil {
		t.Fatal(err)
	}
	if info.Title != "买菜" || info.Repeating {
		t.Fatalf("完成结果不对：%+v", info)
	}
	var after Reminder
	if err := appDB.First(&after, row.ID).Error; err != nil {
		t.Fatal(err)
	}
	if after.CompletedAt == nil {
		t.Fatalf("完成后 completed_at 应写入")
	}
	// 再完成一次应报错
	if _, err := CompleteForAssistant(appDB, userID, row.ID, "test-client"); err == nil {
		t.Fatalf("重复完成应报错")
	}
	// 别人的任务不能完成
	var other Reminder
	if err := appDB.Where("user_id = ? AND title = ?", userID, "交电费").First(&other).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := CompleteForAssistant(appDB, userID+1, other.ID, "test-client"); err == nil {
		t.Fatalf("不能完成别人的任务")
	}
}

func TestCreateForAssistant(t *testing.T) {
	cleanup := testDB(t)
	defer cleanup()
	const userID = 78
	loc := shanghai()
	due := time.Date(2026, 12, 24, 9, 0, 0, 0, loc)
	todo, err := CreateForAssistant(appDB, userID, AssistantCreateInput{
		Type: "todo", Title: "吃药", Notes: "饭后吃", RepeatRule: "none", StartAt: &due,
	}, "test-client")
	if err != nil {
		t.Fatal(err)
	}
	if todo.ID == 0 || todo.Type != "todo" {
		t.Fatalf("创建待办结果不对：%+v", todo)
	}
	start := time.Date(2026, 12, 25, 8, 0, 0, 0, loc)
	end := time.Date(2026, 12, 25, 10, 0, 0, 0, loc)
	plan, err := CreateForAssistant(appDB, userID, AssistantCreateInput{
		Type: "plan", Title: "买菜计划", StartAt: &start, EndAt: &end,
	}, "test-client")
	if err != nil {
		t.Fatal(err)
	}
	if plan.ID == 0 || plan.Type != "plan" {
		t.Fatalf("创建计划结果不对：%+v", plan)
	}
	note, err := CreateForAssistant(appDB, userID, AssistantCreateInput{
		Type: "note", Title: "随手记", Notes: "一点内容",
	}, "test-client")
	if err != nil {
		t.Fatal(err)
	}
	if note.ID == 0 || note.Type != "note" {
		t.Fatalf("创建记事结果不对：%+v", note)
	}
	var count int64
	if err := appDB.Model(&Reminder{}).Where("user_id = ? AND deleted_at IS NULL", userID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 3 {
		t.Fatalf("应落库 3 条，实际 %d", count)
	}
	if _, err := CreateForAssistant(appDB, userID, AssistantCreateInput{Type: "todo", Title: "没时间"}, "c"); err == nil {
		t.Fatalf("待办缺时间应报错")
	}
	if _, err := CreateForAssistant(appDB, userID, AssistantCreateInput{Type: "card", Title: "不支持"}, "c"); err == nil {
		t.Fatalf("不支持的模块应拒绝")
	}
}
