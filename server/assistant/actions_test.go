package assistant

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

func TestDetectActionIntent(t *testing.T) {
	cases := []struct {
		text       string
		digest     *digestInput
		wantKind   string
		wantQuery  string
		wantTarget string
	}{
		{"帮我查询还有哪些待办未完成", nil, "query", ActionQueryTodos, ""},
		{"我还有那些待办", nil, "query", ActionQueryTodos, ""},
		{"我还有哪些待办", nil, "query", ActionQueryTodos, ""},
		{"我的提醒", nil, "query", ActionQueryReminders, ""},
		{"我的计划还有什么", nil, "query", ActionQueryPlans, ""},
		{"计划未完成的有哪些", nil, "query", ActionQueryPlans, ""},
		{"查看记事本", nil, "query", ActionQueryNotes, ""},
		{"获取指定时间的记事本", nil, "query", ActionQueryNotes, ""},
		{"获取有哪些提醒我没有点击完成", nil, "query", ActionQueryReminders, ""},
		{"手上还有哪些没做完", nil, "query", ActionQueryReminders, ""},
		{"手上还有哪些没做完", &digestInput{Option: "open"}, "", "", ""},
		{"帮我写这周的周报", nil, "", "", ""},
		{"写今年的年报", nil, "", "", ""},
		{"你好", nil, "", "", ""},
		{"帮我创建一个待办，明天早上九点提醒我吃柳氮黄吡啶这个药", nil, "create", "", ""},
		{"提醒我明天还有开会", nil, "create", "", ""},
		{"明天早上八点我要去买菜，给我建一个计划", nil, "create", "", ""},
		{"记一下：客户尾款两万", nil, "create", "", ""},
		{"帮我把买菜标记为完成", nil, "complete", "", "买菜"},
		{"确认完成吃药", nil, "complete", "", "吃药"},
		{"我做完交电费了", nil, "complete", "", "交电费"},
		{"把明天的开会提醒完成一下", nil, "complete", "", "明天的开会"},
		{"有哪些提醒我没有点击完成", nil, "query", ActionQueryReminders, ""},
	}
	for _, tc := range cases {
		got := detectActionIntent(tc.text, tc.digest)
		if got.Kind != tc.wantKind || got.QueryKind != tc.wantQuery || got.Target != tc.wantTarget {
			t.Errorf("detectActionIntent(%q) = %+v，期望 kind=%q query=%q target=%q", tc.text, got, tc.wantKind, tc.wantQuery, tc.wantTarget)
		}
	}
}

func TestHandleChatQueryActionUsesProvider(t *testing.T) {
	resetPendingActionsForTest()
	t.Cleanup(resetPendingActionsForTest)
	seq, baseURL := stubChat(t, "不应调用模型")
	db := newTestDB(t)
	saveComplete(t, db, baseURL, settingsInput{})

	var gotReq ActionQueryRequest
	prev := setActionProviderForTest(&ActionProvider{
		Query: func(_ *gorm.DB, userID uint, req ActionQueryRequest) (ActionQueryResult, error) {
			gotReq = req
			return ActionQueryResult{
				Kind: req.Kind, Label: "待办（未完成）", Total: 2,
				Items: []ActionQueryItem{
					{ID: 1, Kind: "task", Title: "买菜", Day: "2026-12-24", Clock: "09:00", ListName: "生活"},
					{ID: 2, Kind: "task", Title: "交电费", Day: "2026-12-22", Clock: "23:59", Overdue: true, OverdueDay: 1},
				},
			}, nil
		},
	})
	t.Cleanup(func() { setActionProviderForTest(prev) })

	status, parsed := postJSON(t, handleChat(db), `{"messages":[{"role":"user","content":"帮我查询还有哪些待办未完成"}]}`)
	if status != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（%v）", status, parsed)
	}
	data := dataOf(t, parsed)
	if data["mode"] != "action" {
		t.Fatalf("动作回复 mode 应为 action：%v", data)
	}
	reply := asString(data["reply"])
	for _, want := range []string{"买菜", "交电费", "已逾期 1 天", "标记为完成"} {
		if !strings.Contains(reply, want) {
			t.Fatalf("回复里应包含 %q：\n%s", want, reply)
		}
	}
	if gotReq.Kind != ActionQueryTodos {
		t.Fatalf("Query 请求类别应为 todos，实际 %+v", gotReq)
	}
	if seq.calls != 0 {
		t.Fatalf("数据查询不应调用模型，实际调用 %d 次", seq.calls)
	}
}

