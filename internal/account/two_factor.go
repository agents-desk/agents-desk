package account

import (
	"context"
	"encoding/base64"
	"log/slog"
	"net/http"
	"strings"

	"github.com/cockroachdb/errors"
	"github.com/danielgtaylor/huma/v2"
	"github.com/uptrace/bun"
	"rsc.io/qr"

	"github.com/go-tenon/tenon/v2/activity"
	"github.com/go-tenon/tenon/v2/apitoken"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/errorx"
	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/login"
)

// ErrTwoFactorRequired 表示管理员已开启强制两步认证，用户不能自行关闭。
var ErrTwoFactorRequired = errorx.Define(errorx.PermissionDenied, "account.two_factor_required")

// LoginStatus 表示登录接口返回的处理阶段。
type LoginStatus string

const (
	LoginAuthenticated     LoginStatus = "authenticated"       // 登录已完成并写入会话 cookie
	LoginTwoFactorRequired LoginStatus = "two_factor_required" // 需提交 TOTP 动态码或恢复码完成第二步
	LoginEnrollRequired    LoginStatus = "enroll_required"     // 平台已强制要求两步认证，需先扫码绑定验证器
)

// LoginResult 是账号密码登录的响应体。
type LoginResult struct {
	Status  LoginStatus     `json:"status" enum:"authenticated,two_factor_required,enroll_required"`
	Pending string          `json:"pending,omitempty" doc:"待完成两步认证的凭证"`
	Enroll  string          `json:"enroll,omitempty" doc:"待完成首次强制绑定两步认证的凭证"`
	TOTP    *TwoFactorSetup `json:"totp,omitempty" doc:"强制绑定时生成的二维码与手动密钥"`
}

// TwoFactorLoginInput 是提交两步认证第二步的请求。
type TwoFactorLoginInput struct {
	Body struct {
		Pending string `json:"pending" minLength:"1" maxLength:"256"`
		Code    string `json:"code" minLength:"1" maxLength:"32"`
	}
}

// EnrollTwoFactorInput 是强制首次绑定两步认证的确认请求。
type EnrollTwoFactorInput struct {
	Body struct {
		Enroll string `json:"enroll" minLength:"1" maxLength:"256"`
		Code   string `json:"code" minLength:"1" maxLength:"16"`
	}
}

// TwoFactorStatus 是当前账号的两步认证状态。
type TwoFactorStatus struct {
	Enabled           bool `json:"enabled"`             // 是否已启用两步认证
	Required          bool `json:"required"`            // 平台当前是否对该端强制要求两步认证
	RecoveryCodesLeft int  `json:"recovery_codes_left"` // 剩余可用的恢复码数量
}

// TwoFactorStatusOutput 是读取两步认证状态的响应。
type TwoFactorStatusOutput struct {
	Body TwoFactorStatus
}

// TwoFactorSetup 是开启或强制绑定 TOTP 时交给前端的扫码信息。
type TwoFactorSetup struct {
	Secret    string `json:"secret" doc:"base32 密钥，供无法扫码时手动输入"`
	URI       string `json:"uri" doc:"otpauth:// 标准链接"`
	QRDataURL string `json:"qr_data_url" doc:"PNG 格式二维码 Data URL"`
}

// TwoFactorSetupOutput 是开始绑定两步认证的响应。
type TwoFactorSetupOutput struct {
	Body TwoFactorSetup
}

// TwoFactorRotate 是开始更换验证器设备时交给前端的换绑凭证与新二维码。
type TwoFactorRotate struct {
	Token     string `json:"token" doc:"换绑确认凭证"`
	Secret    string `json:"secret" doc:"新验证器的 base32 密钥"`
	URI       string `json:"uri" doc:"新验证器的 otpauth:// 标准链接"`
	QRDataURL string `json:"qr_data_url" doc:"新验证器的 PNG 二维码 Data URL"`
}

