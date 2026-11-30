/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  cleanup,
  render,
  screen,
  waitFor,
  within,
} from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { AxiosError, AxiosHeaders } from 'axios'
import { afterEach, expect, it, vi } from 'vitest'

import { api } from '@/lib/api'

import { fetchCyber, getCyberWhitelistUsers, type CyberPolicy } from '../api'
import { CyberBans } from '../CyberBans'
import { CyberEvents } from '../CyberEvents'
import { CyberPolicySettings } from '../CyberPolicySettings'

const policy: CyberPolicy = {
  mode: 'shadow',
  scope: 'token',
  token_ids: [82],
  channel_ids: [],
  ttl_seconds: 600,
  match_message: false,
}

const clients: QueryClient[] = []

function renderPanel(panel: React.ReactNode) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  clients.push(client)
  return render(
    <QueryClientProvider client={client}>{panel}</QueryClientProvider>
  )
}

afterEach(() => {
  cleanup()
  for (const client of clients.splice(0)) client.clear()
})

it('saves all-token permanent enforcement only after the operator confirms', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: { success: true, data: policy },
  })
  const save = vi.spyOn(api, 'put').mockResolvedValue({
    data: {
      success: true,
      data: {
        ...policy,
        mode: 'enforce',
        scope: 'all',
        ttl_seconds: 0,
        match_message: true,
      },
    },
  })
  const user = userEvent.setup()
  renderPanel(<CyberPolicySettings userId={1} canWrite />)
  expect(
    await screen.findByText(
      /retain conversation text and visible responses, excluding attachments/
    )
  ).toBeVisible()
  await user.selectOptions(
    await screen.findByRole('combobox', { name: 'Mode' }),
    'enforce'
  )
  await user.selectOptions(
    screen.getByRole('combobox', { name: 'Scope' }),
    'all'
  )
  await user.selectOptions(
    screen.getByRole('combobox', { name: 'Ban duration' }),
    '0'
  )
  await user.click(screen.getByRole('switch', { name: /Match cyber_policy/ }))
  await user.click(screen.getByRole('button', { name: 'Save' }))
  const dialog = await screen.findByRole('alertdialog')
  expect(save).not.toHaveBeenCalled()
  await user.click(within(dialog).getByRole('button', { name: 'Save' }))
  expect(save).toHaveBeenCalledWith(
    '/api/cyber/policy',
    expect.objectContaining({
      mode: 'enforce',
      scope: 'all',
      ttl_seconds: 0,
      match_message: true,
    })
  )
})

it('switches permanent enforcement to a ten-minute ban after confirmation', async () => {
  const current = { ...policy, mode: 'enforce', scope: 'all', ttl_seconds: 0 }
  vi.spyOn(api, 'get').mockResolvedValue({
    data: { success: true, data: current },
  })
  const save = vi.spyOn(api, 'put').mockResolvedValue({
    data: { success: true, data: { ...current, ttl_seconds: 600 } },
  })
  const user = userEvent.setup()
  renderPanel(<CyberPolicySettings userId={1} canWrite />)
  const duration = await screen.findByRole('combobox', { name: 'Ban duration' })
  expect(duration).toHaveValue('0')
  await user.selectOptions(duration, '600')
  await user.click(screen.getByRole('button', { name: 'Save' }))
  const dialog = await screen.findByRole('alertdialog')
  expect(save).not.toHaveBeenCalled()
  await user.click(within(dialog).getByRole('button', { name: 'Save' }))
  expect(save).toHaveBeenCalledWith(
    '/api/cyber/policy',
    expect.objectContaining({ ttl_seconds: 600 })
  )
})

it('preserves an existing custom duration and saves an edited duration', async () => {
  const current = { ...policy, ttl_seconds: 900 }
  vi.spyOn(api, 'get').mockResolvedValue({
    data: { success: true, data: current },
  })
  const save = vi.spyOn(api, 'put').mockResolvedValue({
    data: { success: true, data: { ...current, ttl_seconds: 120 } },
  })
  const user = userEvent.setup()
  renderPanel(<CyberPolicySettings userId={1} canWrite />)
  const duration = await screen.findByRole('combobox', { name: 'Ban duration' })
  expect(duration).toHaveValue('custom')
  const seconds = screen.getByRole('spinbutton', { name: /Ban duration/ })
  expect(seconds).toHaveValue(900)
  await user.clear(seconds)
  await user.type(seconds, '120')
  await user.click(screen.getByRole('button', { name: 'Save' }))
  const dialog = await screen.findByRole('alertdialog')
  await user.click(within(dialog).getByRole('button', { name: 'Save' }))
  expect(save).toHaveBeenCalledWith(
    '/api/cyber/policy',
    expect.objectContaining({ ttl_seconds: 120 })
  )
})

