-- +goose Up
CREATE TABLE channels (
    id              uuid PRIMARY KEY,
    created_at      timestamptz NOT NULL,
    updated_at      timestamptz NOT NULL,
    tenant_id       uuid NOT NULL REFERENCES tenants (id),
    kind            text NOT NULL,
    audience        text NOT NULL DEFAULT 'customer' CHECK (audience IN ('customer', 'partner', 'internal')),
    name            text NOT NULL,
    settings        jsonb NOT NULL DEFAULT '{}',
    team_id         uuid REFERENCES teams (id) ON DELETE SET NULL,
    owner_member_id uuid REFERENCES members (id) ON DELETE SET NULL,
    public_code     text,
    enabled         boolean NOT NULL DEFAULT true,
    archived_at     timestamptz
);

CREATE INDEX channels_tenant ON channels (tenant_id);
CREATE INDEX channels_tenant_owner ON channels (tenant_id, owner_member_id) WHERE owner_member_id IS NOT NULL;
CREATE UNIQUE INDEX channels_public_code_unique ON channels (public_code) WHERE public_code IS NOT NULL;
CREATE INDEX channels_tenant_audience ON channels (tenant_id, audience);
CREATE INDEX channels_tenant_active ON channels (tenant_id, kind) WHERE archived_at IS NULL;

COMMENT ON TABLE channels IS '接入渠道：工作区收发外部消息的具体入口（如网页聊天插件、Telegram 机器人、测试渠道）';
COMMENT ON COLUMN channels.id IS '主键';
COMMENT ON COLUMN channels.created_at IS '创建时间';
COMMENT ON COLUMN channels.updated_at IS '更新时间';
COMMENT ON COLUMN channels.tenant_id IS '所属工作区 ID';
COMMENT ON COLUMN channels.kind IS '渠道类型，决定由哪个连接器收发消息';
COMMENT ON COLUMN channels.audience IS '渠道服务对象：customer（外部客户）、partner（合作商家/商务）或 internal（内部员工）';
COMMENT ON COLUMN channels.name IS '渠道名称';
COMMENT ON COLUMN channels.settings IS '渠道连接器配置（JSON 对象）';
COMMENT ON COLUMN channels.team_id IS '新会话默认进入的团队收件箱 ID；为空表示进入未指派';
COMMENT ON COLUMN channels.owner_member_id IS '个人商务渠道所属的工作区成员 ID；为空表示工作区公共客服渠道';
COMMENT ON COLUMN channels.public_code IS '网页商务链接的公开短码，用于 /c/{code} 短链访问与重置访问码；非商务链接为空';
COMMENT ON COLUMN channels.enabled IS '是否启用该渠道';
COMMENT ON COLUMN channels.archived_at IS '渠道归档时间，保留历史会话与报表关联；未归档时为空';

-- +goose Down
DROP TABLE channels;
