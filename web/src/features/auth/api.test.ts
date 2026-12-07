import { act, render, renderHook, screen } from '@testing-library/react'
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
// @vitest-environment-options {"url":"https://gateway.example.test"}
import { createElement } from 'react'
import { toast } from 'sonner'
import { afterEach, describe, expect, test, vi } from 'vitest'

import { api, type RefreshOutcome } from '@/lib/api'
import type { AuthBundle } from '@/stores/auth-store'

import { createOAuthAuthorization, executeLogout } from './api'
import { OAuthProviders } from './components/oauth-providers'
import { useOAuthLogin } from './hooks/use-oauth-login'
import { consumeOAuthLoginRedirect } from './lib/oauth-callback-mode'

afterEach(() => vi.restoreAllMocks())

const githubAuthorizationUrl = `https://github.com/login/oauth/authorize?${new URLSearchParams(
  {
    client_id: 'test-client',
    state: 'github-state',
    code_challenge_method: 'S256',
    code_challenge: 'A'.repeat(43),
    redirect_uri: 'https://gateway.example.test/oauth/github',
  }
)}`

test.each([
  ['https://gateway.example.test', true],
  ['https://other.example.test', false],
  ['http://gateway.example.test', false],
  ['invalid', false],
  [undefined, false],
] as const)(
  'only shows the GitHub login and registration button on the configured HTTPS origin: %s',
  (serverAddress, visible) => {
    render(
      createElement(OAuthProviders, {
        status: {
          github_oauth: true,
          github_client_id: 'test-client',
          discord_oauth: true,
          server_address: serverAddress,
        },
      })
    )

    expect(
      !!screen.queryByRole('button', { name: /Continue with GitHub/ })
    ).toBe(visible)
    expect(
      screen.getByRole('button', { name: /Continue with Discord/ })
    ).toBeInTheDocument()
  }
)

test('starts GitHub OAuth using the server authorization URL', async () => {
  vi.spyOn(window, 'localStorage', 'get').mockReturnValue(window.sessionStorage)
  vi.spyOn(api, 'post').mockImplementation(async (url) => {
    if (url === '/api/oauth/state') {
      return {
        data: {
          success: true,
          data: {
            flow_token: 'github-state',
            authorization_url: githubAuthorizationUrl,
          },
        },
      }
    }
    if (url === '/api/user/auth/logout') return { data: { success: true } }
    throw new Error(`Unexpected POST ${url}`)
  })
  const open = vi.spyOn(window, 'open').mockReturnValue(null)
  const { result } = renderHook(() =>
    useOAuthLogin({ github_oauth: true, github_client_id: 'test-client' })
  )

  await act(() => result.current.handleGitHubLogin())

  expect(open).toHaveBeenCalledExactlyOnceWith(githubAuthorizationUrl, '_self')
})

test.each([
  ['a legacy state-only response', 'github-state'],
  ['a missing server URL', { flow_token: 'github-state' }],
  [
    'an unexpected authorization origin',
    {
      flow_token: 'github-state',
      authorization_url: githubAuthorizationUrl.replace(
        'github.com',
        'gateway.example.test'
      ),
    },
  ],
  [
    'a mismatched state',
    {
      flow_token: 'github-state',
      authorization_url: githubAuthorizationUrl.replace(
        'state=github-state',
        'state=other-state'
      ),
    },
  ],
  [
    'an unsupported PKCE method',
    {
      flow_token: 'github-state',
      authorization_url: githubAuthorizationUrl.replace('S256', 'plain'),
    },
  ],
  [
    'duplicate authorization state parameters',
    {
      flow_token: 'github-state',
      authorization_url: `${githubAuthorizationUrl}&state=github-state`,
    },
  ],
  [
    'a callback with a query string',
    {
      flow_token: 'github-state',
      authorization_url: `${githubAuthorizationUrl}%3Fextra%3D1`,
    },
  ],
  [
    'a callback with a fragment',
    {
      flow_token: 'github-state',
      authorization_url: `${githubAuthorizationUrl}%23section`,
    },
  ],
])('rejects GitHub OAuth when the server returns %s', async (_name, data) => {
  vi.spyOn(api, 'post').mockResolvedValue({ data: { success: true, data } })

  await expect(createOAuthAuthorization('github', 'bind')).rejects.toThrow(
    'Failed to initialize OAuth'
  )
})