// TwoFactorRotateOutput 是开始更换验证器设备的响应。
type TwoFactorRotateOutput struct {
	Body TwoFactorRotate
}

// TwoFactorCodes 是确认启用、换绑或重新生成后返回的一次性恢复码列表。
type TwoFactorCodes struct {
	RecoveryCodes []string `json:"recovery_codes"`
}

// TwoFactorCodesOutput 是返回恢复码列表的响应。
type TwoFactorCodesOutput struct {
	Body TwoFactorCodes
}

// TwoFactorCodeInput 是提交 6 位动态验证码的请求。
type TwoFactorCodeInput struct {
	Body struct {
		Code string `json:"code" minLength:"1" maxLength:"16"`
	}
}

// TwoFactorPasswordInput 是需要当前密码确认身份的请求。
type TwoFactorPasswordInput struct {
	Body struct {
		CurrentPassword string `json:"current_password" minLength:"1" maxLength:"128"`
	}
}

// TwoFactorRotateConfirmInput 是确认更换验证器设备的请求。
type TwoFactorRotateConfirmInput struct {
	Body struct {
		Token string `json:"token" minLength:"1" maxLength:"256"`
		Code  string `json:"code" minLength:"1" maxLength:"16"`
	}
}

// RenderTOTPQR 把 otpauth:// 链接编码为 PNG 格式的 Data URL，供网页与客户端直接展示扫码。
func RenderTOTPQR(uri string) (string, error) {
	code, err := qr.Encode(uri, qr.M)
	if err != nil {
		return "", errors.Wrap(err, "encode totp qr")
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(code.PNG()), nil
}

// TwoFactor 管理调用者自己的谷歌验证器两步认证。平台管理员和工作区成员各用自己的 login.Realm 和 apitoken.Store 构造一个。
type TwoFactor struct {
	db     *bun.DB
	logins *login.Realm
	tokens *apitoken.Store
}

// NewTwoFactor 返回两步认证管理动作。
func NewTwoFactor(db *bun.DB, logins *login.Realm, tokens *apitoken.Store) *TwoFactor {
	return &TwoFactor{db: db, logins: logins, tokens: tokens}
}

// Status 读取 sub 当前的两步认证状态、强制策略与剩余恢复码数量。
func (a *TwoFactor) Status(ctx context.Context, sub identity.Subject) (TwoFactorStatus, error) {
	enabled, err := a.logins.TwoFactorEnabled(ctx, sub.Ref())
	if err != nil {
		return TwoFactorStatus{}, err
	}
	policy, err := a.logins.Policy(ctx)
	if err != nil {
		return TwoFactorStatus{}, err
	}
	var left int
	if enabled {
		left, err = a.logins.RecoveryCodesLeft(ctx, sub.Ref())
		if err != nil {
			return TwoFactorStatus{}, err
		}
	}
	return TwoFactorStatus{
		Enabled:           enabled,
		Required:          policy.RequireTwoFactor,
		RecoveryCodesLeft: left,
	}, nil
}

// Setup 为 sub 生成待确认的 TOTP 密钥与二维码；已启用时返回 login.ErrTwoFactorEnabled。
func (a *TwoFactor) Setup(ctx context.Context, sub identity.Subject) (TwoFactorSetup, error) {
	accountName, err := a.accountLabel(ctx, sub.Ref())
	if err != nil {
		return TwoFactorSetup{}, err
	}
	setup, err := a.logins.SetupTOTP(ctx, a.db, sub.Ref(), accountName)
	if err != nil {
		return TwoFactorSetup{}, err
	}
	qrDataURL, err := RenderTOTPQR(setup.URI)
	if err != nil {
		return TwoFactorSetup{}, err
	}
	return TwoFactorSetup{Secret: setup.Secret, URI: setup.URI, QRDataURL: qrDataURL}, nil
}

// Confirm 用验证器上的 6 位动态码确认启用两步认证，记录操作日志并返回 8 个一次性恢复码。
func (a *TwoFactor) Confirm(ctx context.Context, sub identity.Subject, code string) ([]string, error) {
	var codes []string
	err := database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
		var err error
		codes, err = a.logins.ConfirmTOTP(ctx, tx, sub.Ref(), strings.TrimSpace(code))
		if err != nil {
			if errors.Is(err, login.ErrInvalidCode) {
				return login.ErrInvalidCode.New(errorx.Field("code"))
			}
			return err
		}
		return activity.Record(ctx, tx, sub, activity.Activity{
			Event: string(sub.Type) + ".two_factor_enabled", TargetType: string(sub.Type), TargetID: sub.ID,
		})
	})
	if err == nil {
		slog.InfoContext(ctx, "account two-factor enabled", "subject_type", sub.Type, "subject_id", sub.ID)
	}
	return codes, err
}

