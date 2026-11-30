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
import { skipToken, useQuery, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'

import { ErrorState } from '@/components/error-state'
import { MultiSelect } from '@/components/multi-select'
import { useDebounce } from '@/hooks/use-debounce'
import { getServerErrorMessage } from '@/lib/server-error-message'

import { getCyberWhitelistUsers, type CyberWhitelistUser } from './api'

export function CyberWhitelistSelect(props: {
  userId: number
  ids: number[]
  onChange: (ids: number[]) => void
  disabled: boolean
  invalid: boolean
}) {
  const { t } = useTranslation()
  const client = useQueryClient()
  const [open, setOpen] = useState(false)
  const [search, setSearch] = useState('')
  const keyword = search.trim()
  const debounced = useDebounce(keyword, 250)
  const metadataKey = [
    'cyber',
    props.userId,
    'whitelist-users',
    'metadata',
  ] as const
  const metadata = useQuery<ReadonlyMap<number, CyberWhitelistUser | null>>({
    queryKey: metadataKey,
    queryFn: skipToken,
  }).data
  const unknownIDs = props.ids.filter((id) => !metadata?.has(id))
  const selected = useQuery({
    queryKey: ['cyber', props.userId, 'whitelist-users', 'lookup', unknownIDs],
    queryFn: async ({ signal }) => {
      const rows = await getCyberWhitelistUsers(unknownIDs, signal)
      const byID = new Map(rows.map((row) => [row.id, row]))
      client.setQueryData<ReadonlyMap<number, CyberWhitelistUser | null>>(
        metadataKey,
        (previous) => {
          const next = new Map(previous)
          for (const id of unknownIDs) next.set(id, byID.get(id) ?? null)
          return next
        }
      )
      return rows
    },
    enabled: unknownIDs.length > 0,
    retry: false,
    meta: { errorToast: false },
  })
  const results = useQuery({
    queryKey: ['cyber', props.userId, 'whitelist-users', 'search', debounced],
    queryFn: ({ signal }) => getCyberWhitelistUsers(debounced, signal),
    enabled: open && !props.disabled && keyword === debounced,
    staleTime: 60_000,
    retry: false,
    meta: { errorToast: false },
  })
  const matches = keyword === debounced ? (results.data ?? []) : []
  const rows = new Map(metadata)
  for (const row of matches) rows.set(row.id, row)
  const options = [
    ...new Set([...matches.map((row) => row.id), ...props.ids]),
  ].map((id) => {
    const row = rows.get(id)
    return {
      value: String(id),
      label: row ? `${row.username} (#${id})` : `#${id}`,
      hint: row === null ? t('Unavailable user') : undefined,
    }
  })
  const error = selected.error ?? results.error

  return (
    <div className='space-y-1.5'>
      <MultiSelect
        id='cyber-whitelist-users'
        aria-describedby='cyber-whitelist-description'
        aria-invalid={props.invalid}
        options={options}
        selected={props.ids.map(String)}
        onChange={(values) => {
          client.setQueryData<ReadonlyMap<number, CyberWhitelistUser | null>>(
            metadataKey,
            rows
          )
          props.onChange(values.map(Number))
        }}
        disabled={props.disabled}
        placeholder={t('Search by user ID or username')}
        maxVisibleChips={4}
        remoteSearch={{ onSearchChange: setSearch, onOpenChange: setOpen }}
        emptyText={
          keyword !== debounced || results.isFetching
            ? t('Loading...')
            : t('No matching users')
        }
      />
      {error && (
        <ErrorState
          description={getServerErrorMessage(error)}
          onRetry={() => {
            if (selected.isError) void selected.refetch()
            if (results.isError) void results.refetch()
          }}
        />
      )}
    </div>
  )
}
