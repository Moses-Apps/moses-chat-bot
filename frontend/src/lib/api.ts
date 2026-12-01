// Shared axios instance for the moses-chat-bot frontend.
//
// The app runs on the apps origin, in a sandboxed iframe, with NO Moses session
// cookie: the browser may talk only to THIS app's own backend, under the app's
// base path (never root-relative: that would hit the gateway, not the app).
// The backend learns who is calling from the identity the Moses gateway adds
// to the request, so there are no credentials, cookies or CSRF tokens here.
// The backend rejects cross-site state changes itself (Sec-Fetch-Site).

import axios, { AxiosError, type AxiosInstance, type AxiosResponse } from 'axios';
import { mosesBasePath } from './basePath';

export interface ApiError {
  status: number;
  code: string;
  message: string;
  /** Original axios error, retained for debugging. */
  cause?: unknown;
}

function resolveBaseURL(): string {
  // import.meta.env is statically replaced by Vite at build time; the optional
  // chain guards tests that mock a bare environment.
  const env = (import.meta as { env?: Record<string, string | undefined> }).env;
  if (env?.VITE_API_BASE) return env.VITE_API_BASE;
  // The runtime deploy prefix, e.g. /apps/<tenant>/<slug>.
  return `${mosesBasePath()}/api/v1`;
}

/**
 * A Go nil slice encodes as JSON `null`, not `[]`. Pass every list from an API
 * response through asList at the transport boundary so components can always
 * `.map` it: a crash on null renders a blank page.
 */
export function asList<T>(list: T[] | null | undefined): T[] {
  return Array.isArray(list) ? list : [];
}

function toApiError(error: AxiosError): ApiError {
  const status = error.response?.status ?? 0;
  const data = error.response?.data as { code?: string; error?: string; message?: string } | undefined;
  return {
    status,
    code: data?.code ?? (status ? `http_${status}` : 'network_error'),
    message: data?.message ?? data?.error ?? error.message ?? 'Request failed',
    cause: error,
  };
}

/** Apply the error-shaping interceptor to an axios instance (exported for tests). */
export function attachInterceptors(instance: AxiosInstance): AxiosInstance {
  instance.interceptors.response.use(
    (response: AxiosResponse) => response,
    (error: AxiosError) => Promise.reject(toApiError(error)),
  );
  return instance;
}

/** Singleton client used by the rest of the app. */
export const api: AxiosInstance = attachInterceptors(
  axios.create({
    baseURL: resolveBaseURL(),
    headers: { 'Content-Type': 'application/json' },
  }),
);

export default api;
