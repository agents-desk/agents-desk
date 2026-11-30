package audit_test

import (
	"context"
	"errors"
	"testing"

	"github.com/go-tenon/tenon/v2/i18n"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/login"

	"agents-desk/internal/apptest"
	"agents-desk/internal/audit"
	"agents-desk/internal/auth"
	"agents-desk/internal/member"
	"agents-desk/internal/platformadmin"
	"agents-desk/internal/tenant"
	"agents-desk/locales"
)

// TestLoginLogScopesAndIsolation 验证平台、工作区与个人三个视角的登录日志记录、翻译和严格跨工作区隔离。
func TestLoginLogScopesAndIsolation(t *testing.T) {
	t.Parallel()
	env := apptest.New(t)
	bundle := i18n.MustNew("zh-CN", locales.FS)
	zhCtx := i18n.WithLocale(identity.WithClient(context.Background(), identity.Client{
		IP:        "203.0.113.20",
		UserAgent: "AgentsDeskBrowser/1.0",
	}), bundle, "zh-CN")
	enCtx := i18n.WithLocale(zhCtx, bundle, "en")

	createTenant := tenant.NewCreate(env.DB, env.Roles, env.MemberLogins, tenant.Addresses{})
	alpha, err := createTenant.Handle(zhCtx, apptest.Admin, tenant.CreateParams{
		Name: "login-a", Slug: "login-a", OwnerEmail: "alice@logina.com", OwnerName: "Alice", OwnerPassword: "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	beta, err := createTenant.Handle(zhCtx, apptest.Admin, tenant.CreateParams{
		Name: "login-b", Slug: "login-b", OwnerEmail: "bob@loginb.com", OwnerName: "Bob", OwnerPassword: "password123",
	})
	if err != nil {
		t.Fatal(err)
	}
	adminAcc, err := platformadmin.NewCreate(env.DB, env.Roles, env.AdminLogins).Handle(zhCtx, identity.Subject{Type: identity.System, ID: "cli"}, "平台运维", "ops@example.com", "admin-pass-123")
	if err != nil {
		t.Fatal(err)
	}

	// 1. 未知邮箱探测 + Alice 密码错误 + Alice 登录成功 + Alice 退出登录
	if _, err := env.MemberLogins.Password(zhCtx, login.Email("ghost@example.com"), "wrong"); !errors.Is(err, login.ErrInvalidCredentials) {
		t.Fatalf("ghost login err = %v", err)
	}
	if _, err := env.MemberLogins.Password(zhCtx, login.Email("alice@logina.com"), "bad-pass"); !errors.Is(err, login.ErrInvalidCredentials) {
		t.Fatalf("alice bad pass err = %v", err)
	}
	aliceOut, err := env.MemberLogins.Password(zhCtx, login.Email("alice@logina.com"), "password123")
	if err != nil {
		t.Fatal(err)
	}
	if err := env.MemberLogins.RecordSignOut(zhCtx, aliceOut.Subject); err != nil {
		t.Fatal(err)
	}

	// 2. Bob 登录成功；停用 Bob 后再次登录被拒绝（触发 member.disabled 原因码）
	if _, err := env.MemberLogins.Password(zhCtx, login.Email("bob@loginb.com"), "password123"); err != nil {
		t.Fatal(err)
	}
	if _, err := member.NewAdminDisable(env.DB, env.Roles, env.MemberLogins).Handle(zhCtx, apptest.Admin, beta.OwnerID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.MemberLogins.Password(zhCtx, login.Email("bob@loginb.com"), "password123"); err == nil {
		t.Fatal("disabled bob should fail login")
	}

	// 3. 平台管理员登录成功与退出
	adminOut, err := env.AdminLogins.Password(zhCtx, login.Email("ops@example.com"), "admin-pass-123")
	if err != nil {
		t.Fatal(err)
	}
	if err := env.AdminLogins.RecordSignOut(zhCtx, adminOut.Subject); err != nil {
		t.Fatal(err)
	}

	// 平台视角：应看到全部 8 条记录（含未知邮箱探测与管理员登录），且支持筛选和中英文翻译
	platformLogs := audit.NewLoginLogList(env.DB)
	all, err := platformLogs.Handle(zhCtx, audit.LoginLogListInput{})
	if err != nil {
		t.Fatal(err)
	}
	if all.Total != 8 {
		t.Fatalf("platform total = %d, want 8", all.Total)
	}
	adminOnly, err := platformLogs.Handle(zhCtx, audit.LoginLogListInput{SubjectType: string(platformadmin.Type)})
	if err != nil || adminOnly.Total != 2 || adminOnly.Items[0].SubjectName != "平台运维" || adminOnly.Items[0].ID == "" || adminAcc.ID == "" {
		t.Fatalf("adminOnly = %+v err=%v", adminOnly, err)
	}
	bobFailedEn, err := platformLogs.Handle(enCtx, audit.LoginLogListInput{
		SubjectType: string(member.Type),
		Event:       string(login.EventSignInFailed),
		Q:           "bob@",
	})
	if err != nil || bobFailedEn.Total != 1 {
		t.Fatalf("bobFailedEn = %+v err=%v", bobFailedEn, err)
	}
	if bobFailedEn.Items[0].SubjectName != "Bob" || bobFailedEn.Items[0].EventLabel != "Sign-in failed" || bobFailedEn.Items[0].ReasonLabel == "" || bobFailedEn.Items[0].ReasonLabel == bobFailedEn.Items[0].Reason {
		t.Fatalf("bobFailedEn translation invalid: %+v", bobFailedEn.Items[0])
	}

	// 工作区视角：alpha 只能看到 Alice 的 3 条记录，看不到 Bob 和未知邮箱探测；即使指定 Bob 的 ID 也返回空
	alphaSub := identity.Subject{
		Type: member.Type, ID: alpha.OwnerID, Tenant: alpha.ID,
		Permissions: auth.WithBase(auth.RolePermissions(auth.ScopeAll, auth.TenantPermissions.Values())),
	}
	tenantLogs := audit.NewTenantLoginLogList(env.DB)
	alphaAll, err := tenantLogs.Handle(zhCtx, alphaSub, audit.TenantLoginLogListInput{})
	if err != nil {
		t.Fatal(err)
	}
	if alphaAll.Total != 3 {
		t.Fatalf("alpha total = %d, want 3 (only Alice); items=%+v", alphaAll.Total, alphaAll.Items)
	}
	for _, it := range alphaAll.Items {
		if it.SubjectID != alpha.OwnerID || it.SubjectName != "Alice" {
			t.Fatalf("alpha leaked non-member record: %+v", it)
		}
	}
	crossAttempt, err := tenantLogs.Handle(zhCtx, alphaSub, audit.TenantLoginLogListInput{MemberID: beta.OwnerID})
	if err != nil {
		t.Fatal(err)
	}
	if crossAttempt.Total != 0 || len(crossAttempt.Items) != 0 {
		t.Fatalf("cross-tenant member filter leaked: %+v", crossAttempt)
	}

	// 个人视角：Alice 只能看到自己的 3 条记录
	myLogs := audit.NewMyLoginLogList(env.DB)
	aliceMine, err := myLogs.Handle(zhCtx, identity.Subject{Type: member.Type, ID: alpha.OwnerID}, audit.MyLoginLogListInput{})
	if err != nil {
		t.Fatal(err)
	}
	if aliceMine.Total != 3 {
		t.Fatalf("alice mine total = %d, want 3", aliceMine.Total)
	}
}