it('shows the live policy without editable controls to administrators without write access', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: { success: true, data: policy },
  })
  renderPanel(<CyberPolicySettings userId={2} canWrite={false} />)
  expect(await screen.findByRole('combobox', { name: 'Mode' })).toBeDisabled()
  expect(
    screen.getByRole('switch', {
      name: 'Record full Cyber requests and responses',
    })
  ).toHaveAttribute('aria-disabled', 'true')
  expect(screen.queryByRole('button', { name: 'Save' })).not.toBeInTheDocument()
  expect(
    screen.getByRole('combobox', { name: 'Cyber user whitelist' })
  ).toBeDisabled()
})

it('searches users, preserves saved names and saves a user whitelist after confirmation', async () => {
  const current = { ...policy, whitelist: { user_ids: [12] } }
  const saved = { ...policy, whitelist: { user_ids: [12, 34] } }
  vi.spyOn(api, 'get').mockImplementation(async (path, config) => {
    if (path === '/api/cyber/policy') {
      return { data: { success: true, data: current } }
    }
    const users = new URLSearchParams(config?.params).has('id')
      ? [{ id: 12, username: 'alice' }]
      : [{ id: 34, username: 'bob' }]
    return { data: { success: true, data: users } }
  })
  const save = vi.spyOn(api, 'put').mockResolvedValue({
    data: { success: true, data: saved },
  })
  const user = userEvent.setup()
  renderPanel(<CyberPolicySettings userId={1} canWrite />)
  expect(await screen.findByText('alice (#12)')).toBeVisible()
  const input = screen.getByRole('combobox', { name: 'Cyber user whitelist' })
  await user.click(input)
  await user.type(input, 'bob')
  await user.click(await screen.findByRole('option', { name: 'bob (#34)' }))
  await user.tab()
  expect(screen.getByText('alice (#12)')).toBeVisible()
  expect(screen.getByText('bob (#34)')).toBeVisible()
  await user.click(screen.getByRole('button', { name: 'Save' }))
  const dialog = await screen.findByRole('alertdialog')
  expect(save).not.toHaveBeenCalled()
  await user.click(within(dialog).getByRole('button', { name: 'Save' }))
  await waitFor(() =>
    expect(save).toHaveBeenCalledWith(
      '/api/cyber/policy',
      expect.objectContaining({ whitelist: { user_ids: [12, 34] } })
    )
  )
})

it('shows a whitelist lookup failure and retries without changing the saved user IDs', async () => {
  let fail = true
  vi.spyOn(api, 'get').mockImplementation(async (path) => {
    if (path === '/api/cyber/policy') {
      return {
        data: {
          success: true,
          data: { ...policy, whitelist: { user_ids: [12] } },
        },
      }
    }
    if (fail) {
      return { data: { success: false, message: 'User lookup unavailable' } }
    }
    return { data: { success: true, data: [{ id: 12, username: 'alice' }] } }
  })
  const user = userEvent.setup()
  renderPanel(<CyberPolicySettings userId={1} canWrite />)
  expect(await screen.findByText('User lookup unavailable')).toBeVisible()
  expect(screen.getByText('#12')).toBeVisible()
  expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled()
  fail = false
  await user.click(screen.getByRole('button', { name: 'Retry' }))
  expect(await screen.findByText('alice (#12)')).toBeVisible()
  expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled()
})

it('reuses recent user search results when reopening the whitelist selector', async () => {
  const get = vi.spyOn(api, 'get').mockImplementation(async (path) => ({
    data: {
      success: true,
      data:
        path === '/api/cyber/policy' ? policy : [{ id: 34, username: 'bob' }],
    },
  }))
  const user = userEvent.setup()
  renderPanel(<CyberPolicySettings userId={1} canWrite />)
  const input = await screen.findByRole('combobox', {
    name: 'Cyber user whitelist',
  })
  await user.click(input)
  expect(await screen.findByRole('option', { name: 'bob (#34)' })).toBeVisible()
  await user.tab()
  await user.click(input)
  expect(await screen.findByRole('option', { name: 'bob (#34)' })).toBeVisible()
  expect(
    get.mock.calls.filter(([path]) => path === '/api/cyber/whitelist/users')
  ).toHaveLength(1)
})

