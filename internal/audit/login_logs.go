package audit

import (
	"context"
	"slices"

	"github.com/cockroachdb/errors"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/login"
	"github.com/go-tenon/tenon/v2/login/loginapi"
	"github.com/go-tenon/tenon/v2/page"

	"agents-desk/internal/member"
)

// LoginLogItem 是登录日志表格中的一条展示记录。
type LoginLogItem = loginapi.Item

// LoginLogListOutput 是登录日志的分页响应。
type LoginLogListOutput struct {
	Body page.Offset[LoginLogItem]
}

// LoginLogListInput 是平台登录日志的查询参数。
type LoginLogListInput struct {
	page.OffsetParams
	SubjectType string `query:"subject_type" enum:",member,platform_admin" doc:"按账号类型筛选；为空时返回全部"`
	Event       string `query:"event" enum:",signed_in,sign_in_failed,signed_out,password_reset,two_factor_enabled,two_factor_disabled" doc:"按事件类型筛选；为空时返回全部"`
	Q           string `query:"q" maxLength:"128" doc:"按登录邮箱模糊搜索"`
	IP          string `query:"ip" maxLength:"64" doc:"按客户端 IP 精确筛选"`
}

// LoginLogList 读取全平台（工作区成员与平台管理员）的认证与登录日志。
type LoginLogList struct {
	svc *loginapi.Service
}

// NewLoginLogList 返回平台登录日志查询动作。
func NewLoginLogList(db *bun.DB) *LoginLogList {
	svc := loginapi.New(db, loginapi.Options{
		SubjectNames: func(ctx context.Context, refs []identity.Ref) (map[identity.Ref]string, error) {
			return loadActorNames(ctx, db, refs)
		},
	})
	return &LoginLogList{svc: svc}
}

// Handle 按条件分页查询全平台登录日志，补全账号姓名并按当前语言翻译事件、认证方式与失败原因。
func (a *LoginLogList) Handle(ctx context.Context, in LoginLogListInput) (page.Offset[LoginLogItem], error) {
	return a.svc.List(ctx, login.EventQuery{
		SubjectType: identity.SubjectType(in.SubjectType),
		Event:       login.EventKind(in.Event),
		Identifier:  in.Q,
		IP:          in.IP,
		Page:        in.OffsetParams,
	})
}

// HTTP 处理 GET /admin/api/login-logs。
func (a *LoginLogList) HTTP(ctx context.Context, in *LoginLogListInput) (*LoginLogListOutput, error) {
	res, err := a.Handle(ctx, *in)
	if err != nil {
		return nil, err
	}
	return &LoginLogListOutput{Body: res}, nil
}

// TenantLoginLogListInput 是工作区成员登录日志的查询参数。
type TenantLoginLogListInput struct {
	page.OffsetParams
	MemberID string `query:"member_id" maxLength:"64" doc:"按指定成员 ID 筛选；必须属于当前工作区"`
	Event    string `query:"event" enum:",signed_in,sign_in_failed,signed_out,password_reset,two_factor_enabled,two_factor_disabled" doc:"按事件类型筛选；为空时返回全部"`
}

// TenantLoginLogList 读取当前工作区（sub.Tenant）所属成员的登录日志，严格按工作区成员归属隔离。
type TenantLoginLogList struct {
	db  *bun.DB
	svc *loginapi.Service
}

// NewTenantLoginLogList 返回工作区成员登录日志查询动作。
func NewTenantLoginLogList(db *bun.DB) *TenantLoginLogList {
	svc := loginapi.New(db, loginapi.Options{
		SubjectNames: func(ctx context.Context, refs []identity.Ref) (map[identity.Ref]string, error) {
			return loadActorNames(ctx, db, refs)
		},
	})
	return &TenantLoginLogList{db: db, svc: svc}
}

// Handle 按当前工作区成员范围隔离查询登录日志。
func (a *TenantLoginLogList) Handle(ctx context.Context, sub identity.Subject, in TenantLoginLogListInput) (page.Offset[LoginLogItem], error) {
	memberIDs, err := loadTenantMemberIDs(ctx, a.db, sub.Tenant)
	if err != nil {
		return page.Offset[LoginLogItem]{}, err
	}
	scopedIDs := memberIDs
	if in.MemberID != "" {
		if slices.Contains(memberIDs, in.MemberID) {
			scopedIDs = []string{in.MemberID}
		} else {
			scopedIDs = []string{}
		}
	}
	return a.svc.List(ctx, login.EventQuery{
		SubjectType: member.Type,
		SubjectIDs:  scopedIDs,
		Event:       login.EventKind(in.Event),
		Page:        in.OffsetParams,
	})
}

// HTTP 处理 GET /t/{slug}/api/login-logs。
func (a *TenantLoginLogList) HTTP(ctx context.Context, in *TenantLoginLogListInput) (*LoginLogListOutput, error) {
	sub, _ := identity.FromContext(ctx)
	res, err := a.Handle(ctx, sub, *in)
	if err != nil {
		return nil, err
	}
	return &LoginLogListOutput{Body: res}, nil
}

// loadTenantMemberIDs 返回指定工作区内全部成员 ID（始终返回非 nil 切片以保证空工作区查询返回空页）。
func loadTenantMemberIDs(ctx context.Context, db bun.IDB, tenantID string) ([]string, error) {
	ids := []string{}
	err := db.NewSelect().
		Table("authz_assignments").
		Distinct().
		Column("subject_id").
		Where("tenant = ? AND subject_type = ?", tenantID, member.Type).
		Scan(ctx, &ids)
	if err != nil {
		return nil, errors.Wrap(err, "load tenant member ids for login logs")
	}
	return ids, nil
}

// MyLoginLogListInput 是成员个人登录日志的查询参数。
type MyLoginLogListInput struct {
	page.OffsetParams
	Event string `query:"event" enum:",signed_in,sign_in_failed,signed_out,password_reset,two_factor_enabled,two_factor_disabled" doc:"按事件类型筛选；为空时返回全部"`
}

// MyLoginLogList 读取当前登录成员本人的认证与登录历史。
type MyLoginLogList struct {
	svc *loginapi.Service
}

// NewMyLoginLogList 返回成员个人登录日志查询动作。
func NewMyLoginLogList(db *bun.DB) *MyLoginLogList {
	svc := loginapi.New(db, loginapi.Options{})
	return &MyLoginLogList{svc: svc}
}

// Handle 分页查询当前登录成员本人的认证与登录历史。
func (a *MyLoginLogList) Handle(ctx context.Context, sub identity.Subject, in MyLoginLogListInput) (page.Offset[LoginLogItem], error) {
	return a.svc.List(ctx, login.EventQuery{
		SubjectType: member.Type,
		SubjectID:   sub.ID,
		Event:       login.EventKind(in.Event),
		Page:        in.OffsetParams,
	})
}

// HTTP 处理 GET /api/me/login-logs。
func (a *MyLoginLogList) HTTP(ctx context.Context, in *MyLoginLogListInput) (*LoginLogListOutput, error) {
	sub, _ := identity.FromContext(ctx)
	res, err := a.Handle(ctx, sub, *in)
	if err != nil {
		return nil, err
	}
	return &LoginLogListOutput{Body: res}, nil
}
