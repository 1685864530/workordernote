package assistant

import (
	"time"

	"gorm.io/gorm"
)

// 网页版小秘的动作能力桥接：assistant 不直接 import reminder（避免 import cycle），
// 由 server/main.go 在启动时把 reminder 的真实查询/完成/创建函数注入进来。
const (
	ActionQueryTodos     = "todos"
	ActionQueryPlans     = "plans"
	ActionQueryReminders = "reminders"
	ActionQueryNotes     = "notes"
)

type ActionQueryRequest struct {
	Kind    string
	Option  string
	From    string
	To      string
	Keyword string
	Text    string
	ListID  uint
	Limit   int
}

type ActionQueryItem struct {
	ID         uint
	Kind       string
	Title      string
	Notes      string
	Day        string
	Clock      string
	EndDay     string
	EndClock   string
	ListName   string
	RepeatRule string
	Overdue    bool
	OverdueDay int
}

type ActionQueryResult struct {
	Kind       string
	Label      string
	Total      int
	Items      []ActionQueryItem
	Truncated  bool
	NeedsRange bool
}

type ActionCompleteResult struct {
	ID          uint
	Title       string
	Repeating   bool
	NextDue     *time.Time
	CompletedAt time.Time
}

type ActionCreateRequest struct {
	Type       string
	Title      string
	Notes      string
	RepeatRule string
	StartAt    *time.Time
	EndAt      *time.Time
}

type ActionCreateResult struct {
	ID       uint
	Type     string
	Title    string
	ListName string
	StartAt  *time.Time
	EndAt    *time.Time
}

type ActionUpdateRequest struct {
	ID       uint
	TargetAt *time.Time
	Skip     bool
}

type ActionUpdateResult struct {
	ID         uint
	Title      string
	StartAt    *time.Time
	EndAt      *time.Time
	DueAt      *time.Time
	RepeatRule string
	Skipped    bool
}

type ActionDeleteResult struct {
	ID    uint
	Title string
}

// ActionProvider 是注入的动作函数。为 nil 表示数据模块没装配，对应请求会回落普通对话。
type ActionProvider struct {
	Query    func(db *gorm.DB, userID uint, req ActionQueryRequest) (ActionQueryResult, error)
	Complete func(db *gorm.DB, userID, reminderID uint, originClientID string) (ActionCompleteResult, error)
	Create   func(db *gorm.DB, userID uint, in ActionCreateRequest, originClientID string) (ActionCreateResult, error)
	Update   func(db *gorm.DB, userID uint, in ActionUpdateRequest, originClientID string) (ActionUpdateResult, error)
	Delete   func(db *gorm.DB, userID, reminderID uint, originClientID string) (ActionDeleteResult, error)
}

var actionProvider *ActionProvider

// RegisterActionProvider 由 main.go 调用一次。
func RegisterActionProvider(p ActionProvider) {
	copyP := p
	actionProvider = &copyP
}

// setActionProviderForTest 只给单测替换/清空注入用。
func setActionProviderForTest(p *ActionProvider) *ActionProvider {
	previous := actionProvider
	actionProvider = p
	return previous
}
