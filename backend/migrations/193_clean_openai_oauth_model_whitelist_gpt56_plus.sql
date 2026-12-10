-- Clean OpenAI OAuth model_mapping whitelist to only GPT-5.6+ flagship/general models
--
-- Reference: https://developers.openai.com/zh-Hans/api/docs/models
-- Previous migrations (158 / 192) or earlier model syncs left identity entries such as
-- dated snapshots (gpt-5.2-2025-12-11, gpt-5.2-pro-2025-12-11), realtime/audio models
-- (gpt-realtime-*, gpt-4o-realtime-preview), daybreak/cyber models (gpt-daybreak-*,
-- gpt-5.6-cyber, gpt-6-cyber), and image models (gpt-image-*) in credentials->'model_mapping'.
-- This migration sets the exact GPT-5.6+ model whitelist while preserving only genuine
-- non-identity custom mappings (where key <> value).

UPDATE accounts
SET credentials = jsonb_set(
    COALESCE(credentials, '{}'::jsonb),
    '{model_mapping}',
    (
        '{
            "gpt-6.2": "gpt-6.2-sol",
            "gpt-6.2-sol": "gpt-6.2-sol",
            "gpt-6.2-astra": "gpt-6.2-astra",
            "gpt-6.1": "gpt-6.1-sol",
            "gpt-6.1-sol": "gpt-6.1-sol",
            "gpt-6.1-terra": "gpt-6.1-terra",
            "gpt-6": "gpt-6-astra",
            "gpt-6-astra": "gpt-6-astra",
            "gpt-6-sol": "gpt-6-sol",
            "gpt-6-luna": "gpt-6-luna",
            "gpt-5.6": "gpt-5.6-sol",
            "gpt-5.6-sol": "gpt-5.6-sol",
            "gpt-5.6-terra": "gpt-5.6-terra",
            "gpt-5.6-luna": "gpt-5.6-luna",
            "codex-auto-review": "codex-auto-review"
        }'::jsonb ||
        COALESCE(
            (
                SELECT jsonb_object_agg(kv.key, to_jsonb(kv.value))
                FROM jsonb_each_text(
                    CASE
                        WHEN jsonb_typeof(credentials->'model_mapping') = 'object'
                        THEN credentials->'model_mapping'
                        ELSE '{}'::jsonb
                    END
                ) AS kv(key, value)
                WHERE kv.key <> kv.value
                  AND kv.key NOT IN (
                      'gpt-6-cyber', 'gpt-5.6-cyber',
                      'gpt-daybreak-blue-latest', 'gpt-daybreak-red-latest'
                  )
            ),
            '{}'::jsonb
        )
    ),
    true
)
WHERE platform = 'openai'
  AND type = 'oauth'
  AND deleted_at IS NULL;
