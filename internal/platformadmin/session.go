package platformadmin

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/apitoken"
	"github.com/go-tenon/tenon/v2/errorx"
	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/filesystem/fileapi"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/login"

	"agents-desk/internal/account"
)

// LoginInput 是登录的请求：邮箱和密码。
type LoginInput struct {
	Body struct {
		Email    string `json:"email" format:"email" maxLength:"254"`
		Password string `json:"password" minLength:"1" maxLength:"128"`
	}
}

// SessionOutput 写入或清除平台管理员的会话 cookie。
type SessionOutput struct {
	SetCookie *http.Cookie `header:"Set-Cookie"`
}

// LoginOutput 返回登录阶段结果；直接登录成功时同时写入会话 cookie。
type LoginOutput struct {
	SetCookie *http.Cookie `header:"Set-Cookie"`
	Body      account.LoginResult
}

// EnrollOutput 在强制首次绑定两步认证完成后写入会话 cookie 并返回一次性恢复码。
type EnrollOutput struct {
	SetCookie *http.Cookie `header:"Set-Cookie"`
	Body      account.TwoFactorCodes
}

// Profile 是当前登录的平台管理员，以及他在平台的域上的权限：管理员端据此显示菜单和按钮。
type Profile struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Email        string   `json:"email"`
	AvatarFileID string   `json:"avatar_file_id,omitempty" doc:"头像的文件 ID，修改个人资料时原样传回表示不换头像"`
	AvatarURL    string   `json:"avatar_url" doc:"头像的地址；没有头像时为空"`
	Permissions  []string `json:"permissions"`
}

// ProfileOutput 是当前管理员的响应。
type ProfileOutput struct {
	Body Profile
}

// Session 是平台管理员的登录、退出和当前账号。
type Session struct {
	db       *bun.DB
	logins   *login.Realm
	tokens   *apitoken.Store
	files    *filesystem.Service
	lifetime time.Duration // 浏览器保存会话 cookie 的时长，与登录 token 的最长有效期相同
}

// NewSession 返回平台管理员的会话处理器。
func NewSession(db *bun.DB, logins *login.Realm, tokens *apitoken.Store, files *filesystem.Service, lifetime time.Duration) *Session {
	return &Session{db: db, logins: logins, tokens: tokens, files: files, lifetime: lifetime}
}

// Login 校验邮箱和密码：未开启且不强制两步认证时直接签发登录 token 写进会话 cookie；
// 已启用两步认证时返回待验证凭证；平台强制开启且尚未绑定时返回绑定凭证与二维码。
// 密码错误返回 401，同一个邮箱错太多次返回 429，账号停用时返回 401。
func (s *Session) Login(ctx context.Context, in *LoginInput) (*LoginOutput, error) {
	out, err := s.logins.Password(ctx, login.Email(in.Body.Email), in.Body.Password)
	if err != nil {
		return nil, err
	}
	if out.Pending != "" {
		return &LoginOutput{Body: account.LoginResult{
			Status:  account.LoginTwoFactorRequired,
			Pending: out.Pending,
		}}, nil
	}
	if out.Enroll != "" {
		setup, err := s.logins.EnrollTOTP(ctx, out.Enroll, strings.TrimSpace(in.Body.Email))
		if err != nil {
			return nil, err
		}
		qrDataURL, err := account.RenderTOTPQR(setup.URI)
		if err != nil {
			return nil, err
		}
		return &LoginOutput{Body: account.LoginResult{
			Status: account.LoginEnrollRequired,
			Enroll: out.Enroll,
			TOTP:   &account.TwoFactorSetup{Secret: setup.Secret, URI: setup.URI, QRDataURL: qrDataURL},
		}}, nil
	}
	token, err := s.tokens.Login(ctx, out.Subject, apitoken.Device{})
	if err != nil {
		return nil, err
	}
	return &LoginOutput{
		SetCookie: SessionCookie.Set(token, s.lifetime),
		Body:      account.LoginResult{Status: account.LoginAuthenticated},
	}, nil
}

