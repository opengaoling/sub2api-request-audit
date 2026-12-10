-- Restrict default model_mapping whitelist for OpenAI OAuth accounts to GPT-5.6+ models
--
-- Reference: https://developers.openai.com/zh-Hans/api/docs/models
-- Migration 158 previously populated OpenAI OAuth accounts with legacy pre-5.6 and
-- deprecated models (GPT-5.5, GPT-5.4, GPT-5.3, GPT-5.2, o1/o3/o4, GPT-4.1, GPT-4o,
-- GPT-4, GPT-3.5, and GPT-Image 1/1.5/2). This migration updates existing OpenAI OAuth
-- accounts to the GPT-5.6 and later model whitelist while preserving any custom mappings.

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
            "gpt-6-cyber": "gpt-6-cyber",
            "gpt-5.6": "gpt-5.6-sol",
            "gpt-5.6-sol": "gpt-5.6-sol",
            "gpt-5.6-terra": "gpt-5.6-terra",
            "gpt-5.6-luna": "gpt-5.6-luna",
            "gpt-5.6-cyber": "gpt-5.6-cyber",
            "gpt-image-2.5-flare": "gpt-image-2.5-flare",
            "gpt-image-2.5-sunburst": "gpt-image-2.5-sunburst",
            "gpt-image-2.6-flare": "gpt-image-2.6-flare",
            "gpt-image-2.6-sunburst": "gpt-image-2.6-sunburst"
        }'::jsonb ||
        CASE
            WHEN jsonb_typeof(credentials->'model_mapping') = 'object'
            THEN (credentials->'model_mapping') - ARRAY[
                'gpt-5.5', 'gpt-5.5-pro',
                'gpt-5.4', 'gpt-5.4-pro', 'gpt-5.4-mini', 'gpt-5.4-nano',
                'gpt-5.3', 'gpt-5.3-codex', 'gpt-5.3-codex-spark', 'gpt-5.3-chat-latest', 'codex-auto-review',
                'gpt-5.2', 'gpt-5.2-pro', 'gpt-5.2-codex', 'gpt-5.2-chat-latest',
                'gpt-5.1', 'gpt-5.1-codex', 'gpt-5.1-codex-max', 'gpt-5.1-codex-mini',
                'gpt-5', 'gpt-5-mini', 'gpt-5-nano', 'gpt-5-pro', 'gpt-5-codex',
                'o1', 'o1-pro', 'o1-mini', 'o1-preview',
                'o3', 'o3-pro', 'o3-mini', 'o3-deep-research',
                'o4-mini', 'o4-mini-deep-research',
                'gpt-4.1', 'gpt-4.1-mini', 'gpt-4.1-nano',
                'gpt-4o', 'gpt-4o-mini', 'gpt-4o-search-preview', 'gpt-4o-mini-search-preview',
                'gpt-4-turbo', 'gpt-4', 'gpt-3.5-turbo',
                'gpt-image-1', 'gpt-image-1-mini', 'gpt-image-1.5', 'gpt-image-2'
            ]
            ELSE '{}'::jsonb
        END
    ),
    true
)
WHERE platform = 'openai'
  AND type = 'oauth'
  AND deleted_at IS NULL;
