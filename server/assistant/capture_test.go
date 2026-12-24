package assistant

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func captureTestNow(t *testing.T) time.Time {
	t.Helper()
	loc := noteLocation()
	return time.Date(2026, 12, 23, 14, 30, 0, 0, loc)
}

func TestParseCaptureJSONToleratesFencesAndNoise(t *testing.T) {
	raw := "好的，结果如下：\n```json\n{\"type\":\"todo\",\"title\":\"交电费\",\"date\":\"2026-12-24\",\"time\":\"10:00\"}\n```\n希望有用"
	got, ok := parseCaptureJSON(raw)
	if !ok {
		t.Fatal("expected JSON to be parsed")
	}
	if got.Type != "todo" || got.Title != "交电费" || got.Date != "2026-12-24" || got.Time != "10:00" {
		t.Fatalf("unexpected parsed result: %+v", got)
	}
	if _, ok := parseCaptureJSON("完全不是 JSON"); ok {
		t.Fatal("garbage should not parse")
	}
	if _, ok := parseCaptureJSON(`{"foo":""}`); ok {
		t.Fatal("empty JSON object should not count as a valid draft")
	}
}

func TestParseCaptureBatchJSON(t *testing.T) {
	// 新格式：items 数组
	raw := "```json\n{\"items\":[{\"type\":\"todo\",\"title\":\"买菜\",\"date\":\"2026-12-24\",\"time\":\"09:00\"},{\"type\":\"todo\",\"title\":\"交电费\",\"date\":\"2026-12-24\",\"time\":\"10:00\"}]}\n```"
	items, ok := parseCaptureBatchJSON(raw)
	if !ok || len(items) != 2 || items[0].Title != "买菜" || items[1].Title != "交电费" {
		t.Fatalf("items 数组解析不对：ok=%t items=%+v", ok, items)
	}
	// 顶层数组也接受
	items, ok = parseCaptureBatchJSON(`[{"type":"note","title":"随手记"},{"type":"note","title":"第二条"}]`)
	if !ok || len(items) != 2 {
		t.Fatalf("顶层数组解析不对：ok=%t items=%+v", ok, items)
	}
	// 旧单对象兼容为 1 条
	items, ok = parseCaptureBatchJSON(`{"type":"todo","title":"交电费","date":"2026-12-24","time":"10:00"}`)
	if !ok || len(items) != 1 || items[0].Title != "交电费" {
		t.Fatalf("旧单对象兼容不对：ok=%t items=%+v", ok, items)
	}
	if _, ok := parseCaptureBatchJSON(`{"items":[]}`); ok {
		t.Fatal("空 items 不应解析成功")
	}
	if _, ok := parseCaptureBatchJSON("完全不是 JSON"); ok {
		t.Fatal("garbage should not parse")
	}
}

func TestClassifyCaptureBatchUsesStubModel(t *testing.T) {
	db := newTestDB(t)
	var requestBody map[string]interface{}
	upstream := newStubUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &requestBody)
		w.Header().Set("Content-Type", "application/json")
		content := `{"items":[
			{"type":"todo","title":"吃药","notes":"早上吃药","date":"2099-01-02","time":"09:00","repeat":"none"},
			{"type":"plan","title":"买菜","notes":"去买菜","date":"2099-01-03","time":"08:00","end_date":"2099-01-03","end_time":"10:00","repeat":"none"}
		]}`
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"model": "cloud-model",
			"choices": []map[string]interface{}{
				{"message": map[string]interface{}{"content": "```json\n" + content + "\n```"}},
			},
			"usage": map[string]int{"prompt_tokens": 120, "completion_tokens": 60},
		})
	})
	saveComplete(t, db, upstream.URL+"/v1", settingsInput{Provider: "custom", Model: "cloud-model", TimeoutSeconds: 30})

	batch, err := ClassifyCaptureBatch(db, 7, "明天九点提醒我吃药，后天八点到十点去买菜", nil)
	if err != nil {
		t.Fatalf("ClassifyCaptureBatch: %v", err)
	}
	if batch.Fallback || len(batch.Items) != 2 {
		t.Fatalf("应拆出 2 条：%+v", batch)
	}
	if batch.Items[0].Type != CaptureTypeTodo || batch.Items[0].Title != "吃药" || batch.Items[0].StartAt == nil ||
		batch.Items[0].StartAt.Format("2006-01-02 15:04") != "2099-01-02 09:00" {
		t.Fatalf("第 1 条不对：%+v", batch.Items[0])
	}
	if batch.Items[1].Type != CaptureTypePlan || batch.Items[1].Title != "买菜" || batch.Items[1].StartAt == nil ||
		batch.Items[1].EndAt == nil || batch.Items[1].EndAt.Format("2006-01-02 15:04") != "2099-01-03 10:00" {
		t.Fatalf("第 2 条不对：%+v", batch.Items[1])
	}
	msgs, _ := requestBody["messages"].([]interface{})
	first, _ := msgs[0].(map[string]interface{})
	prompt, _ := first["content"].(string)
	if !strings.Contains(prompt, "items") || !strings.Contains(prompt, "最多 10 条") {
		t.Fatalf("prompt 应说明 items 格式与条数上限：%s", prompt)
	}
}

