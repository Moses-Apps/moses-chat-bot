import { describe, it, expect, vi } from 'vitest';
import axios from 'axios';
import { asList, attachInterceptors } from './api';

describe('api transport', () => {
  it('shapes failures as { status, code, message } from the backend error body', async () => {
    const instance = attachInterceptors(axios.create());
    instance.defaults.adapter = vi.fn(async (config) =>
      Promise.reject(
        Object.assign(new axios.AxiosError('boom', 'ERR_BAD_REQUEST', config, {}, {
          status: 403,
          statusText: 'Forbidden',
          headers: {},
          config,
          data: { error: 'ask an admin', code: 'admin_role_required' },
        })),
      ),
    );
    await expect(instance.get('/x')).rejects.toMatchObject({
      status: 403,
      code: 'admin_role_required',
      message: 'ask an admin',
    });
  });

  it('sends no credentials, cookies, CSRF or iframe-marker headers', async () => {
    const instance = attachInterceptors(axios.create());
    let seen: Record<string, unknown> = {};
    instance.defaults.adapter = vi.fn(async (config) => {
      seen = { creds: config.withCredentials, headers: { ...config.headers.toJSON() } };
      return { data: {}, status: 200, statusText: 'OK', headers: {}, config };
    });
    await instance.post('/x', {});
    expect(seen.creds).toBeUndefined();
    expect(Object.keys(seen.headers as object).map((k) => k.toLowerCase())).not.toContain('x-csrf-token');
    expect(Object.keys(seen.headers as object).map((k) => k.toLowerCase())).not.toContain('x-requested-with');
  });

  it('asList turns a Go nil slice (null) into an empty list', () => {
    expect(asList(null)).toEqual([]);
    expect(asList(undefined)).toEqual([]);
    expect(asList([1, 2])).toEqual([1, 2]);
  });
});
