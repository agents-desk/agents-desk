-- +goose Up
ALTER TABLE chats
    ADD COLUMN auto_translate boolean NOT NULL DEFAULT false,
    ADD COLUMN peer_meta jsonb NOT NULL DEFAULT '{}'::jsonb,
    ADD COLUMN history_exhausted boolean NOT NULL DEFAULT false;

-- 将历史 channels.settings.synced_peers 中的 Telegram 对端元数据回填至 chats.peer_meta
UPDATE chats c
SET peer_meta = jsonb_strip_nulls(jsonb_build_object(
    'peer_type', p->>'peer_type',
    'peer_id', CASE WHEN (p->>'peer_id') ~ '^-?[0-9]+$' THEN (p->>'peer_id')::bigint ELSE NULL END,
    'access_hash', p->>'access_hash',
    'title', p->>'title',
    'username', p->>'username',
    'is_group', COALESCE((p->>'is_group')::boolean, false)
))
FROM channels ch,
     LATERAL jsonb_array_elements(
         CASE
             WHEN jsonb_typeof(ch.settings->'synced_peers') = 'array' THEN ch.settings->'synced_peers'
             ELSE '[]'::jsonb
         END
     ) AS p
WHERE c.channel_id = ch.id
  AND c.tenant_id = ch.tenant_id
  AND ch.kind = 'telegram_account'
  AND c.external_chat_id <> ''
  AND p->>'external_chat_id' = c.external_chat_id;

COMMENT ON COLUMN chats.auto_translate IS '外部商务聊天是否开启自动翻译（Telegram 个人号默认关闭，开启后入站与浏览自动翻译）';
COMMENT ON COLUMN chats.peer_meta IS '外部渠道对端访问元数据（JSON 对象，如 Telegram 的 peer_type/peer_id/access_hash/username/is_group）';
COMMENT ON COLUMN chats.history_exhausted IS '外部渠道更早历史消息是否已全部同步完毕';

-- +goose Down
ALTER TABLE chats
    DROP COLUMN history_exhausted,
    DROP COLUMN peer_meta,
    DROP COLUMN auto_translate;