func TestHandleChatCompleteNeedsConfirm(t *testing.T) {
	resetPendingActionsForTest()
	t.Cleanup(resetPendingActionsForTest)
	db := newTestDB(t)
	saveComplete(t, db, "http://127.0.0.1:1", settingsInput{})

	completeCalled := 0
	var completedID uint
	prev := setActionProviderForTest(&ActionProvider{
		Query: func(_ *gorm.DB, _ uint, req ActionQueryRequest) (ActionQueryResult, error) {
			return ActionQueryResult{
				Kind: req.Kind, Total: 2,
				Items: []ActionQueryItem{
					{ID: 11, Title: "交电费", Day: "2026-12-22", Clock: "23:59", Overdue: true},
					{ID: 12, Title: "买菜", Day: "2026-12-24", Clock: "09:00"},
				},
			}, nil
		},
		Complete: func(_ *gorm.DB, _ uint, reminderID uint, _ string) (ActionCompleteResult, error) {
			completeCalled++
			completedID = reminderID
			return ActionCompleteResult{ID: reminderID, Title: "买菜"}, nil
		},
	})
	t.Cleanup(func() { setActionProviderForTest(prev) })

	// 第一步：说「把买菜标记完成」只应复述并要确认，不能直接落库。
	status, parsed := postJSON(t, handleChat(db), `{"messages":[{"role":"user","content":"帮我把买菜标记为完成"}]}`)
	if status != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（%v）", status, parsed)
	}
	reply := asString(dataOf(t, parsed)["reply"])
	if !strings.Contains(reply, "确认把它标记为完成吗") || !strings.Contains(reply, "买菜") {
		t.Fatalf("应先复述并询问确认，实际：%s", reply)
	}
	if completeCalled != 0 {
		t.Fatalf("确认前不应执行完成，实际调用 %d 次", completeCalled)
	}

	// 第二步：回复「确认」才执行。
	status, parsed = postJSON(t, handleChat(db), `{"messages":[{"role":"user","content":"确认"}]}`)
	if status != http.StatusOK {
		t.Fatalf("确认期望 200，实际 %d（%v）", status, parsed)
	}
	reply = asString(dataOf(t, parsed)["reply"])
	if completeCalled != 1 || completedID != 12 {
		t.Fatalf("确认后应完成 id=12 一次，实际 calls=%d id=%d", completeCalled, completedID)
	}
	if !strings.Contains(reply, "已把「买菜」标记为完成") {
		t.Fatalf("确认后的回复不对：%s", reply)
	}
}

func TestHandleChatCompleteCancel(t *testing.T) {
	resetPendingActionsForTest()
	t.Cleanup(resetPendingActionsForTest)
	db := newTestDB(t)
	saveComplete(t, db, "http://127.0.0.1:1", settingsInput{})
	completeCalled := 0
	prev := setActionProviderForTest(&ActionProvider{
		Query: func(_ *gorm.DB, _ uint, req ActionQueryRequest) (ActionQueryResult, error) {
			return ActionQueryResult{Kind: req.Kind, Total: 1, Items: []ActionQueryItem{{ID: 5, Title: "买菜"}}}, nil
		},
		Complete: func(_ *gorm.DB, _ uint, _ uint, _ string) (ActionCompleteResult, error) {
			completeCalled++
			return ActionCompleteResult{}, nil
		},
	})
	t.Cleanup(func() { setActionProviderForTest(prev) })

	_, parsed := postJSON(t, handleChat(db), `{"messages":[{"role":"user","content":"帮我把买菜标记为完成"}]}`)
	if !strings.Contains(asString(dataOf(t, parsed)["reply"]), "确认") {
		t.Fatalf("应先问确认：%v", parsed)
	}
	_, parsed = postJSON(t, handleChat(db), `{"messages":[{"role":"user","content":"算了，取消"}]}`)
	if completeCalled != 0 {
		t.Fatalf("取消后不应执行完成，实际 %d", completeCalled)
	}
	if !strings.Contains(asString(dataOf(t, parsed)["reply"]), "已取消") {
		t.Fatalf("取消回复不对：%v", parsed)
	}
}

