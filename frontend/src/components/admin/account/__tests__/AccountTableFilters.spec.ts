import { mount } from '@vue/test-utils'
import { describe, expect, it, vi } from 'vitest'
import AccountTableFilters from '../AccountTableFilters.vue'

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string) => key
    })
  }
})

const SelectStub = {
  props: ['modelValue', 'options'],
  emits: ['update:modelValue', 'change'],
  template: `
    <select
      class="select-stub"
      :value="modelValue ?? ''"
      @change="onChange"
    >
      <option v-for="opt in options" :key="String(opt.value)" :value="opt.value">
        {{ opt.label }}
      </option>
    </select>
  `,
  methods: {
    onChange(e: Event) {
      const target = e.target as HTMLSelectElement
      ;(this as any).$emit('update:modelValue', target.value)
      ;(this as any).$emit('change')
    }
  }
}

describe('AccountTableFilters', () => {
  it('renders plan_type options including Pro and emits filter updates', async () => {
    const wrapper = mount(AccountTableFilters, {
      props: {
        searchQuery: '',
        filters: {
          platform: '',
          type: '',
          status: '',
          privacy_mode: '',
          plan_type: '',
          group: ''
        },
        groups: []
      },
      global: {
        stubs: {
          Select: SelectStub,
          SearchInput: true
        }
      }
    })

    const selects = wrapper.findAllComponents(SelectStub)
    expect(selects).toHaveLength(6)

    const planTypeSelect = selects[4]
    const options = planTypeSelect.props('options') as Array<{ value: string; label: string }>
    expect(options).toEqual([
      { value: '', label: 'admin.accounts.allPlanTypes' },
      { value: '__unset__', label: 'admin.accounts.planTypeUnset' },
      { value: 'pro', label: 'Pro' },
      { value: 'prolite', label: 'Pro Lite' },
      { value: 'plus', label: 'Plus' },
      { value: 'team', label: 'Team' },
      { value: 'ultra', label: 'Ultra' },
      { value: 'free', label: 'Free' },
      { value: 'abnormal', label: 'admin.accounts.subscriptionAbnormal' }
    ])

    await planTypeSelect.find('select').setValue('pro')

    expect(wrapper.emitted('update:filters')).toEqual([
      [
        {
          platform: '',
          type: '',
          status: '',
          privacy_mode: '',
          plan_type: 'pro',
          group: ''
        }
      ]
    ])
    expect(wrapper.emitted('change')).toHaveLength(1)
  })
})
