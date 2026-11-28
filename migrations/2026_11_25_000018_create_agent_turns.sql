-- +goose Up
CREATE TABLE agent_turns (
    id              uuid PRIMARY KEY,
    created_at      timestamptz NOT NULL,
    updated_at      timestamptz NOT NULL,
    tenant_id       uuid NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    conversation_id uuid NOT NULL REFERENCES conversations (id) ON DELETE CASCADE,
    generation_id   uuid REFERENCES generations (id) ON DELETE SET NULL,
    run_id          text NOT NULL DEFAULT '',
    after_seq       bigint NOT NULL DEFAULT 0,
    turn_order      integer NOT NULL DEFAULT 0,
    role            text NOT NULL CHECK (role IN ('assistant', 'tool')),
    message         jsonb NOT NULL
);

CREATE INDEX agent_turns_conv_order ON agent_turns (tenant_id, conversation_id, after_seq, turn_order, created_at);

COMMENT ON TABLE agent_turns IS 'AI 中间轮次：保存带工具调用的 assistant 与 tool 消息，供 ai/chat 断点审批与恢复上下文';
COMMENT ON COLUMN agent_turns.id IS '主键';
COMMENT ON COLUMN agent_turns.created_at IS '创建时间';
COMMENT ON COLUMN agent_turns.updated_at IS '更新时间';
COMMENT ON COLUMN agent_turns.tenant_id IS '所属工作区 ID';
COMMENT ON COLUMN agent_turns.conversation_id IS '所属会话 ID';
COMMENT ON COLUMN agent_turns.generation_id IS '产生该轮次的生成 ID';
COMMENT ON COLUMN agent_turns.run_id IS '运行 ID';
COMMENT ON COLUMN agent_turns.after_seq IS '基准时间线锚点序号';
COMMENT ON COLUMN agent_turns.turn_order IS '同一锚点序号下的轮次递增顺序';
COMMENT ON COLUMN agent_turns.role IS '消息角色：assistant（带工具调用）或 tool（工具结果）';
COMMENT ON COLUMN agent_turns.message IS '序列化后的 model.Message 内容（JSON 对象）';

-- +goose Down
DROP TABLE agent_turns;