func TestHandleChatNotesQuery(t *testing.T) {
	resetPendingActionsForTest()
	t.Cleanup(resetPendingActionsForTest)
	db := newTestDB(t)
	saveComplete(t, db, "http://127.0.0.1:1", settingsInput{})
	prev := setActionProviderForTest(&ActionProvider{
		Query: func(_ *gorm.DB, _ uint, req ActionQueryRequest) (ActionQueryResult, error) {
			if req.Kind != ActionQueryNotes {
				t.Fatalf("应为 note 查询，实际 %+v", req)
			}
			if req.Option != "week" {
				t.Fatalf("应把 digest 的时间段传下去，实际 %q", req.Option)
			}
			return ActionQueryResult{
				Kind: ActionQueryNotes, Label: "本周", Total: 1,
				Items: []ActionQueryItem{{ID: 3, Kind: "note", Title: "会议记录", Notes: "讨论了明年的预算", Day: "2026-12-23", Clock: "10:00", ListName: "工作"}},
			}, nil
		},
	})
	t.Cleanup(func() { setActionProviderForTest(prev) })

	body := `{"messages":[{"role":"user","content":"查看记事本"}],"digest":{"option":"week"}}`
	status, parsed := postJSON(t, handleChat(db), body)
	if status != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（%v）", status, parsed)
	}
	reply := asString(dataOf(t, parsed)["reply"])
	if !strings.Contains(reply, "本周 的记事有 1 条") || !strings.Contains(reply, "会议记录") || !strings.Contains(reply, "预算") {
		t.Fatalf("记事回复不对：\n%s", reply)
	}
}

func TestHandleChatCreateNeedsConfirm(t *testing.T) {
	resetPendingActionsForTest()
	t.Cleanup(resetPendingActionsForTest)
	loc := noteLocation()
	tomorrow := time.Now().In(loc).AddDate(0, 0, 1)
	dateStr := tomorrow.Format("2006-01-02")
	captureJSON := fmt.Sprintf(`{"type":"todo","title":"吃药","notes":"饭后吃柳氮黄吡啶","date":"%s","time":"09:00","repeat":"none"}`, dateStr)
	seq, baseURL := stubChat(t, captureJSON)
	db := newTestDB(t)
	saveComplete(t, db, baseURL, settingsInput{})

	createCalled := 0
	var created ActionCreateRequest
	prev := setActionProviderForTest(&ActionProvider{
		Query: func(_ *gorm.DB, _ uint, req ActionQueryRequest) (ActionQueryResult, error) {
			return ActionQueryResult{Kind: req.Kind}, nil
		},
		Create: func(_ *gorm.DB, _ uint, in ActionCreateRequest, _ string) (ActionCreateResult, error) {
			createCalled++
			created = in
			return ActionCreateResult{ID: 99, Type: in.Type, Title: in.Title, StartAt: in.StartAt}, nil
		},
	})
	t.Cleanup(func() { setActionProviderForTest(prev) })

	msg := `{"messages":[{"role":"user","content":"帮我创建一个待办，明天早上九点提醒我吃柳氮黄吡啶这个药"}]}`
	status, parsed := postJSON(t, handleChat(db), msg)
	if status != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（%v）", status, parsed)
	}
	reply := asString(dataOf(t, parsed)["reply"])
	if !strings.Contains(reply, "将创建待办：吃药") || !strings.Contains(reply, dateStr+" 09:00") {
		t.Fatalf("应先复述待办内容并要确认：\n%s", reply)
	}
	if createCalled != 0 {
		t.Fatalf("确认前不应落库，实际调用 %d 次", createCalled)
	}
	if seq.calls != 1 {
		t.Fatalf("整理草稿应只调用一次模型，实际 %d 次", seq.calls)
	}

	// 用户修改时间 → 合并后重新抽取、再确认，仍不落库。
	// 然后回复确认 → 才创建。
	status, parsed = postJSON(t, handleChat(db), `{"messages":[{"role":"user","content":"确认"}]}`)
	if status != http.StatusOK {
		t.Fatalf("确认期望 200，实际 %d（%v）", status, parsed)
	}
	reply = asString(dataOf(t, parsed)["reply"])
	if createCalled != 1 {
		t.Fatalf("确认后应创建一次，实际 %d", createCalled)
	}
	if created.Type != "todo" || created.Title != "吃药" || created.StartAt == nil {
		t.Fatalf("创建参数不对：%+v", created)
	}
	if !strings.Contains(reply, "已创建待办：吃药") {
		t.Fatalf("创建后回复不对：%s", reply)
	}
}