func TestNormalizeCaptureDraft(t *testing.T) {
	now := captureTestNow(t)
	loc := now.Location()

	t.Run("todo with time", func(t *testing.T) {
		got := normalizeCaptureDraft(captureJSON{
			Type: "todo", Title: "交电费", Notes: "明天上午十点提醒我交电费",
			Date: "2026-12-24", Time: "10:00", Repeat: "none",
		}, "明天上午十点提醒我交电费", now)
		if got.Type != CaptureTypeTodo || got.Missing != "" || got.StartAt == nil {
			t.Fatalf("unexpected result: %+v", got)
		}
		want := time.Date(2026, 12, 24, 10, 0, 0, 0, loc)
		if !got.StartAt.Equal(want) {
			t.Fatalf("start = %v, want %v", got.StartAt, want)
		}
	})

	t.Run("plan with start only", func(t *testing.T) {
		got := normalizeCaptureDraft(captureJSON{
			Type: "plan", Title: "买菜", Date: "2026-12-24", Time: "08:00",
		}, "明天我早上八点要去买菜，给我建一个计划", now)
		if got.Type != CaptureTypePlan || got.Missing != "" || got.StartAt == nil {
			t.Fatalf("unexpected result: %+v", got)
		}
		if got.EndAt != nil {
			t.Fatalf("end should stay nil, got %v", got.EndAt)
		}
	})

	t.Run("plan end before start is dropped", func(t *testing.T) {
		got := normalizeCaptureDraft(captureJSON{
			Type: "plan", Title: "买菜", Date: "2026-12-24", Time: "08:00",
			EndDate: "2026-12-23", EndTime: "09:00",
		}, "x", now)
		if got.EndAt != nil {
			t.Fatalf("end before start should be dropped, got %v", got.EndAt)
		}
	})

	t.Run("note clears scheduling fields", func(t *testing.T) {
		got := normalizeCaptureDraft(captureJSON{
			Type: "note", Title: "客户尾款两万", Date: "2026-12-24", Time: "10:00", Repeat: "daily",
		}, "记一下：客户尾款两万", now)
		if got.Type != CaptureTypeNote || got.StartAt != nil || got.EndAt != nil || got.RepeatRule != "none" || got.Missing != "" {
			t.Fatalf("unexpected note result: %+v", got)
		}
	})

	t.Run("missing time leaves StartAt nil and asks", func(t *testing.T) {
		got := normalizeCaptureDraft(captureJSON{
			Type: "todo", Title: "交电费", Date: "2026-12-24", Time: "",
		}, "明天交电费", now)
		if got.Missing != CaptureMissingTime || got.StartAt != nil {
			t.Fatalf("expected missing time without StartAt, got %+v", got)
		}
	})

	t.Run("past time keeps StartAt for the question but marks missing", func(t *testing.T) {
		got := normalizeCaptureDraft(captureJSON{
			Type: "todo", Title: "交电费", Date: "2026-12-23", Time: "08:00",
		}, "今天早上八点交电费", now)
		if got.Missing != CaptureMissingTime {
			t.Fatalf("past time should be treated as missing, got %+v", got)
		}
		if got.StartAt == nil || got.StartAt.Hour() != 8 {
			t.Fatalf("past StartAt should be kept for the question, got %v", got.StartAt)
		}
	})

	t.Run("all-day hint fills 23:59 for todo", func(t *testing.T) {
		got := normalizeCaptureDraft(captureJSON{
			Type: "todo", Title: "交电费", Date: "2026-12-23", Time: "",
		}, "今天交电费，全天都行", now)
		if got.Missing != "" || got.StartAt == nil {
			t.Fatalf("unexpected result: %+v", got)
		}
		if got.StartAt.Hour() != 23 || got.StartAt.Minute() != 59 {
			t.Fatalf("want 23:59, got %v", got.StartAt)
		}
	})

	t.Run("unknown type falls back to note", func(t *testing.T) {
		got := normalizeCaptureDraft(captureJSON{Type: "whatever", Title: "随便"}, "随便", now)
		if got.Type != CaptureTypeNote {
			t.Fatalf("unknown type should become note, got %s", got.Type)
		}
	})

	t.Run("chinese repeat and title cleanup", func(t *testing.T) {
		got := normalizeCaptureDraft(captureJSON{
			Type: "todo", Title: "帮我提醒我：倒垃圾", Date: "2026-12-24", Time: "08:00", Repeat: "每周",
		}, "每周一早上八点提醒我倒垃圾", now)
		if got.RepeatRule != "weekly" {
			t.Fatalf("repeat = %q, want weekly", got.RepeatRule)
		}
		if got.Title != "倒垃圾" {
			t.Fatalf("title = %q, want 倒垃圾", got.Title)
		}
	})
}

