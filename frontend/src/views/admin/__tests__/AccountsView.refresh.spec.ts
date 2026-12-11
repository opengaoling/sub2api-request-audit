import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'

import AccountsView from '../AccountsView.vue'

const {
  listAccounts,
  listWithEtag,
  getBatchTodayStats,
  getAllProxies,
  getAllGroups,
  refreshCredentials,
  showSuccess,
  showWarning,
  showError
} = vi.hoisted(() => ({
  listAccounts: vi.fn(),
  listWithEtag: vi.fn(),
  getBatchTodayStats: vi.fn(),
  getAllProxies: vi.fn(),
  getAllGroups: vi.fn(),
  refreshCredentials: vi.fn(),
  showSuccess: vi.fn(),
  showWarning: vi.fn(),
  showError: vi.fn()
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    accounts: {
      list: listAccounts,
      listWithEtag,
      getBatchTodayStats,
      delete: vi.fn(),
      batchClearError: vi.fn(),
      batchRefresh: vi.fn(),
      refreshCredentials,
      toggleSchedulable: vi.fn()
    },
    proxies: {
      getAll: getAllProxies
    },
    groups: {
      getAll: getAllGroups
    }
  }
}))

vi.mock('@/stores/app', () => ({
  useAppStore: () => ({
    showError,
    showSuccess,
    showWarning,
    showInfo: vi.fn()
  })
}))

vi.mock('@/stores/auth', () => ({
  useAuthStore: () => ({
    token: 'test-token'
  })
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string) => key
    })
  }
})

const AccountActionMenuStub = {
  props: ['show', 'account', 'position'],
  emits: ['refresh-token', 'close'],
  template: `
    <button
      data-test="refresh-single"
      @click="$emit('refresh-token', { id: 101, name: 'acc-1', platform: 'openai', type: 'oauth', status: 'error', schedulable: false })"
    >
      refresh
    </button>
  `
}

function mountView() {
  return mount(AccountsView, {
    global: {
      stubs: {
        AppLayout: { template: '<div><slot /></div>' },
        TablePageLayout: {
          template: '<div><slot name="filters" /><slot name="table" /><slot name="pagination" /></div>'
        },
        DataTable: true,
        HelpTooltip: true,
        Pagination: true,
        ConfirmDialog: true,
        AccountTableActions: { template: '<div><slot name="beforeCreate" /><slot name="after" /></div>' },
        AccountTableFilters: { template: '<div></div>' },
        AccountBulkActionsBar: true,
        AccountActionMenu: AccountActionMenuStub,
        ImportDataModal: true,
        ReAuthAccountModal: true,
        AccountTestModal: true,
        AccountStatsModal: true,
        ScheduledTestsPanel: true,
        SyncFromCrsModal: true,
        TempUnschedStatusModal: true,
        ErrorPassthroughRulesModal: true,
        TLSFingerprintProfilesModal: true,
        CreateAccountModal: true,
        EditAccountModal: true,
        BulkEditAccountModal: true,
        PlatformTypeBadge: true,
        AccountCapacityCell: true,
        AccountStatusIndicator: true,
        AccountTodayStatsCell: true,
        AccountGroupsCell: true,
        AccountUsageCell: true,
        Icon: true
      }
    }
  })
}

describe('admin AccountsView single account token refresh feedback', () => {
  beforeEach(() => {
    localStorage.clear()
    listAccounts.mockReset()
    listWithEtag.mockReset()
    getBatchTodayStats.mockReset()
    getAllProxies.mockReset()
    getAllGroups.mockReset()
    refreshCredentials.mockReset()
    showSuccess.mockReset()
    showWarning.mockReset()
    showError.mockReset()

    listAccounts.mockResolvedValue({
      items: [],
      total: 0,
      page: 1,
      page_size: 20,
      pages: 0
    })
    listWithEtag.mockResolvedValue({
      notModified: false,
      etag: '"test"',
      data: {
        items: [
          {
            id: 101,
            name: 'acc-1',
            platform: 'openai',
            type: 'oauth',
            status: 'error',
            schedulable: false
          }
        ],
        total: 1,
        page: 1,
        page_size: 20,
        pages: 1
      }
    })
    getBatchTodayStats.mockResolvedValue({ stats: {} })
    getAllProxies.mockResolvedValue([])
    getAllGroups.mockResolvedValue([])
  })

  it('shows success toast when single refresh succeeds', async () => {
    refreshCredentials.mockResolvedValue({
      id: 101,
      name: 'acc-1',
      platform: 'openai',
      type: 'oauth',
      status: 'active',
      schedulable: true
    })

    const wrapper = mountView()
    await flushPromises()

    await wrapper.get('[data-test="refresh-single"]').trigger('click')
    await flushPromises()

    expect(refreshCredentials).toHaveBeenCalledWith(101)
    expect(showSuccess).toHaveBeenCalledWith('admin.accounts.tokenRefreshed')
    expect(showError).not.toHaveBeenCalled()
  })

  it('shows warning toast when single refresh returns temporary project_id warning', async () => {
    refreshCredentials.mockResolvedValue({
      warning: 'missing_project_id_temporary',
      message: 'Token refreshed, project_id pending'
    })

    const wrapper = mountView()
    await flushPromises()

    await wrapper.get('[data-test="refresh-single"]').trigger('click')
    await flushPromises()

    expect(showWarning).toHaveBeenCalledWith('Token refreshed, project_id pending')
  })

  it('shows error toast and reloads list when single refresh fails', async () => {
    refreshCredentials.mockRejectedValue({
      status: 400,
      message: 'invalid_grant'
    })

    const wrapper = mountView()
    await flushPromises()
    const initialListCalls = listAccounts.mock.calls.length

    await wrapper.get('[data-test="refresh-single"]').trigger('click')
    await flushPromises()

    expect(showError).toHaveBeenCalledWith('invalid_grant')
    expect(showSuccess).not.toHaveBeenCalled()
    expect(listAccounts.mock.calls.length).toBeGreaterThan(initialListCalls)
  })
})