func TestHandleChatCreateMultipleNeedsConfirm(t *testing.T) {
	resetPendingActionsForTest()
	t.Cleanup(resetPendingActionsForTest)
	loc := noteLocation()
	now := time.Now().In(loc)
	day1 := now.AddDate(0, 0, 1).Format("2006-01-02")
	day2 := now.AddDate(0, 0, 2).Format("2006-01-02")
	captureJSON := fmt.Sprintf(`{"items":[
		{"type":"todo","title":"吃药","notes":"早上吃药","date":"%s","time":"09:00","repeat":"none"},
		{"type":"todo","title":"交电费","notes":"交电费","date":"%s","time":"10:00","repeat":"none"},
		{"type":"note","title":"采购清单","notes":"牛奶、鸡蛋","repeat":"none"}
	]}`, day1, day2)
	_, baseURL := stubChat(t, captureJSON)
	db := newTestDB(t)
	saveComplete(t, db, baseURL, settingsInput{})

	var created []ActionCreateRequest
	prev := setActionProviderForTest(&ActionProvider{
		Query: func(_ *gorm.DB, _ uint, req ActionQueryRequest) (ActionQueryResult, error) {
			return ActionQueryResult{Kind: req.Kind}, nil
		},
		Create: func(_ *gorm.DB, _ uint, in ActionCreateRequest, _ string) (ActionCreateResult, error) {
			created = append(created, in)
			return ActionCreateResult{ID: uint(100 + len(created)), Type: in.Type, Title: in.Title, StartAt: in.StartAt}, nil
		},
	})
	t.Cleanup(func() { setActionProviderForTest(prev) })

	msg := `{"messages":[{"role":"user","content":"明天九点提醒我吃药，后天十点提醒我交电费，另外记一下采购清单"}]}`
	status, parsed := postJSON(t, handleChat(db), msg)
	if status != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（%v）", status, parsed)
	}
	reply := asString(dataOf(t, parsed)["reply"])
	for _, want := range []string{"将创建以下 3 条记录", "[待办] 吃药", "[待办] 交电费", "[记事] 采购清单"} {
		if !strings.Contains(reply, want) {
			t.Fatalf("批量复述应包含 %q：\n%s", want, reply)
		}
	}
	if len(created) != 0 {
		t.Fatalf("确认前不应创建，实际 %d 条", len(created))
	}

	status, parsed = postJSON(t, handleChat(db), `{"messages":[{"role":"user","content":"确认"}]}`)
	if status != http.StatusOK {
		t.Fatalf("确认期望 200，实际 %d（%v）", status, parsed)
	}
	reply = asString(dataOf(t, parsed)["reply"])
	if len(created) != 3 {
		t.Fatalf("确认后应创建 3 条，实际 %d：%+v", len(created), created)
	}
	if created[0].Title != "吃药" || created[1].Title != "交电费" || created[2].Type != "note" {
		t.Fatalf("创建顺序/类型不对：%+v", created)
	}
	if !strings.Contains(reply, "已全部创建 3 条") || !strings.Contains(reply, "已创建待办：吃药") || !strings.Contains(reply, "已保存到记事本：采购清单") {
		t.Fatalf("批量创建回复不对：\n%s", reply)
	}
}

