-- +goose Up
CREATE TABLE external_groups (
    id              uuid PRIMARY KEY,
    created_at      timestamptz NOT NULL,
    updated_at      timestamptz NOT NULL,
    tenant_id       uuid NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    channel_id      uuid NOT NULL REFERENCES channels (id) ON DELETE CASCADE,
    external_id     text NOT NULL,
    name            text NOT NULL DEFAULT '',
    status          text NOT NULL DEFAULT 'pending_setup' CHECK (status IN ('pending_setup', 'active', 'removed')),
    team_id         uuid REFERENCES teams (id) ON DELETE SET NULL,
    organization_id uuid REFERENCES organizations (id) ON DELETE SET NULL,
    ai_profile_id   uuid,
    language        text NOT NULL DEFAULT '',
    language_manual boolean NOT NULL DEFAULT false,
    metadata        jsonb NOT NULL DEFAULT '{}',
    last_active_at  timestamptz,
    CONSTRAINT external_groups_channel_external_unique UNIQUE (tenant_id, channel_id, external_id)
);

CREATE INDEX external_groups_tenant_channel ON external_groups (tenant_id, channel_id, status);
CREATE INDEX external_groups_tenant_status ON external_groups (tenant_id, status, updated_at DESC);
CREATE INDEX external_groups_tenant_org ON external_groups (tenant_id, organization_id) WHERE organization_id IS NOT NULL;

COMMENT ON TABLE external_groups IS '外部群路由配置：机器人所在第三方群聊的路由、归属团队、组织与语言配置（不搬运群聊日常消息）';
COMMENT ON COLUMN external_groups.id IS '主键';
COMMENT ON COLUMN external_groups.created_at IS '创建时间';
COMMENT ON COLUMN external_groups.updated_at IS '更新时间';
COMMENT ON COLUMN external_groups.tenant_id IS '所属工作区 ID';
COMMENT ON COLUMN external_groups.channel_id IS '所属机器人渠道 ID';
COMMENT ON COLUMN external_groups.external_id IS '第三方平台中的群聊唯一标识（如 Telegram chat_id、企微 chatid）';
COMMENT ON COLUMN external_groups.name IS '外部群名称';
COMMENT ON COLUMN external_groups.status IS '外部群状态：pending_setup（待设置）、active（已启用）或 removed（已移出）';
COMMENT ON COLUMN external_groups.team_id IS '该群请求默认进入的团队收件箱 ID，优先于渠道默认团队';
COMMENT ON COLUMN external_groups.organization_id IS '所属外部组织 ID；为空表示内部群';
COMMENT ON COLUMN external_groups.ai_profile_id IS '该群绑定的 AI 用途 ID；为空表示未启用 AI 接待';
COMMENT ON COLUMN external_groups.language IS '该外部群识别或手动设置的沟通语言（BCP 47）';
COMMENT ON COLUMN external_groups.language_manual IS '群语言是否由成员手动设置';
COMMENT ON COLUMN external_groups.metadata IS '渠道特定的群元数据（JSON 对象）';
COMMENT ON COLUMN external_groups.last_active_at IS '该群最近一次收到机器人请求的时间';

-- +goose Down
DROP TABLE external_groups;
