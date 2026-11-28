-- +goose Up
CREATE TABLE conversation_participants (
    id               uuid PRIMARY KEY,
    created_at       timestamptz NOT NULL,
    updated_at       timestamptz NOT NULL,
    conversation_id  uuid NOT NULL REFERENCES conversations (id) ON DELETE CASCADE,
    participant_type text NOT NULL,
    participant_id   text NOT NULL,
    left_at          timestamptz
);

CREATE UNIQUE INDEX conversation_participants_active
    ON conversation_participants (conversation_id, participant_type, participant_id)
    WHERE left_at IS NULL;
CREATE INDEX conversation_participants_history
    ON conversation_participants (conversation_id, participant_type, participant_id, created_at);
CREATE INDEX conversation_participants_participant_active
    ON conversation_participants (participant_type, participant_id, conversation_id)
    WHERE left_at IS NULL;
CREATE INDEX conversation_participants_participant_conv
    ON conversation_participants (participant_type, participant_id, conversation_id);

COMMENT ON TABLE conversation_participants IS '会话参与者记录（联系人、成员等）：带有效期的区间，left_at 为空表示仍在会话中';
COMMENT ON COLUMN conversation_participants.id IS '主键';
COMMENT ON COLUMN conversation_participants.created_at IS '加入会话时间';
COMMENT ON COLUMN conversation_participants.updated_at IS '更新时间';
COMMENT ON COLUMN conversation_participants.conversation_id IS '会话 ID';
COMMENT ON COLUMN conversation_participants.participant_type IS '参与者类型（如 contact、member、bot）';
COMMENT ON COLUMN conversation_participants.participant_id IS '参与者 ID';
COMMENT ON COLUMN conversation_participants.left_at IS '离开会话的时间；为空表示仍在会话中';

-- +goose Down
DROP TABLE conversation_participants;
