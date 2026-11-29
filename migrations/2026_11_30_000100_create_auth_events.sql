-- +goose Up
CREATE TABLE auth_events (
    id uuid PRIMARY KEY,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    tenant text NOT NULL,
    subject_type text NOT NULL,
    subject_id text NOT NULL,
    event text NOT NULL,
    method text NOT NULL,
    reason text NOT NULL,
    identifier_kind text NOT NULL,
    identifier text NOT NULL,
    ip text NOT NULL,
    user_agent text NOT NULL,
    request_id text NOT NULL
);
CREATE INDEX auth_events_subject ON auth_events (subject_type, subject_id, id);
CREATE INDEX auth_events_tenant_subject_type ON auth_events (tenant, subject_type, id);
CREATE INDEX auth_events_created_at ON auth_events (created_at);
COMMENT ON TABLE auth_events IS '认证事件日志：记录账号体系的登录成功、登录失败、退出登录、密码重置与二次验证变更';
COMMENT ON COLUMN auth_events.id IS '主键（UUIDv7，按时间递增）';
COMMENT ON COLUMN auth_events.created_at IS '事件发生时间';
COMMENT ON COLUMN auth_events.updated_at IS '更新时间';
COMMENT ON COLUMN auth_events.tenant IS 'PerTenant 账号体系所属的租户；全局账号体系为空字符串';
COMMENT ON COLUMN auth_events.subject_type IS '账号体系的主体类型';
COMMENT ON COLUMN auth_events.subject_id IS '命中的主体 ID；未匹配到已注册账号的失败尝试为空字符串';
COMMENT ON COLUMN auth_events.event IS '事件类型：signed_in、sign_in_failed、signed_out、password_reset、two_factor_enabled、two_factor_disabled';
COMMENT ON COLUMN auth_events.method IS '认证方式，多个方式以空格分隔（如 password、password totp、email、google、passkey）';
COMMENT ON COLUMN auth_events.reason IS '失败原因码；成功事件为空字符串';
COMMENT ON COLUMN auth_events.identifier_kind IS '本次尝试使用的登录标识类型（如 email、phone、username、google、passkey）；无特定标识时为空字符串';
COMMENT ON COLUMN auth_events.identifier IS '本次尝试使用的登录标识规范化值；无特定标识时为空字符串';
COMMENT ON COLUMN auth_events.ip IS '客户端 IP 地址';
COMMENT ON COLUMN auth_events.user_agent IS '客户端 User-Agent（最长 255 字符）';
COMMENT ON COLUMN auth_events.request_id IS '触发本次认证事件的请求 ID';

-- +goose Down
DROP TABLE auth_events;