func TestCaptureClockAndRepeatFromText(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, noteLocation()) // 周四中午
	loc := now.Location()

	t.Run("daily 09:05 corrects 09:50 and rolls to tomorrow", func(t *testing.T) {
		got := normalizeCaptureDraftForSource(captureJSON{
			Type: "todo", Title: "吃药", Date: "2026-12-24", Time: "09:50", Repeat: "none",
		}, "每天早上九点五分提醒我吃药", "每天早上九点五分提醒我吃药", now)
		if got.RepeatRule != "daily" || got.Missing != "" || got.StartAt == nil {
			t.Fatalf("unexpected: %+v", got)
		}
		want := time.Date(2026, 12, 25, 9, 5, 0, 0, loc)
		if !got.StartAt.Equal(want) {
			t.Fatalf("start = %v, want %v", got.StartAt, want)
		}
	})

	t.Run("weekly Monday missing clock asks time only", func(t *testing.T) {
		got := normalizeCaptureDraftForSource(captureJSON{
			Type: "todo", Title: "联系下一期授课人", Repeat: "none",
		}, "每周一提醒我应知应会联系下一期授课人", "每周一提醒我应知应会联系下一期授课人", now)
		if got.RepeatRule != "weekly" || got.Missing != CaptureMissingTime || got.StartAt != nil {
			t.Fatalf("unexpected: %+v", got)
		}
	})

	t.Run("weekly Monday with clock anchors next Monday", func(t *testing.T) {
		got := normalizeCaptureDraftForSource(captureJSON{
			Type: "todo", Title: "联系授课人", Repeat: "none",
		}, "每周一上午九点提醒我联系授课人", "每周一上午九点提醒我联系授课人", now)
		if got.RepeatRule != "weekly" || got.Missing != "" || got.StartAt == nil {
			t.Fatalf("unexpected: %+v", got)
		}
		want := time.Date(2026, 12, 28, 9, 0, 0, 0, loc)
		if !got.StartAt.Equal(want) {
			t.Fatalf("start = %v, want %v", got.StartAt, want)
		}
	})

	t.Run("daily evening today stays today", func(t *testing.T) {
		got := normalizeCaptureDraftForSource(captureJSON{
			Type: "todo", Title: "吃药", Date: "2026-12-24", Time: "19:00", Repeat: "none",
		}, "每天晚上七点提醒我吃药", "每天晚上七点提醒我吃药", now)
		if got.RepeatRule != "daily" || got.Missing != "" || got.StartAt == nil {
			t.Fatalf("unexpected: %+v", got)
		}
		want := time.Date(2026, 12, 24, 19, 0, 0, 0, loc)
		if !got.StartAt.Equal(want) {
			t.Fatalf("start = %v, want %v", got.StartAt, want)
		}
	})
}