func TestHandleChatCreateMultipleMissingTimeThenComplete(t *testing.T) {
	resetPendingActionsForTest()
	t.Cleanup(resetPendingActionsForTest)
	loc := noteLocation()
	now := time.Now().In(loc)
	day1 := now.AddDate(0, 0, 1).Format("2006-01-02")
	day2 := now.AddDate(0, 0, 2).Format("2006-01-02")
	firstReply := fmt.Sprintf(`{"items":[
		{"type":"todo","title":"买菜","date":"%s","time":"09:00"},
		{"type":"todo","title":"交电费","date":"%s","time":""}
	]}`, day1, day2)
	secondReply := fmt.Sprintf(`{"items":[
		{"type":"todo","title":"买菜","date":"%s","time":"09:00"},
		{"type":"todo","title":"交电费","date":"%s","time":"10:00"}
	]}`, day1, day2)
	seq, baseURL := stubChat(t, firstReply, secondReply)
	db := newTestDB(t)
	saveComplete(t, db, baseURL, settingsInput{})
	created := 0
	prev := setActionProviderForTest(&ActionProvider{
		Query: func(_ *gorm.DB, _ uint, req ActionQueryRequest) (ActionQueryResult, error) {
			return ActionQueryResult{Kind: req.Kind}, nil
		},
		Create: func(_ *gorm.DB, _ uint, in ActionCreateRequest, _ string) (ActionCreateResult, error) {
			created++
			return ActionCreateResult{ID: uint(created), Type: in.Type, Title: in.Title, StartAt: in.StartAt}, nil
		},
	})
	t.Cleanup(func() { setActionProviderForTest(prev) })

	_, parsed := postJSON(t, handleChat(db), `{"messages":[{"role":"user","content":"明天提醒我买菜和交电费"}]}`)
	reply := asString(dataOf(t, parsed)["reply"])
	if !strings.Contains(reply, "有 1 条记录还缺时间") || !strings.Contains(reply, "交电费") {
		t.Fatalf("缺时间时应指出是哪条：\n%s", reply)
	}
	if created != 0 {
		t.Fatalf("缺时间时不能创建，实际 %d", created)
	}
	if seq.calls != 1 {
		t.Fatalf("第一次整理应调用模型 1 次，实际 %d", seq.calls)
	}
	// 补充时间 → 合并重抽（第二次调用模型），再复述确认，仍不落库
	_, parsed = postJSON(t, handleChat(db), `{"messages":[{"role":"user","content":"交电费明天上午十点"}]}`)
	reply = asString(dataOf(t, parsed)["reply"])
	if seq.calls != 2 {
		t.Fatalf("补充信息后应重新调用模型，实际 %d 次", seq.calls)
	}
	if !strings.Contains(reply, "将创建以下 2 条记录") || !strings.Contains(reply, "交电费") {
		t.Fatalf("补齐后应复述全部条目：\n%s", reply)
	}
	// 第二次请求应带上上一版草稿（items）让模型合并
	if len(seq.bodies) < 2 || len(seq.bodies[1].Messages) == 0 || !strings.Contains(seq.bodies[1].Messages[0].Content, "上一版草稿") {
		t.Fatalf("补充时应把上一版草稿作为 hint 发给模型")
	}
	if created != 0 {
		t.Fatalf("确认前不能创建，实际 %d", created)
	}
	_, parsed = postJSON(t, handleChat(db), `{"messages":[{"role":"user","content":"确认"}]}`)
	if created != 2 || !strings.Contains(asString(dataOf(t, parsed)["reply"]), "已全部创建 2 条") {
		t.Fatalf("确认后应创建 2 条：created=%d reply=%v", created, parsed)
	}
}

func TestHandleChatMixedRepeatsAsksOnlyForMissingClock(t *testing.T) {
	resetPendingActionsForTest()
	t.Cleanup(resetPendingActionsForTest)
	initialReply := `{"items":[
		{"type":"todo","title":"吃药","notes":"每天早上九点五分提醒我吃药","date":"","time":"09:50","repeat":"none"},
		{"type":"todo","title":"联系下一期授课人","notes":"每周一提醒我应知应会联系下一期授课人","date":"","time":"","repeat":"none"},
		{"type":"todo","title":"吃药","notes":"每天晚上七点提醒我吃药","date":"","time":"19:00","repeat":"none"}
	]}`
	_, baseURL := stubChat(t, initialReply)
	db := newTestDB(t)
	saveComplete(t, db, baseURL, settingsInput{})
	prev := setActionProviderForTest(&ActionProvider{
		Query: func(_ *gorm.DB, _ uint, req ActionQueryRequest) (ActionQueryResult, error) {
			return ActionQueryResult{Kind: req.Kind}, nil
		},
		Create: func(_ *gorm.DB, _ uint, in ActionCreateRequest, _ string) (ActionCreateResult, error) {
			return ActionCreateResult{ID: 1, Type: in.Type, Title: in.Title, StartAt: in.StartAt}, nil
		},
	})
	t.Cleanup(func() { setActionProviderForTest(prev) })

	msg := `{"messages":[{"role":"user","content":"帮我创建待办，1.每天早上九点五分提醒我吃药，2.每周一提醒我应知应会联系下一期授课人，3.每天晚上七点提醒我吃药"}]}`
	status, parsed := postJSON(t, handleChat(db), msg)
	if status != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（%v）", status, parsed)
	}
	reply := asString(dataOf(t, parsed)["reply"])
	for _, want := range []string{"有 1 条记录还缺时间", "联系下一期授课人（每周一，还缺具体几点）", "其余 2 条已经整理好了"} {
		if !strings.Contains(reply, want) {
			t.Fatalf("回复应包含 %q：\n%s", want, reply)
		}
	}
	if strings.Contains(reply, "已经过了") {
		t.Fatalf("每日重复任务不应被当成已过期一次性任务：\n%s", reply)
	}
	if strings.Contains(reply, "[待办] 吃药") {
		t.Fatalf("已经识别出每天 09:05 和 19:00 的吃药不应再被追问：\n%s", reply)
	}
}