// RotateStart 校验当前密码后生成更换验证器设备所需的换绑凭证与新二维码，确认前原验证器继续有效。
func (a *TwoFactor) RotateStart(ctx context.Context, sub identity.Subject, currentPassword string) (TwoFactorRotate, error) {
	if err := a.confirmPassword(ctx, sub.Ref(), currentPassword); err != nil {
		return TwoFactorRotate{}, err
	}
	accountName, err := a.accountLabel(ctx, sub.Ref())
	if err != nil {
		return TwoFactorRotate{}, err
	}
	rot, err := a.logins.RotateTOTP(ctx, a.db, sub.Ref(), accountName)
	if err != nil {
		return TwoFactorRotate{}, err
	}
	qrDataURL, err := RenderTOTPQR(rot.URI)
	if err != nil {
		return TwoFactorRotate{}, err
	}
	return TwoFactorRotate{
		Token:     rot.Token,
		Secret:    rot.Secret,
		URI:       rot.URI,
		QRDataURL: qrDataURL,
	}, nil
}

// RotateConfirm 用新验证器上的 6 位动态码确认换绑，原子替换密钥、重新生成恢复码，并撤销其他设备的登录会话。
func (a *TwoFactor) RotateConfirm(ctx context.Context, sub identity.Subject, token, code string) ([]string, error) {
	var codes []string
	err := database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
		var err error
		codes, err = a.logins.ConfirmRotateTOTP(ctx, tx, sub.Ref(), strings.TrimSpace(token), strings.TrimSpace(code))
		if err != nil {
			if errors.Is(err, login.ErrInvalidCode) {
				return login.ErrInvalidCode.New(errorx.Field("code"))
			}
			return err
		}
		return activity.Record(ctx, tx, sub, activity.Activity{
			Event: string(sub.Type) + ".two_factor_rotated", TargetType: string(sub.Type), TargetID: sub.ID,
		})
	})
	if err != nil {
		return nil, err
	}
	if _, err := a.tokens.RevokeOthers(ctx, sub); err != nil {
		return nil, err
	}
	slog.InfoContext(ctx, "account two-factor rotated", "subject_type", sub.Type, "subject_id", sub.ID)
	return codes, nil
}

// RegenerateCodes 校验当前密码后作废旧恢复码并生成新的一组 8 个恢复码。
func (a *TwoFactor) RegenerateCodes(ctx context.Context, sub identity.Subject, currentPassword string) ([]string, error) {
	if err := a.confirmPassword(ctx, sub.Ref(), currentPassword); err != nil {
		return nil, err
	}
	var codes []string
	err := database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
		var err error
		codes, err = a.logins.RegenerateRecoveryCodes(ctx, tx, sub.Ref())
		if err != nil {
			return err
		}
		return activity.Record(ctx, tx, sub, activity.Activity{
			Event: string(sub.Type) + ".recovery_codes_regenerated", TargetType: string(sub.Type), TargetID: sub.ID,
		})
	})
	return codes, err
}