it('keeps unavailable users visible and lets the operator remove them from the whitelist', async () => {
  vi.spyOn(api, 'get').mockImplementation(async (path) => ({
    data: {
      success: true,
      data:
        path === '/api/cyber/policy'
          ? { ...policy, whitelist: { user_ids: [12] } }
          : [],
    },
  }))
  const save = vi.spyOn(api, 'put').mockResolvedValue({
    data: { success: true, data: { ...policy, whitelist: { user_ids: [] } } },
  })
  const user = userEvent.setup()
  renderPanel(<CyberPolicySettings userId={1} canWrite />)
  expect(await screen.findByTitle('Unavailable user')).toBeVisible()
  await user.click(
    screen.getByRole('combobox', { name: 'Cyber user whitelist' })
  )
  await user.keyboard('{Backspace}')
  await user.tab()
  await user.click(screen.getByRole('button', { name: 'Save' }))
  const dialog = await screen.findByRole('alertdialog')
  await user.click(within(dialog).getByRole('button', { name: 'Save' }))
  await waitFor(() =>
    expect(save).toHaveBeenCalledWith(
      '/api/cyber/policy',
      expect.objectContaining({ whitelist: { user_ids: [] } })
    )
  )
})

it('looks up large saved whitelists in bounded requests while preserving every user', async () => {
  vi.spyOn(api, 'get').mockImplementation(async (_path, config) => ({
    data: {
      success: true,
      data: new URLSearchParams(config?.params)
        .getAll('id')
        .map((value) => ({ id: Number(value), username: `user-${value}` })),
    },
  }))
  const ids = Array.from(
    { length: 1024 },
    (_, index) => Number.MAX_SAFE_INTEGER - index
  )
  const users = await getCyberWhitelistUsers(ids, new AbortController().signal)
  expect(users.map((user) => user.id)).toEqual(ids)
  expect(vi.mocked(api.get).mock.calls.length).toBeLessThanOrEqual(6)
  for (const [, config] of vi.mocked(api.get).mock.calls) {
    expect(String(config?.params).length).toBeLessThan(4096)
  }
})

it('allows continuing an empty scan window and distinguishes storage errors from zero bans', async () => {
  vi.spyOn(api, 'get')
    .mockResolvedValueOnce({
      data: { success: true, data: { items: [], cursor: '15' } },
    })
    .mockRejectedValueOnce(
      new AxiosError('Request failed', undefined, undefined, undefined, {
        data: { success: false, message: 'Cyber ban storage unavailable' },
        status: 503,
        statusText: 'Unavailable',
        headers: {},
        config: { headers: new AxiosHeaders() },
      })
    )
  renderPanel(<CyberBans userId={1} canWrite />)
  await userEvent.click(await screen.findByRole('button', { name: 'Next' }))
  expect(await screen.findByText('Cyber ban storage unavailable')).toBeVisible()
  expect(screen.queryByText('No active session bans')).not.toBeInTheDocument()
})

it('separates a newly written ban from a request blocked before relay', async () => {
  const base = {
    created_at: 1795000000,
    channel_id: 3,
    token_id: 82,
    token_name: 'test',
    protocol: 'sse',
    source: 'message',
  }
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      success: true,
      data: {
        total: 2,
        items: [
          {
            ...base,
            request_id: 'upstream-rejection',
            action: 'permanent',
            error_code: 'cyber_policy',
          },
          {
            ...base,
            request_id: 'subsequent-block',
            action: 'blocked',
            error_code: 'cyber_session_blocked',
          },
        ],
      },
    },
  })
  renderPanel(<CyberEvents userId={1} />)
  const eventRow = await screen.findByRole('row', {
    name: /Permanent ban recorded/,
  })
  expect(
    screen.getByRole('row', { name: /Request blocked locally/ })
  ).toBeVisible()
  expect(within(eventRow).getByRole('link')).toHaveAttribute(
    'href',
    '/conversation-audit/?request_id=upstream-rejection'
  )
})

it('keeps old policies blocking and requires an enabled fallback plus explicit data-routing confirmation', async () => {
  vi.spyOn(api, 'get').mockImplementation(async (url) => ({
    data: {
      success: true,
      data:
        url === '/api/cyber/policy'
          ? policy
          : {
              channels: [
                {
                  id: 3,
                  name: 'Fallback upstream',
                  status: 1,
                  groups: ['default'],
                },
                {
                  id: 4,
                  name: 'Disabled upstream',
                  status: 2,
                  groups: ['default'],
                },
              ],
              groups: ['default'],
            },
    },
  }))
  const save = vi
    .spyOn(api, 'put')
    .mockResolvedValue({ data: { success: true, data: policy } })
  const user = userEvent.setup()
  renderPanel(<CyberPolicySettings userId={1} canWrite />)
  const action = await screen.findByRole('combobox', {
    name: 'Action for blocked sessions',
  })
  expect(action).toHaveValue('block')
  await user.selectOptions(action, 'reroute')
  const target = await screen.findByRole('combobox', {
    name: 'Fallback channel',
  })
  expect(
    await screen.findByRole('option', { name: '#4 Disabled upstream' })
  ).toBeDisabled()
  await user.selectOptions(target, '3')
  await user.click(screen.getByRole('button', { name: 'Save' }))
  const dialog = await screen.findByRole('alertdialog')
  expect(within(dialog).getByText(/Request context will be sent/)).toBeVisible()
  expect(save).not.toHaveBeenCalled()
  await user.click(within(dialog).getByRole('button', { name: 'Save' }))
  expect(save).toHaveBeenCalledWith(
    '/api/cyber/policy',
    expect.objectContaining({
      blocked_action: 'reroute',
      fallback_channel_id: 3,
    })
  )
})

