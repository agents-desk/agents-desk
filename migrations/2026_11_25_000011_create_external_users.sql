-- +goose Up
CREATE TABLE external_users (
    id          uuid PRIMARY KEY,
    created_at  timestamptz NOT NULL,
    updated_at  timestamptz NOT NULL,
    tenant_id   uuid NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    channel_id  uuid NOT NULL REFERENCES channels (id) ON DELETE CASCADE,
    external_id text NOT NULL,
    name        text NOT NULL DEFAULT '',
    avatar_url  text NOT NULL DEFAULT '',
    metadata    jsonb NOT NULL DEFAULT '{}',
    CONSTRAINT external_users_channel_external_unique UNIQUE (tenant_id, channel_id, external_id)
);

CREATE INDEX external_users_tenant_channel ON external_users (tenant_id, channel_id);

COMMENT ON TABLE external_users IS '外部群发言人轻量资料：记录群内 @ 机器人或外部群发言人的显示名称与平台账号，不写入客户联系人表';
COMMENT ON COLUMN external_users.id IS '主键';
COMMENT ON COLUMN external_users.created_at IS '创建时间';
COMMENT ON COLUMN external_users.updated_at IS '更新时间';
COMMENT ON COLUMN external_users.tenant_id IS '所属工作区 ID';
COMMENT ON COLUMN external_users.channel_id IS '所属渠道 ID';
COMMENT ON COLUMN external_users.external_id IS '发言人在第三方平台中的用户标识（用于展示与回复时 @ 提及）';
COMMENT ON COLUMN external_users.name IS '发言人显示名称';
COMMENT ON COLUMN external_users.avatar_url IS '发言人头像地址';
COMMENT ON COLUMN external_users.metadata IS '渠道特定的发言人元数据（JSON 对象）';

-- +goose Down
DROP TABLE external_users;
