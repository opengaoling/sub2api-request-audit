import { describe, expect, it, vi } from 'vitest'

vi.mock('@/api/admin/accounts', () => ({
  getAntigravityDefaultModelMapping: vi.fn()
}))

import { buildModelMappingObject, getModelsByPlatform, getPresetMappingsByPlatform, splitModelMappingObject } from '../useModelWhitelist'

describe('useModelWhitelist', () => {
  it('openai 模型列表包含 GPT-5.4 官方快照与 6.2 等最新支持模型', () => {
    const models = getModelsByPlatform('openai')

    expect(models).toContain('gpt-5.4')
    expect(models).toContain('gpt-5.4-mini')
    expect(models).toContain('gpt-5.4-2026-03-05')
    expect(models).toContain('codex-auto-review')
    expect(models).toContain('gpt-5.6-sol')
    expect(models).toContain('gpt-6-astra')
    expect(models).toContain('gpt-6.3-astra')
    expect(models).toContain('gpt-6.2-sol')
    expect(models).toContain('gpt-6.2-astra')
    expect(models).toContain('gpt-6.1-sol')
    expect(models).toContain('gpt-6.1-terra')
    expect(models).toContain('gpt-6-sol')
    expect(models).toContain('gpt-6-luna')
    expect(models).not.toContain('gpt-6.3')
    expect(models).not.toContain('gpt-6.2')
    expect(models).not.toContain('gpt-6.1')
    expect(models).not.toContain('gpt-6')
    expect(models).not.toContain('gpt-5.6')
    expect(models).toContain('o1')
    expect(models).toContain('o3')
    expect(models).toContain('o4-mini')
    expect(models).toContain('gpt-4o')
    expect(models).toContain('gpt-4.1')
    expect(models).toContain('gpt-image-2.6-flare')
    expect(models).toContain('gpt-image-2.6-sunburst')
  })

  it('openai 预设映射仅保留带后缀的具体模型', () => {
    const presets = getPresetMappingsByPlatform('openai')
    expect(presets).toEqual(expect.arrayContaining([
      expect.objectContaining({ label: 'GPT-6.3 Astra', from: 'gpt-6.3-astra', to: 'gpt-6.3-astra' }),
      expect.objectContaining({ label: 'GPT-6.2 Sol', from: 'gpt-6.2-sol', to: 'gpt-6.2-sol' }),
      expect.objectContaining({ label: 'GPT-6.2 Astra', from: 'gpt-6.2-astra', to: 'gpt-6.2-astra' }),
      expect.objectContaining({ label: 'GPT-6.1 Sol', from: 'gpt-6.1-sol', to: 'gpt-6.1-sol' }),
      expect.objectContaining({ label: 'GPT-6.1 Terra', from: 'gpt-6.1-terra', to: 'gpt-6.1-terra' }),
      expect.objectContaining({ label: 'GPT-6 Astra', from: 'gpt-6-astra', to: 'gpt-6-astra' }),
      expect.objectContaining({ label: 'GPT-5.6 Sol', from: 'gpt-5.6-sol', to: 'gpt-5.6-sol' })
    ]))
    expect(presets.map((p) => p.from)).not.toContain('gpt-6.3')
    expect(presets.map((p) => p.from)).not.toContain('gpt-6.2')
    expect(presets.map((p) => p.from)).not.toContain('gpt-6.1')
    expect(presets.map((p) => p.from)).not.toContain('gpt-6')
    expect(presets.map((p) => p.from)).not.toContain('gpt-5.6')
  })

  it('openai 平台名称会先归一化再匹配模型列表', () => {
    expect(getModelsByPlatform(' OpenAI ')).toContain('gpt-5.6-sol')
  })

  it('openai oauth 账号模型白名单仅包含 5.6 及以后通用模型', () => {
    const models = getModelsByPlatform('openai', 'oauth')

    expect(models).toEqual([
      'gpt-6.3-astra',
      'gpt-6.2-sol', 'gpt-6.2-astra',
      'gpt-6.1-sol', 'gpt-6.1-terra',
      'gpt-6-astra', 'gpt-6-sol', 'gpt-6-luna',
      'gpt-5.6-sol', 'gpt-5.6-terra', 'gpt-5.6-luna',
      'codex-auto-review'
    ])

    expect(models).not.toContain('gpt-6-cyber')
    expect(models).not.toContain('gpt-5.6-cyber')
    expect(models).not.toContain('gpt-daybreak-blue-latest')
    expect(models).not.toContain('gpt-daybreak-red-latest')
    expect(models).not.toContain('gpt-image-2.5-flare')
    expect(models).not.toContain('gpt-image-2.5-sunburst')
    expect(models).not.toContain('gpt-image-2.6-flare')
    expect(models).not.toContain('gpt-image-2.6-sunburst')
    expect(models).not.toContain('gpt-realtime-1.5')
    expect(models).not.toContain('gpt-realtime-2')
    expect(models).not.toContain('gpt-realtime-2.1')
    expect(models).not.toContain('gpt-realtime-2.1-mini')
    expect(models).not.toContain('gpt-realtime-translate')
    expect(models).not.toContain('gpt-4o-realtime-preview')
    expect(models).not.toContain('gpt-5.2-2025-12-11')
    expect(models).not.toContain('gpt-5.2-pro-2025-12-11')
    expect(models).not.toContain('gpt-5.5')
    expect(models).not.toContain('gpt-5.4')
    expect(models).not.toContain('gpt-4o')
  })

  it('openai 模型列表不再暴露已下线的 ChatGPT 登录 Codex 模型', () => {
    const models = getModelsByPlatform('openai')

    expect(models).not.toContain('gpt-5')
    expect(models).not.toContain('gpt-5.1')
    expect(models).not.toContain('gpt-5.1-codex')
    expect(models).not.toContain('gpt-5.1-codex-max')
    expect(models).not.toContain('gpt-5.1-codex-mini')
    expect(models).not.toContain('gpt-5.2-codex')
    expect(models).not.toContain('gpt-5.3-codex')
  })

  it('antigravity 模型列表包含图片模型兼容项', () => {
    const models = getModelsByPlatform('antigravity')

    expect(models).toContain('gemini-2.5-flash-image')
    expect(models).toContain('gemini-3.1-flash-image')
    expect(models).toContain('gemini-3-pro-image')
  })

  it('Claude 模型列表包含新发布的 Claude 模型', () => {
    expect(getModelsByPlatform('claude')).toContain('claude-fable-5')
    expect(getModelsByPlatform('antigravity')).toContain('claude-fable-5')
    expect(getModelsByPlatform('claude')).toContain('claude-opus-4-8')
    expect(getModelsByPlatform('antigravity')).toContain('claude-opus-4-8')
  })

  it('gemini 模型列表包含原生生图模型', () => {
    const models = getModelsByPlatform('gemini')

    expect(models).toContain('gemini-2.5-flash-image')
    expect(models).toContain('gemini-3.1-flash-image')
    expect(models.indexOf('gemini-3.1-flash-image')).toBeLessThan(models.indexOf('gemini-2.0-flash'))
    expect(models.indexOf('gemini-2.5-flash-image')).toBeLessThan(models.indexOf('gemini-2.5-flash'))
  })

  it('antigravity 模型列表会把新的 Gemini 图片模型排在前面', () => {
    const models = getModelsByPlatform('antigravity')

    expect(models.indexOf('gemini-3.1-flash-image')).toBeLessThan(models.indexOf('gemini-2.5-flash'))
    expect(models.indexOf('gemini-2.5-flash-image')).toBeLessThan(models.indexOf('gemini-2.5-flash-lite'))
  })

  it('whitelist 模式会忽略通配符条目', () => {
    const mapping = buildModelMappingObject('whitelist', ['claude-*', 'gemini-3.1-flash-image'], [])
    expect(mapping).toEqual({
      'gemini-3.1-flash-image': 'gemini-3.1-flash-image'
    })
  })

  it('whitelist 模式会保留 GPT-5.4 官方快照的精确映射', () => {
    const mapping = buildModelMappingObject('whitelist', ['gpt-5.4-2026-03-05'], [])

    expect(mapping).toEqual({
      'gpt-5.4-2026-03-05': 'gpt-5.4-2026-03-05'
    })
  })

  it('whitelist keeps GPT-5.4 mini exact mappings', () => {
    const mapping = buildModelMappingObject('whitelist', ['gpt-5.4-mini'], [])

    expect(mapping).toEqual({
      'gpt-5.4-mini': 'gpt-5.4-mini'
    })
  })

  it('combined 模式会同时保留白名单身份映射和模型映射', () => {
    const mapping = buildModelMappingObject(
      'combined',
      ['gpt-5.4', 'claude-*'],
      [
        { from: 'gpt-latest', to: 'gpt-5.4' },
        { from: 'gpt-5.4', to: 'gpt-5.4-mini' }
      ]
    )

    expect(mapping).toEqual({
      'gpt-5.4': 'gpt-5.4-mini',
      'gpt-latest': 'gpt-5.4'
    })
  })

  it('splitModelMappingObject 会把身份映射还原成白名单，其余保留为映射', () => {
    const parsed = splitModelMappingObject({
      'gpt-5.4': 'gpt-5.4',
      'gpt-latest': 'gpt-5.4',
      ' ': 'gpt-empty',
      broken: 123
    })

    expect(parsed).toEqual({
      allowedModels: ['gpt-5.4'],
      modelMappings: [{ from: 'gpt-latest', to: 'gpt-5.4' }]
    })
  })
})