// Disable 在非强制模式下校验当前密码后关闭两步认证；平台已开启强制策略时返回 ErrTwoFactorRequired。
func (a *TwoFactor) Disable(ctx context.Context, sub identity.Subject, currentPassword string) error {
	policy, err := a.logins.Policy(ctx)
	if err != nil {
		return err
	}
	if policy.RequireTwoFactor {
		return ErrTwoFactorRequired.New()
	}
	if err := a.confirmPassword(ctx, sub.Ref(), currentPassword); err != nil {
		return err
	}
	err = database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
		if err := a.logins.DisableTwoFactor(ctx, tx, sub.Ref()); err != nil {
			return err
		}
		return activity.Record(ctx, tx, sub, activity.Activity{
			Event: string(sub.Type) + ".two_factor_disabled", TargetType: string(sub.Type), TargetID: sub.ID,
		})
	})
	if err == nil {
		slog.InfoContext(ctx, "account two-factor disabled", "subject_type", sub.Type, "subject_id", sub.ID)
	}
	return err
}

// confirmPassword 校验当前密码；密码错误时映射为 422 ErrWrongPassword（字段 current_password），避免触发前端 401 登出。
func (a *TwoFactor) confirmPassword(ctx context.Context, ref identity.Ref, password string) error {
	if err := a.logins.Confirm(ctx, ref, password); err != nil {
		if errors.Is(err, login.ErrInvalidCredentials) {
			return ErrWrongPassword.New(errorx.Field("current_password"))
		}
		return err
	}
	return nil
}

// accountLabel 读取验证器 App 中显示的账号名（优先使用绑定邮箱，缺失时回退主体 ID）。
func (a *TwoFactor) accountLabel(ctx context.Context, ref identity.Ref) (string, error) {
	ids, err := a.logins.Identifiers(ctx, ref)
	if err != nil {
		return "", err
	}
	for _, id := range ids {
		if id.Kind == login.KindEmail && id.Value != "" {
			return id.Value, nil
		}
	}
	return ref.ID, nil
}

// StatusHTTP 处理 GET /me/two-factor。
func (a *TwoFactor) StatusHTTP(ctx context.Context, _ *struct{}) (*TwoFactorStatusOutput, error) {
	sub, _ := identity.FromContext(ctx)
	st, err := a.Status(ctx, sub)
	if err != nil {
		return nil, err
	}
	return &TwoFactorStatusOutput{Body: st}, nil
}

// SetupHTTP 处理 POST /me/two-factor/setup。
func (a *TwoFactor) SetupHTTP(ctx context.Context, _ *struct{}) (*TwoFactorSetupOutput, error) {
	sub, _ := identity.FromContext(ctx)
	setup, err := a.Setup(ctx, sub)
	if err != nil {
		return nil, err
	}
	return &TwoFactorSetupOutput{Body: setup}, nil
}

// ConfirmHTTP 处理 POST /me/two-factor/confirm。
func (a *TwoFactor) ConfirmHTTP(ctx context.Context, in *TwoFactorCodeInput) (*TwoFactorCodesOutput, error) {
	sub, _ := identity.FromContext(ctx)
	codes, err := a.Confirm(ctx, sub, in.Body.Code)
	if err != nil {
		return nil, err
	}
	return &TwoFactorCodesOutput{Body: TwoFactorCodes{RecoveryCodes: codes}}, nil
}

// RotateStartHTTP 处理 POST /me/two-factor/rotate/start。
func (a *TwoFactor) RotateStartHTTP(ctx context.Context, in *TwoFactorPasswordInput) (*TwoFactorRotateOutput, error) {
	sub, _ := identity.FromContext(ctx)
	rot, err := a.RotateStart(ctx, sub, in.Body.CurrentPassword)
	if err != nil {
		return nil, err
	}
	return &TwoFactorRotateOutput{Body: rot}, nil
}