func TestClassifyCaptureBatchMixedRepeatsFromClauses(t *testing.T) {
	db := newTestDB(t)
	upstream := newStubUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		content := `{"items":[
			{"type":"todo","title":"吃药","notes":"每天早上九点五分提醒我吃药","date":"2026-12-24","time":"09:50","repeat":"none"},
			{"type":"todo","title":"联系下一期授课人","notes":"每周一提醒我应知应会联系下一期授课人","date":"","time":"","repeat":"none"},
			{"type":"todo","title":"吃药","notes":"每天晚上七点提醒我吃药","date":"2026-12-24","time":"19:00","repeat":"none"}
		]}`
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"model":   "cloud-model",
			"choices": []map[string]interface{}{{"message": map[string]interface{}{"content": content}}},
			"usage":   map[string]int{"prompt_tokens": 80, "completion_tokens": 40},
		})
	})
	saveComplete(t, db, upstream.URL+"/v1", settingsInput{Provider: "custom", Model: "cloud-model", TimeoutSeconds: 30})

	original := "帮我创建待办，1.每天早上九点五分提醒我吃药，2.每周一提醒我应知应会联系下一期授课人，3.每天晚上七点提醒我吃药"
	batch, err := ClassifyCaptureBatch(db, 7, original, nil)
	if err != nil || batch.Fallback || len(batch.Items) != 3 {
		t.Fatalf("应拆出 3 条：batch=%+v err=%v", batch, err)
	}
	if batch.Items[0].RepeatRule != "daily" || batch.Items[0].StartAt == nil || batch.Items[0].StartAt.Minute() != 5 || batch.Items[0].StartAt.Hour() != 9 {
		t.Fatalf("第 1 条应为每天 09:05：%+v", batch.Items[0])
	}
	if batch.Items[1].RepeatRule != "weekly" || batch.Items[1].Missing != CaptureMissingTime || batch.Items[1].StartAt != nil {
		t.Fatalf("第 2 条应为每周一缺几点：%+v", batch.Items[1])
	}
	if batch.Items[2].RepeatRule != "daily" || batch.Items[2].StartAt == nil || batch.Items[2].StartAt.Hour() != 19 {
		t.Fatalf("第 3 条应为每天 19:00：%+v", batch.Items[2])
	}
}

func TestClassifyCaptureBatchRetriesOnUnparseableOutput(t *testing.T) {
	db := newTestDB(t)
	calls := 0
	upstream := newStubUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		content := "好的，我帮你整理一下"
		if calls > 1 {
			content = `{"items":[{"type":"todo","title":"吃药","date":"2099-01-02","time":"09:00","repeat":"none"}]}`
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"model":   "cloud-model",
			"choices": []map[string]interface{}{{"message": map[string]interface{}{"content": content}}},
			"usage":   map[string]int{"prompt_tokens": 80, "completion_tokens": 20},
		})
	})
	saveComplete(t, db, upstream.URL+"/v1", settingsInput{Provider: "custom", Model: "cloud-model", TimeoutSeconds: 30})

	batch, err := ClassifyCaptureBatch(db, 7, "明天九点提醒我吃药", nil)
	if err != nil || batch.Fallback || len(batch.Items) != 1 {
		t.Fatalf("第二次应解析成功：%+v err=%v", batch, err)
	}
	if calls != 2 {
		t.Fatalf("解析失败应重试一次，实际调用 %d 次", calls)
	}
}

