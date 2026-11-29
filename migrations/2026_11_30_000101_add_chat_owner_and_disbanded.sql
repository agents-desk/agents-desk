-- +goose Up
ALTER TABLE chats
    ADD COLUMN owner_id     uuid REFERENCES members (id) ON DELETE SET NULL,
    ADD COLUMN disbanded_at timestamptz;

COMMENT ON COLUMN chats.owner_id IS '内部群聊当前群主成员 ID；单聊、外部聊天及已解散群聊为空';
COMMENT ON COLUMN chats.disbanded_at IS '内部群聊解散时间；为空表示群聊处于活跃状态';

-- 回填存量内部群聊的群主：优先沿用仍在群内的创建者，否则顺延给最早加入的活跃成员。
UPDATE chats ch
SET owner_id = COALESCE(
    (
        SELECT cp.participant_id::uuid
        FROM conversation_participants cp
        WHERE cp.conversation_id = ch.conversation_id
          AND cp.participant_type = 'member'
          AND cp.left_at IS NULL
          AND ch.created_by IS NOT NULL
          AND cp.participant_id = ch.created_by::text
        LIMIT 1
    ),
    (
        SELECT cp.participant_id::uuid
        FROM conversation_participants cp
        WHERE cp.conversation_id = ch.conversation_id
          AND cp.participant_type = 'member'
          AND cp.left_at IS NULL
        ORDER BY cp.created_at ASC, cp.participant_id ASC
        LIMIT 1
    )
)
WHERE ch.scope = 'internal' AND ch.mode = 'group';

-- 将存量已无活跃人类成员的内部群聊标记为已解散。
UPDATE chats ch
SET disbanded_at = ch.updated_at
WHERE ch.scope = 'internal'
  AND ch.mode = 'group'
  AND ch.owner_id IS NULL;

-- +goose Down
ALTER TABLE chats
    DROP COLUMN IF EXISTS disbanded_at,
    DROP COLUMN IF EXISTS owner_id;