// RotateConfirmHTTP 处理 POST /me/two-factor/rotate/confirm。
func (a *TwoFactor) RotateConfirmHTTP(ctx context.Context, in *TwoFactorRotateConfirmInput) (*TwoFactorCodesOutput, error) {
	sub, _ := identity.FromContext(ctx)
	codes, err := a.RotateConfirm(ctx, sub, in.Body.Token, in.Body.Code)
	if err != nil {
		return nil, err
	}
	return &TwoFactorCodesOutput{Body: TwoFactorCodes{RecoveryCodes: codes}}, nil
}

// RegenerateCodesHTTP 处理 POST /me/two-factor/recovery-codes。
func (a *TwoFactor) RegenerateCodesHTTP(ctx context.Context, in *TwoFactorPasswordInput) (*TwoFactorCodesOutput, error) {
	sub, _ := identity.FromContext(ctx)
	codes, err := a.RegenerateCodes(ctx, sub, in.Body.CurrentPassword)
	if err != nil {
		return nil, err
	}
	return &TwoFactorCodesOutput{Body: TwoFactorCodes{RecoveryCodes: codes}}, nil
}

// DisableHTTP 处理 POST /me/two-factor/disable。
func (a *TwoFactor) DisableHTTP(ctx context.Context, in *TwoFactorPasswordInput) (*struct{}, error) {
	sub, _ := identity.FromContext(ctx)
	return nil, a.Disable(ctx, sub, in.Body.CurrentPassword)
}

// RegisterTwoFactorRoutes 在 api 上注册个人两步认证管理接口（查询状态、启用、确认、换绑、重置恢复码、关闭）。
// requireRead 保护状态查询，requireWrite 保护写操作（成员端额外附带 rest.DirectOnly）。
func RegisterTwoFactorRoutes(api *rest.API, requireRead, requireWrite func(*huma.Operation), db *bun.DB, logins *login.Realm, tokens *apitoken.Store) {
	tf := NewTwoFactor(db, logins, tokens)

	op := huma.Operation{OperationID: "auth-two-factor-status", Method: http.MethodGet, Path: "/me/two-factor", Summary: "读取当前账号两步认证状态"}
	requireRead(&op)
	rest.Register(api, op, tf.StatusHTTP)

	op = huma.Operation{OperationID: "auth-two-factor-setup", Method: http.MethodPost, Path: "/me/two-factor/setup", Summary: "生成两步认证二维码与密钥"}
	requireWrite(&op)
	rest.Register(api, op, tf.SetupHTTP)

	op = huma.Operation{OperationID: "auth-two-factor-confirm", Method: http.MethodPost, Path: "/me/two-factor/confirm", Summary: "确认开启两步认证并返回恢复码"}
	requireWrite(&op)
	rest.Register(api, op, tf.ConfirmHTTP)

	op = huma.Operation{OperationID: "auth-two-factor-rotate-start", Method: http.MethodPost, Path: "/me/two-factor/rotate/start", Summary: "校验密码并开始更换验证器设备"}
	requireWrite(&op)
	rest.Register(api, op, tf.RotateStartHTTP)

	op = huma.Operation{OperationID: "auth-two-factor-rotate-confirm", Method: http.MethodPost, Path: "/me/two-factor/rotate/confirm", Summary: "确认更换验证器设备并返回新恢复码"}
	requireWrite(&op)
	rest.Register(api, op, tf.RotateConfirmHTTP)

	op = huma.Operation{OperationID: "auth-two-factor-recovery-codes", Method: http.MethodPost, Path: "/me/two-factor/recovery-codes", Summary: "重新生成一次性恢复码"}
	requireWrite(&op)
	rest.Register(api, op, tf.RegenerateCodesHTTP)

	op = huma.Operation{OperationID: "auth-two-factor-disable", Method: http.MethodPost, Path: "/me/two-factor/disable", Summary: "关闭两步认证", DefaultStatus: http.StatusNoContent}
	requireWrite(&op)
	rest.Register(api, op, tf.DisableHTTP)
}