test.each([true, false])(
  'starts Telegram OAuth only when configuration is ready: %s',
  async (configured) => {
    vi.spyOn(window, 'localStorage', 'get').mockReturnValue(
      window.sessionStorage
    )
    const post = vi.spyOn(api, 'post').mockImplementation(async (url) => {
      if (url === '/api/oauth/state') {
        return {
          data: {
            success: true,
            data: {
              flow_token: 'telegram-state',
              authorization_url: 'https://oauth.telegram.org/auth?server=pkce',
            },
          },
        }
      }
      if (url === '/api/user/auth/logout') return { data: { success: true } }
      throw new Error(`Unexpected POST ${url}`)
    })
    const open = vi.spyOn(window, 'open').mockReturnValue(null)
    const error = vi.spyOn(toast, 'error')
    const { result } = renderHook(() =>
      useOAuthLogin(
        { telegram_oauth: true, telegram_oauth_configured: configured },
        '/console/personal'
      )
    )
    await act(() => result.current.handleTelegramLogin())
    if (configured) {
      expect(post.mock.calls.map(([url]) => url)).toEqual([
        '/api/oauth/state',
        '/api/user/auth/logout',
      ])
      expect(post).toHaveBeenCalledWith(
        '/api/oauth/state',
        expect.objectContaining({ provider: 'telegram', intent: 'login' }),
        expect.anything()
      )
      expect(open).toHaveBeenCalledWith(
        'https://oauth.telegram.org/auth?server=pkce',
        '_self'
      )
      expect(consumeOAuthLoginRedirect('telegram-state')).toBe(
        '/console/personal'
      )
    } else {
      expect(post).not.toHaveBeenCalled()
      expect(open).not.toHaveBeenCalled()
      expect(error).toHaveBeenCalledWith(
        'Telegram OAuth is not configured or enabled. Please contact your administrator.'
      )
    }
  }
)

const bundle: AuthBundle = {
  access_token: 'access-token',
  token_type: 'Bearer',
  access_expires_at: 1_900_000_000,
  user: { id: 1, username: 'test-user', role: 1 },
  session: {
    sid: 'session-b',
    current: true,
    login_method: 'password',
    ip: '127.0.0.1',
    user_agent: 'test',
    created_at: 1,
    last_active_at: 1,
    expires_at: 1_900_000_000,
  },
}

function mismatchError() {
  return {
    isAxiosError: true,
    response: {
      status: 409,
      data: { code: 'AUTH_SESSION_MISMATCH' },
    },
  }
}

describe('logout coordination', () => {
  test('returns an unsuccessful response without pretending to sign out', async () => {
    let refreshCount = 0
    const result = await executeLogout({
      getExpectedSID: () => 'session-a',
      request: async () => ({ success: false, message: 'not revoked' }),
      refresh: async () => {
        refreshCount += 1
        return { kind: 'anonymous' }
      },
    })

    expect(result).toEqual({ success: false, message: 'not revoked' })
    expect(refreshCount).toBe(0)
  })

  test('recovers a cookie mismatch and retries with the refreshed SID', async () => {
    let sid = 'session-a'
    const requestedSIDs: Array<string | undefined> = []
    const result = await executeLogout({
      getExpectedSID: () => sid,
      request: async (expectedSID) => {
        requestedSIDs.push(expectedSID)
        if (requestedSIDs.length === 1) throw mismatchError()
        return { success: true, message: '' }
      },
      refresh: async () => {
        sid = bundle.session.sid
        return { kind: 'authenticated', bundle }
      },
    })

    expect(result).toEqual({ success: true, message: '' })
    expect(requestedSIDs).toEqual(['session-a', 'session-b'])
  })

  test('treats a mismatch that refresh confirms anonymous as signed out', async () => {
    const result = await executeLogout({
      getExpectedSID: () => 'session-a',
      request: async () => {
        throw mismatchError()
      },
      refresh: async () => ({ kind: 'anonymous' }),
    })

    expect(result).toEqual({ success: true, message: '' })
  })

  test('preserves the active session when mismatch recovery is temporary', async () => {
    const originalError = mismatchError()
    const transient: RefreshOutcome = {
      kind: 'transient_error',
      error: new Error('offline'),
    }

    await expect(
      executeLogout({
        getExpectedSID: () => 'session-a',
        request: async () => {
          throw originalError
        },
        refresh: async () => transient,
      })
    ).rejects.toBe(originalError)
  })
})