// LoginTwoFactor 校验谷歌验证器 6 位动态码或恢复码，通过后签发平台管理员会话 cookie。
func (s *Session) LoginTwoFactor(ctx context.Context, in *account.TwoFactorLoginInput) (*SessionOutput, error) {
	out, err := s.logins.TwoFactor(ctx, strings.TrimSpace(in.Body.Pending), strings.TrimSpace(in.Body.Code))
	if err != nil {
		if errors.Is(err, login.ErrInvalidCode) {
			return nil, login.ErrInvalidCode.New(errorx.Field("code"))
		}
		return nil, err
	}
	token, err := s.tokens.Login(ctx, out.Subject, apitoken.Device{})
	if err != nil {
		return nil, err
	}
	return &SessionOutput{SetCookie: SessionCookie.Set(token, s.lifetime)}, nil
}

// LoginEnrollTwoFactor 在强制两步认证模式下确认首次绑定，启用 TOTP、签发会话 cookie 并返回 8 个一次性恢复码。
func (s *Session) LoginEnrollTwoFactor(ctx context.Context, in *account.EnrollTwoFactorInput) (*EnrollOutput, error) {
	out, codes, err := s.logins.CompleteEnroll(ctx, strings.TrimSpace(in.Body.Enroll), strings.TrimSpace(in.Body.Code))
	if err != nil {
		if errors.Is(err, login.ErrInvalidCode) {
			return nil, login.ErrInvalidCode.New(errorx.Field("code"))
		}
		return nil, err
	}
	token, err := s.tokens.Login(ctx, out.Subject, apitoken.Device{})
	if err != nil {
		return nil, err
	}
	return &EnrollOutput{
		SetCookie: SessionCookie.Set(token, s.lifetime),
		Body:      account.TwoFactorCodes{RecoveryCodes: codes},
	}, nil
}

// Logout 撤销这次登录的 token，并清除会话 cookie。
func (s *Session) Logout(ctx context.Context, _ *struct{}) (*SessionOutput, error) {
	sub, _ := identity.FromContext(ctx)
	if err := s.tokens.Revoke(ctx, sub, sub.Credential); err != nil {
		return nil, err
	}
	if err := s.logins.RecordSignOut(ctx, sub); err != nil {
		return nil, err
	}
	return &SessionOutput{SetCookie: SessionCookie.Clear()}, nil
}

// Me 返回当前登录的平台管理员：名字、登录邮箱、头像和权限。
func (s *Session) Me(ctx context.Context, _ *struct{}) (*ProfileOutput, error) {
	sub, _ := identity.FromContext(ctx)
	p, err := loadProfile(ctx, s.db, s.logins, s.files, sub)
	if err != nil {
		return nil, err
	}
	return &ProfileOutput{Body: *p}, nil
}

// loadProfile 读取 sub 的个人资料：名字、登录邮箱、头像的地址，以及本次请求中 sub 的权限。
func loadProfile(ctx context.Context, db bun.IDB, logins *login.Realm, files *filesystem.Service, sub identity.Subject) (*Profile, error) {
	a, err := find(ctx, db, sub.ID)
	if err != nil {
		return nil, err
	}
	ids, err := logins.Identifiers(ctx, a.Ref())
	if err != nil {
		return nil, err
	}
	var email string
	if i := slices.IndexFunc(ids, func(id login.Attached) bool { return id.Kind == login.KindEmail }); i >= 0 {
		email = ids[i].Value
	}
	avatar, err := fileapi.URL(ctx, files, a.AvatarFileID)
	if err != nil {
		return nil, err
	}
	p := &Profile{ID: a.ID, Name: a.Name, Email: email, AvatarURL: avatar, Permissions: sub.Permissions}
	if a.AvatarFileID != nil {
		p.AvatarFileID = a.AvatarFileID.String()
	}
	return p, nil
}
