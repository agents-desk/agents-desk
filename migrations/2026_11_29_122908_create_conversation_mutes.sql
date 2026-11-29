-- +goose Up
CREATE TABLE conversation_mutes (
    tenant_id       uuid NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    member_id       uuid NOT NULL REFERENCES members (id) ON DELETE CASCADE,
    conversation_id uuid NOT NULL REFERENCES conversations (id) ON DELETE CASCADE,
    created_at      timestamptz NOT NULL,
    PRIMARY KEY (member_id, conversation_id)
);

CREATE INDEX conversation_mutes_tenant_member ON conversation_mutes (tenant_id, member_id);
CREATE INDEX conversation_mutes_conv ON conversation_mutes (conversation_id);

COMMENT ON TABLE conversation_mutes IS '成员对指定会话（含客服会话、工单、内部聊天与商务沟通）的静音免打扰记录';
COMMENT ON COLUMN conversation_mutes.tenant_id IS '所属工作区 ID';
COMMENT ON COLUMN conversation_mutes.member_id IS '成员 ID';
COMMENT ON COLUMN conversation_mutes.conversation_id IS '被静音的会话 ID';
COMMENT ON COLUMN conversation_mutes.created_at IS '开启静音免打扰的时间';

-- +goose Down
DROP TABLE conversation_mutes;
