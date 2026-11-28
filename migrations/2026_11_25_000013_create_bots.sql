-- +goose Up
CREATE TABLE bots (
    id         uuid PRIMARY KEY,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    tenant_id  uuid NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    name       text NOT NULL,
    enabled    boolean NOT NULL DEFAULT true,
    settings   jsonb NOT NULL DEFAULT '{}'
);

CREATE INDEX bots_tenant ON bots (tenant_id, created_at);

COMMENT ON TABLE bots IS '机器人：工作区中的 AI 助手或外部 agent，可以作为参与者加入会话';
COMMENT ON COLUMN bots.id IS '主键';
COMMENT ON COLUMN bots.created_at IS '创建时间';
COMMENT ON COLUMN bots.updated_at IS '更新时间';
COMMENT ON COLUMN bots.tenant_id IS '所属工作区 ID';
COMMENT ON COLUMN bots.name IS '机器人的显示名称';
COMMENT ON COLUMN bots.enabled IS '是否启用；停用的机器人不再回复';
COMMENT ON COLUMN bots.settings IS '模型、系统提示词等配置（JSON 对象），内容由具体用途决定';

-- +goose Down
DROP TABLE bots;
