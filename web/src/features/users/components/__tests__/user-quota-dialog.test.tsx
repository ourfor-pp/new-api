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
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, test, vi } from 'vitest'

import { api } from '@/lib/api'

import { UserQuotaDialog } from '../user-quota-dialog'

function renderQuotaDialog() {
  const onSuccess = vi.fn()
  render(
    <UserQuotaDialog
      open
      userId={7}
      currentQuota={500000}
      onOpenChange={() => undefined}
      onSuccess={onSuccess}
    />
  )
  return onSuccess
}

test('an empty override cannot clear the balance but explicit zero can', async () => {
  const user = userEvent.setup()
  const post = vi
    .spyOn(api, 'post')
    .mockResolvedValue({ data: { success: true } })
  const onSuccess = renderQuotaDialog()
  await user.click(screen.getByRole('button', { name: 'Override' }))
  const input = screen.getByRole('spinbutton')
  const confirm = screen.getByRole('button', { name: 'Confirm' })
  await user.click(input)
  await user.keyboard('{Enter}')
  expect(post).not.toHaveBeenCalled()
  expect(confirm).toBeDisabled()

  await user.type(input, '0')
  expect(confirm).toBeEnabled()
  await user.click(confirm)
  await waitFor(() => expect(onSuccess).toHaveBeenCalledOnce())
  expect(post).toHaveBeenCalledWith('/api/user/manage', {
    id: 7,
    action: 'add_quota',
    mode: 'override',
    value: 0,
  })
})

test('Enter cannot repeat a pending adjustment and a failed request can be retried', async () => {
  const user = userEvent.setup()
  let finish!: () => void
  const pending = new Promise<void>((resolve) => {
    finish = resolve
  })
  const post = vi
    .spyOn(api, 'post')
    .mockImplementationOnce(async () => {
      await pending
      return { data: { success: false, message: 'Try again' } }
    })
    .mockResolvedValue({ data: { success: true } })
  const onSuccess = renderQuotaDialog()
  const input = screen.getByRole('spinbutton')
  await user.type(input, '1{Enter}')
  fireEvent.keyDown(input, { key: 'Enter', repeat: true })
  fireEvent.keyDown(input, { key: 'Enter' })
  expect(post).toHaveBeenCalledOnce()
  expect(screen.getByRole('button', { name: 'Processing...' })).toBeDisabled()
  finish()
  const confirm = await screen.findByRole('button', { name: 'Confirm' })
  expect(onSuccess).not.toHaveBeenCalled()
  fireEvent.keyDown(input, { key: 'Enter', repeat: true })
  expect(post).toHaveBeenCalledOnce()
  await user.click(confirm)
  await waitFor(() => expect(onSuccess).toHaveBeenCalledOnce())
  expect(post).toHaveBeenCalledTimes(2)
})