func TestHandleChatClarificationSendsOnlyLatestAndReadableHint(t *testing.T) {
	resetPendingActionsForTest()
	t.Cleanup(resetPendingActionsForTest)
	initialReply := `{"items":[
		{"type":"todo","title":"吃药","date":"","time":"09:50","repeat":"none"},
		{"type":"todo","title":"联系下一期授课人","date":"","time":"","repeat":"none"},
		{"type":"todo","title":"吃药","date":"","time":"19:00","repeat":"none"}
	]}`
	secondReply := `{"items":[
		{"type":"todo","title":"吃药","date":"","time":"09:05","repeat":"daily"},
		{"type":"todo","title":"联系下一期授课人","date":"","time":"09:00","repeat":"weekly"},
		{"type":"todo","title":"吃药","date":"","time":"19:00","repeat":"daily"}
	]}`
	seq, baseURL := stubChat(t, initialReply, secondReply)
	db := newTestDB(t)
	saveComplete(t, db, baseURL, settingsInput{})
	var created []ActionCreateRequest
	prev := setActionProviderForTest(&ActionProvider{
		Query: func(_ *gorm.DB, _ uint, req ActionQueryRequest) (ActionQueryResult, error) {
			return ActionQueryResult{Kind: req.Kind}, nil
		},
		Create: func(_ *gorm.DB, _ uint, in ActionCreateRequest, _ string) (ActionCreateResult, error) {
			created = append(created, in)
			return ActionCreateResult{ID: uint(len(created)), Type: in.Type, Title: in.Title, StartAt: in.StartAt}, nil
		},
	})
	t.Cleanup(func() { setActionProviderForTest(prev) })

	original := "帮我创建待办，1.每天早上九点五分提醒我吃药，2.每周一提醒我应知应会联系下一期授课人，3.每天晚上七点提醒我吃药"
	_, parsed := postJSON(t, handleChat(db), fmt.Sprintf(`{"messages":[{"role":"user","content":%q}]}`, original))
	if reply := asString(dataOf(t, parsed)["reply"]); !strings.Contains(reply, "有 1 条记录还缺时间") {
		t.Fatalf("第一次应只追问缺几点的条目：\n%s", reply)
	}
	clarify := "吃药是每天早上九点五分重复提醒，联系应知应会下一期授课人需要每周一上午九点提醒我"
	_, parsed = postJSON(t, handleChat(db), fmt.Sprintf(`{"messages":[{"role":"user","content":%q}]}`, clarify))
	reply := asString(dataOf(t, parsed)["reply"])
	for _, want := range []string{
		"将创建以下 3 条记录",
		"[待办] 吃药 — 提醒时间：",
		"重复：每天",
		"[待办] 联系下一期授课人 — 提醒时间：",
		"重复：每周一",
	} {
		if !strings.Contains(reply, want) {
			t.Fatalf("确认文案应包含 %q：\n%s", want, reply)
		}
	}
	if len(seq.bodies) < 2 {
		t.Fatalf("应调用模型两次，实际 %d", len(seq.bodies))
	}
	sys := seq.bodies[1].Messages[0].Content
	if !strings.Contains(sys, "上一版草稿") || !strings.Contains(sys, "[1] 待办 标题：吃药") || !strings.Contains(sys, "repeat=weekly") {
		t.Fatalf("第二次请求应带可读的编号草稿：\n%s", sys)
	}
	user := seq.bodies[1].Messages[1].Content
	if !strings.Contains(user, clarify) {
		t.Fatalf("第二次请求应包含用户最新补充：\n%s", user)
	}
	if strings.Contains(user, "帮我创建待办") {
		t.Fatalf("补充阶段不应再把最初整段原文拼进 user 消息：\n%s", user)
	}
	if len(created) != 0 {
		t.Fatalf("确认前不能创建，实际 %d 条", len(created))
	}
}

// 确保 json 包被使用（stub 捕获 chatRequest 时用的辅助场景）。
var _ = json.Marshal
