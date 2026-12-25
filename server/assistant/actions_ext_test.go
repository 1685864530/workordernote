package assistant

import (
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

func TestDetectMaintenanceIntents(t *testing.T) {
	cases := []struct {
		text       string
		wantKind   string
		wantTarget string
		wantTime   string
	}{
		{"把买菜改到明天下午三点", "update", "买菜", "明天下午三点"},
		{"把第2条推迟一小时", "update", "第2条", "一小时"},
		{"删掉第2条", "delete", "第2条", ""},
		{"把吃药删除", "delete", "吃药", ""},
		{"跳过吃药", "skip", "吃药", ""},
		{"把第2条跳过本次", "skip", "第2条", ""},
		{"今天有什么安排", "query", "", ""},
		{"把明天的开会提醒完成一下", "complete", "明天的开会", ""},
	}
	for _, tc := range cases {
		got := detectActionIntent(tc.text, nil)
		if got.Kind != tc.wantKind || got.Target != tc.wantTarget || got.TimeExpr != tc.wantTime {
			t.Errorf("detectActionIntent(%q) = %+v，期望 kind=%q target=%q time=%q", tc.text, got, tc.wantKind, tc.wantTarget, tc.wantTime)
		}
	}
}

func TestParseAssistantTargetTime(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	now := time.Date(2026, 12, 25, 9, 0, 0, 0, loc) // 周五
	old := time.Date(2026, 12, 25, 10, 0, 0, 0, loc)
	cases := []struct {
		expr string
		want string
	}{
		{"明天下午三点", "2026-12-26 15:00"},
		{"推迟一小时", "2026-12-25 11:00"},
		{"延后半小时", "2026-12-25 10:30"},
		{"提前10分钟", "2026-12-25 09:50"},
		{"下周一上午九点", "2026-12-28 09:00"},
		{"明天", "2026-12-26 10:00"},
		{"2026年12月30日 8:30", "2026-12-30 08:30"},
	}
	for _, tc := range cases {
		got, ok := parseAssistantTargetTime(tc.expr, &old, now, loc)
		if !ok || got.Format("2006-01-02 15:04") != tc.want {
			t.Errorf("parseAssistantTargetTime(%q) = %v ok=%v，期望 %s", tc.expr, got, ok, tc.want)
		}
	}
	if _, ok := parseAssistantTargetTime("随便吧", &old, now, loc); ok {
		t.Errorf("无法解析的时间应返回 false")
	}
}

func TestExtractAssistantNoteKeyword(t *testing.T) {
	cases := map[string]string{
		"查一下记事里关于预算的": "预算",
		"找找记事本里报销":    "报销",
		"查看记事本":       "",
		"查一下记事里包含合同的": "合同",
	}
	for text, want := range cases {
		if got := extractAssistantNoteKeyword(text); got != want {
			t.Errorf("extractAssistantNoteKeyword(%q) = %q，期望 %q", text, got, want)
		}
	}
}

func TestQueryContextOrdinalComplete(t *testing.T) {
	resetPendingActionsForTest()
	t.Cleanup(resetPendingActionsForTest)
	db := newTestDB(t)
	saveComplete(t, db, "http://127.0.0.1:1", settingsInput{})
	completedID := uint(0)
	prev := setActionProviderForTest(&ActionProvider{
		Query: func(_ *gorm.DB, _ uint, req ActionQueryRequest) (ActionQueryResult, error) {
			return ActionQueryResult{Kind: req.Kind, Total: 2, Items: []ActionQueryItem{
				{ID: 11, Kind: "task", Title: "交电费", Day: "2026-12-22", Clock: "23:59", Overdue: true},
				{ID: 12, Kind: "task", Title: "买菜", Day: "2026-12-24", Clock: "09:00"},
			}}, nil
		},
		Complete: func(_ *gorm.DB, _ uint, id uint, _ string) (ActionCompleteResult, error) {
			completedID = id
			return ActionCompleteResult{ID: id, Title: "买菜"}, nil
		},
	})
	t.Cleanup(func() { setActionProviderForTest(prev) })

	postJSON(t, handleChat(db), `{"messages":[{"role":"user","content":"帮我查询还有哪些待办未完成"}]}`)
	_, parsed := postJSON(t, handleChat(db), `{"messages":[{"role":"user","content":"把第2条标记为完成"}]}`)
	if !strings.Contains(asString(dataOf(t, parsed)["reply"]), "买菜") {
		t.Fatalf("第 2 条应对应查询列表里的买菜：%v", parsed)
	}
	_, parsed = postJSON(t, handleChat(db), `{"messages":[{"role":"user","content":"确认"}]}`)
	if completedID != 12 {
		t.Fatalf("确认后应完成 id=12，实际 %d", completedID)
	}
}

func TestQueryContextOrdinalDelete(t *testing.T) {
	resetPendingActionsForTest()
	t.Cleanup(resetPendingActionsForTest)
	db := newTestDB(t)
	saveComplete(t, db, "http://127.0.0.1:1", settingsInput{})
	deletedID := uint(0)
	prev := setActionProviderForTest(&ActionProvider{
		Query: func(_ *gorm.DB, _ uint, req ActionQueryRequest) (ActionQueryResult, error) {
			return ActionQueryResult{Kind: req.Kind, Total: 2, Items: []ActionQueryItem{
				{ID: 11, Kind: "task", Title: "交电费", Day: "2026-12-22", Clock: "23:59"},
				{ID: 12, Kind: "task", Title: "买菜", Day: "2026-12-24", Clock: "09:00"},
			}}, nil
		},
		Delete: func(_ *gorm.DB, _ uint, id uint, _ string) (ActionDeleteResult, error) {
			deletedID = id
			return ActionDeleteResult{ID: id, Title: "交电费"}, nil
		},
	})
	t.Cleanup(func() { setActionProviderForTest(prev) })

	postJSON(t, handleChat(db), `{"messages":[{"role":"user","content":"查看未完成待办"}]}`)
	_, parsed := postJSON(t, handleChat(db), `{"messages":[{"role":"user","content":"删掉第1条"}]}`)
	reply := asString(dataOf(t, parsed)["reply"])
	if !strings.Contains(reply, "交电费") || !strings.Contains(reply, "确认删除") {
		t.Fatalf("删除前应先复述确认：%s", reply)
	}
	if deletedID != 0 {
		t.Fatalf("确认前不应删除")
	}
	postJSON(t, handleChat(db), `{"messages":[{"role":"user","content":"确认"}]}`)
	if deletedID != 11 {
		t.Fatalf("确认后应删除 id=11，实际 %d", deletedID)
	}
}

func TestUpdateAndSkipFlowsNeedConfirm(t *testing.T) {
	resetPendingActionsForTest()
	t.Cleanup(resetPendingActionsForTest)
	db := newTestDB(t)
	saveComplete(t, db, "http://127.0.0.1:1", settingsInput{})
	var gotReq ActionUpdateRequest
	updateCalls := 0
	prev := setActionProviderForTest(&ActionProvider{
		Query: func(_ *gorm.DB, _ uint, req ActionQueryRequest) (ActionQueryResult, error) {
			return ActionQueryResult{Kind: req.Kind, Total: 2, Items: []ActionQueryItem{
				{ID: 31, Kind: "task", Title: "吃药", RepeatRule: "daily", Day: "2026-12-26", Clock: "09:00"},
				{ID: 32, Kind: "task", Title: "买菜", Day: "2026-12-26", Clock: "10:00"},
			}}, nil
		},
		Update: func(_ *gorm.DB, _ uint, in ActionUpdateRequest, _ string) (ActionUpdateResult, error) {
			updateCalls++
			gotReq = in
			when := in.TargetAt
			return ActionUpdateResult{ID: in.ID, Title: "买菜", StartAt: when, DueAt: when}, nil
		},
	})
	t.Cleanup(func() { setActionProviderForTest(prev) })

	// 改期：先复述，确认后才执行。
	_, parsed := postJSON(t, handleChat(db), `{"messages":[{"role":"user","content":"把买菜改到明天下午三点"}]}`)
	reply := asString(dataOf(t, parsed)["reply"])
	if !strings.Contains(reply, "买菜") || !strings.Contains(reply, "15:00") || !strings.Contains(reply, "确认吗") {
		t.Fatalf("改期应先复述目标时间和确认：%s", reply)
	}
	if updateCalls != 0 {
		t.Fatalf("确认前不应改期")
	}
	postJSON(t, handleChat(db), `{"messages":[{"role":"user","content":"确认"}]}`)
	if updateCalls != 1 || gotReq.ID != 32 || gotReq.TargetAt == nil || gotReq.TargetAt.Hour() != 15 {
		t.Fatalf("确认后改期参数不对：calls=%d req=%+v", updateCalls, gotReq)
	}

	// 跳过重复任务本次：同样需要确认。
	updateCalls = 0
	gotReq = ActionUpdateRequest{}
	_, parsed = postJSON(t, handleChat(db), `{"messages":[{"role":"user","content":"跳过吃药本次"}]}`)
	reply = asString(dataOf(t, parsed)["reply"])
	if !strings.Contains(reply, "跳过") || !strings.Contains(reply, "确认吗") {
		t.Fatalf("跳过本次应先确认：%s", reply)
	}
	postJSON(t, handleChat(db), `{"messages":[{"role":"user","content":"确认"}]}`)
	if updateCalls != 1 || gotReq.ID != 31 || !gotReq.Skip {
		t.Fatalf("确认后应以 skip 调用 id=31：calls=%d req=%+v", updateCalls, gotReq)
	}
}

func TestDeleteCancelDoesNothing(t *testing.T) {
	resetPendingActionsForTest()
	t.Cleanup(resetPendingActionsForTest)
	db := newTestDB(t)
	saveComplete(t, db, "http://127.0.0.1:1", settingsInput{})
	deleteCalls := 0
	prev := setActionProviderForTest(&ActionProvider{
		Query: func(_ *gorm.DB, _ uint, req ActionQueryRequest) (ActionQueryResult, error) {
			return ActionQueryResult{Kind: req.Kind, Total: 1, Items: []ActionQueryItem{{ID: 41, Kind: "task", Title: "交电费", Day: "2026-12-26", Clock: "09:00"}}}, nil
		},
		Delete: func(_ *gorm.DB, _ uint, _ uint, _ string) (ActionDeleteResult, error) {
			deleteCalls++
			return ActionDeleteResult{}, nil
		},
	})
	t.Cleanup(func() { setActionProviderForTest(prev) })

	postJSON(t, handleChat(db), `{"messages":[{"role":"user","content":"删掉交电费"}]}`)
	_, parsed := postJSON(t, handleChat(db), `{"messages":[{"role":"user","content":"取消"}]}`)
	if deleteCalls != 0 || !strings.Contains(asString(dataOf(t, parsed)["reply"]), "不会删除") {
		t.Fatalf("取消后不应删除：calls=%d parsed=%v", deleteCalls, parsed)
	}
}