func TestClassifyCaptureUsesStubModel(t *testing.T) {
	db := newTestDB(t)
	var requestBody map[string]interface{}
	upstream := newStubUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &requestBody)
		w.Header().Set("Content-Type", "application/json")
		content := "```json\n{\"type\":\"todo\",\"title\":\"交电费\",\"notes\":\"明天上午十点提醒我交电费\",\"date\":\"2099-01-02\",\"time\":\"10:00\",\"repeat\":\"none\"}\n```"
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"model": "qwen3:0.6b",
			"choices": []map[string]interface{}{
				{"message": map[string]interface{}{"content": content}},
			},
			"usage": map[string]int{"prompt_tokens": 120, "completion_tokens": 30},
		})
	})
	saveComplete(t, db, upstream.URL+"/v1", settingsInput{Provider: "ollama", Model: "qwen3:0.6b", TimeoutSeconds: 30})

	got, err := ClassifyCapture(db, 7, "明天上午十点提醒我交电费", nil)
	if err != nil {
		t.Fatalf("ClassifyCapture: %v", err)
	}
	if got.Type != CaptureTypeTodo || got.Title != "交电费" || got.Fallback || got.Missing != "" || got.StartAt == nil {
		t.Fatalf("unexpected result: %+v", got)
	}
	if got.StartAt.Format("2006-01-02 15:04") != "2099-01-02 10:00" {
		t.Fatalf("start = %v", got.StartAt)
	}

	// 抓取链路必须强制关思考、低温：本地 0.6B 开思考会拖到超时。
	if requestBody["reasoning_effort"] != "none" {
		t.Fatalf("expected reasoning_effort=none, got %v", requestBody["reasoning_effort"])
	}
	if _, ok := requestBody["temperature"]; !ok {
		t.Fatalf("expected temperature to be sent, got %v", requestBody)
	}
	// 系统提示词里必须带当前日期与星期，小模型靠它换算「明天」。
	msgs, _ := requestBody["messages"].([]interface{})
	if len(msgs) == 0 {
		t.Fatal("no messages sent")
	}
	first, _ := msgs[0].(map[string]interface{})
	content, _ := first["content"].(string)
	if !strings.Contains(content, "当前北京时间") || !strings.Contains(content, "星期") {
		t.Fatalf("prompt missing current date/weekday: %s", content)
	}
}

func TestClassifyCaptureFallsBackOnBadOutputOrError(t *testing.T) {
	db := newTestDB(t)

	// 模型不可用：直接按原文存记事。
	upstreamBad := newStubUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"我觉得这是一条很重要的信息"}}]}`))
	})
	saveComplete(t, db, upstreamBad.URL+"/v1", settingsInput{Provider: "custom", Model: "test-model"})
	got, err := ClassifyCapture(db, 7, "记一下：客户尾款两万", nil)
	if err != nil || !got.Fallback || got.Type != CaptureTypeNote || got.Title == "" {
		t.Fatalf("expected note fallback, got %+v err=%v", got, err)
	}
	if got.Notes != "记一下：客户尾款两万" {
		t.Fatalf("fallback notes = %q", got.Notes)
	}

	// 上游 500：同样兜底，不向调用方抛错。
	upstreamErr := newStubUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	saveComplete(t, db, upstreamErr.URL+"/v1", settingsInput{Provider: "custom", Model: "test-model"})
	got, err = ClassifyCapture(db, 7, "明天上午十点交电费", nil)
	if err != nil || !got.Fallback || got.Type != CaptureTypeNote {
		t.Fatalf("expected fallback on upstream error, got %+v err=%v", got, err)
	}

	// 未启用 AI：不发请求，直接兜底。
	emptyDB := newTestDB(t)
	got, err = ClassifyCapture(emptyDB, 7, "随便记一句", nil)
	if err != nil || !got.Fallback || got.Type != CaptureTypeNote {
		t.Fatalf("expected fallback when assistant disabled, got %+v err=%v", got, err)
	}
}