it('does not save rerouting when no fallback channels are available', async () => {
  vi.spyOn(api, 'get').mockImplementation(async (url) => ({
    data: {
      success: true,
      data: url === '/api/cyber/policy' ? policy : { channels: [], groups: [] },
    },
  }))
  const save = vi.spyOn(api, 'put')
  const user = userEvent.setup()
  renderPanel(<CyberPolicySettings userId={1} canWrite />)
  await user.selectOptions(
    await screen.findByRole('combobox', {
      name: 'Action for blocked sessions',
    }),
    'reroute'
  )
  expect(await screen.findByText('No available channels')).toBeVisible()
  await user.click(screen.getByRole('button', { name: 'Save' }))
  expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument()
  expect(save).not.toHaveBeenCalled()
})

it('defaults Cyber full payload capture on and persists an explicit off selection', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: { success: true, data: policy },
  })
  const save = vi.spyOn(api, 'put').mockResolvedValue({
    data: { success: true, data: { ...policy, capture_full_payload: false } },
  })
  const user = userEvent.setup()
  renderPanel(<CyberPolicySettings userId={1} canWrite />)
  const capture = await screen.findByRole('switch', {
    name: 'Record full Cyber requests and responses',
  })
  expect(capture).toBeChecked()
  await user.click(capture)
  await user.click(screen.getByRole('button', { name: 'Save' }))
  const dialog = await screen.findByRole('alertdialog')
  await user.click(within(dialog).getByRole('button', { name: 'Save' }))
  expect(save).toHaveBeenCalledWith(
    '/api/cyber/policy',
    expect.objectContaining({ capture_full_payload: false })
  )
  expect(
    await screen.findByRole('switch', {
      name: 'Record full Cyber requests and responses',
    })
  ).not.toBeChecked()
})

it('loads the policy with a fresh signal after an earlier mount cancels its request', async () => {
  const adapter = api.defaults.adapter
  api.defaults.adapter = async (config) => ({
    config,
    data: { success: true, data: policy },
    status: 200,
    statusText: 'OK',
    headers: {},
  })
  try {
    const firstMount = new AbortController()
    const first = fetchCyber('policy', undefined, firstMount.signal)
    const canceled = expect(first).rejects.toMatchObject({
      code: 'ERR_CANCELED',
    })
    firstMount.abort()
    const next = fetchCyber('policy', undefined, new AbortController().signal)
    await canceled
    await expect(next).resolves.toEqual(policy)
  } finally {
    api.defaults.adapter = adapter
  }
})

it('clears a rotated webhook secret after saving and omits it on the next policy update', async () => {
  const current: CyberPolicy = {
    ...policy,
    notify_webhook_url: 'https://hooks.example.com/cyber',
    notify_webhook_secret: '',
    notify_webhook_secret_configured: true,
  }
  vi.spyOn(api, 'get').mockResolvedValue({
    data: { success: true, data: current },
  })
  const save = vi.spyOn(api, 'put').mockResolvedValue({
    data: { success: true, data: current },
  })
  const user = userEvent.setup()
  renderPanel(<CyberPolicySettings userId={1} canWrite />)
  const secret = await screen.findByLabelText(/Ban notification webhook secret/)
  await user.type(secret, 'rotated-secret')
  await user.click(screen.getByRole('button', { name: 'Save' }))
  await user.click(
    within(await screen.findByRole('alertdialog')).getByRole('button', {
      name: 'Save',
    })
  )
  await waitFor(() => expect(secret).toHaveValue(''))
  expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled()
  expect(save).toHaveBeenLastCalledWith(
    '/api/cyber/policy',
    expect.objectContaining({ notify_webhook_secret: 'rotated-secret' })
  )

  await user.click(screen.getByRole('switch', { name: /Match cyber_policy/ }))
  await user.click(screen.getByRole('button', { name: 'Save' }))
  await user.click(
    within(await screen.findByRole('alertdialog')).getByRole('button', {
      name: 'Save',
    })
  )
  expect(save).toHaveBeenLastCalledWith(
    '/api/cyber/policy',
    expect.objectContaining({ notify_webhook_secret: '', match_message: true })
  )
})
