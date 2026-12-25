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

func TestCreateForAssistantUsesBoundChannels(t *testing.T) {
	cleanup := testDB(t)
	defer cleanup()
	const userID = 79
	loc := shanghai()
	due := time.Now().In(loc).Add(2 * time.Hour)
	for _, b := range []ChannelBinding{
		{UserID: userID, Channel: ChannelEmail, Target: "a@b.com", TargetMasked: "a***@b.com", Status: "active"},
		{UserID: userID, Channel: ChannelQQ, Target: "openid-1", TargetMasked: "QQ 用户", Status: "active"},
		{UserID: userID, Channel: ChannelFeishu, Target: "open-2", TargetMasked: "飞书", Status: "disabled"},
	} {
		if err := appDB.Create(&b).Error; err != nil {
			t.Fatal(err)
		}
	}
	info, err := CreateForAssistant(appDB, userID, AssistantCreateInput{
		Type: "todo", Title: "吃药", RepeatRule: "none", StartAt: &due,
	}, "test-client")
	if err != nil {
		t.Fatal(err)
	}
	dto, err := getReminder(appDB, userID, info.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, ch := range dto.Channels {
		got[ch] = true
	}
	for _, want := range []string{ChannelInApp, ChannelEmail, ChannelQQ} {
		if !got[want] {
			t.Errorf("AI 创建的待办应包含渠道 %s，实际 %v", want, dto.Channels)
		}
	}
	if got[ChannelFeishu] {
		t.Errorf("未启用的飞书绑定不应加入渠道：%v", dto.Channels)
	}
}

func TestUpdateSkipAndDeleteForAssistant(t *testing.T) {
	cleanup := testDB(t)
	defer cleanup()
	const userID = 80
	loc := shanghai()
	now := time.Now().In(loc)
	due := time.Date(now.Year(), now.Month(), now.Day(), 9, 0, 0, 0, loc).AddDate(0, 0, 1)
	info, err := CreateForAssistant(appDB, userID, AssistantCreateInput{
		Type: "todo", Title: "吃药", Notes: "饭后", RepeatRule: "daily", StartAt: &due,
	}, "test-client")
	if err != nil {
		t.Fatal(err)
	}
	target := due.Add(3 * time.Hour)
	upd, err := UpdateForAssistant(appDB, userID, AssistantUpdateInput{ID: info.ID, TargetAt: &target}, "test-client")
	if err != nil {
		t.Fatal(err)
	}
	if upd.Title != "吃药" || upd.DueAt == nil || !upd.DueAt.Equal(target) || upd.RepeatRule != "daily" {
		t.Fatalf("改期结果不对：%+v", upd)
	}
	dto, err := getReminder(appDB, userID, info.ID)
	if err != nil {
		t.Fatal(err)
	}
	if dto.Notes != "饭后" || dto.Title != "吃药" {
		t.Fatalf("改期不应丢失备注/标题：%+v", dto)
	}
	oldDue := *upd.DueAt
	skip, err := UpdateForAssistant(appDB, userID, AssistantUpdateInput{ID: info.ID, Skip: true}, "test-client")
	if err != nil {
		t.Fatal(err)
	}
	if !skip.Skipped || skip.DueAt == nil || !skip.DueAt.After(oldDue) || skip.DueAt.Sub(oldDue) != 24*time.Hour {
		t.Fatalf("跳过本次应顺延到下一次：old=%v skip=%+v", oldDue, skip)
	}
	if _, err := DeleteForAssistant(appDB, userID, info.ID, "test-client"); err != nil {
		t.Fatal(err)
	}
	if _, err := getReminder(appDB, userID, info.ID); err == nil {
		t.Fatalf("删除后不应再查到该记录")
	}
}

func TestAssistantTaskQueryFilter(t *testing.T) {
	loc := shanghai()
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, loc) // 周五
	cases := []struct {
		text    string
		wantAny bool
		all     bool
		overdue bool
		from    string
		to      string
	}{
		{"今天有什么安排", true, false, false, "2026-12-25", "2026-12-26"},
		{"明天有哪些提醒", true, false, false, "2026-12-26", "2026-12-27"},
		{"本周未完成的计划", true, false, false, "2026-12-21", "2026-12-28"},
		{"下周的计划", true, false, false, "2026-12-28", "2027-01-04"},
		{"所有未完成待办", false, true, false, "", ""},
		{"有哪些逾期提醒", true, false, true, "", ""},
	}
	for _, tc := range cases {
		from, to, all, overdue, any := assistantTaskQueryFilter(AssistantQueryOptions{Text: tc.text}, now, loc)
		if any != tc.wantAny || all != tc.all || overdue != tc.overdue {
			t.Errorf("%q flags = any:%v all:%v overdue:%v，期望 %v/%v/%v", tc.text, any, all, overdue, tc.wantAny, tc.all, tc.overdue)
			continue
		}
		gotFrom, gotTo := "", ""
		if from != nil {
			gotFrom = from.Format("2006-01-02")
		}
		if to != nil {
			gotTo = to.Format("2006-01-02")
		}
		if gotFrom != tc.from || gotTo != tc.to {
			t.Errorf("%q 范围 = %s~%s，期望 %s~%s", tc.text, gotFrom, gotTo, tc.from, tc.to)
		}
	}
}

func TestQueryForAssistantAllTodosAndNoteKeyword(t *testing.T) {
	cleanup := testDB(t)
	defer cleanup()
	const userID = 81
	loc := shanghai()
	now := time.Now().In(loc)
	soon := now.Add(2 * 24 * time.Hour)
	far := now.Add(30 * 24 * time.Hour)
	if _, err := CreateForAssistant(appDB, userID, AssistantCreateInput{Type: "todo", Title: "近期待办", RepeatRule: "none", StartAt: &soon}, "c"); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateForAssistant(appDB, userID, AssistantCreateInput{Type: "todo", Title: "远期待办", RepeatRule: "none", StartAt: &far}, "c"); err != nil {
		t.Fatal(err)
	}
	near, err := QueryForAssistant(appDB, userID, AssistantQueryOptions{Kind: "todos"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if near.Total != 1 {
		t.Fatalf("默认待办口径应只包含近 7 天，实际 %d：%+v", near.Total, near.Items)
	}
	all, err := QueryForAssistant(appDB, userID, AssistantQueryOptions{Kind: "todos", Text: "所有未完成待办"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if all.Total != 2 {
		t.Fatalf("「所有未完成待办」应包含全部未完成，实际 %d：%+v", all.Total, all.Items)
	}
	if _, err := CreateNote(appDB, userID, "会议记录", "讨论了明年的预算和合同", "c"); err != nil {
		t.Fatal(err)
	}
	hit, err := QueryForAssistant(appDB, userID, AssistantQueryOptions{Kind: "notes", Keyword: "预算"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if hit.Total != 1 {
		t.Fatalf("记事关键词查询应命中 1 条，实际 %d", hit.Total)
	}
	miss, err := QueryForAssistant(appDB, userID, AssistantQueryOptions{Kind: "notes", Keyword: "不存在的词"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if miss.Total != 0 {
		t.Fatalf("不存在的关键词不应命中，实际 %d", miss.Total)
	}
}
