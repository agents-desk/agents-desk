package bootstrap

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-tenon/tenon/v2/login/logintest"

	"agents-desk/internal/account"
	"agents-desk/internal/apptest"
	"agents-desk/internal/member"
	"agents-desk/internal/platformadmin"
	"agents-desk/internal/platformsettings"
	"agents-desk/internal/tenant"
)

// TestTwoFactorEndToEnd 验证平台管理员端与工作区端的两步认证完整生命周期：
// 绑定、两步登录、换绑、重新生成恢复码、非强制关闭、平台开关强制绑定与禁止关闭、后台管理员重置他人 2FA。
func TestTwoFactorEndToEnd(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		env := apptest.New(t)
		admin, err := platformadmin.NewCreate(env.DB, env.Roles, env.AdminLogins).Handle(ctx, apptest.Admin, "主管理员", "ops@example.com", "password")
		if err != nil {
			t.Fatal(err)
		}
		admin2, err := platformadmin.NewCreate(env.DB, env.Roles, env.AdminLogins).Handle(ctx, apptest.Admin, "副管理员", "ops2@example.com", "password")
		if err != nil {
			t.Fatal(err)
		}
		tn, err := tenant.NewCreate(env.DB, env.Roles, env.MemberLogins, tenant.Addresses{}).Handle(ctx, apptest.Admin, tenant.CreateParams{
			Name: "Alpha", Slug: "alpha", OwnerEmail: "owner@alpha.com", OwnerName: "Owner", OwnerPassword: "password",
		})
		if err != nil {
			t.Fatal(err)
		}
		h := newTestApp(env).routes(nil)

		type sideCase struct {
			name         string
			api          string
			email        string
			targetID     string
			cookieName   string
			toggleSwitch func(bool)
		}
		general := platformsettings.NewGeneralGroup(env.DB)
		setGeneral := func(requireAdmin, requireMember bool) {
			t.Helper()
			if err := general.Update(ctx, func(cur *platformsettings.General) error {
				cur.RequireAdminTwoFactor = requireAdmin
				cur.RequireMemberTwoFactor = requireMember
				return nil
			}); err != nil {
				t.Fatalf("更新平台常规设置失败: %v", err)
			}
		}

		sides := []sideCase{
			{
				name:       "管理员端",
				api:        "/admin/api",
				email:      "ops2@example.com",
				targetID:   admin2.ID,
				cookieName: "__Host-admin",
				toggleSwitch: func(on bool) {
					setGeneral(on, false)
				},
			},
			{
				name:       "工作区端",
				api:        "/api",
				email:      "owner@alpha.com",
				targetID:   tn.OwnerID,
				cookieName: "__Host-session",
				toggleSwitch: func(on bool) {
					setGeneral(false, on)
				},
			},
		}

		for _, side := range sides {
			side.toggleSwitch(false)

			// 1. 开关关闭且未绑定时一步登录成功。
			res := call(h, http.MethodPost, side.api+"/auth/login", `{"email":"`+side.email+`","password":"password"}`, nil)
			if res.status != http.StatusOK || res.cookie == nil || res.cookie.Name != side.cookieName {
				t.Fatalf("一步登录失败: status=%d body=%s cookie=%v", res.status, res.body, res.cookie)
			}
			var loginRes account.LoginResult
			if err := json.Unmarshal([]byte(res.body), &loginRes); err != nil || loginRes.Status != account.LoginAuthenticated {
				t.Fatalf("一步登录响应异常: %s", res.body)
			}
			session := res.cookie

			// 2. 读取初始状态 -> 开始绑定 -> 6 位码确认启用。
			res = call(h, http.MethodGet, side.api+"/me/two-factor", "", session)
			var st account.TwoFactorStatus
			if res.status != http.StatusOK || json.Unmarshal([]byte(res.body), &st) != nil || st.Enabled || st.Required {
				t.Fatalf("初始状态异常: status=%d body=%s", res.status, res.body)
			}
			res = call(h, http.MethodPost, side.api+"/me/two-factor/setup", "", session)
			var setup account.TwoFactorSetup
			if res.status != http.StatusOK || json.Unmarshal([]byte(res.body), &setup) != nil || setup.Secret == "" || !strings.HasPrefix(setup.QRDataURL, "data:image/png;base64,") {
				t.Fatalf("setup 异常: status=%d body=%s", res.status, res.body)
			}
			res = call(h, http.MethodPost, side.api+"/me/two-factor/confirm", `{"code":"`+logintest.TOTP(setup.Secret)+`"}`, session)
			var codesRes account.TwoFactorCodes
			if res.status != http.StatusOK || json.Unmarshal([]byte(res.body), &codesRes) != nil || len(codesRes.RecoveryCodes) != 8 {
				t.Fatalf("confirm 异常: status=%d body=%s", res.status, res.body)
			}
			time.Sleep(30 * time.Second)

			// 3. 已启用 2FA：登录返回 two_factor_required，不签发 cookie；第二步用 TOTP 通过。
			res = call(h, http.MethodPost, side.api+"/auth/login", `{"email":"`+side.email+`","password":"password"}`, nil)
			if res.status != http.StatusOK || res.cookie != nil {
				t.Fatalf("启用 2FA 后第一步不应签发 cookie: status=%d cookie=%v", res.status, res.cookie)
			}
			if err := json.Unmarshal([]byte(res.body), &loginRes); err != nil || loginRes.Status != account.LoginTwoFactorRequired || loginRes.Pending == "" {
				t.Fatalf("启用 2FA 后第一步响应异常: %s", res.body)
			}
			res = call(h, http.MethodPost, side.api+"/auth/login/two-factor", `{"pending":"`+loginRes.Pending+`","code":"`+logintest.TOTP(setup.Secret)+`"}`, nil)
			if res.status != http.StatusNoContent || res.cookie == nil {
				t.Fatalf("第二步 TOTP 登录失败: status=%d body=%s", res.status, res.body)
			}
			otherSession := res.cookie
			time.Sleep(30 * time.Second)

			// 4. 更换验证器设备：先验密码拿新二维码，确认后撤销其他设备会话并返回新恢复码。
			res = call(h, http.MethodPost, side.api+"/me/two-factor/rotate/start", `{"current_password":"wrong"}`, session)
			if res.status != http.StatusUnprocessableEntity || res.code != "account.wrong_password" {
				t.Fatalf("错误密码应返回 422 account.wrong_password: status=%d body=%s", res.status, res.body)
			}
			res = call(h, http.MethodPost, side.api+"/me/two-factor/rotate/start", `{"current_password":"password"}`, session)
			var rot account.TwoFactorRotate
			if res.status != http.StatusOK || json.Unmarshal([]byte(res.body), &rot) != nil || rot.Token == "" || rot.Secret == setup.Secret {
				t.Fatalf("rotate start 异常: status=%d body=%s", res.status, res.body)
			}
			res = call(h, http.MethodPost, side.api+"/me/two-factor/rotate/confirm", `{"token":"`+rot.Token+`","code":"`+logintest.TOTP(rot.Secret)+`"}`, session)
			if res.status != http.StatusOK || json.Unmarshal([]byte(res.body), &codesRes) != nil || len(codesRes.RecoveryCodes) != 8 {
				t.Fatalf("rotate confirm 异常: status=%d body=%s", res.status, res.body)
			}
			if r := call(h, http.MethodGet, side.api+"/me", "", otherSession); r.status != http.StatusUnauthorized {
				t.Fatalf("换绑后其他会话应失效: status=%d", r.status)
			}
			time.Sleep(30 * time.Second)

			// 5. 重新生成恢复码。
			res = call(h, http.MethodPost, side.api+"/me/two-factor/recovery-codes", `{"current_password":"password"}`, session)
			if res.status != http.StatusOK || json.Unmarshal([]byte(res.body), &codesRes) != nil || len(codesRes.RecoveryCodes) != 8 {
				t.Fatalf("重新生成恢复码失败: status=%d body=%s", res.status, res.body)
			}

			// 6. 打开平台强制开关后，禁止自行关闭 2FA。
			side.toggleSwitch(true)
			res = call(h, http.MethodPost, side.api+"/me/two-factor/disable", `{"current_password":"password"}`, session)
			if res.status != http.StatusForbidden || res.code != "account.two_factor_required" {
				t.Fatalf("强制模式下应禁止自行关闭: status=%d body=%s", res.status, res.body)
			}

			// 7. 关掉开关后允许自行关闭；再打开强制开关，未绑定用户登录进入 enroll_required 强制绑定流程。
			side.toggleSwitch(false)
			res = call(h, http.MethodPost, side.api+"/me/two-factor/disable", `{"current_password":"password"}`, session)
			if res.status != http.StatusNoContent {
				t.Fatalf("非强制模式关闭失败: status=%d body=%s", res.status, res.body)
			}

			side.toggleSwitch(true)
			res = call(h, http.MethodPost, side.api+"/auth/login", `{"email":"`+side.email+`","password":"password"}`, nil)
			if res.status != http.StatusOK || res.cookie != nil {
				t.Fatalf("强制绑定第一步不应签发 cookie: status=%d cookie=%v", res.status, res.cookie)
			}
			if err := json.Unmarshal([]byte(res.body), &loginRes); err != nil || loginRes.Status != account.LoginEnrollRequired || loginRes.Enroll == "" || loginRes.TOTP == nil {
				t.Fatalf("强制绑定第一步响应异常: %s", res.body)
			}
			res = call(h, http.MethodPost, side.api+"/auth/login/enroll-two-factor", `{"enroll":"`+loginRes.Enroll+`","code":"`+logintest.TOTP(loginRes.TOTP.Secret)+`"}`, nil)
			if res.status != http.StatusOK || res.cookie == nil || json.Unmarshal([]byte(res.body), &codesRes) != nil || len(codesRes.RecoveryCodes) != 8 {
				t.Fatalf("强制绑定确认失败: status=%d body=%s cookie=%v", res.status, res.body, res.cookie)
			}
			enrolledSession := res.cookie
			side.toggleSwitch(false)

			// 8. 平台主管理员在后台重置目标账号的 2FA，目标会话立即失效，且主管理员不能重置自己。
			adminRes := call(h, http.MethodPost, "/admin/api/auth/login", `{"email":"ops@example.com","password":"password"}`, nil)
			if adminRes.status != http.StatusOK || adminRes.cookie == nil {
				t.Fatalf("主管理员登录失败: status=%d body=%s", adminRes.status, adminRes.body)
			}
			adminCookie := adminRes.cookie

			if side.api == "/admin/api" {
				selfRes := call(h, http.MethodPost, "/admin/api/admins/"+admin.ID+"/reset-two-factor", "", adminCookie)
				if selfRes.status != http.StatusForbidden || selfRes.code != "platform_admin.self" {
					t.Fatalf("管理员不能重置自己的 2FA: status=%d body=%s", selfRes.status, selfRes.body)
				}
				resetRes := call(h, http.MethodPost, "/admin/api/admins/"+side.targetID+"/reset-two-factor", "", adminCookie)
				var dto platformadmin.AdminDTO
				if resetRes.status != http.StatusOK || json.Unmarshal([]byte(resetRes.body), &dto) != nil || dto.TwoFactorEnabled {
					t.Fatalf("后台重置管理员 2FA 失败: status=%d body=%s", resetRes.status, resetRes.body)
				}
			} else {
				resetRes := call(h, http.MethodPost, "/admin/api/members/"+side.targetID+"/reset-two-factor", "", adminCookie)
				var dto member.AdminMemberDTO
				if resetRes.status != http.StatusOK || json.Unmarshal([]byte(resetRes.body), &dto) != nil || dto.TwoFactorEnabled {
					t.Fatalf("后台重置成员 2FA 失败: status=%d body=%s", resetRes.status, resetRes.body)
				}
			}
			if r := call(h, http.MethodGet, side.api+"/me", "", enrolledSession); r.status != http.StatusUnauthorized {
				t.Fatalf("后台重置 2FA 后目标旧会话应失效: status=%d", r.status)
			}
		}

		// 验证代为登录会话无法操作成员自己的 2FA 写接口。
		adminLogin := call(h, http.MethodPost, "/admin/api/auth/login", `{"email":"ops@example.com","password":"password"}`, nil)
		impRes := call(h, http.MethodPost, "/admin/api/tenants/"+tn.ID+"/impersonate", `{"member_id":"`+tn.OwnerID+`","reason":"排查问题"}`, adminLogin.cookie)
		if impRes.status != http.StatusOK {
			t.Fatalf("发起代登失败: status=%d body=%s", impRes.status, impRes.body)
		}
		var impOut tenant.ImpersonateResult
		if err := json.Unmarshal([]byte(impRes.body), &impOut); err != nil {
			t.Fatalf("解析代登响应失败: %v", err)
		}
		var impCookie *http.Cookie
		for _, ck := range impRes.cookies {
			if ck.Name == "__Host-impersonation" {
				impCookie = ck
			}
		}
		if impCookie == nil {
			t.Fatalf("未写入代登 cookie: %+v", impOut)
		}
		if r := call(h, http.MethodPost, "/api/me/two-factor/setup", "", impCookie); r.status != http.StatusForbidden {
			t.Fatalf("代为登录不应允许修改成员 2FA: status=%d body=%s", r.status, r.body)
		}
	})
}
