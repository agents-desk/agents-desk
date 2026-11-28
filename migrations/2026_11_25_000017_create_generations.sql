-- +goose Up
CREATE TABLE generations (
    id                uuid PRIMARY KEY,
    created_at        timestamptz NOT NULL,
    updated_at        timestamptz NOT NULL,
    tenant_id         uuid NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    conversation_id   uuid NOT NULL REFERENCES conversations (id) ON DELETE CASCADE,
    actor_id          uuid NOT NULL REFERENCES bots (id) ON DELETE CASCADE,
    trigger_item_id   uuid NOT NULL REFERENCES timeline_items (id) ON DELETE CASCADE,
    state             text NOT NULL CHECK (state IN ('pending', 'streaming', 'waiting_approval', 'completed', 'failed', 'canceled')),
    mode              text NOT NULL DEFAULT 'reply' CHECK (mode IN ('reply', 'draft')),
    run_id            text NOT NULL DEFAULT '',
    trigger_seq       bigint NOT NULL DEFAULT 0,
    cancel_reason     text NOT NULL DEFAULT '',
    parts             jsonb NOT NULL DEFAULT '{}',
    checkpoint_seq     bigint NOT NULL DEFAULT 0,
    pending_approvals jsonb NOT NULL DEFAULT '[]',
    tool_calls        jsonb NOT NULL DEFAULT '[]',
    citations         jsonb NOT NULL DEFAULT '[]',
    prompt_version    text NOT NULL DEFAULT '',
    item_id           uuid REFERENCES timeline_items (id) ON DELETE SET NULL,
    error             text NOT NULL DEFAULT '',
    usage             jsonb NOT NULL DEFAULT '{}',
    expires_at        timestamptz NOT NULL,
    CONSTRAINT generations_completed_item_check CHECK (state <> 'completed' OR mode = 'draft' OR item_id IS NOT NULL)
);

ALTER TABLE timeline_items
    ADD CONSTRAINT timeline_items_generation_id_fkey
        FOREIGN KEY (generation_id) REFERENCES generations (id) ON DELETE SET NULL;

CREATE UNIQUE INDEX generations_trigger ON generations (conversation_id, trigger_item_id, actor_id);
CREATE INDEX generations_tenant_conversation_active ON generations (tenant_id, conversation_id, created_at)
    WHERE state IN ('pending', 'streaming', 'waiting_approval');
CREATE INDEX generations_expires_active ON generations (expires_at)
    WHERE state IN ('pending', 'streaming', 'waiting_approval');
CREATE UNIQUE INDEX generations_one_active_per_conversation ON generations (conversation_id)
    WHERE state IN ('pending', 'streaming', 'waiting_approval');

COMMENT ON TABLE generations IS 'AI 回复的生成：可变、短生命周期，定稿时在同一个事务里追加一条时间线消息';
COMMENT ON COLUMN generations.id IS '主键';
COMMENT ON COLUMN generations.created_at IS '创建时间';
COMMENT ON COLUMN generations.updated_at IS '更新时间';
COMMENT ON COLUMN generations.tenant_id IS '所属工作区 ID';
COMMENT ON COLUMN generations.conversation_id IS '生成所在的会话 ID';
COMMENT ON COLUMN generations.actor_id IS '产出回复的机器人 ID';
COMMENT ON COLUMN generations.trigger_item_id IS '触发这次生成的时间线项 ID；同一机器人对同一触发项只生成一次';
COMMENT ON COLUMN generations.state IS '阶段：pending、streaming、waiting_approval、completed、failed 或 canceled';
COMMENT ON COLUMN generations.mode IS '生成模式：reply 直接回复并入时间线，draft 副驾驶草稿（不直接发送）';
COMMENT ON COLUMN generations.run_id IS '底层 ai/chat.Run 的运行标识，用于跨实例续传、插话和取消';
COMMENT ON COLUMN generations.trigger_seq IS '触发这次生成的消息时间线序号';
COMMENT ON COLUMN generations.cancel_reason IS '取消原因：manual、human_takeover、barge_in、conversation_closed 或 merged';
COMMENT ON COLUMN generations.parts IS '已产出的内容（JSON 对象），例如 text';
COMMENT ON COLUMN generations.checkpoint_seq IS '产出片段的序号，客户端用它续上气泡';
COMMENT ON COLUMN generations.pending_approvals IS '等待成员确认的工具调用列表（JSON 数组）';
COMMENT ON COLUMN generations.tool_calls IS '本次生成执行的工具调用与耗时记录（JSON 数组）';
COMMENT ON COLUMN generations.citations IS '本次生成引用的知识库切片证据列表（JSON 数组）';
COMMENT ON COLUMN generations.prompt_version IS '触发本次生成时所使用的提示词版本标识';
COMMENT ON COLUMN generations.item_id IS '定稿后的时间线项 ID；未定稿时为空';
COMMENT ON COLUMN generations.error IS '失败原因，便于排障';
COMMENT ON COLUMN generations.usage IS '模型用量（JSON 对象）';
COMMENT ON COLUMN generations.expires_at IS '有效期；超过它仍未结束的生成由定时任务标记为失败';

-- +goose Down
ALTER TABLE timeline_items DROP CONSTRAINT timeline_items_generation_id_fkey;
DROP TABLE generations;
