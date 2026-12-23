package reminder

import (
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

func qqCaptureTestNow() time.Time {
	return time.Date(2026, 12, 23, 14, 30, 0, 0, shanghai())
}

func stubQuickCapture(t *testing.T, fn QuickCaptureHandler) {
	t.Helper()
	resetQQCaptureStateForTest()
	SetQuickCaptureHandler(fn)
	t.Cleanup(resetQQCaptureStateForTest)
}

func countReminders(t *testing.T, db *gorm.DB, userID uint) int64 {
	t.Helper()
	var n int64
	if err := db.Model(&Reminder{}).Where("user_id = ?", userID).Count(&n).Error; err != nil {
		t.Fatalf("count reminders: %v", err)
	}
	return n
}

func TestQQCaptureTodoClarifyThenConfirm(t *testing.T) {
	cleanup := testDB(t)
	defer cleanup()
	now := qqCaptureTestNow()
	stubQuickCapture(t, func(db *gorm.DB, userID uint, text string, hint *QuickCaptureResult) (QuickCaptureResult, error) {
		if strings.Contains(text, "十点") {
			due := time.Date(2026, 12, 24, 10, 0, 0, 0, shanghai())
			return QuickCaptureResult{Type: "todo", Title: "交电费", Notes: text, StartAt: &due, RepeatRule: "none"}, nil
		}
		return QuickCaptureResult{Type: "todo", Title: "交电费", Notes: text, Missing: "time"}, nil
	})

	reply := processQQCapture(appDB, 42, "交电费", now)
	if !strings.Contains(reply, "什么时候提醒你") {
		t.Fatalf("first reply should ask for time, got: %s", reply)
	}
	if got := countReminders(t, appDB, 42); got != 0 {
		t.Fatalf("nothing should be saved before confirmation, got %d", got)
	}

	reply = processQQCapture(appDB, 42, "明天上午十点", now)
	if !strings.Contains(reply, "将创建待办：交电费") || !strings.Contains(reply, "2026-12-24 10:00") {
		t.Fatalf("second reply should summarize the todo, got: %s", reply)
	}
	if got := countReminders(t, appDB, 42); got != 0 {
		t.Fatalf("nothing should be saved before confirmation, got %d", got)
	}

	reply = processQQCapture(appDB, 42, "确认", now)
	if !strings.Contains(reply, "已创建待办：交电费") {
		t.Fatalf("confirm reply = %s", reply)
	}
	if got := countReminders(t, appDB, 42); got != 1 {
		t.Fatalf("expected 1 reminder, got %d", got)
	}
	var item Reminder
	if err := appDB.Where("user_id = ?", 42).First(&item).Error; err != nil {
		t.Fatalf("load reminder: %v", err)
	}
	want := time.Date(2026, 12, 24, 10, 0, 0, 0, shanghai())
	if item.Kind != KindTask || item.Title != "交电费" || item.DueAt == nil || !item.DueAt.Equal(want) {
		t.Fatalf("unexpected reminder: kind=%s title=%q due=%v", item.Kind, item.Title, item.DueAt)
	}
	if item.StartAt != nil || item.EndAt != nil {
		t.Fatalf("todo should not carry start/end, got start=%v end=%v", item.StartAt, item.EndAt)
	}
}

func TestQQCapturePlanModifyThenConfirm(t *testing.T) {
	cleanup := testDB(t)
	defer cleanup()
	now := qqCaptureTestNow()
	stubQuickCapture(t, func(db *gorm.DB, userID uint, text string, hint *QuickCaptureResult) (QuickCaptureResult, error) {
		hour := 8
		if strings.Contains(text, "九点") {
			hour = 9
		}
		start := time.Date(2026, 12, 24, hour, 0, 0, 0, shanghai())
		return QuickCaptureResult{Type: "plan", Title: "买菜", Notes: text, StartAt: &start, RepeatRule: "none"}, nil
	})

	reply := processQQCapture(appDB, 42, "明天我早上八点要去买菜，给我建一个计划", now)
	if !strings.Contains(reply, "将创建计划：买菜") || !strings.Contains(reply, "开始：2026-12-24 08:00") || !strings.Contains(reply, "未设结束时间") {
		t.Fatalf("plan summary = %s", reply)
	}
	if got := countReminders(t, appDB, 42); got != 0 {
		t.Fatalf("nothing should be saved yet, got %d", got)
	}

	// 复述阶段说修改：不能直接创建，要按新时间重新复述。
	reply = processQQCapture(appDB, 42, "改成九点", now)
	if !strings.Contains(reply, "将创建计划：买菜") || !strings.Contains(reply, "开始：2026-12-24 09:00") {
		t.Fatalf("modified summary = %s", reply)
	}
	if got := countReminders(t, appDB, 42); got != 0 {
		t.Fatalf("modification must not create anything, got %d", got)
	}

	reply = processQQCapture(appDB, 42, "好的", now)
	if !strings.Contains(reply, "已创建计划：买菜") {
		t.Fatalf("confirm reply = %s", reply)
	}
	var item Reminder
	if err := appDB.Where("user_id = ?", 42).First(&item).Error; err != nil {
		t.Fatalf("load reminder: %v", err)
	}
	wantStart := time.Date(2026, 12, 24, 9, 0, 0, 0, shanghai())
	if item.StartAt == nil || !item.StartAt.Equal(wantStart) || item.DueAt == nil || !item.DueAt.Equal(wantStart) || item.EndAt != nil {
		t.Fatalf("unexpected plan: start=%v due=%v end=%v", item.StartAt, item.DueAt, item.EndAt)
	}
}

func TestQQCaptureNoteFallbackAndCancel(t *testing.T) {
	cleanup := testDB(t)
	defer cleanup()
	now := qqCaptureTestNow()
	stubQuickCapture(t, nil) // 没有小秘实现：走「原文存记事」兜底

	reply := processQQCapture(appDB, 42, "记一下：客户尾款两万", now)
	if !strings.Contains(reply, "没太看懂") || !strings.Contains(reply, "记事") {
		t.Fatalf("fallback summary = %s", reply)
	}
	// 取消后不落库。
	if reply = processQQCapture(appDB, 42, "取消", now); !strings.Contains(reply, "已取消") {
		t.Fatalf("cancel reply = %s", reply)
	}
	if got := countReminders(t, appDB, 42); got != 0 {
		t.Fatalf("cancel must not save, got %d", got)
	}

	// 再发一次并确认：原文存成记事（创建即完成）。
	_ = processQQCapture(appDB, 42, "记一下：客户尾款两万", now)
	reply = processQQCapture(appDB, 42, "确认", now)
	if !strings.Contains(reply, "已保存到记事本") {
		t.Fatalf("confirm reply = %s", reply)
	}
	var item Reminder
	if err := appDB.Where("user_id = ?", 42).First(&item).Error; err != nil {
		t.Fatalf("load note: %v", err)
	}
	if item.Kind != KindNote || item.CompletedAt == nil || item.Notes != "记一下：客户尾款两万" {
		t.Fatalf("unexpected note: kind=%s completed=%v notes=%q", item.Kind, item.CompletedAt, item.Notes)
	}
}

func TestQQCaptureBatchClarifyThenConfirm(t *testing.T) {
	cleanup := testDB(t)
	defer cleanup()
	now := qqCaptureTestNow()
	resetQQCaptureStateForTest()
	t.Cleanup(resetQQCaptureStateForTest)
	var lastHint *QuickCaptureBatch
	SetQuickCaptureBatchHandler(func(db *gorm.DB, userID uint, text string, hint *QuickCaptureBatch) (QuickCaptureBatch, error) {
		if hint != nil {
			cp := *hint
			lastHint = &cp
		}
		due1 := time.Date(2026, 12, 24, 9, 0, 0, 0, shanghai())
		due2 := time.Date(2026, 12, 24, 10, 0, 0, 0, shanghai())
		first := QuickCaptureResult{Type: "todo", Title: "买菜", Notes: text, StartAt: &due1, RepeatRule: "none"}
		if strings.Contains(text, "十点") {
			second := QuickCaptureResult{Type: "todo", Title: "交电费", Notes: text, StartAt: &due2, RepeatRule: "none"}
			return QuickCaptureBatch{Items: []QuickCaptureResult{first, second}}, nil
		}
		second := QuickCaptureResult{Type: "todo", Title: "交电费", Notes: text, Missing: "time", RepeatRule: "none"}
		return QuickCaptureBatch{Items: []QuickCaptureResult{first, second}}, nil
	})

	reply := processQQCapture(appDB, 42, "明天上午九点提醒我买菜，还有交电费", now)
	if !strings.Contains(reply, "有 1 条记录还缺时间") || !strings.Contains(reply, "交电费") {
		t.Fatalf("缺时间时应指出是哪条：%s", reply)
	}
	if got := countReminders(t, appDB, 42); got != 0 {
		t.Fatalf("nothing should be saved, got %d", got)
	}

	// 补充时间：应把上一版两条草稿作为 hint 交给模型合并重抽，再复述确认。
	reply = processQQCapture(appDB, 42, "交电费明天上午十点", now)
	if lastHint == nil || len(lastHint.Items) != 2 {
		t.Fatalf("补充时应把上一版 2 条草稿作为 hint，实际 %+v", lastHint)
	}
	for _, want := range []string{"将创建以下 2 条记录", "1. [待办] 买菜", "2. [待办] 交电费"} {
		if !strings.Contains(reply, want) {
			t.Fatalf("批量复述应包含 %q：\n%s", want, reply)
		}
	}
	if got := countReminders(t, appDB, 42); got != 0 {
		t.Fatalf("确认前不应落库，got %d", got)
	}

	reply = processQQCapture(appDB, 42, "确认", now)
	if !strings.Contains(reply, "已全部创建 2 条") || !strings.Contains(reply, "已创建待办：买菜") || !strings.Contains(reply, "已创建待办：交电费") {
		t.Fatalf("批量确认回复不对：%s", reply)
	}
	if got := countReminders(t, appDB, 42); got != 2 {
		t.Fatalf("应创建 2 条，实际 %d", got)
	}
}

func TestQQCaptureConfirmTextHeuristics(t *testing.T) {
	cases := []struct {
		text string
		want bool
	}{
		{"确认", true},
		{"确认！", true},
		{"好的", true},
		{"好的，不过改成明天", false}, // 带修改的不能当确认
		{"改成九点", false},
		{"确认不建", false},
		{"取消", false},
	}
	for _, tc := range cases {
		if got := qqIsConfirmText(tc.text); got != tc.want {
			t.Errorf("qqIsConfirmText(%q) = %t, want %t", tc.text, got, tc.want)
		}
	}
	if !qqIsCancelText("取消") || !qqIsCancelText("算了") || qqIsCancelText("确认") {
		t.Error("cancel heuristic failed")
	}
}

func TestQQCaptureClarifyRoundsAndExpiry(t *testing.T) {
	cleanup := testDB(t)
	defer cleanup()
	now := qqCaptureTestNow()
	stubQuickCapture(t, func(db *gorm.DB, userID uint, text string, hint *QuickCaptureResult) (QuickCaptureResult, error) {
		return QuickCaptureResult{Type: "todo", Title: "交电费", Notes: text, Missing: "time"}, nil
	})

	if reply := processQQCapture(appDB, 42, "交电费", now); !strings.Contains(reply, "什么时候提醒你") {
		t.Fatalf("round 1 = %s", reply)
	}
	for i := 0; i < 2; i++ {
		if reply := processQQCapture(appDB, 42, "还是没说时间", now); !strings.Contains(reply, "什么时候提醒你") {
			t.Fatalf("round %d = %s", i+2, reply)
		}
	}
	// 第 4 次仍不明确：放弃并提示重发。
	if reply := processQQCapture(appDB, 42, "嗯", now); reply != qqCaptureIncompleteText {
		t.Fatalf("expected incomplete prompt, got %s", reply)
	}

	// 草稿 15 分钟过期：过期后的新消息按全新处理，不会带上旧草稿。
	_ = processQQCapture(appDB, 43, "交电费", now)
	expired := now.Add(qqCaptureSessionTTL + time.Minute)
	if sess := qqTakeSession(43, expired); sess != nil {
		t.Fatalf("session should expire after TTL, got %+v", sess)
	}
}

func TestQQCaptureRateLimitAndDedupe(t *testing.T) {
	resetQQCaptureStateForTest()
	now := qqCaptureTestNow()
	for i := 0; i < qqCaptureRateBurstLimit; i++ {
		if !qqAllowCapture(100, now.Add(time.Duration(i)*time.Second)) {
			t.Fatalf("hit %d should be allowed", i)
		}
	}
	if qqAllowCapture(100, now.Add(3*time.Second)) {
		t.Fatal("4th message within 10s should be rate limited")
	}
	if !qqAllowCapture(101, now) {
		t.Fatal("rate limit must be per-user")
	}
	if !qqAllowCapture(100, now.Add(qqCaptureRateWindow+2*time.Second)) {
		t.Fatal("should be allowed after the burst window passes")
	}

	if qqCaptureDedupeSeen("msg-1") {
		t.Fatal("first message id should not be a duplicate")
	}
	if !qqCaptureDedupeSeen("msg-1") {
		t.Fatal("same message id should be treated as duplicate")
	}
	if qqCaptureDedupeSeen("msg-2") {
		t.Fatal("different message id should not be a duplicate")
	}
	if qqCaptureDedupeSeen("") {
		t.Fatal("empty message id should never dedupe")
	}
	resetQQCaptureStateForTest()
}

func TestFindUserByQQOpenID(t *testing.T) {
	cleanup := testDB(t)
	defer cleanup()
	t.Setenv("REMINDER_DATA_KEY", "test-secret-key")
	encrypted, err := encryptTarget(appDB, "openid-abc")
	if err != nil {
		t.Fatalf("encryptTarget: %v", err)
	}
	other, err := encryptTarget(appDB, "openid-other")
	if err != nil {
		t.Fatalf("encryptTarget: %v", err)
	}
	rows := []ChannelBinding{
		{UserID: 7, Channel: ChannelQQ, Target: other, TargetMasked: "other", Status: "active"},
		{UserID: 9, Channel: ChannelQQ, Target: encrypted, TargetMasked: "abc", Status: "active"},
		{UserID: 11, Channel: ChannelEmail, Target: encrypted, TargetMasked: "abc", Status: "active"},
	}
	for i := range rows {
		if err := appDB.Create(&rows[i]).Error; err != nil {
			t.Fatalf("seed binding: %v", err)
		}
	}
	uid, ok := findUserByQQOpenID(appDB, "openid-abc")
	if !ok || uid != 9 {
		t.Fatalf("findUserByQQOpenID = (%d, %t), want (9, true)", uid, ok)
	}
	if _, ok := findUserByQQOpenID(appDB, "openid-missing"); ok {
		t.Fatal("unknown openid should not match")
	}
}
