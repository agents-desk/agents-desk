-- +goose Up
CREATE TABLE ticket_targets (
    id                     uuid PRIMARY KEY,
    created_at             timestamptz NOT NULL,
    updated_at             timestamptz NOT NULL,
    tenant_id              uuid NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    ticket_id              uuid NOT NULL REFERENCES tickets (conversation_id) ON DELETE CASCADE,
    contact_id             uuid REFERENCES contacts (id) ON DELETE CASCADE,
    external_group_id      uuid REFERENCES external_groups (id) ON DELETE CASCADE,
    source_conversation_id uuid REFERENCES conversations (id) ON DELETE SET NULL,
    created_by             uuid REFERENCES members (id) ON DELETE SET NULL,
    CONSTRAINT ticket_targets_peer_xor CHECK ((contact_id IS NOT NULL) <> (external_group_id IS NOT NULL))
);

CREATE UNIQUE INDEX ticket_targets_ticket_contact_unique ON ticket_targets (tenant_id, ticket_id, contact_id) WHERE contact_id IS NOT NULL;
CREATE UNIQUE INDEX ticket_targets_ticket_group_unique ON ticket_targets (tenant_id, ticket_id, external_group_id) WHERE external_group_id IS NOT NULL;
CREATE INDEX ticket_targets_ticket_idx ON ticket_targets (tenant_id, ticket_id);
CREATE INDEX ticket_targets_contact_idx ON ticket_targets (tenant_id, contact_id) WHERE contact_id IS NOT NULL;
CREATE INDEX ticket_targets_group_idx ON ticket_targets (tenant_id, external_group_id) WHERE external_group_id IS NOT NULL;

COMMENT ON TABLE ticket_targets IS '工单与受影响对象（联系人或外部群）的多对多关联表（可选记录触发建单的来源服务型会话）';
COMMENT ON COLUMN ticket_targets.id IS '关联记录 ID（UUIDv7）';
COMMENT ON COLUMN ticket_targets.created_at IS '关联创建时间';
COMMENT ON COLUMN ticket_targets.updated_at IS '关联更新时间';
COMMENT ON COLUMN ticket_targets.tenant_id IS '所属工作区 ID';
COMMENT ON COLUMN ticket_targets.ticket_id IS '工单会话 ID（关联 tickets.conversation_id）';
COMMENT ON COLUMN ticket_targets.contact_id IS '受影响联系人 ID（与 external_group_id 互斥）';
COMMENT ON COLUMN ticket_targets.external_group_id IS '受影响外部群 ID（与 contact_id 互斥）';
COMMENT ON COLUMN ticket_targets.source_conversation_id IS '由哪条服务型会话转成此工单（可选）';
COMMENT ON COLUMN ticket_targets.created_by IS '建立关联的成员 ID（系统自动创建时为空）';

-- +goose Down
DROP TABLE ticket_targets;
